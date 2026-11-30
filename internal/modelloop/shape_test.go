package modelloop

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func shapeRequest(t *testing.T, body map[string]any) *http.Request {
	t.Helper()
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		"https://provider.test/v1/chat/completions", bytes.NewReader(raw))
	require.NoError(t, err)
	return req
}

// A request with many long messages drops the oldest messages first so the
// request settings, tool names and newest messages survive as valid JSON
// within maxShape, and reports how many messages were left out.
func TestRequestShapeKeepsSettingsAndNewestMessages(t *testing.T) {
	const totalMessages = 60
	messages := make([]map[string]any, 0, totalMessages)
	for i := range totalMessages - 1 {
		messages = append(messages, map[string]any{
			"role": "assistant",
			"tool_calls": []map[string]any{{
				"id":   fmt.Sprintf("call_%03d", i),
				"type": "function",
				"function": map[string]any{
					"name":      "search_products",
					"arguments": `{"query":"secret shopper query"}`,
				},
			}},
		})
	}
	messages = append(messages, map[string]any{
		"role":         "tool",
		"tool_call_id": "call_last",
		"content":      "secret tool output",
	})

	req := shapeRequest(t, map[string]any{
		"model":            "gemini-test",
		"reasoning_effort": "low",
		"tool_choice":      "auto",
		"tools": []map[string]any{
			{"type": "function", "function": map[string]any{
				"name": "search_products", "description": "secret desc",
			}},
			{"type": "function", "function": map[string]any{
				"name": "add_to_cart", "description": "secret desc",
			}},
		},
		"messages": messages,
	})

	got := requestShape(req)
	require.NotEmpty(t, got)
	assert.LessOrEqual(t, utf8.RuneCountInString(got), maxShape)
	assert.NotContains(t, got, "secret shopper query")
	assert.NotContains(t, got, "secret tool output")

	var decoded struct {
		Model           string           `json:"model"`
		ReasoningEffort string           `json:"reasoning_effort"`
		ToolChoice      string           `json:"tool_choice"`
		Tools           []string         `json:"tools"`
		Messages        []map[string]any `json:"messages"`
		MessagesOmitted int              `json:"messages_omitted"`
	}
	require.NoError(t, json.Unmarshal([]byte(got), &decoded),
		"shape must be valid JSON")
	assert.Equal(t, "gemini-test", decoded.Model)
	assert.Equal(t, "low", decoded.ReasoningEffort)
	assert.Equal(t, "auto", decoded.ToolChoice)
	assert.Equal(t, []string{"search_products", "add_to_cart"}, decoded.Tools)
	require.NotEmpty(t, decoded.Messages)
	assert.Equal(t, "call_last",
		decoded.Messages[len(decoded.Messages)-1]["tool_call_id"])
	assert.Positive(t, decoded.MessagesOmitted)
	assert.Equal(t, totalMessages,
		decoded.MessagesOmitted+len(decoded.Messages))
}

// A small request fits within maxShape unchanged apart from redaction and
// carries no messages_omitted field.
func TestRequestShapeLeavesSmallRequestUnchanged(t *testing.T) {
	req := shapeRequest(t, map[string]any{
		"model":            "gemini-test",
		"reasoning_effort": "medium",
		"tools": []map[string]any{
			{"type": "function", "function": map[string]any{
				"name": "get_page", "description": "reads a page",
			}},
		},
		"messages": []map[string]any{
			{"role": "system", "content": "system prompt"},
			{"role": "user", "content": "hello"},
		},
	})

	got := requestShape(req)
	require.NotEmpty(t, got)
	assert.LessOrEqual(t, utf8.RuneCountInString(got), maxShape)

	var raw map[string]any
	require.NoError(t, json.Unmarshal([]byte(got), &raw))
	_, hasOmitted := raw["messages_omitted"]
	assert.False(t, hasOmitted, "small request must not set messages_omitted")
	assert.Equal(t, "gemini-test", raw["model"])
	assert.Equal(t, "medium", raw["reasoning_effort"])
	assert.Equal(t, []any{"get_page"}, raw["tools"])
	assert.Equal(t, []any{
		map[string]any{"role": "system", "content": "(13 chars)"},
		map[string]any{"role": "user", "content": "(5 chars)"},
	}, raw["messages"])
}

// When even the settings and tool names exceed maxShape, tools is reduced to
// tools_count so the result stays valid JSON within maxShape.
func TestRequestShapeFallsBackToToolsCountWhenSettingsExceedCap(t *testing.T) {
	const toolCount = 250
	tools := make([]map[string]any, 0, toolCount)
	for i := range toolCount {
		tools = append(tools, map[string]any{
			"type": "function",
			"function": map[string]any{
				"name": fmt.Sprintf("long_tool_name_number_%03d", i),
			},
		})
	}
	req := shapeRequest(t, map[string]any{
		"model":            "gemini-test",
		"reasoning_effort": "high",
		"tools":            tools,
		"messages": []map[string]any{
			{"role": "user", "content": "hi"},
		},
	})

	got := requestShape(req)
	require.NotEmpty(t, got)
	assert.LessOrEqual(t, utf8.RuneCountInString(got), maxShape)

	var raw map[string]any
	require.NoError(t, json.Unmarshal([]byte(got), &raw),
		"fallback shape must be valid JSON")
	_, hasTools := raw["tools"]
	assert.False(t, hasTools, "tools list should be replaced by tools_count")

	var decoded struct {
		Model           string `json:"model"`
		ReasoningEffort string `json:"reasoning_effort"`
		ToolsCount      int    `json:"tools_count"`
	}
	require.NoError(t, json.Unmarshal([]byte(got), &decoded))
	assert.Equal(t, toolCount, decoded.ToolsCount)
	assert.Equal(t, "gemini-test", decoded.Model)
	assert.Equal(t, "high", decoded.ReasoningEffort)
}
