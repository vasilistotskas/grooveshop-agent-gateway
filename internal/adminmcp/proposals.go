package adminmcp

import (
	"bytes"
	"context"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/mcptool"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/tenant"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/text"
)

// A tier B or C action changes nothing when it is called: Django records
// a proposal (django#987) that someone on the store's team approves or
// declines in their own signed-in admin, never through this server, which
// has no route to do it and only shows the way there and reports how it
// ended.
//
// A client that can open links (elicitation.url, protocol 2026-07-28) is
// asked to open the proposal's admin page; its next call reads the
// proposal and never runs the action again. The request state it echoes
// is authenticated and bound to the store, the person, the action and the
// arguments of the call that proposed it, and lasts as long as the
// proposal (MCP 2026-07-28, basic/patterns/mrtr, server requirements),
// so a state replayed or mixed up with another call's reports nothing.
// Every other client gets the proposal and the link as the call's result.

const (
	proposalStatusTool = "proposal_status"
	// approvalRequest is the id of the one input request.
	approvalRequest = "approval"
	// aiChangesList is where the store's admin lists every change an AI
	// app made or proposed.
	aiChangesList = "the AI Changes list in the store admin (Settings, " +
		"AI Changes; «Αλλαγές AI» in Greek)"
	// proposedNote goes with a proposal answered as an ordinary result.
	proposedNote = "Nothing has changed yet: give the person the link in " +
		"adminUrl, where someone on the store's team approves or declines it."
	// stateOutlivesProposal is how long past its proposal's expiry a
	// request state is still read, so that a change approved in time, or one
	// that lapsed, is answered by the store when the call comes back late.
	stateOutlivesProposal = 24 * time.Hour
	// stateKeyLabel separates the request state's key from the secret's
	// other uses.
	stateKeyLabel = "grooveshop-agent-gateway admin-mcp request-state v1"
)

// actionProposalNote is said by every action tool whose change waits for a
// person.
const actionProposalNote = " It does not change the store by itself: " +
	"the store keeps it as a proposal that someone on the store's team " +
	"approves or declines in the store's admin, and it expires if nobody " +
	"does. Never call it a second time for the same change: " +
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

// stateSigner makes and reads request states: "<change>.<expiry>.<mac>",
// the expiry in Unix seconds.
type stateSigner struct{ key []byte }

// newStateSigner derives the state's key from secret, which every pod
// shares, so the call that comes back may reach any of them. No secret is
// a wiring mistake that would leave states unauthenticated.
func newStateSigner(secret []byte) stateSigner {
	if len(secret) == 0 {
		panic("adminmcp: no secret for the request state")
	}
	key, err := hkdf.Key(sha256.New, secret, nil, stateKeyLabel, sha256.Size)
	if err != nil { // only a length past HKDF's limit fails
		panic("adminmcp: request state key: " + err.Error())
	}
	return stateSigner{key: key}
}

// binding is what a state holds for: the call that proposed the change.
type binding struct{ store, person, action, arguments string }

func bindingOf(
	t *tenant.Tenant, staff *Staff, a django.StaffAction,
	args django.StaffActionArgs,
) (binding, error) {
	digest, err := argumentsDigest(args)
	if err != nil {
		return binding{}, err
	}
	return binding{store: t.SchemaName, person: staff.Profile.Email,
		action: a.Name, arguments: digest}, nil
}

// argumentsDigest names arguments whatever the order of their members.
func argumentsDigest(args django.StaffActionArgs) (string, error) {
	decoded := make(map[string]any, len(args))
	for name, raw := range args {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		var value any
		if err := dec.Decode(&value); err != nil {
			return "", fmt.Errorf("adminmcp: argument %q: %w", name, err)
		}
		decoded[name] = value
	}
	// encoding/json writes a map's keys in order, at every depth.
	canonical, err := json.Marshal(decoded)
	if err != nil {
		return "", fmt.Errorf("adminmcp: arguments: %w", err)
	}
	sum := sha256.Sum256(canonical)
	return base64.RawURLEncoding.EncodeToString(sum[:]), nil
}

func (s stateSigner) mac(change, expiry string, b binding) string {
	// A JSON array of strings separates the parts unambiguously, and
	// strings always marshal.
	message, _ := json.Marshal([]string{change, expiry, b.store, b.person,
		b.action, b.arguments})
	h := hmac.New(sha256.New, s.key)
	_, _ = h.Write(message)
	return base64.RawURLEncoding.EncodeToString(h.Sum(nil))
}

func (s stateSigner) seal(change string, until time.Time, b binding) string {
	expiry := strconv.FormatInt(until.Unix(), 10)
	return change + "." + expiry + "." + s.mac(change, expiry, b)
}

// open answers the change a state names, when this server made the state
// for b, and whether its time has passed.
func (s stateSigner) open(
	state string, b binding, now time.Time,
) (change string, expired, ok bool) {
	parts := strings.Split(state, ".")
	if len(parts) != 3 || uuid.Validate(parts[0]) != nil ||
		!hmac.Equal([]byte(parts[2]), []byte(s.mac(parts[0], parts[1], b))) {
		return "", false, false
	}
	expiry, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return "", false, false
	}
	return parts[0], !now.Before(time.Unix(expiry, 0)), true
}

// proposedOut is a proposal answered as an ordinary result.
func proposedOut(
	action, state, change, expiresAt, adminURL string,
) ActionOut {
	return ActionOut{Action: action, State: state, Change: change,
		ExpiresAt: expiresAt, AdminURL: adminURL, Note: proposedNote}
}

// proposed answers a run Django only proposed.
func (h *handlers) proposed(
	req *mcp.CallToolRequest, t *tenant.Tenant, lang string, staff *Staff,
	a django.StaffAction, args django.StaffActionArgs,
	res *django.StaffActionRun,
) (*mcp.CallToolResult, ActionOut, error) {
	until, err := time.Parse(time.RFC3339, res.ExpiresAt)
	if res.Change == "" || res.AdminURL == "" || err != nil {
		return nil, ActionOut{}, &mcptool.ToolError{
			Code: mcptool.CodeOutcomeUnknown,
			Hint: "the store kept the change as a proposal but did not " +
				"say where or until when to approve it; ask the person to " +
				"look in " + aiChangesList + "; do not call this again"}
	}
	if !opensLinks(req) {
		return nil, proposedOut(res.Action, res.State, res.Change,
			res.ExpiresAt, res.AdminURL), nil
	}
	b, err := bindingOf(t, staff, a, args)
	if err != nil {
		return nil, ActionOut{}, err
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
		RequestState: h.state.seal(res.Change,
			until.Add(stateOutlivesProposal), b),
	}, ActionOut{}, nil
}

// resumeProposal answers the call that comes back after the person was
// asked to open a proposal's page: it reads the proposal the request state
// names and never runs the action. A change that is not applied is never
// reported as done.
func (h *handlers) resumeProposal(
	ctx context.Context, req *mcp.CallToolRequest, t *tenant.Tenant,
	lang string, staff *Staff, a django.StaffAction,
	args django.StaffActionArgs,
) (*mcp.CallToolResult, ActionOut, error) {
	b, err := bindingOf(t, staff, a, args)
	if err != nil {
		return nil, ActionOut{}, err
	}
	id, expired, ok := h.state.open(req.Params.RequestState, b, time.Now())
	if !ok {
		return nil, ActionOut{}, &mcptool.ToolError{Code: mcptool.CodeInvalid,
			Hint: "the requestState is missing, is no longer valid or was " +
				"not given for this call and these arguments; nothing was " +
				"run. Look in " + aiChangesList + " before asking for the " +
				"change again"}
	}
	if expired {
		return nil, ActionOut{}, &mcptool.ToolError{Code: mcptool.CodeInvalid,
			Hint: fmt.Sprintf("this approval request is too old to answer; "+
				"nothing was run. Read how proposal %s ended with %s", id,
				proposalStatusTool)}
	}
	p, err := h.deps.Django.StaffProposal(ctx, t.Domain, lang,
		staff.Bearer, id)
	if err != nil {
		return nil, ActionOut{}, h.unreadProposal(ctx, err, id)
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
			return nil, proposedOut(p.Action, p.State, p.Change,
				p.ExpiresAt, p.AdminURL), nil
		}
		return nil, ActionOut{}, awaitingApproval(p)
	case django.ActionStateDeclined:
		return nil, ActionOut{}, &mcptool.ToolError{
			Code: mcptool.CodeProposalDeclined,
			Hint: "someone on the store's team declined this change in the " +
				"admin; nothing changed. Do not propose it again unless the " +
				"person asks"}
	case django.ActionStateExpired:
		return nil, ActionOut{}, &mcptool.ToolError{
			Code: mcptool.CodeProposalExpired,
			Hint: "nobody decided this change in time; nothing changed. " +
				"Propose it again only if the person still wants it"}
	}
	return nil, ActionOut{}, &mcptool.ToolError{Code: mcptool.CodeUnavailable,
		Hint: fmt.Sprintf("the store answered the state %q, which this "+
			"server does not handle; tell the person to check the change "+
			"in %s", p.State, aiChangesList)}
}

// acceptedApproval reports whether the client says the person opened the
// link: that is all accepting a URL request says.
func acceptedApproval(req *mcp.CallToolRequest) bool {
	r, ok := req.Params.InputResponses[approvalRequest].(*mcp.ElicitResult)
	return ok && r.Action == "accept"
}

// awaitingApproval answers a call whose link was opened while the proposal
// still waits. The link is not asked for again: a client would show the
// same request twice with no explanation.
func awaitingApproval(p *django.StaffProposal) error {
	return &mcptool.ToolError{Code: mcptool.CodeAwaitingApproval,
		Hint: fmt.Sprintf("nothing has changed: the link was opened but "+
			"the change is not approved yet. It waits at %s until %s. Do not call this again for it; call %s with "+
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
	if te.Code == django.CodeUnknownProposal {
		// An app that connected again is another app to the store, so
		// proposal_status would not find it either.
		named.Hint += fmt.Sprintf(". Ask the person to look for it in %s "+
			"before this is called again", aiChangesList)
		return &named
	}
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
			Hint: "this connection has no such proposal in this store; " +
				"every AI change is in " + aiChangesList}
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
	State     string `json:"state" jsonschema:"proposed (waiting for a decision), applied, declined or expired"`
	Change    string `json:"change"`
	ExpiresAt string `json:"expiresAt" jsonschema:"after this a waiting change can no longer be approved"`
	AdminURL  string `json:"adminUrl" jsonschema:"where someone on the store's team approves or declines it, after signing in to the store's admin"`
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
