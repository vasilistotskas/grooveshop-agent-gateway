package modelloop

import (
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strconv"
	"unicode/utf8"
)

// shapeKeys are the fields whose text a request's shape keeps: what
// the request was built from, never what a person or a tool wrote.
var shapeKeys = map[string]bool{
	"role": true, "type": true, "id": true, "tool_call_id": true,
	"name": true, "model": true, "reasoning_effort": true,
	"tool_choice": true,
}

// maxShape caps the shape a failure logs, like upstream_response.
const maxShape = 4096

// requestShape is the body a failed model call sent, without its words:
// every message's role, its tool calls (id, name and the
// extra_content a provider asked to have echoed, such as Gemini's
// thought signature) and the tool call each tool message answers, the
// request's parameters and its tools by name. Every other text, the
// conversation's and the tools' arguments and results included, is
// replaced by its length, so the shape shows what a provider refused and
// never what a shopper typed or a page the editor has not published.
// When the shape exceeds maxShape runes, the oldest messages are dropped
// first (recorded in messages_omitted) so the settings, tool names and
// newest messages survive as valid JSON; if even the settings alone
// exceed maxShape, tools is replaced by tools_count.
// Empty when the request's body cannot be read again.
func requestShape(req *http.Request) string {
	if req == nil || req.GetBody == nil {
		return ""
	}
	body, err := req.GetBody()
	if err != nil {
		return ""
	}
	raw, err := io.ReadAll(body)
	// A body read again is the SDK's copy in memory: closing it fails
	// nothing.
	_ = body.Close()
	if err != nil {
		return ""
	}
	var request map[string]any
	if err := json.Unmarshal(raw, &request); err != nil {
		return ""
	}
	tools, _ := request["tools"].([]any)
	redact("", request)
	if tools != nil {
		request["tools"] = toolNames(tools)
	}
	return fitShape(request, tools)
}

// fitShape marshals request as valid JSON within maxShape runes, keeping
// settings and tool names and dropping the oldest messages first.
func fitShape(request map[string]any, tools []any) string {
	full, err := json.Marshal(request)
	if err != nil {
		return ""
	}
	if utf8.RuneCount(full) <= maxShape {
		return string(full)
	}

	msgs, hasMessages := request["messages"].([]any)
	if hasMessages {
		request["messages"] = []json.RawMessage{}
		if len(msgs) > 0 {
			request["messages_omitted"] = len(msgs)
		}
	}

	base, err := json.Marshal(request)
	if err != nil {
		return ""
	}
	if utf8.RuneCount(base) > maxShape && tools != nil {
		delete(request, "tools")
		request["tools_count"] = len(tools)
		base, err = json.Marshal(request)
		if err != nil {
			return ""
		}
	}
	if !hasMessages || len(msgs) == 0 || utf8.RuneCount(base) > maxShape {
		return string(base)
	}

	budget := maxShape - utf8.RuneCount(base)
	var kept []json.RawMessage
	for _, msg := range slices.Backward(msgs) {
		encoded, err := json.Marshal(msg)
		if err != nil {
			return ""
		}
		need := utf8.RuneCount(encoded)
		if len(kept) > 0 {
			need++ // comma between elements
		}
		if need > budget {
			break
		}
		budget -= need
		kept = append(kept, encoded)
	}
	slices.Reverse(kept)
	if kept == nil {
		kept = []json.RawMessage{}
	}
	request["messages"] = kept
	if omitted := len(msgs) - len(kept); omitted > 0 {
		request["messages_omitted"] = omitted
	} else {
		delete(request, "messages_omitted")
	}
	shape, err := json.Marshal(request)
	if err != nil {
		return ""
	}
	return string(shape)
}

// redact replaces every text under v whose key is not a shapeKeys one by
// its length.
func redact(key string, v any) any {
	switch v := v.(type) {
	case map[string]any:
		for k, x := range v {
			v[k] = redact(k, x)
		}
		return v
	case []any:
		for i, x := range v {
			v[i] = redact(key, x)
		}
		return v
	case string:
		if shapeKeys[key] {
			return v
		}
		return "(" + strconv.Itoa(utf8.RuneCountInString(v)) + " chars)"
	default:
		return v
	}
}

// toolNames lists a request's function tools by name: their definitions
// are the gateway's own code.
func toolNames(tools []any) []any {
	names := make([]any, 0, len(tools))
	for _, t := range tools {
		tool, _ := t.(map[string]any)
		function, _ := tool["function"].(map[string]any)
		name, _ := function["name"].(string)
		names = append(names, name)
	}
	return names
}
