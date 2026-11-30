package modelloop

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/packages/ssestream"
	"github.com/openai/openai-go/v3/shared"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/ai"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
)

// The provider's wait reaches the widget in whole seconds, rounded up:
// its Retry-After header first, else Gemini's hint in the body.
func TestModelRetryAfter(t *testing.T) {
	header := providerError{
		header: http.Header{"Retry-After": {"20"}}, body: "retry in 3s"}
	assert.Equal(t, 20, header.retryAfter())

	hinted := providerError{header: http.Header{},
		body: `[{"error": {"message": "Quota exceeded. ` +
			`Please retry in 12.3s."}}]`}
	assert.Equal(t, 13, hinted.retryAfter())

	assert.Equal(t, 0, providerError{body: "quota exceeded"}.retryAfter())

	dated := providerError{header: http.Header{"Retry-After": {
		time.Now().Add(30 * time.Second).UTC().Format(http.TimeFormat)}}}
	assert.InDelta(t, 30, dated.retryAfter(), 1, "an HTTP date counts")

	past := providerError{header: http.Header{"Retry-After": {
		time.Now().Add(-time.Minute).UTC().Format(http.TimeFormat)}},
		body: "retry in 3s"}
	assert.Equal(t, 3, past.retryAfter(), "a past date falls to the hint")
}

// A provider error is read the same way whether the provider answered the
// request with it or sent it inside the stream; anything else is none.
func TestProviderErrorOf(t *testing.T) {
	answered, ok := providerErrorOf(fmt.Errorf("chat: %w", &openai.Error{
		StatusCode: http.StatusTooManyRequests,
		Request:    &http.Request{Header: http.Header{}},
		Response: &http.Response{
			Header: http.Header{"Retry-After": {"4"}}},
	}))
	require.True(t, ok)
	assert.Equal(t, http.StatusTooManyRequests, answered.status)
	assert.Equal(t, 4, answered.retryAfter())

	streamed, ok := providerErrorOf(&ssestream.StreamError{
		Event: ssestream.Event{Data: []byte(`{"error": {"code": 429, ` +
			`"message": "Rate limit exceeded"}}`)},
	})
	require.True(t, ok)
	assert.Equal(t, http.StatusTooManyRequests, streamed.status)

	quoted, ok := providerErrorOf(&ssestream.StreamError{
		Event: ssestream.Event{Data: []byte(`{"error": {"code": "429"}}`)},
	})
	require.True(t, ok)
	assert.Equal(t, http.StatusTooManyRequests, quoted.status)

	named, ok := providerErrorOf(&ssestream.StreamError{
		Event: ssestream.Event{Data: []byte(
			`{"error": {"code": "server_error"}}`)},
	})
	require.True(t, ok)
	assert.Zero(t, named.status, "a code that is no status is none")

	_, ok = providerErrorOf(fmt.Errorf("chat: %w", http.ErrHandlerTimeout))
	assert.False(t, ok)
}

// A provider's failure never logs the request it was sent: that is the
// whole conversation, a shopper's words or a page not yet published.
func TestAFailureLogsNoRequestBody(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost,
		"https://provider.test/v1/chat/completions",
		strings.NewReader(`{"messages":[{"content":"unpublished copy"}]}`))
	req.Header.Set("Authorization", "Bearer sk-secret")
	f := Describe(&openai.Error{
		StatusCode: http.StatusBadRequest,
		Request:    req,
		Response: &http.Response{StatusCode: http.StatusBadRequest,
			Header: http.Header{},
			Body:   io.NopCloser(strings.NewReader(`{"error":{}}`))},
	})
	require.True(t, f.Provider)
	logged := fmt.Sprint(f.Attrs...)
	assert.NotContains(t, logged, "unpublished copy")
	assert.NotContains(t, logged, "sk-secret")
	assert.Contains(t, logged, "provider.test")
}

// A provider's refusal of a turn's later model call is logged with the
// request it refused: its method, URL and headers, though the turn has
// ended the request's context by then, and its shape, which names every
// message's role, tool calls and echoed signatures and none of its words.
func TestAFailureLogsTheShapeOfTheRequestItRefused(t *testing.T) {
	const signed = `data: {"id":"c","object":"chat.completion.chunk",` +
		`"created":1,"model":"m","choices":[{"index":0,"delta":{"role":` +
		`"assistant","tool_calls":[{"index":0,"id":"call_1","type":` +
		`"function","function":{"name":"search_products","arguments":` +
		`"{\"query\":\"shopper query\"}"},"extra_content":{"google":` +
		`{"thought_signature":"c2lnbmF0dXJl"}}}]},"finish_reason":` +
		`"stop"}]}` + "\n\n" + "data: [DONE]\n\n"
	var calls atomic.Int32
	client := ai.New(true, option.WithHTTPClient(&http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if calls.Add(1) == 1 {
				return &http.Response{StatusCode: http.StatusOK,
					Header: http.Header{
						"Content-Type": {"text/event-stream"}},
					Body: io.NopCloser(strings.NewReader(signed))}, nil
			}
			return &http.Response{StatusCode: http.StatusBadRequest,
				Request: r,
				Header: http.Header{
					"Content-Type": {"application/json"}},
				Body: io.NopCloser(strings.NewReader(`[{"error": ` +
					`{"code": 400, "status": "INVALID_ARGUMENT"}}]`))}, nil
		})}))
	_, err := Run(t.Context(), client, Params{
		Profile: &django.AIProfile{Provider: "gemini",
			BaseURL: "https://provider.test/v1beta/openai/",
			Model:   "gemini-test", APIKey: "sk-secret",
			ReasoningEffort: "low"},
		Messages: []openai.ChatCompletionMessageParamUnion{
			openai.SystemMessage("the store's prompt"),
			openai.UserMessage("what the shopper typed"),
		},
		Tools: []openai.ChatCompletionToolUnionParam{
			openai.ChatCompletionFunctionTool(shared.FunctionDefinitionParam{
				Name:        "search_products",
				Description: openai.String("the tool's description"),
			}),
		},
		MaxIterations: 3, MaxTokens: 100, Timeout: 5 * time.Second,
	}, &recording{})
	require.Error(t, err)

	f := Describe(err)
	attrs := map[string]string{}
	for _, a := range f.Attrs {
		attr := a.(slog.Attr)
		attrs[attr.Key] = attr.Value.String()
	}
	assert.Contains(t, attrs["upstream_request"],
		"POST /v1beta/openai/chat/completions")
	assert.Contains(t, attrs["upstream_request"], "provider.test")
	assert.NotContains(t, attrs["upstream_request"], "sk-secret")

	var shape struct {
		Model           string           `json:"model"`
		ReasoningEffort string           `json:"reasoning_effort"`
		Tools           []string         `json:"tools"`
		Messages        []map[string]any `json:"messages"`
	}
	require.NoError(t, json.Unmarshal(
		[]byte(attrs["upstream_request_shape"]), &shape))
	assert.Equal(t, "gemini-test", shape.Model)
	assert.Equal(t, "low", shape.ReasoningEffort)
	assert.Equal(t, []string{"search_products"}, shape.Tools)
	roles := []any{}
	for _, m := range shape.Messages {
		roles = append(roles, m["role"])
	}
	assert.Equal(t,
		[]any{"system", "user", "assistant", "tool"}, roles)
	assert.Equal(t, "call_1", shape.Messages[3]["tool_call_id"])
	logged := attrs["upstream_request_shape"]
	assert.Contains(t, logged, `"name":"search_products"`)
	assert.Contains(t, logged,
		`"extra_content":{"google":{"thought_signature":"(12 chars)"}}`)
	for _, words := range []string{"the store's prompt",
		"the tool's description",
		"what the shopper typed", "shopper query", "c2lnbmF0dXJl",
		"sk-secret"} {
		assert.NotContains(t, logged, words)
	}
}
