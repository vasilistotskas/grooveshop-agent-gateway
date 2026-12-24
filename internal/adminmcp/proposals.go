package adminmcp

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/mcptool"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/tenant"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/text"
)

// A tier B or C action changes nothing when it is called: Django records
// a proposal (django#987) that the connected person approves or declines
// in their own signed-in admin, never through this server, which has no
// route to do it and only shows the way there and reports how it ended.
//
// A client that can open links (elicitation.url, protocol 2026-07-28) is
// asked to open the proposal's admin page, with the proposal's id as the
// request state; its next call reads the proposal and never runs the
// action again. The state is not signed: Django answers a proposal only
// to the person and the app that made it, and the action it names is
// checked against the tool, so a changed state reaches nothing the client
// could not already read with proposal_status. Every other client gets
// the proposal and the link as the call's result.

const (
	proposalStatusTool = "proposal_status"
	// approvalRequest is the id of the one input request.
	approvalRequest = "approval"
)

// actionProposalNote is said by every action tool whose change waits for a
// person.
const actionProposalNote = " It does not change the store by itself: " +
	"the store keeps it as a proposal that the connected person approves " +
	"or declines in the store's admin, and it expires if they do " +
	"neither. Never call it a second time for the same change: " +
	proposalStatusTool + " says how it ended."

// approvalMessages is what the person reads beside the link, by language,
// English for any other; %s is the action's title.
var approvalMessages = map[string]string{
	"el": "Έγκρινε την αλλαγή «%s» στη διαχείριση του καταστήματος. " +
		"Δεν αλλάζει τίποτα πριν την εγκρίνεις.",
	"en": "Approve the change “%s” in your store's admin. Nothing " +
		"changes until you approve it.",
}

func approvalMessage(lang, title string) string {
	message, ok := approvalMessages[text.BaseLanguage(lang)]
	if !ok {
		message = approvalMessages["en"]
	}
	return fmt.Sprintf(message, title)
}

// opensLinks reports whether the call's client can show the person a
// link: it declares URL mode elicitation. Only a client on protocol
// 2026-07-28 states its capabilities on a call, which is the only one a
// stateless server can ask: an older one's are never seen.
func opensLinks(req *mcp.CallToolRequest) bool {
	caps := req.ClientCapabilities()
	return caps != nil && caps.Elicitation != nil &&
		caps.Elicitation.URL != nil
}

// proposed answers a run Django only proposed.
func proposed(
	req *mcp.CallToolRequest, lang string, a django.StaffAction,
	res *django.StaffActionRun,
) (*mcp.CallToolResult, ActionOut, error) {
	if res.Change == "" || res.AdminURL == "" {
		return nil, ActionOut{}, &mcptool.ToolError{
			Code: mcptool.CodeOutcomeUnknown,
			Hint: "the store kept the change as a proposal but did not " +
				"say where to approve it; ask the person to look in the " +
				"store admin's list of AI changes; do not call this again"}
	}
	if !opensLinks(req) {
		return nil, ActionOut{Action: res.Action, State: res.State,
			Change: res.Change, ExpiresAt: res.ExpiresAt,
			AdminURL: res.AdminURL}, nil
	}
	return &mcp.CallToolResult{
		InputRequests: mcp.InputRequestMap{
			approvalRequest: &mcp.ElicitParams{
				Mode:    "url",
				Message: approvalMessage(lang, a.Title),
				// The plain admin page: the person signs in as usual.
				URL: res.AdminURL,
			},
		},
		RequestState: res.Change,
	}, ActionOut{}, nil
}

// resumeProposal answers the call that comes back after the person was
// asked to open a proposal's page: it reads the proposal named by the
// request state and never runs the action. A change that is not applied
// is a tool error, never reported as done.
func (h *handlers) resumeProposal(
	ctx context.Context, req *mcp.CallToolRequest, t *tenant.Tenant,
	lang string, staff *Staff, a django.StaffAction,
) (*mcp.CallToolResult, ActionOut, error) {
	id := req.Params.RequestState
	if uuid.Validate(id) != nil {
		return nil, ActionOut{}, &mcptool.ToolError{Code: mcptool.CodeInvalid,
			Hint: "the requestState is not one this tool gave; nothing was " +
				"run. Call it again without one only if the person wants " +
				"the change proposed anew"}
	}
	p, err := h.deps.Django.StaffProposal(ctx, t.Domain, lang,
		staff.Bearer, id)
	if err != nil {
		return nil, ActionOut{}, h.unreadProposal(ctx, err, id)
	}
	if p.Action != a.Name {
		return nil, ActionOut{}, &mcptool.ToolError{Code: mcptool.CodeInvalid,
			Hint: "the requestState belongs to another action's proposal; " +
				"nothing was run"}
	}
	switch p.State {
	case django.ActionStateApplied:
		return nil, ActionOut{Action: p.Action, State: p.State,
			Change: p.Change}, nil
	case django.ActionStateProposed:
		if !acceptedApproval(req) {
			// The link was declined, or the request cancelled, which a
			// client also does when it cannot show it: the person may
			// never have seen it, so it goes back as to a client that
			// opens none.
			return nil, ActionOut{Action: p.Action, State: p.State,
				Change: p.Change, ExpiresAt: p.ExpiresAt,
				AdminURL: p.AdminURL}, nil
		}
		return nil, ActionOut{}, awaitingApproval(p)
	case django.ActionStateDeclined:
		return nil, ActionOut{}, &mcptool.ToolError{
			Code: mcptool.CodeProposalDeclined,
			Hint: "the person declined this change in the store's admin; " +
				"nothing changed. Do not propose it again unless they ask"}
	case django.ActionStateExpired:
		return nil, ActionOut{}, &mcptool.ToolError{
			Code: mcptool.CodeProposalExpired,
			Hint: "nobody decided this change in time; nothing changed. " +
				"Propose it again only if the person still wants it"}
	}
	return nil, ActionOut{}, &mcptool.ToolError{Code: mcptool.CodeUnavailable,
		Hint: fmt.Sprintf("the store answered the state %q, which this "+
			"server does not handle; tell the person to check the change "+
			"in the store's admin", p.State)}
}

// acceptedApproval reports whether the client says the person opened the
// link: that is all accepting a URL request says.
func acceptedApproval(req *mcp.CallToolRequest) bool {
	r, ok := req.Params.InputResponses[approvalRequest].(*mcp.ElicitResult)
	return ok && r.Action == "accept"
}

// awaitingApproval answers a person who opened the link while the proposal
// still waits. The link is not asked for again: a client would show the
// same request twice with no explanation.
func awaitingApproval(p *django.StaffProposal) error {
	return &mcptool.ToolError{Code: mcptool.CodeAwaitingApproval,
		Hint: fmt.Sprintf("nothing has changed: they opened the link but "+
			"have not approved it yet. The change waits for the person at "+
			"%s until %s. Do not call this again for it; call %s with "+
			"change %s to see how it ended", p.AdminURL, p.ExpiresAt,
			proposalStatusTool, p.Change)}
}

// unreadProposal answers a proposal that could not be read on the way
// back: the client may never have been told its id, so the hint names it
// and says not to run the action again, which would propose it twice.
func (h *handlers) unreadProposal(
	ctx context.Context, err error, id string,
) error {
	failed := h.proposalErr(ctx, err)
	te, ok := errors.AsType[*mcptool.ToolError](failed)
	if !ok {
		return failed
	}
	named := *te
	named.Hint += fmt.Sprintf(". The change is proposal %s: read it with "+
		"%s, and do not call this again for it", id, proposalStatusTool)
	return &named
}

// proposalErr is upstreamErr for a proposal's read: Django's 404 with its
// code is a proposal this person's app did not make.
func (h *handlers) proposalErr(ctx context.Context, err error) error {
	if apiErr, ok := errors.AsType[*django.APIError](err); ok &&
		apiErr.Code == django.CodeUnknownProposal {
		return &mcptool.ToolError{Code: apiErr.Code, Detail: apiErr.Detail,
			Hint: "this connection has no such proposal in this store"}
	}
	return h.upstreamErr(ctx, err, "the store has no such proposal")
}

// ProposalIn names a proposal.
type ProposalIn struct {
	Change string `json:"change" jsonschema:"the proposed change's id, as its proposal answered it"`
}

// ProposalOut is how a proposed change stands.
type ProposalOut struct {
	Action    string `json:"action"`
	State     string `json:"state" jsonschema:"proposed (waiting for the person), applied, declined or expired"`
	Change    string `json:"change"`
	ExpiresAt string `json:"expiresAt" jsonschema:"after this a waiting change can no longer be approved"`
	AdminURL  string `json:"adminUrl" jsonschema:"where the person approves or declines it, after signing in to the store's admin"`
}

// proposalStatus reads how a proposal of this connection stands. It needs
// no scope of its own: Django answers only the person and the app that
// made it.
func (h *handlers) proposalStatus(
	ctx context.Context, _ *mcp.CallToolRequest, in ProposalIn,
) (*mcp.CallToolResult, ProposalOut, error) {
	t, lang, staff, err := h.call(ctx, "")
	if err != nil {
		return nil, ProposalOut{}, err
	}
	if uuid.Validate(in.Change) != nil {
		return nil, ProposalOut{}, &mcptool.ToolError{Code: mcptool.CodeInvalid,
			Hint: "change is the id a proposal answered, a UUID"}
	}
	p, err := h.deps.Django.StaffProposal(ctx, t.Domain, lang,
		staff.Bearer, in.Change)
	if err != nil {
		return nil, ProposalOut{}, h.proposalErr(ctx, err)
	}
	return nil, ProposalOut{Action: p.Action, State: p.State,
		Change: p.Change, ExpiresAt: p.ExpiresAt, AdminURL: p.AdminURL}, nil
}
