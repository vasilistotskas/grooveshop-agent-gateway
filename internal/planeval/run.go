package planeval

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/ai"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/builderassistant"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/config"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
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
	return providers, nil
}

// profile is p as a store's AI profile, or why it cannot be measured.
func (p Provider) profile(getenv func(string) string) (*django.AIProfile, string) {
	switch {
	case p.Model == "":
		return nil, "no model named"
	case p.KeyEnv == "" || getenv(p.KeyEnv) == "":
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
	// CostUSD is nil when the provider states no price.
	CostUSD *float64 `json:"costUsd,omitempty"`
}

// Measurement is a whole run: the results, and each provider that could
// not be measured, with why.
type Measurement struct {
	Results     []Result          `json:"results"`
	NotMeasured map[string]string `json:"notMeasured"`
}

// errorRunes bounds a provider's answer kept in a result.
const errorRunes = 500

// Run sends every case through the plan mode on every provider that can be
// measured, one call at a time.
func Run(
	ctx context.Context, cfg config.Config, client *ai.Client,
	providers []Provider, cases []Case, catalogues string,
	getenv func(string) string, log *slog.Logger,
) (Measurement, error) {
	inputs := make([]builderassistant.PlanCase, len(cases))
	for i, c := range cases {
		var err error
		if inputs[i], err = c.planCase(catalogues); err != nil {
			return Measurement{}, err
		}
	}
	m := Measurement{NotMeasured: map[string]string{}}
	for _, p := range providers {
		profile, why := p.profile(getenv)
		if profile == nil {
			m.NotMeasured[p.Provider] = why
			continue
		}
		for i, c := range cases {
			if err := ctx.Err(); err != nil {
				return m, err
			}
			log.InfoContext(ctx, "planning", slog.String("provider",
				p.Provider), slog.String("case", c.Name))
			run, err := builderassistant.RunPlan(ctx, cfg, client, profile,
				inputs[i], log)
			m.Results = append(m.Results, result(p, c, run, err))
		}
	}
	return m, nil
}

func result(
	p Provider, c Case, run builderassistant.PlanRun, err error,
) Result {
	r := Result{Provider: p.Provider, Model: p.Model, Case: c.Name,
		InputTokens:  run.Usage.PromptTokens,
		OutputTokens: run.Usage.CompletionTokens}
	if p.InputUSDPerMTok > 0 || p.OutputUSDPerMTok > 0 {
		cost := (float64(r.InputTokens)*p.InputUSDPerMTok +
			float64(r.OutputTokens)*p.OutputUSDPerMTok) / 1e6
		r.CostUSD = &cost
	}
	switch {
	case errors.Is(err, builderassistant.ErrPlanInvalid):
		r.Status = StatusRefused
	case err != nil:
		r.Status = StatusError
		r.Error = text.Ellipsize(err.Error(), errorRunes)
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
