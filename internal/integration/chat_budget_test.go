//go:build integration

package integration

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/ai"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
)

// textTurnWithUsageSSE is a streamed assistant turn carrying an OpenAI
// usage chunk at the end, as providers send for stream_options.include_usage.
func textTurnWithUsageSSE(text string, prompt, completion int64) string {
	var b strings.Builder
	chunk(&b, `{"role":"assistant","content":""}`, "")
	raw, _ := json.Marshal(text)
	chunk(&b, `{"content":`+string(raw)+`}`, "")
	chunk(&b, `{}`, "stop")
	fmt.Fprintf(&b,
		`data: {"id":"cmpl-e2e","object":"chat.completion.chunk",`+
			`"created":1,"model":"fake","choices":[],`+
			`"usage":{"prompt_tokens":%d,"completion_tokens":%d,`+
			`"total_tokens":%d}}`+"\n\n",
		prompt, completion, prompt+completion)
	b.WriteString("data: [DONE]\n\n")
	return b.String()
}

// A completed turn reports its token usage to Django with the store's
// schema, feature and model; once Django answers that the store's monthly
// budget is exhausted, the next turn is refused 403 with the localized
// message before any model call.
func TestChatMonthlyAIBudgetReportsUsageAndRefusesOnceExhausted(t *testing.T) {
	base := fakeDjangoMux(t)
	var (
		mu        sync.Mutex
		reports   []django.AIUsageReport
		exhausted bool
	)
	djangoH := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/tenant/ai-usage" {
			base.ServeHTTP(w, r)
			return
		}
		assert.Equal(t, "test-secret", r.Header.Get("X-Internal-Token"))
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodGet:
			assert.Equal(t, "demostore", r.URL.Query().Get("schemaName"))
			mu.Lock()
			ex := exhausted
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"monthTokens":        0,
				"monthlyTokenBudget": 1000,
				"exhausted":          ex,
				"resetsAt":           "2026-12-01T00:00:00+02:00",
			})
		case http.MethodPost:
			var rep django.AIUsageReport
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&rep))
			mu.Lock()
			reports = append(reports, rep)
			exhausted = true
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"monthTokens":        rep.InputTokens + rep.OutputTokens,
				"monthlyTokenBudget": 1000,
				"exhausted":          true,
				"resetsAt":           "2026-12-01T00:00:00+02:00",
			})
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	})

	fake := &fakeChatAPI{scripts: []string{
		textTurnWithUsageSSE("γεια σου", 850, 200),
	}}
	gw, _ := newChatGateway(t, fake, djangoH, quietLogger())

	// First turn succeeds and reports its token usage to Django.
	status, _ := postChatFrom(t, gw.URL, "203.0.113.10")
	assert.Equal(t, http.StatusOK, status)
	assert.EqualValues(t, 1, fake.calls.Load())

	mu.Lock()
	require.Len(t, reports, 1)
	assert.Equal(t, django.AIUsageReport{
		SchemaName:   "demostore",
		Feature:      ai.FeatureChat,
		Model:        "gemini-3.5-flash-lite",
		InputTokens:  850,
		OutputTokens: 200,
	}, reports[0])
	mu.Unlock()

	// Django's POST response marked the store exhausted and updated Redis,
	// so the next turn is refused 403 in the store's language with no
	// further model call.
	status, msg := postChatFrom(t, gw.URL, "203.0.113.11")
	assert.Equal(t, http.StatusForbidden, status)
	assert.Equal(t, "Ο βοηθός δεν είναι διαθέσιμος αυτή τη στιγμή.", msg)

	// English locale receives the English refusal.
	status, msg = postChatFrom(t, gw.URL, "203.0.113.12", map[string]any{
		"message": "hello", "locale": "en",
	})
	assert.Equal(t, http.StatusForbidden, status)
	assert.Equal(t, "The assistant is not available right now.", msg)
	assert.EqualValues(t, 1, fake.calls.Load(),
		"no model call once the store's AI budget is exhausted")
}
