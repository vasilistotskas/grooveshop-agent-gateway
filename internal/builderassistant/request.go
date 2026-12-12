package builderassistant

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"golang.org/x/text/language"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/adminmcp"
)

// assistantRequest is a turn's body (.claude/rules/builder-assistant-sse.md).
type assistantRequest struct {
	// DocumentKey is the edited document: page:<slug>, template:<name> or
	// group:<name>.
	DocumentKey string `json:"documentKey"`
	// Document is the editor's working copy of it, unsaved edits
	// included, as the draft save takes it. Django is never asked for it.
	Document *assistantDocument `json:"document"`
	// NodeID is the selected section or block; nil for the whole page.
	NodeID *string `json:"nodeId"`
	Mode   string  `json:"mode"`
	// Message is the person's request.
	Message string `json:"message"`
	// History is the conversation's earlier messages, held by the editor.
	History []historyMessage `json:"history"`
	// Locale is the editor's language, for the assistant's own words.
	Locale string `json:"locale"`
	// References is what plan mode reads: images and one HTML file.
	References *references `json:"references"`
	// Plan is the plan the person confirmed, which a change turn builds
	// from. Later turns carry it; the reference never.
	Plan *pagePlan `json:"plan"`
}

// references are what a person gives plan mode to read: screenshots (a tall
// page cut into tiles, top to bottom) and at most one HTML file.
type references struct {
	Images []referenceImage `json:"images"`
	// HTML is the file's text.
	HTML string `json:"html"`
	// TextsAreMine: the person says the reference's texts are theirs to
	// copy; otherwise the page gets new texts.
	TextsAreMine bool `json:"textsAreMine"`
}

// referenceImage is one image: its media type and its base64 (standard
// alphabet, padded) bytes.
type referenceImage struct {
	MediaType string `json:"mediaType"`
	Data      string `json:"data"`
}

type assistantDocument struct {
	Draft json.RawMessage `json:"draft"`
	I18n  json.RawMessage `json:"i18n"`
}

type historyMessage struct {
	Role string `json:"role"`
	Text string `json:"text"`
}

const (
	roleUser      = "user"
	roleAssistant = "assistant"
)

// errBadRequest is a body this endpoint refuses (400 bad_request).
var errBadRequest = errors.New("builderassistant: bad request")

// requestLimits are what a request may be: its body, its history, and which
// route it came by. The plan route's requests carry a reference and no
// document, and every other request the reverse, so the body cap each is
// held to is known before a byte is read.
type requestLimits struct {
	maxBytes, maxHistory int
	plan                 bool
}

// decodeRequest reads one JSON object of known fields, at most
// lim.maxBytes, and checks it. On the plan route: mode plan, a reference,
// no document, node, history or plan. Otherwise: every field the turn
// needs present, mode change or ideas (ideas with a node), no reference,
// at most lim.maxHistory earlier messages, each a user's or the
// assistant's with text, and a locale that is a language tag. What the
// reference and the plan may hold is checked later, where their limits are
// known.
func decodeRequest(
	w http.ResponseWriter, r *http.Request, lim requestLimits,
) (assistantRequest, error) {
	var req assistantRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, int64(lim.maxBytes)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return req, fmt.Errorf("%w: %w", errBadRequest, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return req, fmt.Errorf("%w: more than one JSON value", errBadRequest)
	}
	req.Message = strings.TrimSpace(req.Message)
	var problems []string
	if req.DocumentKey == "" {
		problems = append(problems, "documentKey")
	}
	if lim.plan {
		// A plan is made for the page, not from it: no working copy rides
		// in the body.
		if req.Document != nil {
			problems = append(problems, "document")
		}
	} else if req.Document == nil || isNull(req.Document.Draft) {
		problems = append(problems, "document.draft")
	}
	if req.NodeID != nil && *req.NodeID == "" {
		problems = append(problems, "nodeId")
	}
	switch {
	case lim.plan:
		if req.Mode != modePlan || req.NodeID != nil || req.References == nil ||
			len(req.History) > 0 || req.Plan != nil {
			problems = append(problems, "mode")
		}
	case req.Mode == adminmcp.EditorChange:
	case req.Mode == adminmcp.EditorIdeas && req.NodeID != nil:
	default:
		problems = append(problems, "mode")
	}
	if !lim.plan && req.References != nil {
		problems = append(problems, "references")
	}
	if req.Plan != nil && req.Mode != adminmcp.EditorChange {
		problems = append(problems, "plan")
	}
	if req.Message == "" {
		problems = append(problems, "message")
	}
	if len(req.History) > lim.maxHistory {
		problems = append(problems, "history")
	}
	for _, m := range req.History {
		if (m.Role != roleUser && m.Role != roleAssistant) ||
			strings.TrimSpace(m.Text) == "" {
			problems = append(problems, "history")
			break
		}
	}
	if _, err := language.Parse(req.Locale); err != nil || req.Locale == "" {
		problems = append(problems, "locale")
	}
	if len(problems) > 0 {
		return req, fmt.Errorf("%w: %s", errBadRequest,
			strings.Join(problems, ", "))
	}
	return req, nil
}

func isNull(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) == 0 || string(trimmed) == "null"
}

// node is the selected node's id, "" for the whole page.
func (r assistantRequest) node() string {
	if r.NodeID == nil {
		return ""
	}
	return *r.NodeID
}
