package modelloop

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/shared"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/ai"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
)

func onceParams(messages ...openai.ChatCompletionMessageParamUnion) OnceParams {
	return OnceParams{
		Profile: &django.AIProfile{Provider: "openai",
			BaseURL: "https://api.openai.com/v1/", Model: "m",
			APIKey: "sk-test"},
		System: "system", Messages: messages,
		Tools: []openai.ChatCompletionToolUnionParam{
			openai.ChatCompletionFunctionTool(shared.FunctionDefinitionParam{
				Name: "remove_section"})},
		MaxTokens: 100, Timeout: 5 * time.Second,
	}
}

func clientAnswering(body string) *ai.Client {
	return ai.New(true, option.WithHTTPClient(&http.Client{
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK,
				Header: http.Header{"Content-Type": {"text/event-stream"}},
				Body:   io.NopCloser(strings.NewReader(body))}, nil
		})}))
}

// Once answers one call whole: its tool calls, what to send back, and what
// it spent. Nothing is said anywhere and no tool runs.
func TestOnceAnswersOneCallWhole(t *testing.T) {
	got, err := Once(t.Context(), clientAnswering(toolCallEnding("tool_calls")),
		onceParams(openai.UserMessage("hi")))
	require.NoError(t, err)
	require.Len(t, got.Message.ToolCalls, 1)
	assert.Equal(t, "remove_section", got.Message.ToolCalls[0].Function.Name)
	assert.Equal(t, int64(5), got.Usage.PromptTokens)
	require.NotNil(t, got.Assistant.OfAssistant)
	assert.Len(t, got.Assistant.OfAssistant.ToolCalls, 1)
}

// A response cut short is an error, and its usage still counts.
func TestOnceRefusesAResponseCutShort(t *testing.T) {
	for _, finish := range []string{"length", "content_filter", ""} {
		got, err := Once(t.Context(), clientAnswering(toolCallEnding(finish)),
			onceParams(openai.UserMessage("hi")))
		require.Error(t, err, finish)
		assert.Equal(t, int64(5), got.Usage.PromptTokens, finish)
	}
}

// The provider's status is on its Failure, for a caller that reads what a
// refusal means.
func TestAFailureNamesTheProvidersStatus(t *testing.T) {
	_, err := Once(t.Context(), ai.New(true, option.WithHTTPClient(&http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusUnprocessableEntity,
				Request: r, Header: http.Header{"Content-Type": {"application/json"}},
				Body: io.NopCloser(strings.NewReader(`{"error":{}}`))}, nil
		})})), onceParams(openai.UserMessage("hi")))
	require.Error(t, err)
	f := Describe(err)
	assert.True(t, f.Provider)
	assert.Equal(t, http.StatusUnprocessableEntity, f.Status)
	assert.Zero(t, Describe(errors.New("other")).Status)
}

// A request that carries an image logs it by its length alone, as every
// text is: the shape of a refused request never holds what a person gave.
func TestAFailureLogsAnImageByItsLengthAlone(t *testing.T) {
	const secret = "QUJDREVGR0hJSktMTU5PUA=="
	req := httptest.NewRequest(http.MethodPost,
		"https://provider.test/v1/chat/completions", nil)
	raw, err := json.Marshal(map[string]any{
		"model": "m",
		"messages": []map[string]any{{"role": "user", "content": []map[string]any{
			{"type": "text", "text": "the reference's words"},
			{"type": "image_url", "image_url": map[string]any{
				"url": "data:image/jpeg;base64," + secret}},
		}}},
	})
	require.NoError(t, err)
	req.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader(string(raw))), nil
	}
	shape := requestShape(req)
	assert.NotContains(t, shape, secret)
	assert.NotContains(t, shape, "the reference's words")
	assert.Contains(t, shape, `"type":"image_url"`)
	assert.Contains(t, shape, fmt.Sprintf("(%d chars)", len("data:image/jpeg;base64,"+secret)))
}
