package planeval

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/openai/openai-go/v4/option"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/adminmcp"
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
			"kinds":   []string{"section"},
			"purpose": "Shows " + kind + ".",
			"translatable": []string{"/heading", "/content", "/prompt/title",
				"/alt", "/imageAlt", "/answer"},
			"schema": map[string]any{"properties": map[string]any{
				"content": map[string]any{"contentMediaType": "text/html"}}}})
	}
	raw, err := json.Marshal(map[string]any{"blocks": blocks,
		"$defs": map[string]any{}, "childGroups": map[string]any{}})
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
	require.Len(t, cases, 3)
	screenshots := 0
	for _, c := range cases {
		require.NotNil(t, c.Expected, c.Name)
		var types []string
		for _, s := range c.Expected.Sections {
			types = append(types, s.Type)
			assert.NotEmpty(t, s.Texts, "%s %s", c.Name, s.Type)
		}
		in, err := c.planCase(catalogueDir(t, types...))
		require.NoError(t, err)
		if in.HTML == "" {
			// A screenshot's texts are read by eye; it must fit the caps.
			screenshots++
			require.Len(t, in.Images, 1, c.Name)
			size, err := png.DecodeConfig(bytes.NewReader(in.Images[0].Data))
			require.NoError(t, err, c.Name)
			edge := planConfig(t).BuilderReferenceMaxImageEdge
			assert.LessOrEqual(t, max(size.Width, size.Height), edge, c.Name)
			continue
		}
		page := strings.Join(strings.Fields(in.HTML), " ")
		for _, s := range c.Expected.Sections {
			for _, text := range s.Texts {
				assert.Contains(t, page, text, "%s shows what it expects", c.Name)
			}
		}
	}
	assert.Equal(t, 1, screenshots, "a run must send an image")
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
// plan as propose_page_plan's arguments. Once they run out it refuses with
// refusal (a 500 with no body when nil).
type model struct {
	mu      sync.Mutex
	answers []string
	bodies  []string
	refusal *refusal
	// noUsage: the stream ends without the usage chunk.
	noUsage bool
}

type refusal struct {
	status int
	body   string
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
		if m.refusal != nil {
			resp.StatusCode = m.refusal.status
			resp.Header.Set("Content-Type", "application/json")
			resp.Header.Set("Openai-Organization", "org-in-a-header")
			resp.Body = io.NopCloser(strings.NewReader(m.refusal.body))
		}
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
	if !m.noUsage {
		chunk(`[]`, `,"usage":{"prompt_tokens":1000000,`+
			`"completion_tokens":100000,"total_tokens":1100000}`)
	}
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

// oneCase writes and loads a case of an HTML page showing a hero.
func oneCase(t *testing.T) []Case {
	t.Helper()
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
	return cases
}

const providerBase = "https://api.example.com/v1/"

func keys(name string) string {
	return map[string]string{"KEY": "sk-test-key"}[name]
}

// runOn measures cases on providers, each answered by m.
func runOn(
	t *testing.T, ctx context.Context, m *model, providers []Provider,
	cases []Case, maxCalls int,
) (Measurement, error) {
	t.Helper()
	client := ai.New(true, option.WithHTTPClient(&http.Client{Transport: m}))
	return Run(ctx, planConfig(t), client, providers, cases,
		catalogueDir(t, "hero_banner"), maxCalls, keys,
		slog.New(slog.DiscardHandler))
}

var priced = Provider{Provider: "openai", BaseURL: providerBase, Model: "m",
	KeyEnv: "KEY", InputUSDPerMTok: 2, OutputUSDPerMTok: 10}

// Each case goes through the plan mode: the gateway's checks, its repair,
// the scores and the cost. A provider without a key or a model is not
// measured, and a case no plan came of scores nothing.
func TestARunMeasuresEachProvider(t *testing.T) {
	cases := oneCase(t)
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
			providers := []Provider{
				priced,
				{Provider: "gemini", BaseURL: providerBase, Model: "m",
					KeyEnv: "NO_KEY"},
				{Provider: "groq", BaseURL: providerBase, KeyEnv: "KEY"},
			}

			got, err := runOn(t, t.Context(), m, providers, cases, 2)

			require.NoError(t, err)
			assert.Equal(t, []Unmeasured{
				{Provider: "gemini", Model: "m", Why: `no key in "NO_KEY"`},
				{Provider: "groq", Why: "no model named"}},
				got.NotMeasured)
			require.Len(t, got.Results, 1)
			r := got.Results[0]
			assert.Equal(t, tc.status, r.Status, r.Error)
			assert.Equal(t, &tc.score, r.Score)
			assert.Len(t, m.bodies, tc.calls)
			assert.Contains(t, m.bodies[0], "hero_banner: Shows hero_banner.")
			report := Report(got)
			if tc.status != StatusError {
				n := float64(tc.calls)
				require.NotNil(t, r.CostUSD)
				assert.InDelta(t, n*3, *r.CostUSD, 1e-9)
				assert.Equal(t, int64(tc.calls)*1000000, r.InputTokens)
			} else {
				assert.Nil(t, r.CostUSD)
				assert.Contains(t, report, "| unknown |")
			}
			assert.Contains(t, report, "gemini m: not measured (no key")
			assert.NotContains(t, report, "sk-test-key")
			if r.Plan != nil {
				assert.Contains(t, report, "- A calculator: No block computes.")
			}
		})
	}
}

// A call that failed keeps what the provider answered, not the gateway's
// reading of it (a 400 to a request with images reads as unreadable
// images), without its headers, and never the key.
func TestAFailureKeepsTheProvidersOwnReason(t *testing.T) {
	dir := t.TempDir()
	at := filepath.Join(dir, "shot")
	require.NoError(t, os.MkdirAll(at, 0o750))
	var picture bytes.Buffer
	require.NoError(t, png.Encode(&picture, image.NewGray(image.Rect(0, 0, 8, 8))))
	require.NoError(t, os.WriteFile(filepath.Join(at, "s.png"),
		picture.Bytes(), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(at, caseFile), []byte(
		`{"documentKey":"page:x","catalogue":"default","locale":"en",`+
			`"images":["s.png"]}`), 0o600))
	cases, err := LoadCases(dir)
	require.NoError(t, err)
	m := &model{refusal: &refusal{status: http.StatusBadRequest,
		body: `{"error":{"message":"image_url must be a string, sk-test-key"}}`}}

	got, err := runOn(t, t.Context(), m, []Provider{priced}, cases, 2)

	require.NoError(t, err)
	require.Len(t, got.Results, 1)
	r := got.Results[0]
	assert.Equal(t, StatusError, r.Status)
	assert.Equal(t, `the provider answered 400: {"error":{"message":`+
		`"image_url must be a string, [redacted]"}}`, r.Error)
	assert.Nil(t, r.CostUSD)
}

// A provider that reports no usage has an unknown cost, never none.
func TestACallWithoutUsageHasAnUnknownCost(t *testing.T) {
	m := &model{answers: []string{goodPlan}, noUsage: true}

	got, err := runOn(t, t.Context(), m, []Provider{priced}, oneCase(t), 2)

	require.NoError(t, err)
	require.Len(t, got.Results, 1)
	assert.Equal(t, StatusPassed, got.Results[0].Status)
	assert.Nil(t, got.Results[0].CostUSD)
}

// A run that could make more calls than allowed is refused before the
// first: each case can cost a plan and its repair on each model.
func TestARunPastItsCeilingOfCallsCallsNothing(t *testing.T) {
	m := &model{answers: []string{goodPlan, goodPlan}}
	other := priced
	other.Model = "n"

	_, err := runOn(t, t.Context(), m, []Provider{priced, other},
		oneCase(t), 3)

	require.ErrorContains(t, err, "can make 4 model calls, more than the 3")
	assert.Empty(t, m.bodies)
}

// Two models of one provider are told apart everywhere in the report.
func TestTheReportTellsTwoModelsApart(t *testing.T) {
	m := &model{answers: []string{goodPlan, goodPlan}}
	other := priced
	other.Model = "n"
	none, unnamed := priced, priced
	none.Model, none.KeyEnv = "o", "NO_KEY"
	unnamed.Model, unnamed.KeyEnv = "p", "NO_KEY"

	got, err := runOn(t, t.Context(), m,
		[]Provider{priced, other, none, unnamed}, oneCase(t), 4)

	require.NoError(t, err)
	report := Report(got)
	for _, line := range []string{
		"| one | openai | m | passed |", "| one | openai | n | passed |",
		"one, openai m:", "one, openai n:",
		"openai o: not measured", "openai p: not measured",
	} {
		assert.Contains(t, report, line)
	}
}

// interrupted cancels the run while the call is out, as Ctrl-C does.
type interrupted struct{ cancel context.CancelFunc }

func (i interrupted) RoundTrip(r *http.Request) (*http.Response, error) {
	i.cancel()
	return nil, r.Context().Err()
}

// An interrupted run answers its context's error, and the call cut short is
// not counted against the provider.
func TestAnInterruptedRunIsAnError(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client := ai.New(true, option.WithHTTPClient(
		&http.Client{Transport: interrupted{cancel}}))

	got, err := Run(ctx, planConfig(t), client, []Provider{priced},
		oneCase(t), catalogueDir(t, "hero_banner"), 2, keys,
		slog.New(slog.DiscardHandler))

	require.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, got.Results)
}

// A key pasted where a variable's name belongs is refused without being
// repeated, and an unknown member of a case is refused.
func TestAMistakenFileIsRefused(t *testing.T) {
	file := filepath.Join(t.TempDir(), "providers.json")
	require.NoError(t, os.WriteFile(file, []byte(
		`[{"provider":"openai","keyEnv":"sk-pasted-here"}]`), 0o600))

	_, err := LoadProviders(file)

	require.ErrorContains(t, err, "must be the name of an environment variable")
	assert.NotContains(t, err.Error(), "sk-pasted-here")

	dir := t.TempDir()
	at := filepath.Join(dir, "typo")
	require.NoError(t, os.MkdirAll(at, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(at, caseFile), []byte(
		`{"documentKey":"page:x","catalogue":"default","locale":"en",`+
			`"html":"p.html","expect":{}}`), 0o600))

	_, err = LoadCases(dir)

	require.ErrorContains(t, err, `unknown field "expect"`)
}

// A case's page can hold only the sections placed for it: a header's block
// is none of a page's.
func TestAPageCanHoldOnlyItsOwnSections(t *testing.T) {
	catalogue := []byte(`{"blocks":[{"type":"hero_banner","kinds":["section"]},` +
		`{"type":"header_menu","kinds":["section"],"groups":["header"]}],` +
		`"$defs":{},"childGroups":{}}`)

	types, err := adminmcp.SectionTypesIn(catalogue, "page:x")

	require.NoError(t, err)
	require.Len(t, types, 1)
	assert.Equal(t, "hero_banner", types[0].Type)
}

// A rich text whose shape the catalogue names is read as rich text.
func TestARichTextIsKnownByASharedShape(t *testing.T) {
	path := filepath.Join(t.TempDir(), "default.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"blocks":[{"type":"rich_text",`+
		`"translatable":["/content","/heading"],"schema":{"type":"object",`+
		`"properties":{"content":{"$ref":"#/$defs/s1"},"heading":{"type":"string"}}}}],`+
		`"$defs":{"s1":{"type":"string","contentMediaType":"text/html"}},`+
		`"childGroups":{}}`), 0o600))

	blocks, err := catalogueTexts(path)

	require.NoError(t, err)
	assert.Equal(t, map[string]bool{"/content": true, "/heading": false},
		blocks["rich_text"].rich)
}

// A round trip makes a case per screen from a published page: its sections
// and texts as the answer, its screenshot cut to the plan mode's caps.
func TestFetchMakesCasesOfAPublishedPage(t *testing.T) {
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			asked = append(asked, r.URL.String())
			_, _ = io.WriteString(w, `{"release":3,"page":{"key":"template:home",`+
				`"order":["a","b","r"],"sections":{`+
				`"r":{"type":"recently_viewed@1","settings":{"heading":"Seen"}},`+
				`"b":{"type":"rich_text@1","settings":{"content":`+
				`"<p>One &amp; two.</p><p>More.</p><ul><li><b>Three</b></li></ul>`+
				`<table><tr><th>Size</th><td>Price</td></tr></table>",`+
				`"heading":"Cables <USB-C> and more","alt":"A picture",`+
				`"answer":"Folded away."}},`+
				`"a":{"type":"hero_banner@3","settings":{"heading":"Hi",`+
				`"prompt":{"title":"Ask"},"imageAlt":"A described picture",`+
				// One paragraph over the text limit below, one at it, and one
				// within it once its spaces are collapsed.
				`"content":"<p>`+strings.Repeat("α", 41)+`</p>`+
				`<p>`+strings.Repeat("β", 40)+`</p>`+
				`<p>γ`+strings.Repeat(" ", 60)+`δ</p>"},`+
				`"blockOrder":["c"],"blocks":{`+
				`"c":{"type":"rich_text@1","settings":{"heading":"Child"}}}}}}}`)
		}))
	t.Cleanup(srv.Close)
	catalogues := catalogueDir(t, "hero_banner", "rich_text",
		"recently_viewed")
	out := t.TempDir()
	// 100 by 500: taller than two tiles of 200 hold, so scaled to 400.
	capture := func(_ context.Context, _, _, file string) error {
		f, err := os.Create(file)
		require.NoError(t, err)
		defer func() { _ = f.Close() }()
		return png.Encode(f, image.NewRGBA(image.Rect(0, 0, 100, 500)))
	}

	err := Fetch(t.Context(), srv.Client(), capture, []Target{{
		Name: "home", URL: "https://shop.example/", API: srv.URL + "/api/v1",
		PageKey: "home", Locale: "el", Catalogue: "default"}},
		catalogues, out, PlanCaps{MaxImages: 2, MaxImageBytes: 1 << 20,
			MaxEdge: 200, JPEGQuality: 85, MaxTextChars: 40})

	require.NoError(t, err)
	assert.Equal(t, []string{"/api/v1/builder/published/home?locale=el"}, asked)
	cases, err := LoadCases(out)
	require.NoError(t, err)
	require.Len(t, cases, 2)
	c := cases[0]
	assert.Equal(t, "home-desktop", c.Name)
	assert.Equal(t, "template:home", c.DocumentKey)
	assert.Equal(t, "shop.example", c.Domain)
	assert.Equal(t, &Expected{Sections: []ExpectedSection{
		{Type: "hero_banner", Texts: []string{"Hi",
			strings.Repeat("β", 40), "γ" + strings.Repeat(" ", 60) + "δ",
			"Ask", "Child"}},
		{Type: "rich_text", Texts: []string{"Cables <USB-C> and more",
			"One & two.", "More.", "Three", "Size", "Price"}},
	}}, c.Expected)
	assert.Equal(t, []string{"page-1.jpg", "page-2.jpg"}, c.Images)
	var heights []int
	for _, name := range c.Images {
		f, err := os.Open(filepath.Join(out, c.Name, name))
		require.NoError(t, err)
		img, err := jpeg.DecodeConfig(f)
		require.NoError(t, f.Close())
		require.NoError(t, err)
		assert.Equal(t, 80, img.Width)
		heights = append(heights, img.Height)
	}
	assert.Equal(t, []int{200, 200}, heights)
}

// A page number stands where a setting says {count}.
func TestACountIsAnyNumber(t *testing.T) {
	want := Expected{Sections: []ExpectedSection{{Type: "a",
		Texts: []string{"All {count} posts (new)"}}}}
	for seen, placed := range map[string]int{
		"all 287 posts (new)": 1, "All 1,204 posts (new)": 1,
		"All the posts (new)": 0, "All 1..,,2 posts (new)": 0,
		"All 12. posts (new)": 0,
	} {
		got := score(want, builderassistant.Plan{
			Sections: []builderassistant.PlanSection{
				{Type: "a", TextsSeen: []string{seen}}}})
		assert.Equal(t, placed, got.TextsPlaced, seen)
	}
}

// A published page that cannot give a whole answer makes no case.
func TestAPageThatCannotBeAnsweredIsRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		status  int
		page    string
		problem string
	}{
		"not published": {status: http.StatusNotFound, problem: "404"},
		"an order of what it does not hold": {
			page:    `{"key":"page:x","order":["gone"],"sections":{}}`,
			problem: `orders "gone"`},
		"a block the catalogue does not name": {
			page: `{"key":"page:x","order":["a"],"sections":{"a":{` +
				`"type":"hero_banner@1","blockOrder":["b"],"blocks":{` +
				`"b":{"type":"unheard_of@1"}}}}}`,
			problem: `no block "unheard_of"`},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(
				func(w http.ResponseWriter, _ *http.Request) {
					if tc.status != 0 {
						w.WriteHeader(tc.status)
						return
					}
					_, _ = io.WriteString(w, `{"page":`+tc.page+`}`)
				}))
			t.Cleanup(srv.Close)

			err := Fetch(t.Context(), srv.Client(), nil, []Target{{
				Name: "x", URL: "https://shop.example/", API: srv.URL,
				PageKey: "x", Locale: "el", Catalogue: "default"}},
				catalogueDir(t, "hero_banner"), t.TempDir(), PlanCaps{})

			require.ErrorContains(t, err, tc.problem)
		})
	}
}

// A targets file names each page once, completely.
func TestAMistakenTargetsFileIsRefused(t *testing.T) {
	const one = `{"name":"x","url":"https://a.example/","api":"https://a.example",` +
		`"pageKey":"home","locale":"el","catalogue":"default"}`
	for body, problem := range map[string]string{
		`[]`:                        "names no target",
		`[` + one + `,` + one + `]`: `two targets are named "x"`,
		`[{"name":"x"}]`:            "needs name",
	} {
		file := filepath.Join(t.TempDir(), "targets.json")
		require.NoError(t, os.WriteFile(file, []byte(body), 0o600))

		_, err := LoadTargets(file)

		require.ErrorContains(t, err, problem, body)
	}
}

// Nothing is written inside a repository, however deep.
func TestAnOutputInsideARepositoryIsRefused(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, OutsideRepository(filepath.Join(dir, "out")))
	require.NoError(t, os.Mkdir(filepath.Join(dir, ".git"), 0o750))

	err := OutsideRepository(filepath.Join(dir, "deep", "out"))

	require.ErrorContains(t, err, "is inside the repository at "+dir)
}

// A link is followed to where a write through it would land.
func TestALinkIntoARepositoryIsRefused(t *testing.T) {
	repo, outside := t.TempDir(), t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(repo, ".git"), 0o750))
	require.NoError(t, os.Mkdir(filepath.Join(repo, "data"), 0o750))
	link := func(name, to string) string {
		at := filepath.Join(outside, name)
		require.NoError(t, os.Symlink(to, at))
		return at
	}
	folder := link("folder", filepath.Join(repo, "data"))
	dangling := link("results.json", filepath.Join(repo, "not-yet.json"))

	for _, path := range []string{folder, filepath.Join(folder, "new")} {
		require.ErrorContains(t, OutsideRepository(path),
			"is inside the repository at "+repo, path)
	}
	require.ErrorContains(t, OutsideRepository(dangling),
		"is a symbolic link to nothing")
}

// A case's folder or file that leads into a repository is refused before
// anything is fetched or written.
func TestFetchWritesNothingThroughALinkIntoARepository(t *testing.T) {
	repo := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(repo, ".git"), 0o750))
	for _, name := range []string{"x-mobile", "x-desktop/page-2.jpg"} {
		t.Run(name, func(t *testing.T) {
			out := t.TempDir()
			at := filepath.Join(out, name)
			require.NoError(t, os.MkdirAll(filepath.Dir(at), 0o750))
			require.NoError(t, os.Symlink(repo, at))

			// No client and no capture: neither may be reached.
			err := Fetch(t.Context(), nil, nil, []Target{{Name: "x"}},
				"", out, PlanCaps{MaxImages: 2})

			require.ErrorContains(t, err, "is inside the repository at "+repo)
		})
	}
}

// An image over the plan request's byte cap makes no case.
func TestAnImageOverTheByteCapIsRefused(t *testing.T) {
	dir := t.TempDir()
	shot := filepath.Join(dir, shotFile)
	f, err := os.Create(shot)
	require.NoError(t, err)
	require.NoError(t, png.Encode(f, image.NewRGBA(image.Rect(0, 0, 50, 50))))
	require.NoError(t, f.Close())

	_, err = tile(shot, dir, PlanCaps{MaxImages: 1, MaxImageBytes: 100,
		MaxEdge: 200, JPEGQuality: 85})

	require.ErrorContains(t, err, "BUILDER_REFERENCE_MAX_IMAGE_BYTES")
	assert.NoFileExists(t, filepath.Join(dir, "page-1.jpg"))
}
