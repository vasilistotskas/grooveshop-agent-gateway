package adminmcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/mcptool"
)

const (
	proposalID   = "019b1c2e-7a4f-7c3d-9e21-5b8a0d4f6c13"
	proposalURL  = "https://api.acme.test/admin/agent/agentchange/" + proposalID + "/change/"
	proposalTool = "update_published_post"
)

// publishDjango lists one tier B action, answers its run 202 with a
// proposal and reads that proposal in state.
func publishDjango(t *testing.T, state string) *actionsDjango {
	t.Helper()
	f := alertLevelDjango(t)
	cat, err := json.Marshal(map[string]any{"version": "v4",
		"actions": []any{map[string]any{"name": proposalTool,
			"title": "Change a published post", "description": "Changes a post.",
			"tier": django.ActionTierB, "scope": actionScope,
			"destructiveHint": true, "idempotentHint": true,
			"readOnlyHint": false,
			"inputSchema":  map[string]any{"type": "object"}}}})
	require.NoError(t, err)
	f.catalogue = cat
	f.runStatus = http.StatusAccepted
	f.runBody = recordedFixture(t, "staff_action_proposed.json")
	f.proposalBody = proposalIn(t, state)
	return f
}

// proposalIn is the recorded proposal in state.
func proposalIn(t *testing.T, state string) []byte {
	t.Helper()
	var p map[string]any
	require.NoError(t, json.Unmarshal(
		recordedFixture(t, "staff_proposal.json"), &p))
	p["state"] = state
	b, err := json.Marshal(p)
	require.NoError(t, err)
	return b
}

// person answers every elicitation with answer and records each request.
type person struct {
	answer string

	mu    sync.Mutex
	asked []*mcp.ElicitParams
}

func (p *person) elicit(
	_ context.Context, req *mcp.ElicitRequest,
) (*mcp.ElicitResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.asked = append(p.asked, req.Params)
	return &mcp.ElicitResult{Action: p.answer}, nil
}

func (p *person) requests() []*mcp.ElicitParams {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]*mcp.ElicitParams(nil), p.asked...)
}

// connectWith connects to /mcp/admin served by f as a client with opts,
// on the protocol version given ("" for the latest).
func connectWith(
	t *testing.T, f *actionsDjango, opts *mcp.ClientOptions, version string,
) *mcp.ClientSession {
	t.Helper()
	srv := httptest.NewServer(stack(f.serve(t), acme()))
	t.Cleanup(srv.Close)
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, opts).
		Connect(t.Context(), &mcp.StreamableClientTransport{
			Endpoint:   srv.URL + Path,
			HTTPClient: &http.Client{Transport: bearer{goodToken}},
		}, &mcp.ClientSessionOptions{ProtocolVersion: version})
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() })
	return session
}

// linkClient is a client that opens links, its person answering answer.
func linkClient(
	t *testing.T, f *actionsDjango, answer string,
) (*mcp.ClientSession, *person) {
	t.Helper()
	p := &person{answer: answer}
	return connectWith(t, f, &mcp.ClientOptions{
		ElicitationHandler: p.elicit,
		Capabilities: &mcp.ClientCapabilities{
			Elicitation: &mcp.ElicitationCapabilities{
				URL: &mcp.URLElicitationCapabilities{},
			},
		},
	}, ""), p
}

func callPublish(
	t *testing.T, session *mcp.ClientSession,
) *mcp.CallToolResult {
	t.Helper()
	res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name: proposalTool, Arguments: map[string]any{"post": 7}})
	require.NoError(t, err)
	return res
}

func structured[T any](t *testing.T, res *mcp.CallToolResult) T {
	t.Helper()
	require.False(t, res.IsError, "%v", res.Content)
	raw, err := json.Marshal(res.StructuredContent)
	require.NoError(t, err)
	var out T
	require.NoError(t, json.Unmarshal(raw, &out))
	return out
}

// A tier B or C action is listed with Django's hints, open-world for C
// alone, and says that its change waits for a person.
func TestAnActionThatWaitsForAPersonIsListed(t *testing.T) {
	for _, tc := range []struct {
		tier      string
		openWorld bool
	}{{django.ActionTierB, false}, {django.ActionTierC, true}} {
		t.Run(tc.tier, func(t *testing.T) {
			f := publishDjango(t, django.ActionStateProposed)
			var cat map[string]any
			require.NoError(t, json.Unmarshal(f.catalogue, &cat))
			cat["actions"].([]any)[0].(map[string]any)["tier"] = tc.tier
			b, err := json.Marshal(cat)
			require.NoError(t, err)
			f.catalogue = b

			tool := toolNamed(t, adminSession(t, f.serve(t)), proposalTool)

			require.NotNil(t, tool)
			assert.Equal(t, "Changes a post."+actionProposalNote,
				tool.Description)
			assert.False(t, tool.Annotations.ReadOnlyHint)
			assert.Equal(t, new(true), tool.Annotations.DestructiveHint)
			assert.True(t, tool.Annotations.IdempotentHint)
			assert.Equal(t, new(tc.openWorld), tool.Annotations.OpenWorldHint)
		})
	}
}

// A client that opens links is asked, once, to open the proposal's admin
// page; the call that comes back reads the proposal and never runs the
// action again. Only an applied change is reported as done. A link
// declined or a request cancelled gives the proposal and the link back, as
// an ordinary result: the person may never have seen it.
func TestAProposalIsApprovedOnTheAdminPage(t *testing.T) {
	waiting := &ActionOut{Action: proposalTool, State: "proposed",
		Change: proposalID, ExpiresAt: "2026-12-24T11:00:00+02:00",
		AdminURL: proposalURL}
	applied := &ActionOut{Action: proposalTool, State: "applied",
		Change: proposalID}
	for _, tc := range []struct {
		name, answer, state, code, hint string
		out                             *ActionOut
	}{
		{name: "approved", answer: "accept", state: "applied", out: applied},
		{name: "approved without opening the link", answer: "cancel",
			state: "applied", out: applied},
		{name: "opened and still waiting", answer: "accept",
			state: "proposed", code: mcptool.CodeAwaitingApproval,
			hint: "opened the link but have not approved"},
		{name: "link declined", answer: "decline", state: "proposed",
			out: waiting},
		{name: "request cancelled", answer: "cancel", state: "proposed",
			out: waiting},
		{name: "declined in the admin", answer: "accept", state: "declined",
			code: mcptool.CodeProposalDeclined, hint: "nothing changed"},
		{name: "expired", answer: "accept", state: "expired",
			code: mcptool.CodeProposalExpired, hint: "nothing changed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := publishDjango(t, tc.state)
			session, p := linkClient(t, f, tc.answer)

			res := callPublish(t, session)

			if tc.out != nil {
				assert.Equal(t, *tc.out, structured[ActionOut](t, res))
			} else {
				require.True(t, res.IsError)
				e := toolError(t, res)
				assert.Equal(t, tc.code, e.Code)
				assert.Contains(t, e.Hint, tc.hint)
			}
			asked := p.requests()
			require.Len(t, asked, 1, "the same link is never asked twice")
			assert.Equal(t, "url", asked[0].Mode)
			assert.Equal(t, proposalURL, asked[0].URL)
			assert.Contains(t, asked[0].Message, "Change a published post")
			assert.Len(t, runsOf(f), 1, "proposed once")
			assert.Equal(t, []string{proposalsPath + proposalID}, f.read())
		})
	}
}

// Still waiting, the model is told where the change waits and how to ask
// after it.
func TestAWaitingProposalNamesWhereItWaits(t *testing.T) {
	f := publishDjango(t, "proposed")
	session, _ := linkClient(t, f, "accept")

	e := toolError(t, callPublish(t, session))

	assert.Contains(t, e.Hint, proposalURL)
	assert.Contains(t, e.Hint, "2026-12-24T11:00:00+02:00")
	assert.Contains(t, e.Hint, "proposal_status with change "+proposalID)
}

// A client that cannot open a link (no elicitation, forms only, or an
// older protocol, whose capabilities a stateless server never sees) gets
// the proposal and the link as an ordinary result.
func TestAClientThatCannotOpenLinksGetsTheProposal(t *testing.T) {
	forms := &person{answer: "accept"}
	links := &person{answer: "accept"}
	for _, tc := range []struct {
		name, version string
		opts          *mcp.ClientOptions
	}{
		{name: "no elicitation", opts: nil},
		{name: "forms only",
			opts: &mcp.ClientOptions{ElicitationHandler: forms.elicit}},
		{name: "older protocol", version: "2025-11-25",
			opts: &mcp.ClientOptions{
				ElicitationHandler: links.elicit,
				Capabilities: &mcp.ClientCapabilities{
					Elicitation: &mcp.ElicitationCapabilities{
						URL: &mcp.URLElicitationCapabilities{},
					},
				},
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := publishDjango(t, "proposed")

			res := callPublish(t, connectWith(t, f, tc.opts, tc.version))

			assert.Equal(t, ActionOut{Action: proposalTool,
				State: "proposed", Change: proposalID,
				ExpiresAt: "2026-12-24T11:00:00+02:00",
				AdminURL:  proposalURL}, structured[ActionOut](t, res))
			assert.Len(t, runsOf(f), 1)
			assert.Empty(t, f.read())
		})
	}
	assert.Empty(t, forms.requests())
	assert.Empty(t, links.requests())
}

// A proposal Django names no page for cannot be shown to anyone.
func TestAProposalWithoutAPageIsNotReportedAsDone(t *testing.T) {
	f := publishDjango(t, "proposed")
	f.runBody = []byte(`{"action":"update_published_post","tier":"b",` +
		`"state":"proposed","change":"` + proposalID + `"}`)
	session, p := linkClient(t, f, "accept")

	res := callPublish(t, session)

	require.True(t, res.IsError)
	assert.Equal(t, mcptool.CodeOutcomeUnknown, toolError(t, res).Code)
	assert.Empty(t, p.requests())
}

// Too many waiting proposals: the person decides them first.
func TestTooManyWaitingProposalsSaysWhatToDo(t *testing.T) {
	f := publishDjango(t, "proposed")
	f.runStatus = http.StatusConflict
	f.runBody = recordedFixture(t, "staff_action_too_many_proposals.json")

	res := callPublish(t, adminSession(t, f.serve(t)))

	require.True(t, res.IsError)
	e := toolError(t, res)
	assert.Equal(t, django.CodeTooManyProposals, e.Code)
	assert.Contains(t, e.Hint, "approve or decline them")
	assert.NotContains(t, e.Hint, "read the current state")
}

// A proposal that cannot be read on the way back is named, so the model
// asks after it instead of proposing the change again.
func TestAProposalThatCannotBeReadIsNamed(t *testing.T) {
	f := publishDjango(t, "proposed")
	f.proposalStatus = http.StatusBadGateway
	session, _ := linkClient(t, f, "accept")

	res := callPublish(t, session)

	require.True(t, res.IsError)
	e := toolError(t, res)
	assert.Equal(t, mcptool.CodeUnavailable, e.Code)
	assert.Contains(t, e.Hint, "proposal "+proposalID)
	assert.Contains(t, e.Hint, "do not call this again")
	assert.Len(t, runsOf(f), 1)
}

// A request state this tool did not give, or one naming another action's
// proposal, runs nothing.
func TestAForeignRequestStateRunsNothing(t *testing.T) {
	for _, tc := range []struct {
		name, state, action string
		reads               int
	}{
		{name: "not an id", state: "../actions", action: proposalTool},
		{name: "another action's", state: proposalID,
			action: "delete_post", reads: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := publishDjango(t, "applied")
			var p map[string]any
			require.NoError(t, json.Unmarshal(f.proposalBody, &p))
			p["action"] = tc.action
			b, err := json.Marshal(p)
			require.NoError(t, err)
			f.proposalBody = b
			session := adminSession(t, f.serve(t))

			res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
				Name: proposalTool, Arguments: map[string]any{"post": 7},
				RequestState: tc.state})

			require.NoError(t, err)
			require.True(t, res.IsError)
			assert.Equal(t, mcptool.CodeInvalid, toolError(t, res).Code)
			assert.Empty(t, runsOf(f))
			assert.Len(t, f.read(), tc.reads)
		})
	}
}

// proposal_status answers how a proposal stands, and says so when the
// connection has none of that id.
func TestProposalStatusReadsAProposal(t *testing.T) {
	f := publishDjango(t, "declined")
	session := adminSession(t, f.serve(t))
	call := func(change string) *mcp.CallToolResult {
		res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
			Name:      "proposal_status",
			Arguments: map[string]any{"change": change}})
		require.NoError(t, err)
		return res
	}

	assert.Equal(t, ProposalOut{Action: proposalTool, State: "declined",
		Change: proposalID, ExpiresAt: "2026-12-24T11:00:00+02:00",
		AdminURL: proposalURL},
		structured[ProposalOut](t, call(proposalID)))
	assert.Equal(t, []string{proposalsPath + proposalID}, f.read())

	res := call("7")
	require.True(t, res.IsError)
	assert.Equal(t, mcptool.CodeInvalid, toolError(t, res).Code)
	assert.Len(t, f.read(), 1, "nothing asked for what is no id")

	f.proposalStatus = http.StatusNotFound
	f.proposalBody = recordedFixture(t, "staff_proposal_unknown.json")
	res = call(proposalID)
	require.True(t, res.IsError)
	e := toolError(t, res)
	assert.Equal(t, django.CodeUnknownProposal, e.Code)
	assert.Contains(t, e.Hint, "no such proposal")
}

// The person reads the request in the store's language.
func TestTheApprovalRequestIsInTheStoresLanguage(t *testing.T) {
	assert.Equal(t, "Έγκρινε την αλλαγή «Τίτλος» στη διαχείριση του "+
		"καταστήματος. Δεν αλλάζει τίποτα πριν την εγκρίνεις.",
		approvalMessage("el_GR", "Τίτλος"))
	assert.Equal(t, "Approve the change “Title” in your store's admin. "+
		"Nothing changes until you approve it.",
		approvalMessage("de", "Title"))
}
