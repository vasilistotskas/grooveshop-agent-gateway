//go:build integration

package integration

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/builderassistant"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/config"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
)

// assistantDjango is the fake Django with the editor's session and the
// builder catalogue, recording every call.
type assistantDjango struct {
	mu    sync.Mutex
	calls []string
}

func (a *assistantDjango) handler(t *testing.T) http.Handler {
	base := fakeDjangoMux(t)
	catalogue, err := os.ReadFile(fixturePath("builder_catalogue.json"))
	require.NoError(t, err)
	brandGuide, err := os.ReadFile(fixturePath("builder_brand_guide.json"))
	require.NoError(t, err)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		a.calls = append(a.calls, r.Method+" "+r.URL.Path)
		a.mu.Unlock()
		if !strings.HasPrefix(r.URL.Path, "/api/v1/builder/") {
			base.ServeHTTP(w, r)
			return
		}
		if r.Header.Get("Authorization") != "StaffBearer editor-session" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v1/builder/staff-session":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"expiresAt": "2026-11-29T18:00:00Z",
				"staff": map[string]any{"id": 12, "name": "Alice",
					"role": "owner"},
			})
		case "GET /api/v1/builder/catalogue":
			_, _ = w.Write(catalogue)
		case "GET /api/v1/builder/brand-guide":
			_, _ = w.Write(brandGuide)
		default:
			t.Errorf("unexpected builder call %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
}

func (a *assistantDjango) seen() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.calls...)
}

func assistantTune(c *config.Config) {
	c.BuilderAssistantMaxIterations = 4
	c.BuilderAssistantMaxTokens = 1024
	c.BuilderAssistantTurnTimeout = 30 * time.Second
	c.BuilderAssistantMaxBodyBytes = 1 << 20
	c.BuilderAssistantMaxHistory = 10
	c.BuilderAssistantStoreTurnsPerHour = 100
	c.BuilderAssistantStaffTurnsPerDay = 1
}

// postAssistant sends one turn and answers its status, its refusal or its
// events.
func postAssistant(
	t *testing.T, gwURL string, body map[string]any,
) (*http.Response, []sseEvent) {
	t.Helper()
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	path := builderassistant.Path
	if body["mode"] == "plan" {
		path = builderassistant.PlanPath
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		gwURL+path, bytes.NewReader(raw))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "StaffBearer editor-session")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })
	if resp.StatusCode != http.StatusOK {
		return resp, nil
	}
	var events []sseEvent
	var current sseEvent
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 1<<20), 1<<20)
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case strings.HasPrefix(line, "event: "):
			current = sseEvent{name: strings.TrimPrefix(line, "event: ")}
		case strings.HasPrefix(line, "data: "):
			var data map[string]any
			require.NoError(t, json.Unmarshal(
				[]byte(strings.TrimPrefix(line, "data: ")), &data))
			current.data = data
			events = append(events, current)
		}
	}
	require.NoError(t, scanner.Err())
	return resp, events
}

// Through the real mux, tenant middleware and Redis: an editor's turn
// verifies the session, runs a write on the turn's copy, streams the
// proposal and finishes; the store gets no write, the usage is reported
// as the builder's, and the staff member's daily turn is spent in Redis,
// so the next turn is refused with its wait.
func TestBuilderAssistantTurnEndToEnd(t *testing.T) {
	var doc django.BuilderDocumentDetail
	raw, err := os.ReadFile(fixturePath("builder_document.json"))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &doc))
	args, err := json.Marshal(map[string]any{
		"page": "page:about", "revision": 1, "id": "hero_1",
		"texts": map[string]any{"/heading": map[string]any{
			"el": "Καλώς ήρθες!", "en": "Welcome in!"}},
	})
	require.NoError(t, err)
	fake := &fakeChatAPI{scripts: []string{
		toolUseTurnSSE("set_texts", string(args)),
		textTurnWithUsageSSE("Έκανα το καλωσόρισμα πιο ζεστό.", 50, 10),
	}}
	dj := &assistantDjango{}
	gw, rdb := newChatGateway(t, fake, dj.handler(t), quietLogger(),
		assistantTune)

	body := map[string]any{
		"documentKey": "page:about",
		"document": map[string]any{
			"draft": doc.Draft,
			"i18n":  doc.I18n,
		},
		"nodeId":  "hero_1",
		"mode":    "change",
		"message": "Κάνε το καλωσόρισμα πιο ζεστό.",
		"locale":  "el",
	}
	resp, events := postAssistant(t, gw.URL, body)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var got []string
	for _, e := range events {
		got = append(got, e.name)
	}
	assert.Equal(t, []string{"tool", "tool", "proposal", "delta", "done"},
		got)
	proposal, err := json.Marshal(events[2].data)
	require.NoError(t, err)
	assert.Contains(t, string(proposal), "Καλώς ήρθες!")

	for _, call := range dj.seen() {
		if strings.HasPrefix(call, "GET ") {
			continue
		}
		assert.Equal(t, "POST /api/v1/tenant/ai-usage", call,
			"the turn reaches no other write route")
	}
	keys, err := rdb.Keys(t.Context(),
		"ag:demostore:builder:quota:staff:12:*").Result()
	require.NoError(t, err)
	assert.Len(t, keys, 1)

	refused, _ := postAssistant(t, gw.URL, body)
	assert.Equal(t, http.StatusTooManyRequests, refused.StatusCode)
	assert.NotEmpty(t, refused.Header.Get("Retry-After"))
	var refusal map[string]string
	require.NoError(t, json.NewDecoder(refused.Body).Decode(&refusal))
	assert.Equal(t, "rate_limited", refusal["code"])
	assert.EqualValues(t, 2, fake.calls.Load(), "no model call once spent")
}

func referenceTune(c *config.Config) {
	assistantTune(c)
	c.BuilderReferenceMaxImages = 2
	c.BuilderReferenceMaxImageBytes = 1 << 20
	c.BuilderReferenceMaxImageEdge = 256
	c.BuilderReferenceJPEGQuality = 80
	c.BuilderReferenceMaxHTMLBytes = 64 << 10
	c.BuilderReferenceMaxOutlineChars = 2000
	c.BuilderReferenceMaxBodyBytes = 8 << 20
	c.BuilderReferencePlanMaxTokens = 2048
	c.BuilderReferencePlanMaxItems = 6
	c.BuilderReferencePlanMaxFieldChars = 200
	c.BuilderReferenceMaxConcurrent = 1
	c.BuilderReferenceBuildMaxIterations = 8
	c.BuilderReferenceBuildTurnTimeout = time.Minute
}

// Through the real mux and tenant middleware: a plan turn takes a real PNG
// and an HTML file in a body past the ordinary cap, sends the model the
// image as JPEG and the outline, streams the plan it proposed, and reaches
// the store for nothing but reads.
func TestBuilderAssistantPlanTurnEndToEnd(t *testing.T) {
	var doc django.BuilderDocumentDetail
	raw, err := os.ReadFile(fixturePath("builder_document.json"))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &doc))

	img := image.NewRGBA(image.Rect(0, 0, 200, 120))
	for y := range 120 {
		for x := range 200 {
			img.Set(x, y, color.RGBA{R: uint8(x), G: uint8(y), B: 90, A: 255})
		}
	}
	var encoded bytes.Buffer
	require.NoError(t, png.Encode(&encoded, img))
	plan, err := json.Marshal(map[string]any{
		"sections": []map[string]any{{
			"type": "hero_banner", "intent": "The opening banner",
			"textsSeen": []string{"Summer sale"}, "layoutNotes": "Full width"}},
		"unmatched": []map[string]any{},
	})
	require.NoError(t, err)
	fake := &fakeChatAPI{scripts: []string{
		toolUseTurnSSE("propose_page_plan", string(plan))}}
	dj := &assistantDjango{}
	gw, _ := newChatGateway(t, fake, dj.handler(t), quietLogger(), referenceTune)

	// The ordinary cap is 1 MiB; this body is past it.
	html := "<h1>Summer sale</h1><p>" + strings.Repeat("Free delivery. ", 100) + "</p>"
	body := map[string]any{
		"documentKey": "page:about",
		"mode":        "plan",
		"message":     "Build my page from this design.",
		"locale":      "en",
		"references": map[string]any{
			"images": []map[string]string{{"mediaType": "image/png",
				"data": base64.StdEncoding.EncodeToString(encoded.Bytes())}},
			"html": html,
		},
	}
	resp, events := postAssistant(t, gw.URL, body)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var got []string
	for _, e := range events {
		got = append(got, e.name)
	}
	assert.Equal(t, []string{"tool", "tool", "plan", "done"}, got)
	sections, ok := events[2].data["sections"].([]any)
	require.True(t, ok)
	assert.Len(t, sections, 1)

	require.EqualValues(t, 1, fake.calls.Load())
	sent := string(*fake.lastBody.Load())
	assert.Contains(t, sent, "data:image/jpeg;base64,")
	assert.NotContains(t, sent, "data:image/png")
	assert.Contains(t, sent, "Summer sale")
	for _, call := range dj.seen() {
		assert.NotContains(t, call, "brand-guide")
		if !strings.HasPrefix(call, "GET ") {
			assert.Equal(t, "POST /api/v1/tenant/ai-usage", call,
				"the turn reaches no other write route")
		}
	}

	// Any other request is held to the ordinary cap.
	body["mode"] = "change"
	body["references"] = nil
	body["document"] = map[string]any{"draft": doc.Draft, "i18n": doc.I18n}
	body["message"] = strings.Repeat("a", 1<<20+1)
	refused, _ := postAssistant(t, gw.URL, body)
	assert.Equal(t, http.StatusBadRequest, refused.StatusCode)
}
