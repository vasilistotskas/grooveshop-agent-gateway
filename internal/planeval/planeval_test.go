package planeval

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/openai/openai-go/v3/option"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/ai"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/builderassistant"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/config"
)

const committedCases = "../../testdata/planeval"

func planConfig(t *testing.T) config.Config {
	t.Helper()
	cfg, err := config.LoadPlan()
	require.NoError(t, err)
	return cfg
}

// catalogueDir writes a catalogue "default" whose section types are types.
func catalogueDir(t *testing.T, types ...string) string {
	t.Helper()
	var blocks []map[string]any
	for _, kind := range types {
		blocks = append(blocks, map[string]any{"type": kind, "version": 1,
			"kinds":        []string{"section"},
			"purpose":      "Shows " + kind + ".",
			"translatable": []string{"/heading", "/content", "/prompt/title"}})
	}
	raw, err := json.Marshal(map[string]any{"blocks": blocks})
	require.NoError(t, err)
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "default.json"), raw, 0o600))
	return dir
}

// The committed cases load, and their pages can hold what they expect.
func TestTheCommittedCasesCanBePlanned(t *testing.T) {
	cases, err := LoadCases(committedCases)
	require.NoError(t, err)
	require.Len(t, cases, 2)
	for _, c := range cases {
		require.NotNil(t, c.Expected, c.Name)
		var types []string
		for _, s := range c.Expected.Sections {
			types = append(types, s.Type)
			assert.NotEmpty(t, s.Texts, "%s %s", c.Name, s.Type)
		}
		in, err := c.planCase(catalogueDir(t, types...))
		require.NoError(t, err)
		assert.NotEmpty(t, in.HTML, c.Name)
		page := strings.Join(strings.Fields(in.HTML), " ")
		for _, s := range c.Expected.Sections {
			for _, text := range s.Texts {
				assert.Contains(t, page, text, "%s shows what it expects", c.Name)
			}
		}
	}
}

// A case whose answer its page cannot hold is refused before any provider
// is asked.
func TestAnAnswerThePageCannotHoldIsRefused(t *testing.T) {
	c := Case{Name: "typo", DocumentKey: "page:x", Catalogue: "default",
		HTML: "p.html", Expected: &Expected{
			Sections: []ExpectedSection{{Type: "hero_baner"}}}}

	_, err := c.planCase(catalogueDir(t, "hero_banner"))

	require.ErrorContains(t, err, `expects a "hero_baner" section`)
}

func TestSimilarityCountsEveryEdit(t *testing.T) {
	for _, tc := range []struct {
		name      string
		want, got []string
		score     float64
	}{
		{"the same", []string{"a", "b"}, []string{"a", "b"}, 1},
		{"both empty", nil, nil, 1},
		{"nothing planned", []string{"a", "b"}, nil, 0},
		{"one missing", []string{"a", "b", "c", "d"},
			[]string{"a", "c", "d"}, 0.75},
		{"one extra", []string{"a", "b", "c"},
			[]string{"a", "b", "x", "c"}, 0.75},
		{"swapped", []string{"a", "b"}, []string{"b", "a"}, 0},
	} {
		assert.InDelta(t, tc.score, similarity(tc.want, tc.got), 1e-9, tc.name)
	}
}

// A text is placed when a section of its type records it, however the
// screenshot cased it: Greek capitals carry no accent.
func TestTextsArePlacedInTheirSectionsType(t *testing.T) {
	want := Expected{Sections: []ExpectedSection{
		{Type: "hero_banner", Texts: []string{"Νέες προσφορές", "Δες τις", ""}},
		{Type: "faq", Texts: []string{"Πότε;"}},
	}}
	got := score(want, builderassistant.Plan{Sections: []builderassistant.PlanSection{
		{Type: "hero_banner", TextsSeen: []string{"ΝΕΕΣ  ΠΡΟΣΦΟΡΕΣ", "Πότε;"}},
		{Type: "faq"},
	}})

	assert.Equal(t, Score{Sections: 1, TextsPlaced: 1, TextsExpected: 3}, got)
}

// model is a provider answering each call with the next of answers, each a
// plan as propose_page_plan's arguments, and a 500 once they run out.
type model struct {
	mu      sync.Mutex
	answers []string
	bodies  []string
}

func (m *model) RoundTrip(r *http.Request) (*http.Response, error) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.bodies = append(m.bodies, string(body))
	resp := &http.Response{StatusCode: http.StatusInternalServerError,
		Request: r, Header: http.Header{}, Body: http.NoBody}
	if len(m.answers) == 0 {
		return resp, nil
	}
	args, err := json.Marshal(m.answers[0])
	if err != nil {
		return nil, err
	}
	m.answers = m.answers[1:]
	var b strings.Builder
	chunk := func(choices, usage string) {
		fmt.Fprintf(&b, "data: {\"id\":\"c\",\"object\":"+
			"\"chat.completion.chunk\",\"created\":1,\"model\":\"m\","+
			"\"choices\":%s%s}\n\n", choices, usage)
	}
	chunk(`[{"index":0,"delta":{"role":"assistant","tool_calls":[`+
		`{"index":0,"id":"c1","type":"function","function":{`+
		`"name":"propose_page_plan","arguments":`+string(args)+
		`}}]},"finish_reason":null}]`, "")
	chunk(`[{"index":0,"delta":{},"finish_reason":"tool_calls"}]`, "")
	chunk(`[]`, `,"usage":{"prompt_tokens":1000000,`+
		`"completion_tokens":100000,"total_tokens":1100000}`)
	b.WriteString("data: [DONE]\n\n")
	resp.StatusCode = http.StatusOK
	resp.Header.Set("Content-Type", "text/event-stream")
	resp.Body = io.NopCloser(strings.NewReader(b.String()))
	return resp, nil
}

const goodPlan = `{"sections":[{"type":"hero_banner","intent":"Opens the page.",` +
	`"textsSeen":["Hello"],"layoutNotes":""}],"unmatched":[{"what":` +
	`"A calculator","why":"No block computes."}]}`

const badPlan = `{"sections":[{"type":"video_wall","intent":"x",` +
	`"textsSeen":[],"layoutNotes":""}],"unmatched":[]}`

// Each case goes through the plan mode: the gateway's checks, its repair,
// the scores and the cost. A provider without a key or a model is not
// measured, and a case no plan came of scores nothing.
func TestARunMeasuresEachProvider(t *testing.T) {
	dir := t.TempDir()
	at := filepath.Join(dir, "one")
	require.NoError(t, os.MkdirAll(at, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(at, "p.html"),
		[]byte("<h1>Hello</h1>"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(at, caseFile), []byte(
		`{"documentKey":"page:x","catalogue":"default","locale":"en",`+
			`"html":"p.html","expected":{"sections":[`+
			`{"type":"hero_banner","texts":["Hello"]}]}}`), 0o600))
	cases, err := LoadCases(dir)
	require.NoError(t, err)

	for _, tc := range []struct {
		name    string
		answers []string
		status  string
		score   Score
		calls   int
	}{
		{name: "passed", answers: []string{goodPlan}, status: StatusPassed,
			score: Score{Sections: 1, TextsPlaced: 1, TextsExpected: 1},
			calls: 1},
		{name: "repaired", answers: []string{badPlan, goodPlan},
			status: StatusRepaired,
			score:  Score{Sections: 1, TextsPlaced: 1, TextsExpected: 1},
			calls:  2},
		{name: "refused", answers: []string{badPlan, badPlan},
			status: StatusRefused, score: Score{TextsExpected: 1}, calls: 2},
		{name: "provider failure", status: StatusError,
			score: Score{TextsExpected: 1}, calls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &model{answers: tc.answers}
			const base = "https://api.example.com/v1/"
			client := ai.New(true,
				option.WithHTTPClient(&http.Client{Transport: m}))
			providers := []Provider{
				{Provider: "openai", BaseURL: base, Model: "m",
					KeyEnv: "KEY", InputUSDPerMTok: 2, OutputUSDPerMTok: 10},
				{Provider: "gemini", BaseURL: base, Model: "m",
					KeyEnv: "NO_KEY"},
				{Provider: "groq", BaseURL: base, KeyEnv: "KEY"},
			}
			getenv := func(name string) string {
				return map[string]string{"KEY": "sk-test"}[name]
			}

			got, err := Run(t.Context(), planConfig(t), client,
				providers, cases, catalogueDir(t, "hero_banner"), getenv,
				slog.New(slog.DiscardHandler))

			require.NoError(t, err)
			assert.Equal(t, map[string]string{
				"gemini": `no key in "NO_KEY"`, "groq": "no model named"},
				got.NotMeasured)
			require.Len(t, got.Results, 1)
			r := got.Results[0]
			assert.Equal(t, tc.status, r.Status, r.Error)
			assert.Equal(t, &tc.score, r.Score)
			assert.Len(t, m.bodies, tc.calls)
			assert.Contains(t, m.bodies[0], "hero_banner: Shows hero_banner.")
			if tc.status != StatusError {
				n := float64(tc.calls)
				require.NotNil(t, r.CostUSD)
				assert.InDelta(t, n*3, *r.CostUSD, 1e-9)
				assert.Equal(t, int64(tc.calls)*1000000, r.InputTokens)
			}
			report := Report(got)
			assert.Contains(t, report, "gemini: not measured (no key")
			assert.NotContains(t, report, "sk-test")
			if r.Plan != nil {
				assert.Contains(t, report, "- A calculator: No block computes.")
			}
		})
	}
}
