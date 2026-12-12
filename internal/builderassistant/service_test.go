package builderassistant

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openai/openai-go/v3/option"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/adminmcp"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/ai"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/config"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/httpmw"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/obs"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/tenant"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata",
		"fixtures", "django", name))
	require.NoError(t, err)
	return raw
}

func acme() *tenant.Tenant {
	return &tenant.Tenant{
		SchemaName:       "acme",
		StoreName:        "Acme",
		PrimaryDomain:    "shop.acme.test",
		DefaultLocale:    "el",
		AvailableLocales: []string{"el", "en"},
		Domain:           "shop.acme.test",
		AIProfile: &django.AIProfile{
			Provider: "openai",
			BaseURL:  "https://api.openai.com/v1/",
			Model:    "gpt-test",
			APIKey:   "sk-test",
		},
	}
}

// fakeDjango answers the session check by token, the builder catalogue
// and the AI budget, and records every request.
type fakeDjango struct {
	// onCatalogue, when set, runs before the catalogue is answered.
	onCatalogue func(r *http.Request)
	// brandGuideHandler, when set, overrides GET /api/v1/builder/brand-guide.
	brandGuideHandler func(w http.ResponseWriter, r *http.Request)

	mu        sync.Mutex
	requests  []string
	exhausted bool
	reports   []django.AIUsageReport
}

func (f *fakeDjango) serve(t *testing.T) *django.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.requests = append(f.requests, r.Method+" "+r.URL.Path)
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v1/builder/staff-session":
			role := map[string]string{
				"StaffBearer owner-tok": "owner",
				"StaffBearer admin-tok": "admin",
				"StaffBearer staff-tok": "staff",
			}[r.Header.Get("Authorization")]
			switch {
			case r.Header.Get("Authorization") == "StaffBearer left-tok":
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"detail":"No role."}`))
			case role == "":
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"detail":"Invalid staff token."}`))
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"expiresAt": "2026-11-29T18:00:00Z",
					"staff": map[string]any{"id": 12, "name": "Alice",
						"role": role},
				})
			}
		case "GET /api/v1/builder/catalogue":
			assert.Equal(t, "StaffBearer owner-tok",
				r.Header.Get("Authorization"))
			if f.onCatalogue != nil {
				f.onCatalogue(r)
			}
			_, _ = w.Write(fixture(t, "builder_catalogue.json"))
		case "GET /api/v1/builder/brand-guide":
			if f.brandGuideHandler != nil {
				f.brandGuideHandler(w, r)
				return
			}
			assert.Equal(t, "StaffBearer owner-tok",
				r.Header.Get("Authorization"))
			_, _ = w.Write(fixture(t, "builder_brand_guide.json"))
		case "GET /api/v1/tenant/ai-usage":
			f.mu.Lock()
			exhausted := f.exhausted
			f.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"monthTokens": 10, "monthlyTokenBudget": 1000,
				"exhausted": exhausted,
				"resetsAt":  "2026-12-01T00:00:00+02:00",
			})
		case "POST /api/v1/tenant/ai-usage":
			var rep django.AIUsageReport
			assert.NoError(t, json.Unmarshal(body, &rep))
			f.mu.Lock()
			f.reports = append(f.reports, rep)
			f.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"monthTokens": 20, "monthlyTokenBudget": 1000,
				"exhausted": false,
				"resetsAt":  "2026-12-01T00:00:00+02:00",
			})
		default:
			t.Errorf("unexpected Django call %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return django.New(srv.URL+"/api/v1", "api.acme.test", "secret",
		5*time.Second, slog.New(slog.DiscardHandler), obs.NewMetrics())
}

func (f *fakeDjango) seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.requests...)
}

// fakeRedis answers the quota script with full (0 when the turn may be
// taken), and GET and SET for the budget's cache.
type fakeRedis struct {
	mu    sync.Mutex
	kv    map[string]string
	full  int64
	turns atomic.Int32
}

func (f *fakeRedis) client(t *testing.T) *redis.Client {
	t.Helper()
	f.kv = map[string]string{}
	rdb := redis.NewClient(&redis.Options{
		Dialer: func(context.Context, string, string) (net.Conn, error) {
			t.Error("fakeRedis: command reached the network")
			return nil, net.ErrClosed
		},
	})
	rdb.AddHook(f)
	t.Cleanup(func() { _ = rdb.Close() })
	return rdb
}

func (f *fakeRedis) DialHook(next redis.DialHook) redis.DialHook { return next }

func (f *fakeRedis) ProcessPipelineHook(
	next redis.ProcessPipelineHook,
) redis.ProcessPipelineHook {
	return next
}

func (f *fakeRedis) ProcessHook(redis.ProcessHook) redis.ProcessHook {
	return func(_ context.Context, cmd redis.Cmder) error {
		args := cmd.Args()
		f.mu.Lock()
		defer f.mu.Unlock()
		switch cmd.Name() {
		case "evalsha", "eval":
			f.turns.Add(1)
			cmd.(*redis.Cmd).SetVal(f.full)
		case "get":
			v, ok := f.kv[args[1].(string)]
			if !ok {
				return redis.Nil
			}
			cmd.(*redis.StringCmd).SetVal(v)
		case "set":
			key := args[1].(string)
			_, exists := f.kv[key]
			nx := len(args) > 5 && args[5] == "nx"
			if !nx || !exists {
				f.kv[key] = fmt.Sprint(args[2])
			}
			switch c := cmd.(type) {
			case *redis.StatusCmd:
				c.SetVal("OK")
			case *redis.BoolCmd:
				c.SetVal(!nx || !exists)
			}
		default:
			return fmt.Errorf("fakeRedis: unsupported command %q", cmd.Name())
		}
		return nil
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func chunk(b *strings.Builder, delta, finish string) {
	if finish == "" {
		finish = "null"
	} else {
		finish = `"` + finish + `"`
	}
	fmt.Fprintf(b, `data: {"id":"c","object":"chat.completion.chunk",`+
		`"created":1,"model":"m","choices":[{"index":0,"delta":%s,`+
		`"finish_reason":%s}]}`+"\n\n", delta, finish)
}

// toolCall streams one model response calling name with args.
func toolCall(name string, args any) string {
	raw, _ := json.Marshal(args)
	quoted, _ := json.Marshal(string(raw))
	var b strings.Builder
	chunk(&b, `{"role":"assistant","tool_calls":[{"index":0,"id":"call_1",`+
		`"type":"function","function":{"name":"`+name+`","arguments":`+
		string(quoted)+`}}]}`, "")
	chunk(&b, `{}`, "tool_calls")
	b.WriteString("data: [DONE]\n\n")
	return b.String()
}

// reply streams a model response of text, with its usage.
func reply(text string) string {
	quoted, _ := json.Marshal(text)
	var b strings.Builder
	chunk(&b, `{"role":"assistant","content":`+string(quoted)+`}`, "")
	chunk(&b, `{}`, "stop")
	b.WriteString(`data: {"id":"c","object":"chat.completion.chunk",` +
		`"created":1,"model":"m","choices":[],"usage":{"prompt_tokens":` +
		`100,"completion_tokens":20,"total_tokens":120}}` + "\n\n")
	b.WriteString("data: [DONE]\n\n")
	return b.String()
}

func sseResponse(body string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

// scripted answers the model's successive calls with responses.
func scripted(t *testing.T, responses ...string) (roundTripFunc, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	return func(r *http.Request) (*http.Response, error) {
		n := int(calls.Add(1))
		if n > len(responses) {
			t.Errorf("model called %d times, scripted %d", n, len(responses))
			return nil, io.ErrUnexpectedEOF
		}
		return sseResponse(responses[n-1]), nil
	}, &calls
}

type harness struct {
	dj    *fakeDjango
	redis *fakeRedis
	svc   *Service
	// logs holds what the service logged, as JSON lines.
	logs *bytes.Buffer
}

func newHarness(t *testing.T, model http.RoundTripper) *harness {
	t.Helper()
	return newHarnessTuned(t, model, func(*config.Config) {})
}

// newHarnessTuned is newHarness with tune applied to its config.
func newHarnessTuned(
	t *testing.T, model http.RoundTripper, tune func(*config.Config),
) *harness {
	t.Helper()
	h := &harness{dj: &fakeDjango{}, redis: &fakeRedis{}, logs: &bytes.Buffer{}}
	dj := h.dj.serve(t)
	rdb := h.redis.client(t)
	log := slog.New(slog.NewJSONHandler(h.logs, nil))
	cfg := config.Config{
		UpstreamTimeout:                   5 * time.Second,
		BuilderAssistantMaxIterations:     4,
		BuilderAssistantMaxTokens:         512,
		BuilderAssistantTurnTimeout:       5 * time.Second,
		BuilderAssistantMaxBodyBytes:      1 << 20,
		BuilderAssistantMaxHistory:        2,
		BuilderAssistantStoreTurnsPerHour: 10,
		BuilderAssistantStaffTurnsPerDay:  10,

		BuilderReferenceMaxImages:          2,
		BuilderReferenceMaxImageBytes:      200 << 10,
		BuilderReferenceMaxImageEdge:       64,
		BuilderReferenceJPEGQuality:        80,
		BuilderReferenceMaxHTMLBytes:       4096,
		BuilderReferenceMaxOutlineChars:    400,
		BuilderReferenceMaxBodyBytes:       4 << 20,
		BuilderReferenceMaxConcurrent:      1,
		BuilderReferenceBuildMaxIterations: 6,
		BuilderReferenceBuildTurnTimeout:   10 * time.Second,
		BuilderReferencePlanMaxTokens:      1024,
		BuilderReferencePlanMaxItems:       3,
		BuilderReferencePlanMaxFieldChars:  100,
	}
	tune(&cfg)
	h.svc = New(cfg, dj,
		adminmcp.NewEditor(adminmcp.Deps{Django: dj, Log: log,
			Version: "test"}),
		ai.NewQuota(rdb, ai.FeatureBuilder, QuotaCaller, 10, 10),
		ai.NewBudget(rdb, dj, time.Minute), log, obs.NewMetrics(),
		option.WithHTTPClient(&http.Client{Transport: model}))
	return h
}

func pageBody(t *testing.T, overrides map[string]any) map[string]any {
	t.Helper()
	var doc django.BuilderDocumentDetail
	require.NoError(t, json.Unmarshal(fixture(t, "builder_document.json"), &doc))
	body := map[string]any{
		"documentKey": "page:about",
		"document": map[string]any{
			"draft": doc.Draft,
			"i18n":  doc.I18n,
		},
		"nodeId":  nil,
		"mode":    "change",
		"message": "Make the welcome warmer.",
		"history": []map[string]string{
			{"role": "user", "text": "Hi"},
			{"role": "assistant", "text": "Hello, what should I change?"},
		},
		"locale": "en",
	}
	for k, v := range overrides {
		if v == nil {
			delete(body, k)
			continue
		}
		body[k] = v
	}
	return body
}

func (h *harness) post(
	t *testing.T, tn *tenant.Tenant, token string, body any,
) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	// A plan request goes to the plan route, as the editor's server sends it.
	path, handler := Path, h.svc.Handler()
	if mode, _ := body.(map[string]any)["mode"].(string); mode == modePlan {
		path, handler = PlanPath, h.svc.PlanHandler()
	}
	req := httptest.NewRequest(http.MethodPost, path,
		strings.NewReader(string(raw)))
	if token != "" {
		req.Header.Set("Authorization", "StaffBearer "+token)
	}
	req = req.WithContext(tenant.NewContext(req.Context(), tn))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func decodeRefusal(t *testing.T, rec *httptest.ResponseRecorder) refusal {
	t.Helper()
	var r refusal
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &r), rec.Body.String())
	return r
}

type event struct {
	name string
	data map[string]any
}

func events(t *testing.T, rec *httptest.ResponseRecorder) []event {
	t.Helper()
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, "text/event-stream", rec.Header().Get("Content-Type"))
	var out []event
	var name string
	sc := bufio.NewScanner(strings.NewReader(rec.Body.String()))
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "event: "):
			name = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			var data map[string]any
			require.NoError(t, json.Unmarshal(
				[]byte(strings.TrimPrefix(line, "data: ")), &data))
			out = append(out, event{name, data})
		}
	}
	return out
}

func names(evs []event) []string {
	out := make([]string, 0, len(evs))
	for _, e := range evs {
		out = append(out, e.name)
	}
	return out
}

func noModel(t *testing.T) roundTripFunc {
	return func(*http.Request) (*http.Response, error) {
		t.Error("the model must not be called")
		return nil, io.ErrUnexpectedEOF
	}
}

// A store with no AI profile has no assistant.
func TestAStoreWithoutAnAIProfileHasNoAssistant(t *testing.T) {
	h := newHarness(t, noModel(t))
	tn := acme()
	tn.AIProfile = nil
	rec := h.post(t, tn, "owner-tok", pageBody(t, nil))
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Equal(t, codeAssistantUnavailable, decodeRefusal(t, rec).Code)
	assert.Empty(t, h.dj.seen())
}

// The editor's session is verified with Django before anything is spent;
// only a person whose role may edit drafts is served.
func TestTheEditorsSessionIsVerified(t *testing.T) {
	for _, c := range []struct {
		token  string
		status int
		code   string
	}{
		{"", http.StatusUnauthorized, codeSessionExpired},
		{"expired-tok", http.StatusUnauthorized, codeSessionExpired},
		{"left-tok", http.StatusForbidden, codeCannotEdit},
		{"staff-tok", http.StatusForbidden, codeCannotEdit},
	} {
		t.Run(c.token, func(t *testing.T) {
			h := newHarness(t, noModel(t))
			rec := h.post(t, acme(), c.token, pageBody(t, nil))
			assert.Equal(t, c.status, rec.Code)
			r := decodeRefusal(t, rec)
			assert.Equal(t, c.code, r.Code)
			assert.Equal(t, messageFor("en", c.code), r.Error)
			assert.Zero(t, h.redis.turns.Load(), "no quota turn spent")
		})
	}
}

// A body that is not exactly the contract's is refused before a quota
// turn is spent.
func TestARequestIsCheckedStrictly(t *testing.T) {
	for name, overrides := range map[string]map[string]any{
		"unknown field":   {"extra": true},
		"no message":      {"message": "  "},
		"no document":     {"document": nil},
		"unknown mode":    {"mode": "rewrite"},
		"ideas, no node":  {"mode": "ideas"},
		"empty node":      {"nodeId": ""},
		"node not there":  {"nodeId": "nope"},
		"theme":           {"documentKey": "theme"},
		"history too big": {"history": []map[string]string{{"role": "user", "text": "a"}, {"role": "user", "text": "b"}, {"role": "user", "text": "c"}}},
		"history role":    {"history": []map[string]string{{"role": "system", "text": "a"}}},
		"no locale":       {"locale": nil},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, noModel(t))
			rec := h.post(t, acme(), "owner-tok", pageBody(t, overrides))
			assert.Equal(t, http.StatusBadRequest, rec.Code)
			assert.Equal(t, codeBadRequest, decodeRefusal(t, rec).Code)
			assert.Zero(t, h.redis.turns.Load(), "no quota turn spent")
		})
	}
}

// A turn over the quota is refused with its window's wait.
func TestATurnOverTheQuotaIsRefused(t *testing.T) {
	h := newHarness(t, noModel(t))
	h.redis.full = 2
	rec := h.post(t, acme(), "owner-tok", pageBody(t, nil))
	assert.Equal(t, http.StatusTooManyRequests, rec.Code)
	assert.Equal(t, codeRateLimited, decodeRefusal(t, rec).Code)
	assert.NotEmpty(t, rec.Header().Get("Retry-After"))
}

// A store whose month's AI budget is spent is refused with when it
// renews, as Django said, and the refusal spends no quota turn.
func TestAnExhaustedBudgetIsRefusedWithItsRenewal(t *testing.T) {
	h := newHarness(t, noModel(t))
	h.dj.exhausted = true
	rec := h.post(t, acme(), "owner-tok", pageBody(t, nil))
	assert.Equal(t, http.StatusForbidden, rec.Code)
	r := decodeRefusal(t, rec)
	assert.Equal(t, codeBudgetExhausted, r.Code)
	assert.Equal(t, "2026-11-30T22:00:00Z", r.ResetsAt)
	// Retrying on an exhausted budget costs no quota turn: the editor
	// keeps them for when it renews.
	rec = h.post(t, acme(), "owner-tok", pageBody(t, nil))
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Zero(t, h.redis.turns.Load(), "no quota turn spent")
}

// A change turn streams the model's tool steps, a proposal after each
// write, its words and done; the store is asked only for the session,
// the catalogue and the budget, and the turn's usage is reported as the
// builder's.
func TestAChangeTurnStreamsItsProposals(t *testing.T) {
	model, calls := scripted(t,
		toolCall("get_page", map[string]any{"page": "page:about"}),
		toolCall("set_texts", map[string]any{
			"page": "page:about", "revision": 1, "id": "hero_1",
			"texts": map[string]any{"/heading": map[string]any{
				"el": "Καλώς ήρθες!", "en": "Welcome in!"}}}),
		reply("I made the welcome warmer."),
	)
	h := newHarness(t, model)
	rec := h.post(t, acme(), "owner-tok",
		pageBody(t, map[string]any{"nodeId": "hero_1"}))

	evs := events(t, rec)
	assert.Equal(t, []string{"tool", "tool", "tool", "tool", "proposal",
		"delta", "done"}, names(evs))
	assert.Equal(t, map[string]any{"name": "get_page", "status": "running"},
		evs[0].data)
	assert.Equal(t, map[string]any{"name": "set_texts", "status": "done",
		"nodeId": "hero_1"}, evs[3].data)
	raw, err := json.Marshal(evs[4].data)
	require.NoError(t, err)
	assert.Contains(t, string(raw), "Καλώς ήρθες!")
	assert.Contains(t, string(raw), "Welcome in!")
	assert.Equal(t, "I made the welcome warmer.", evs[5].data["text"])
	assert.Equal(t, int32(3), calls.Load())

	assert.ElementsMatch(t, []string{
		"GET /api/v1/builder/staff-session",
		"GET /api/v1/builder/brand-guide",
		"GET /api/v1/tenant/ai-usage",
		"GET /api/v1/builder/catalogue",
		"POST /api/v1/tenant/ai-usage",
	}, h.dj.seen())
	require.Len(t, h.dj.reports, 1)
	assert.Equal(t, ai.FeatureBuilder, h.dj.reports[0].Feature)
	assert.Equal(t, int64(100), h.dj.reports[0].InputTokens)
}

// An ideas turn streams the versions offered, each a whole document, and
// proposes no change.
func TestAnIdeasTurnStreamsItsIdeas(t *testing.T) {
	idea := func(title, heading string) map[string]any {
		return map[string]any{
			"title": title, "summary": "A " + title + " welcome.",
			"settings": map[string]any{"align": "left"},
			"texts": map[string]any{"/heading": map[string]any{
				"el": heading, "en": heading}},
		}
	}
	model, _ := scripted(t,
		toolCall("offer_ideas", map[string]any{"ideas": []any{
			idea("Warm", "Γεια!"), idea("Bold", "ΓΕΙΑ")}}),
		reply("Two ideas: warm and bold."),
	)
	h := newHarness(t, model)
	rec := h.post(t, acme(), "owner-tok", pageBody(t, map[string]any{
		"nodeId": "hero_1", "mode": "ideas"}))

	evs := events(t, rec)
	assert.Equal(t, []string{"tool", "tool", "ideas", "delta", "done"},
		names(evs))
	assert.Equal(t, "hero_1", evs[0].data["nodeId"])
	options := evs[2].data["options"].([]any)
	require.Len(t, options, 2)
	first := options[0].(map[string]any)
	assert.Equal(t, "Warm", first["title"])
	assert.Contains(t, first, "draft")
	assert.Contains(t, first, "i18n")
}

// A provider's failure ends the stream with its error event, a throttle
// with the provider's wait; a stalled model with turn_timeout.
func TestAFailedTurnEndsWithItsError(t *testing.T) {
	for _, c := range []struct {
		name  string
		model roundTripFunc
		code  string
		wait  any
	}{
		{"throttled", func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusTooManyRequests,
				Header: http.Header{"Retry-After": {"7"},
					"Content-Type": {"application/json"}},
				Body:    io.NopCloser(strings.NewReader(`{"error":{}}`)),
				Request: r}, nil
		}, codeRateLimited, float64(7)},
		{"provider error", func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusBadRequest,
				Header:  http.Header{"Content-Type": {"application/json"}},
				Body:    io.NopCloser(strings.NewReader(`{"error":{}}`)),
				Request: r}, nil
		}, codeProviderError, nil},
		{"stalled", func(r *http.Request) (*http.Response, error) {
			<-r.Context().Done()
			return nil, r.Context().Err()
		}, codeTurnTimeout, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t, c.model)
			h.svc.cfg.BuilderAssistantTurnTimeout = 200 * time.Millisecond
			rec := h.post(t, acme(), "owner-tok", pageBody(t, nil))
			evs := events(t, rec)
			require.Equal(t, []string{"error"}, names(evs))
			assert.Equal(t, c.code, evs[0].data["code"])
			assert.Equal(t, messageFor("en", c.code), evs[0].data["message"])
			assert.Equal(t, c.wait, evs[0].data["retryAfter"])
		})
	}
}

// A turn the pod's shutdown cuts ends with shutting_down; one whose
// caller left ends with no event, and its model call is cancelled.
func TestACutTurnSaysWhy(t *testing.T) {
	for _, c := range []struct {
		name  string
		cause error
		want  []string
	}{
		{"shutdown", httpmw.ErrShuttingDown, []string{"error"}},
		{"caller left", context.Canceled, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx, cut := context.WithCancelCause(t.Context())
			cancelled := make(chan struct{})
			h := newHarness(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				cut(c.cause)
				<-r.Context().Done()
				close(cancelled)
				return nil, r.Context().Err()
			}))
			raw, err := json.Marshal(pageBody(t, nil))
			require.NoError(t, err)
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, Path,
				strings.NewReader(string(raw)))
			req.Header.Set("Authorization", "StaffBearer owner-tok")
			req = req.WithContext(tenant.NewContext(req.Context(), acme()))
			rec := httptest.NewRecorder()
			h.svc.Handler().ServeHTTP(rec, req)

			<-cancelled
			evs := events(t, rec)
			assert.ElementsMatch(t, c.want, names(evs))
			if c.want != nil {
				assert.Equal(t, codeShuttingDown, evs[0].data["code"])
			}
		})
	}
}

// A tool call the shutdown cuts still ends its step with a tool error
// event, before the turn's shutting_down.
func TestAToolCallCutByShutdownEndsItsStep(t *testing.T) {
	model, _ := scripted(t,
		toolCall("get_page", map[string]any{"page": "page:about"}))
	h := newHarness(t, model)
	server, cut := context.WithCancelCause(t.Context())
	defer cut(nil)
	h.dj.onCatalogue = func(r *http.Request) {
		cut(httpmw.ErrShuttingDown)
		<-r.Context().Done()
	}
	raw, err := json.Marshal(pageBody(t, nil))
	require.NoError(t, err)
	req := httptest.NewRequestWithContext(httpmw.WithShutdown(server),
		http.MethodPost, Path, strings.NewReader(string(raw)))
	req.Header.Set("Authorization", "StaffBearer owner-tok")
	ctx, stop := httpmw.UntilShutdown(req.Context())
	defer stop()
	req = req.WithContext(tenant.NewContext(ctx, acme()))
	rec := httptest.NewRecorder()
	h.svc.Handler().ServeHTTP(rec, req)

	evs := events(t, rec)
	require.Equal(t, []string{"tool", "tool", "error"}, names(evs))
	assert.Equal(t, map[string]any{"name": "get_page", "status": "error"},
		evs[1].data)
	assert.Equal(t, codeShuttingDown, evs[2].data["code"])
}

// A turn whose words never reach the editor says it needed more steps and
// logs how its last model call ended, never the page or the ask.
func TestAnUnansweredTurnIsLogged(t *testing.T) {
	model, _ := scripted(t, reply(""))
	h := newHarness(t, model)
	rec := h.post(t, acme(), "owner-tok", pageBody(t, nil))

	evs := events(t, rec)
	assert.Equal(t, []string{"delta", "done"}, names(evs))
	var line map[string]any
	for raw := range strings.SplitSeq(strings.TrimSpace(h.logs.String()), "\n") {
		var entry map[string]any
		require.NoError(t, json.Unmarshal([]byte(raw), &entry))
		if entry["msg"] == "builder assistant turn unanswered" {
			line = entry
		}
	}
	require.NotNil(t, line, "the unanswered turn is logged")
	assert.Equal(t, "WARN", line["level"])
	assert.InDelta(t, 1, line["model_calls"], 0)
	assert.Equal(t, "stop", line["finish_reason"])
	assert.NotContains(t, h.logs.String(), "Make the welcome warmer.")
}

// The brand guide is read once per turn before the model starts (even across
// multiple model calls) and reaches the model's system prompt; a 200 with
// revision 0 omits the block; a Django error refuses before streaming and
// spends no quota turn.
func TestBrandGuideIsReadOncePerTurnAndRefusesOnError(t *testing.T) {
	t.Run("read once across multi-step turn", func(t *testing.T) {
		var guideCalls atomic.Int32
		var systemPrompts []string
		var modelCalls atomic.Int32
		responses := []string{
			toolCall("get_page", map[string]any{"page": "page:about"}),
			reply("Done."),
		}
		model := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			raw, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			var reqBody struct {
				Messages []struct {
					Role    string `json:"role"`
					Content string `json:"content"`
				} `json:"messages"`
			}
			require.NoError(t, json.Unmarshal(raw, &reqBody))
			if len(reqBody.Messages) > 0 && reqBody.Messages[0].Role == "system" {
				systemPrompts = append(systemPrompts, reqBody.Messages[0].Content)
			}
			n := int(modelCalls.Add(1))
			return sseResponse(responses[n-1]), nil
		})
		h := newHarness(t, model)
		h.dj.brandGuideHandler = func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "StaffBearer owner-tok", r.Header.Get("Authorization"))
			guideCalls.Add(1)
			_, _ = w.Write(fixture(t, "builder_brand_guide.json"))
		}
		rec := h.post(t, acme(), "owner-tok", pageBody(t, nil))
		evs := events(t, rec)
		assert.Equal(t, []string{"tool", "tool", "delta", "done"}, names(evs))
		assert.Equal(t, int32(1), guideCalls.Load(), "brand guide read once per turn")
		require.Len(t, systemPrompts, 2)
		assert.Contains(t, systemPrompts[0], "BEGIN STORE BRAND GUIDE")
		assert.Contains(t, systemPrompts[0], "Κατάστημα χειροποίητων κεραμικών από την Αθήνα.")
	})

	t.Run("revision 0 omits brand guide block", func(t *testing.T) {
		var gotSystem string
		model := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			raw, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			var reqBody struct {
				Messages []struct {
					Role    string `json:"role"`
					Content string `json:"content"`
				} `json:"messages"`
			}
			require.NoError(t, json.Unmarshal(raw, &reqBody))
			if len(reqBody.Messages) > 0 {
				gotSystem = reqBody.Messages[0].Content
			}
			return sseResponse(reply("Done.")), nil
		})
		h := newHarness(t, model)
		h.dj.brandGuideHandler = func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"revision":0,"formOfAddress":"formal","neverTranslate":[],"languages":{},"servedLanguages":["el","en"]}`))
		}
		rec := h.post(t, acme(), "owner-tok", pageBody(t, nil))
		evs := events(t, rec)
		assert.Equal(t, []string{"delta", "done"}, names(evs))
		assert.NotContains(t, gotSystem, "BEGIN STORE BRAND GUIDE")
	})

	for _, c := range []struct {
		name       string
		upstream   int
		wantStatus int
		wantCode   string
	}{
		{"upstream 500", http.StatusInternalServerError, http.StatusServiceUnavailable, codeUnavailable},
		{"upstream 404", http.StatusNotFound, http.StatusServiceUnavailable, codeUnavailable},
		{"upstream 401", http.StatusUnauthorized, http.StatusUnauthorized, codeSessionExpired},
		{"upstream 403", http.StatusForbidden, http.StatusForbidden, codeCannotEdit},
		{"upstream 429", http.StatusTooManyRequests, http.StatusTooManyRequests, codeRateLimited},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t, noModel(t))
			h.dj.brandGuideHandler = func(w http.ResponseWriter, _ *http.Request) {
				if c.upstream == http.StatusTooManyRequests {
					w.Header().Set("Retry-After", "5")
				}
				w.WriteHeader(c.upstream)
				_, _ = w.Write([]byte(`{"detail":"err"}`))
			}
			rec := h.post(t, acme(), "owner-tok", pageBody(t, nil))
			assert.Equal(t, c.wantStatus, rec.Code)
			assert.Equal(t, c.wantCode, decodeRefusal(t, rec).Code)
			assert.Zero(t, h.redis.turns.Load(), "no quota turn spent on brand guide failure")
		})
	}
}
