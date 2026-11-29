package builderassistant

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/adminmcp"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/modelloop"
)

// The stream's events (.claude/rules/builder-assistant-sse.md).

type deltaEvent struct {
	Text string `json:"text"`
}

const (
	toolRunning = "running"
	toolDone    = "done"
	toolError   = "error"
)

type toolEvent struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	// NodeID is the node the call targets, when it targets one.
	NodeID string `json:"nodeId,omitempty"`
}

// proposalEvent is the turn's whole copy after a write.
type proposalEvent struct {
	Draft json.RawMessage `json:"draft"`
	I18n  json.RawMessage `json:"i18n"`
}

type ideaOption struct {
	Title   string          `json:"title"`
	Summary string          `json:"summary"`
	Draft   json.RawMessage `json:"draft"`
	I18n    json.RawMessage `json:"i18n"`
}

type ideasEvent struct {
	Options []ideaOption `json:"options"`
}

type errorEvent struct {
	Message    string `json:"message"`
	Code       string `json:"code"`
	RetryAfter int    `json:"retryAfter,omitempty"`
	ResetsAt   string `json:"resetsAt,omitempty"`
}

type sseWriter struct {
	w http.ResponseWriter
	f http.Flusher
}

func (s *sseWriter) event(name string, v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		return
	}
	_, _ = fmt.Fprintf(s.w, "event: %s\ndata: %s\n\n", name, raw)
	s.f.Flush()
}

// offerIdeas is the ideas mode's own tool (adminmcp.Editor).
const offerIdeas = "offer_ideas"

// documentNode is the id set_texts gives the page's own root, which is no
// node.
const documentNode = "@document"

// editorSurface is the assistant's side of a turn: the stream's events
// around each tool call, and the proposals its writes make.
type editorSurface struct {
	br   *modelloop.Bridge
	turn *adminmcp.EditorTurn
	sse  *sseWriter
}

func (e *editorSurface) Say(text string) {
	e.sse.event("delta", deltaEvent{Text: text})
}

func (e *editorSurface) Run(
	ctx context.Context, name string, input map[string]any,
) (string, error) {
	ev := toolEvent{Name: name, Status: toolRunning,
		NodeID: e.target(name, input)}
	e.sse.event("tool", ev)
	before := e.turn.Revision()
	res, err := e.br.Call(ctx, name, input)
	if err != nil {
		// The call was cut (the person left, the pod is stopping): its
		// step still ends, before the turn's own error.
		ev.Status = toolError
		e.sse.event("tool", ev)
		return "", err
	}
	ev.Status = toolDone
	if res.Failed {
		ev.Status = toolError
	}
	e.sse.event("tool", ev)
	if res.Failed {
		return res.Text, nil
	}
	// A write moved the copy's revision: the canvas shows the page as it
	// is now.
	if e.turn.Revision() != before {
		draft, i18n := e.turn.Document()
		e.sse.event("proposal", proposalEvent{Draft: draft, I18n: i18n})
	}
	if name == offerIdeas {
		ideas := e.turn.Ideas()
		options := make([]ideaOption, 0, len(ideas))
		for _, idea := range ideas {
			options = append(options, ideaOption{Title: idea.Title,
				Summary: idea.Summary, Draft: idea.Draft, I18n: idea.I18n})
		}
		e.sse.event("ideas", ideasEvent{Options: options})
	}
	return res.Text, nil
}

// target is the node a call names: offer_ideas the selected one, the
// others their id, else the parent a block is added to.
func (e *editorSurface) target(name string, input map[string]any) string {
	if name == offerIdeas {
		node, _ := e.turn.Node()
		return node
	}
	for _, key := range []string{"id", "parent"} {
		if id, ok := input[key].(string); ok && id != "" &&
			id != documentNode {
			return id
		}
	}
	return ""
}
