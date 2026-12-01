package modelloop

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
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

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

// recording is a Surface that records the tools it was asked to run.
type recording struct{ ran []string }

func (r *recording) Say(string) {}

func (r *recording) Run(
	_ context.Context, name string, _ map[string]any,
) (string, error) {
	r.ran = append(r.ran, name)
	return "ok", nil
}

// toolCallEnding streams one tool call ending with finish ("" for a
// stream that ends with no finish reason), with usage.
func toolCallEnding(finish string) string {
	reason := "null"
	if finish != "" {
		reason = `"` + finish + `"`
	}
	return `data: {"id":"c","object":"chat.completion.chunk","created":1,` +
		`"model":"m","choices":[{"index":0,"delta":{"role":"assistant",` +
		`"tool_calls":[{"index":0,"id":"call_1","type":"function",` +
		`"function":{"name":"remove_section","arguments":"{}"}}]},` +
		`"finish_reason":null}]}` + "\n\n" +
		`data: {"id":"c","object":"chat.completion.chunk","created":1,` +
		`"model":"m","choices":[{"index":0,"delta":{},"finish_reason":` +
		reason + `}]}` + "\n\n" +
		`data: {"id":"c","object":"chat.completion.chunk","created":1,` +
		`"model":"m","choices":[],"usage":{"prompt_tokens":5,` +
		`"completion_tokens":2,"total_tokens":7}}` + "\n\n" +
		"data: [DONE]\n\n"
}

const textReply = `data: {"id":"c","object":"chat.completion.chunk",` +
	`"created":1,"model":"m","choices":[{"index":0,"delta":{"role":` +
	`"assistant","content":"Done."},"finish_reason":"stop"}]}` + "\n\n" +
	"data: [DONE]\n\n"

// A response's tool calls run only when it finished as one: tool_calls,
// or stop as Gemini sends it. One cut by its token cap, a content filter
// or a stream with no finish runs none, fails the turn and still reports
// its usage.
func TestToolCallsOfACutResponseDoNotRun(t *testing.T) {
	for _, c := range []struct {
		finish string
		runs   bool
	}{
		{"tool_calls", true}, {"stop", true},
		{"length", false}, {"content_filter", false}, {"", false},
	} {
		t.Run(c.finish, func(t *testing.T) {
			var calls atomic.Int32
			client := ai.New(true, option.WithHTTPClient(&http.Client{
				Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					body := textReply
					if calls.Add(1) == 1 {
						body = toolCallEnding(c.finish)
					}
					return &http.Response{StatusCode: http.StatusOK,
						Header: http.Header{"Content-Type": {"text/event-stream"}},
						Body:   io.NopCloser(strings.NewReader(body))}, nil
				})}))
			s := &recording{}
			res, err := Run(t.Context(), client, Params{
				Profile: &django.AIProfile{Provider: "openai",
					BaseURL: "https://api.openai.com/v1/", Model: "m",
					APIKey: "sk-test"},
				Messages:      []openai.ChatCompletionMessageParamUnion{openai.UserMessage("hi")},
				MaxIterations: 3, MaxTokens: 100, Timeout: 5 * time.Second,
			}, s)
			assert.Equal(t, int64(5), res.Usage.PromptTokens)
			if c.runs {
				require.NoError(t, err)
				assert.Equal(t, []string{"remove_section"}, s.ran)
				return
			}
			require.Error(t, err)
			assert.Empty(t, s.ran)
			assert.Equal(t, int32(1), calls.Load())
		})
	}
}

// wordsAndToolCallEnding streams words and a tool call ending with
// finish.
func wordsAndToolCallEnding(finish string) string {
	return `data: {"id":"c","object":"chat.completion.chunk","created":1,` +
		`"model":"m","choices":[{"index":0,"delta":{"role":"assistant",` +
		`"content":"Partial"},"finish_reason":null}]}` + "\n\n" +
		toolCallEnding(finish)
}

// On the last iteration a tool call is never run, and a response cut
// short there fails the turn rather than answer its cut words.
func TestACutLastResponseFailsTheTurn(t *testing.T) {
	for _, c := range []struct {
		finish string
		ok     bool
	}{{"stop", true}, {"tool_calls", true}, {"length", false}} {
		t.Run(c.finish, func(t *testing.T) {
			client := ai.New(true, option.WithHTTPClient(&http.Client{
				Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: http.StatusOK,
						Header: http.Header{"Content-Type": {"text/event-stream"}},
						Body: io.NopCloser(strings.NewReader(
							wordsAndToolCallEnding(c.finish)))}, nil
				})}))
			s := &recording{}
			res, err := Run(t.Context(), client, Params{
				Profile: &django.AIProfile{Provider: "openai",
					BaseURL: "https://api.openai.com/v1/", Model: "m",
					APIKey: "sk-test"},
				Messages:      []openai.ChatCompletionMessageParamUnion{openai.UserMessage("hi")},
				MaxIterations: 1, MaxTokens: 100, Timeout: 5 * time.Second,
			}, s)
			assert.Empty(t, s.ran, "no tool runs on the last iteration")
			assert.Equal(t, int64(5), res.Usage.PromptTokens)
			if c.ok {
				require.NoError(t, err)
				assert.Equal(t, "Partial", res.Text)
				return
			}
			require.Error(t, err)
			assert.Empty(t, res.Text)
		})
	}
}

const emptyStop = `data: {"id":"c","object":"chat.completion.chunk",` +
	`"created":1,"model":"m","choices":[{"index":0,"delta":{"role":` +
	`"assistant","content":""},"finish_reason":"stop"}]}` + "\n\n" +
	"data: [DONE]\n\n"

const noChoices = `data: {"id":"c","object":"chat.completion.chunk",` +
	`"created":1,"model":"m","choices":[],"usage":{"prompt_tokens":5,` +
	`"completion_tokens":0,"total_tokens":5}}` + "\n\n" +
	"data: [DONE]\n\n"

const refusal = `data: {"id":"c","object":"chat.completion.chunk",` +
	`"created":1,"model":"m","choices":[{"index":0,"delta":{"role":` +
	`"assistant","refusal":"No."},"finish_reason":"stop"}]}` + "\n\n" +
	"data: [DONE]\n\n"

// unofferedCall streams one tool call naming a tool no one offered, its
// "name" a shopper's words.
const unofferedCall = `data: {"id":"c","object":"chat.completion.chunk",` +
	`"created":1,"model":"m","choices":[{"index":0,"delta":{"role":` +
	`"assistant","tool_calls":[{"index":0,"id":"call_9","type":"function",` +
	`"function":{"name":"Maria 6912345678","arguments":"{}"}}]},` +
	`"finish_reason":"tool_calls"}]}` + "\n\n" +
	"data: [DONE]\n\n"

// A turn that says Incomplete reports how its last model call ended (its
// finish reason and the tool calls it still asked for, which did not
// run), so the log can tell a provider that ignored tool_choice none
// from one that answered nothing. A tool name the turn did not offer is
// only counted: the model may have made it of a shopper's words. A turn
// that answered, or refused, reports none.
func TestAnUnansweredTurnReportsHowItsLastCallEnded(t *testing.T) {
	for _, c := range []struct {
		name, last string
		want       *Unanswered
	}{
		{"tool calls on the last call", toolCallEnding("tool_calls"),
			&Unanswered{ModelCalls: 2, FinishReason: "tool_calls",
				ToolCalls: []string{"remove_section"}}},
		{"a tool call naming no offered tool", unofferedCall,
			&Unanswered{ModelCalls: 2, FinishReason: "tool_calls",
				UnofferedToolCalls: 1}},
		{"an empty answer", emptyStop,
			&Unanswered{ModelCalls: 2, FinishReason: "stop"}},
		{"no choice at all", noChoices, &Unanswered{ModelCalls: 2}},
		{"an answer", textReply, nil},
		{"a refusal", refusal, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			var calls atomic.Int32
			client := ai.New(true, option.WithHTTPClient(&http.Client{
				Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					body := c.last
					if calls.Add(1) == 1 {
						body = toolCallEnding("tool_calls")
					}
					return &http.Response{StatusCode: http.StatusOK,
						Header: http.Header{"Content-Type": {"text/event-stream"}},
						Body:   io.NopCloser(strings.NewReader(body))}, nil
				})}))
			s := &recording{}
			res, err := Run(t.Context(), client, Params{
				Profile: &django.AIProfile{Provider: "openai",
					BaseURL: "https://api.openai.com/v1/", Model: "m",
					APIKey: "sk-test"},
				Messages: []openai.ChatCompletionMessageParamUnion{openai.UserMessage("hi")},
				Tools: []openai.ChatCompletionToolUnionParam{
					openai.ChatCompletionFunctionTool(shared.FunctionDefinitionParam{
						Name: "remove_section"}),
				},
				MaxIterations: 2, MaxTokens: 100, Timeout: 5 * time.Second,
				Incomplete: "needed more steps", Refusal: "refused",
			}, s)
			require.NoError(t, err)
			assert.Equal(t, []string{"remove_section"}, s.ran,
				"only the first call's tool runs")
			assert.Equal(t, c.want, res.Unanswered)
			if c.want != nil {
				assert.Equal(t, "needed more steps", res.Text)
				assert.NotContains(t, fmt.Sprint(res.Unanswered.Attrs()...), "Maria")
			}
		})
	}
}

// The last model call is offered no tools and sends no tool_choice:
// Gemini's OpenAI-compatible endpoint ignores tool_choice "none" and asks
// for a tool anyway, which leaves the turn without an answer.
func TestTheLastCallIsOfferedNoTools(t *testing.T) {
	var bodies []map[string]any
	var calls atomic.Int32
	client := ai.New(true, option.WithHTTPClient(&http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			var body map[string]any
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			bodies = append(bodies, body)
			reply := textReply
			if calls.Add(1) == 1 {
				reply = toolCallEnding("tool_calls")
			}
			return &http.Response{StatusCode: http.StatusOK,
				Header: http.Header{"Content-Type": {"text/event-stream"}},
				Body:   io.NopCloser(strings.NewReader(reply))}, nil
		})}))
	_, err := Run(t.Context(), client, Params{
		Profile: &django.AIProfile{Provider: "openai",
			BaseURL: "https://api.openai.com/v1/", Model: "m", APIKey: "sk-test"},
		System:   "the prompt",
		Messages: []openai.ChatCompletionMessageParamUnion{openai.UserMessage("hi")},
		Tools: []openai.ChatCompletionToolUnionParam{
			openai.ChatCompletionFunctionTool(shared.FunctionDefinitionParam{
				Name: "remove_section"}),
		},
		MaxIterations: 2, MaxTokens: 100, Timeout: 5 * time.Second,
	}, &recording{})
	require.NoError(t, err)
	require.Len(t, bodies, 2)
	assert.Contains(t, bodies[0], "tools", "the first call is offered the tools")
	assert.NotContains(t, bodies[1], "tools", "the last call is offered none")
	assert.NotContains(t, bodies[1], "tool_choice")
	// After rounds of tools the last call is told it must answer: Claude
	// otherwise ended an editor turn with no text at all. It is told in
	// that call's system prompt, and the tool results still end the
	// messages: Mistral refuses a user message right after a tool message.
	lastMessages := bodies[1]["messages"].([]any)
	system := lastMessages[0].(map[string]any)
	assert.Equal(t, "system", system["role"])
	assert.Equal(t, "the prompt\n\n"+lastCallInstruction, system["content"])
	final := lastMessages[len(lastMessages)-1].(map[string]any)
	assert.Equal(t, "tool", final["role"])
	firstMessages := bodies[0]["messages"].([]any)
	assert.Equal(t, "the prompt",
		firstMessages[0].(map[string]any)["content"])
	assert.NotContains(t, fmt.Sprint(firstMessages), "no steps left")
}

// A turn of one call has had no tools to run: its only call is the
// person's question as asked, with no instruction added.
func TestASingleCallTurnIsSentAsAsked(t *testing.T) {
	var bodies []map[string]any
	client := ai.New(true, option.WithHTTPClient(&http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			var body map[string]any
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			bodies = append(bodies, body)
			return &http.Response{StatusCode: http.StatusOK,
				Header: http.Header{"Content-Type": {"text/event-stream"}},
				Body:   io.NopCloser(strings.NewReader(textReply))}, nil
		})}))
	_, err := Run(t.Context(), client, Params{
		Profile: &django.AIProfile{Provider: "openai",
			BaseURL: "https://api.openai.com/v1/", Model: "m", APIKey: "sk-test"},
		System:        "the prompt",
		Messages:      []openai.ChatCompletionMessageParamUnion{openai.UserMessage("hi")},
		MaxIterations: 1, MaxTokens: 100, Timeout: 5 * time.Second,
	}, &recording{})
	require.NoError(t, err)
	require.Len(t, bodies, 1)
	messages := bodies[0]["messages"].([]any)
	require.Len(t, messages, 2)
	assert.Equal(t, "the prompt", messages[0].(map[string]any)["content"])
	assert.Equal(t, "hi", messages[1].(map[string]any)["content"])
}

// geminiParallelCalls streams two tool calls the way Gemini's
// OpenAI-compatible endpoint does (measured 2026-12-01): each call whole,
// in its own delta, with no index, and the finish in a chunk of its own.
const geminiParallelCalls = `data: {"id":"c","object":"chat.completion.chunk",` +
	`"created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant",` +
	`"tool_calls":[{"id":"call_1416757606273311377","type":"function",` +
	`"function":{"name":"get_product_reviews","arguments":"{\"productId\":1}"}}]},` +
	`"finish_reason":null}]}` + "\n\n" +
	`data: {"id":"c","object":"chat.completion.chunk",` +
	`"created":1,"model":"m","choices":[{"index":0,"delta":{` +
	`"tool_calls":[{"id":"call_1416757606273313652","type":"function",` +
	`"function":{"name":"get_product_reviews","arguments":"{\"productId\":68}"},` +
	`"extra_content":{"google":{"thought_signature":"sig-68"}}}]},` +
	`"finish_reason":null}]}` + "\n\n" +
	`data: {"id":"c","object":"chat.completion.chunk",` +
	`"created":1,"model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n" +
	"data: [DONE]\n\n"

// capturing is a Surface that records each tool call with its input.
type capturing struct{ calls []string }

func (c *capturing) Say(string) {}

func (c *capturing) Run(
	_ context.Context, name string, input map[string]any,
) (string, error) {
	c.calls = append(c.calls, fmt.Sprint(name, input))
	return "ok", nil
}

// Each call of a parallel batch streamed without an index runs as its own
// call, and the next request sends them back apart: merged, they were one
// call named get_product_reviewsget_product_reviews, which no tool
// answers and Gemini then refused with a 400 (#232).
func TestParallelToolCallsStreamedWithoutAnIndexStayApart(t *testing.T) {
	var bodies []map[string]any
	var calls atomic.Int32
	client := ai.New(true, option.WithHTTPClient(&http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			var body map[string]any
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			bodies = append(bodies, body)
			reply := textReply
			if calls.Add(1) == 1 {
				reply = geminiParallelCalls
			}
			return &http.Response{StatusCode: http.StatusOK,
				Header: http.Header{"Content-Type": {"text/event-stream"}},
				Body:   io.NopCloser(strings.NewReader(reply))}, nil
		})}))
	s := &capturing{}
	_, err := Run(t.Context(), client, Params{
		Profile: &django.AIProfile{Provider: "gemini",
			BaseURL: "https://generativelanguage.googleapis.com/v1beta/openai/",
			Model:   "m", APIKey: "k"},
		Messages: []openai.ChatCompletionMessageParamUnion{openai.UserMessage("hi")},
		Tools: []openai.ChatCompletionToolUnionParam{
			openai.ChatCompletionFunctionTool(shared.FunctionDefinitionParam{
				Name: "get_product_reviews"}),
		},
		MaxIterations: 2, MaxTokens: 100, Timeout: 5 * time.Second,
	}, s)
	require.NoError(t, err)
	assert.Equal(t, []string{
		"get_product_reviewsmap[productId:1]",
		"get_product_reviewsmap[productId:68]",
	}, s.calls)

	require.Len(t, bodies, 2)
	messages := bodies[1]["messages"].([]any)
	assistant := messages[2].(map[string]any)
	sent := assistant["tool_calls"].([]any)
	require.Len(t, sent, 2)
	for i, want := range []string{`{"productId":1}`, `{"productId":68}`} {
		fn := sent[i].(map[string]any)["function"].(map[string]any)
		assert.Equal(t, "get_product_reviews", fn["name"])
		assert.Equal(t, want, fn["arguments"])
	}
	// Gemini 3 refuses a call sent back without its thought signature:
	// the second call's goes back on the second call, not the first.
	assert.NotContains(t, sent[0], "extra_content")
	assert.Equal(t,
		map[string]any{"google": map[string]any{"thought_signature": "sig-68"}},
		sent[1].(map[string]any)["extra_content"])
}

// saying is a Surface that records what it was told to say.
type saying struct{ said []string }

func (s *saying) Say(text string) { s.said = append(s.said, text) }

func (s *saying) Run(context.Context, string, map[string]any) (string, error) {
	return "ok", nil
}

// textThenToolCall streams a line of text, then a tool call, as Claude
// does when it says what it is about to check before it checks it.
const textThenToolCall = `data: {"id":"c","object":"chat.completion.chunk",` +
	`"created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant",` +
	`"content":"Let me check."},"finish_reason":null}]}` + "\n\n" +
	`data: {"id":"c","object":"chat.completion.chunk","created":1,` +
	`"model":"m","choices":[{"index":0,"delta":{` +
	`"tool_calls":[{"index":0,"id":"call_1","type":"function",` +
	`"function":{"name":"get_cart","arguments":"{}"}}]},` +
	`"finish_reason":"tool_calls"}]}` + "\n\n" +
	"data: [DONE]\n\n"

// The words of a call that follows an earlier call's words start a new
// paragraph, in the reply and on the surface: run together they read
// "Let me check.Done." A call that is the first to speak starts none.
func TestEachModelCallsWordsStartAParagraph(t *testing.T) {
	var calls atomic.Int32
	client := ai.New(true, option.WithHTTPClient(&http.Client{
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			reply := textReply
			if calls.Add(1) == 1 {
				reply = textThenToolCall
			}
			return &http.Response{StatusCode: http.StatusOK,
				Header: http.Header{"Content-Type": {"text/event-stream"}},
				Body:   io.NopCloser(strings.NewReader(reply))}, nil
		})}))
	s := &saying{}
	result, err := Run(t.Context(), client, Params{
		Profile: &django.AIProfile{Provider: "anthropic",
			BaseURL: "https://api.anthropic.com/v1/", Model: "m", APIKey: "k"},
		Messages: []openai.ChatCompletionMessageParamUnion{openai.UserMessage("hi")},
		Tools: []openai.ChatCompletionToolUnionParam{
			openai.ChatCompletionFunctionTool(shared.FunctionDefinitionParam{
				Name: "get_cart"}),
		},
		MaxIterations: 3, MaxTokens: 100, Timeout: 5 * time.Second,
	}, s)
	require.NoError(t, err)
	assert.Equal(t, "Let me check.\n\nDone.", result.Text)
	assert.Equal(t, []string{"Let me check.", "\n\n", "Done."}, s.said)
}

// textEnding streams words only, ending with finish.
func textEnding(finish string) string {
	reason := "null"
	if finish != "" {
		reason = `"` + finish + `"`
	}
	return `data: {"id":"c","object":"chat.completion.chunk","created":1,` +
		`"model":"m","choices":[{"index":0,"delta":{"role":"assistant",` +
		`"content":"Partial"},"finish_reason":null}]}` + "\n\n" +
		`data: {"id":"c","object":"chat.completion.chunk","created":1,` +
		`"model":"m","choices":[{"index":0,"delta":{},"finish_reason":` +
		reason + `}]}` + "\n\n" +
		"data: [DONE]\n\n"
}

// A reply cut short fails the turn like a cut tool call: its words are
// not an answer, and a reply cut before any word is not a turn that
// "needed more steps". Only a reply that stopped is the turn's answer.
func TestACutReplyFailsTheTurn(t *testing.T) {
	for _, c := range []struct {
		finish string
		ok     bool
	}{{"stop", true}, {"length", false}, {"content_filter", false}, {"", false}} {
		t.Run(c.finish, func(t *testing.T) {
			client := ai.New(true, option.WithHTTPClient(&http.Client{
				Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: http.StatusOK,
						Header: http.Header{"Content-Type": {"text/event-stream"}},
						Body:   io.NopCloser(strings.NewReader(textEnding(c.finish)))}, nil
				})}))
			res, err := Run(t.Context(), client, Params{
				Profile: &django.AIProfile{Provider: "gemini",
					BaseURL: "https://generativelanguage.googleapis.com/v1beta/openai/",
					Model:   "m", APIKey: "k"},
				Messages:      []openai.ChatCompletionMessageParamUnion{openai.UserMessage("hi")},
				MaxIterations: 3, MaxTokens: 100, Timeout: 5 * time.Second,
			}, &recording{})
			if c.ok {
				require.NoError(t, err)
				assert.Equal(t, "Partial", res.Text)
				assert.Nil(t, res.Unanswered)
				return
			}
			require.Error(t, err)
			assert.Empty(t, res.Text)
			assert.Nil(t, res.Unanswered, "a cut reply is a failure, not an unanswered turn")
		})
	}
}

// A call that names no index takes one no call in the stream holds, even
// after a call that named its own: index 1 named first, the unnamed call
// is 2, never 1, which would merge the two. Its later argument delta,
// with no id and no index, stays on 2.
func TestAnUnindexedToolCallTakesAFreeIndex(t *testing.T) {
	x := toolCallIndexes{byID: map[string]int64{}}
	var indexes []int64
	for _, raw := range []string{
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"a","type":"function","function":{"name":"f","arguments":"{}"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"id":"b","type":"function","function":{"name":"g","arguments":"{\"q\":"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"function":{"arguments":"1}"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"id":"c","type":"function","function":{"name":"h","arguments":"{}"}}]}}]}`,
	} {
		var chunk openai.ChatCompletionChunk
		require.NoError(t, json.Unmarshal([]byte(raw), &chunk))
		x.assign(&chunk)
		indexes = append(indexes, chunk.Choices[0].Delta.ToolCalls[0].Index)
	}
	assert.Equal(t, []int64{1, 2, 2, 3}, indexes,
		"a later delta naming neither id nor index continues its call")
}
