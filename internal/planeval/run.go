package planeval

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/ai"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/builderassistant"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/config"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/modelloop"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/text"
)

// Provider is one model to measure, as a store's AI profile would name it.
// Its key is read from the environment variable KeyEnv, never from the
// file. The prices, when given, turn the tokens into a cost.
type Provider struct {
	Provider         string  `json:"provider"`
	BaseURL          string  `json:"baseUrl"`
	Model            string  `json:"model"`
	ReasoningEffort  string  `json:"reasoningEffort"`
	KeyEnv           string  `json:"keyEnv"`
	InputUSDPerMTok  float64 `json:"inputUsdPerMTok"`
	OutputUSDPerMTok float64 `json:"outputUsdPerMTok"`
}

// LoadProviders reads the providers file: a JSON array.
func LoadProviders(path string) ([]Provider, error) {
	var providers []Provider
	if err := readJSON(path, &providers); err != nil {
		return nil, err
	}
	if len(providers) == 0 {
		return nil, fmt.Errorf("planeval: %s names no provider", path)
	}
	for _, p := range providers {
		// The value is printed when the variable is empty: a key pasted
		// here must not be, so only a variable's name is taken.
		if !variableName.MatchString(p.KeyEnv) {
			return nil, fmt.Errorf("planeval: %s: the keyEnv of %q must be "+
				"the name of an environment variable (capitals, digits and "+
				"underscores), never a key", path, p.Provider)
		}
	}
	return providers, nil
}

var variableName = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)

// profile is p as a store's AI profile, or why it cannot be measured.
func (p Provider) profile(getenv func(string) string) (*django.AIProfile, string) {
	switch {
	case p.Model == "":
		return nil, "no model named"
	case getenv(p.KeyEnv) == "":
		return nil, fmt.Sprintf("no key in %q", p.KeyEnv)
	}
	profile := &django.AIProfile{Provider: p.Provider, BaseURL: p.BaseURL,
		Model: p.Model, APIKey: getenv(p.KeyEnv),
		ReasoningEffort: p.ReasoningEffort}
	if err := ai.ValidateProfile(profile); err != nil {
		return nil, "the profile is not valid"
	}
	return profile, ""
}

// The outcomes of a case: the plan passed the gateway's checks at the
// first answer or after the repair, was refused after it, or no answer
// came (the provider's or the case's failure).
const (
	StatusPassed   = "passed"
	StatusRepaired = "repaired"
	StatusRefused  = "refused"
	StatusError    = "error"
)

// Result is one case on one provider.
type Result struct {
	Provider     string                 `json:"provider"`
	Model        string                 `json:"model"`
	Case         string                 `json:"case"`
	Status       string                 `json:"status"`
	Error        string                 `json:"error,omitempty"`
	Plan         *builderassistant.Plan `json:"plan,omitempty"`
	Score        *Score                 `json:"score,omitempty"`
	InputTokens  int64                  `json:"inputTokens"`
	OutputTokens int64                  `json:"outputTokens"`
	// CostUSD is nil when it is not known: the provider states no price,
	// or a call failed or reported no usage.
	CostUSD *float64 `json:"costUsd,omitempty"`
}

// Unmeasured is a provider's model that could not be measured, and why.
type Unmeasured struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
	Why      string `json:"why"`
}

// Measurement is a whole run.
type Measurement struct {
	Results     []Result     `json:"results"`
	NotMeasured []Unmeasured `json:"notMeasured"`
}

// errorRunes bounds a provider's answer kept in a result.
const errorRunes = 500

// callsPerCase is the most model calls one case makes: the plan and its
// one repair.
const callsPerCase = 2

// Run sends every case through the plan mode on every provider that can be
// measured, one call at a time. A run that could make more than maxCalls
// model calls is refused before the first. A run cut short answers what it
// has, with ctx's error.
func Run(
	ctx context.Context, cfg config.Config, client *ai.Client,
	providers []Provider, cases []Case, catalogues string, maxCalls int,
	getenv func(string) string, log *slog.Logger,
) (Measurement, error) {
	inputs := make([]builderassistant.PlanCase, len(cases))
	for i, c := range cases {
		var err error
		if inputs[i], err = c.planCase(catalogues); err != nil {
			return Measurement{}, err
		}
	}
	var m Measurement
	type measured struct {
		provider Provider
		profile  *django.AIProfile
	}
	var run []measured
	for _, p := range providers {
		profile, why := p.profile(getenv)
		if profile == nil {
			m.NotMeasured = append(m.NotMeasured, Unmeasured{
				Provider: p.Provider, Model: p.Model, Why: why})
			continue
		}
		run = append(run, measured{p, profile})
	}
	calls := len(run) * len(cases) * callsPerCase
	if calls > maxCalls {
		return m, fmt.Errorf("planeval: %d cases on %d models can make %d "+
			"model calls, more than the %d allowed (-max-calls)", len(cases),
			len(run), calls, maxCalls)
	}
	log.InfoContext(ctx, "model calls at most", slog.Int("calls", calls))
	for _, on := range run {
		for i, c := range cases {
			if err := ctx.Err(); err != nil {
				return m, err
			}
			log.InfoContext(ctx, "planning", slog.String("provider",
				on.provider.Provider), slog.String("case", c.Name))
			made, err := builderassistant.RunPlan(ctx, cfg, client,
				on.profile, inputs[i], log)
			// A call the person interrupted says nothing of the provider.
			if err != nil && ctx.Err() != nil {
				return m, ctx.Err()
			}
			res := result(on.provider, c, made, err, on.profile.APIKey)
			if res.Status == StatusError {
				log.WarnContext(ctx, "no plan", slog.String("provider",
					res.Provider), slog.String("case", res.Case),
					slog.String("error", res.Error))
			}
			m.Results = append(m.Results, res)
		}
	}
	return m, ctx.Err()
}

// reason is why no plan came: what the provider itself answered, else the
// gateway's error. key is taken out, should a provider echo it.
func reason(err error, key string) string {
	said := err.Error()
	if f := modelloop.Describe(err); f.Provider {
		said = fmt.Sprintf("the provider answered %d: %s", f.Status,
			strings.TrimSpace(f.Answer))
	}
	return text.Ellipsize(strings.ReplaceAll(said, key, "[redacted]"),
		errorRunes)
}

func result(
	p Provider, c Case, run builderassistant.PlanRun, err error, key string,
) Result {
	r := Result{Provider: p.Provider, Model: p.Model, Case: c.Name,
		InputTokens:  run.Usage.PromptTokens,
		OutputTokens: run.Usage.CompletionTokens}
	answered := err == nil || errors.Is(err, builderassistant.ErrPlanInvalid)
	if answered && r.InputTokens > 0 &&
		(p.InputUSDPerMTok > 0 || p.OutputUSDPerMTok > 0) {
		cost := (float64(r.InputTokens)*p.InputUSDPerMTok +
			float64(r.OutputTokens)*p.OutputUSDPerMTok) / 1e6
		r.CostUSD = &cost
	}
	switch {
	case errors.Is(err, builderassistant.ErrPlanInvalid):
		r.Status = StatusRefused
	case err != nil:
		r.Status = StatusError
		r.Error = reason(err, key)
	default:
		r.Status = StatusPassed
		if run.Repaired {
			r.Status = StatusRepaired
		}
		r.Plan = &run.Plan
	}
	// A case with no plan scores nothing right: leaving it out would rank
	// a provider that fails above one that plans badly.
	if c.Expected != nil {
		var plan builderassistant.Plan
		s := Score{}
		if r.Plan != nil {
			plan = *r.Plan
			s = score(*c.Expected, plan)
		} else {
			s.TextsExpected = score(*c.Expected, plan).TextsExpected
		}
		r.Score = &s
	}
	return r
}
