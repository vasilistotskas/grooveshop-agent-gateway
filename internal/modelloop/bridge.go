package modelloop

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/shared"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/mcptool"
)

// Bridge is one turn's in-process MCP client over a surface's tool
// server. The model's tool definitions are derived from the server's own
// schemas, so a surface's model and the MCP clients of the same tools
// can never drift apart.
//
// A bridge is one turn's and is used from that turn's goroutine only:
// its tool calls run one after another (Run).
type Bridge struct {
	session *mcp.ClientSession
	// offered is the set of tools advertised to the model; Call refuses
	// anything else. Withholding a tool from the list is not enough on
	// its own: a confused model, or one following text injected through
	// a tool result, can still name one.
	offered map[string]bool
	// rec is where a call the SDK refuses for its arguments is logged and
	// counted: it never reaches a tool's handler, which records the calls
	// it runs.
	rec mcptool.Recorder
}

// Connect connects an MCP client named client to server over in-memory
// transports. ctx becomes the server session's base context, as on the
// HTTP transport, so it must carry what the tools read from it (the
// store). rec is the surface's recorder, the one its server's tools
// record with.
func Connect(
	ctx context.Context, server *mcp.Server, client string,
	rec mcptool.Recorder,
) (*Bridge, error) {
	serverT, clientT := mcp.NewInMemoryTransports()
	return ConnectOver(ctx, server, client, rec, serverT, clientT)
}

// ConnectOver connects server over serverT and the bridge's client,
// named client, over clientT. Until the bridge is returned, the server session is closed on
// the way out: a client that never connected would not end it.
func ConnectOver(
	ctx context.Context, server *mcp.Server, client string,
	rec mcptool.Recorder, serverT, clientT mcp.Transport,
) (_ *Bridge, err error) {
	ss, err := server.Connect(ctx, serverT, nil)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = ss.Close()
		}
	}()
	session, err := mcp.NewClient(&mcp.Implementation{
		Name:    client,
		Version: "internal",
	}, nil).Connect(ctx, clientT, nil)
	if err != nil {
		return nil, err
	}
	return &Bridge{session: session, rec: rec}, nil
}

// Close ends the bridge's session.
func (b *Bridge) Close() {
	_ = b.session.Close()
}

// Tools converts every tool the server lists that offer keeps into an
// OpenAI-protocol function tool, and offers only those to Call. The MCP
// input schema is JSON Schema (draft 2020-12, as the SDK infers it) and is
// passed as the chat-completions `parameters` object unchanged.
func (b *Bridge) Tools(
	ctx context.Context, offer func(name string) bool,
) ([]openai.ChatCompletionToolUnionParam, error) {
	list, err := b.session.ListTools(ctx, nil)
	if err != nil {
		return nil, err
	}
	tools := make([]openai.ChatCompletionToolUnionParam, 0, len(list.Tools))
	b.offered = make(map[string]bool, len(list.Tools))
	for _, t := range list.Tools {
		if !offer(t.Name) {
			continue
		}
		b.offered[t.Name] = true
		raw, err := json.Marshal(t.InputSchema)
		if err != nil {
			return nil, err
		}
		var params shared.FunctionParameters
		if err := json.Unmarshal(raw, &params); err != nil {
			return nil, err
		}
		tools = append(tools, openai.ChatCompletionFunctionTool(
			shared.FunctionDefinitionParam{
				Name:        t.Name,
				Description: openai.String(t.Description),
				Parameters:  params,
			}))
	}
	return tools, nil
}

// Answer is a tool call's answer: Text is what the model is answered
// with, Structured the tool's structured result (nil without one), and
// Failed whether the call failed.
type Answer struct {
	Text       string
	Structured json.RawMessage
	Failed     bool
}

// Call executes one tool through the MCP session and renders its result
// as the plain text a tool-role message carries. Business failures come
// back as "ERROR: …" text (a tool's mcptool.ToolError: the store's code,
// its words and what to do) so the model can react, and so does a
// protocol error (an unknown tool, arguments that fail the input
// schema): those are the model's mistakes, and aborting would throw away
// the prose the person has already seen. Only a dead request context is
// an error.
//
// A call the SDK refuses for its arguments never reaches the tool's
// handler, which would have logged and counted it, so it is logged and
// counted here (mcptool.Recorder.Refused), once.
func (b *Bridge) Call(
	ctx context.Context, name string, input map[string]any,
) (Answer, error) {
	if !b.offered[name] {
		return Answer{Text: "ERROR: unknown tool " + strconv.Quote(name) +
			"; call only the tools you were given", Failed: true}, nil
	}
	res, err := b.session.CallTool(ctx, &mcp.CallToolParams{
		Name:      name,
		Arguments: input,
	})
	if err != nil {
		if ctx.Err() != nil {
			return Answer{Failed: true}, err
		}
		return Answer{Text: "ERROR: " + err.Error(), Failed: true}, nil
	}

	var parts []string
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			parts = append(parts, tc.Text)
		}
	}
	var structured json.RawMessage
	if res.StructuredContent != nil {
		if raw, err := json.Marshal(res.StructuredContent); err == nil {
			parts = append(parts, string(raw))
			structured = raw
		}
	}
	text := strings.Join(parts, "\n")
	if res.IsError {
		b.rec.Refused(ctx, name, text)
		text = "ERROR: " + text
	}
	return Answer{Text: text, Structured: structured, Failed: res.IsError},
		nil
}
