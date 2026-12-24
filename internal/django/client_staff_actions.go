package django

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
)

// The store's actions (/api/v1/agent/staff/actions, Django's
// agent.actions): every write beside the page builder's drafts and every
// registry read an AI app may run on /mcp/admin, declared once in Django,
// which checks the scope, the role's permissions and the input on every
// call.

// Error codes of the action routes (src/agent/actions/views.py). A role
// without the action's permissions is DRF's own permission_denied.
const (
	CodeUnknownAction    = "unknown_action"
	CodeScopeNotGranted  = "scope_not_granted"
	CodePermissionDenied = "permission_denied"
	// CodeTooManyProposals: the AI app already has as many proposals
	// waiting for its person in this store as it may.
	CodeTooManyProposals = "too_many_proposals"
	CodeUnknownProposal  = "unknown_proposal"
)

// The tiers of an action (AgentActionTierEnum): A changes nothing a
// customer sees (a draft), B changes what customers see, C reaches people
// outside the store. B and C are confirmed by a person (django#987).
const (
	ActionTierA = "a"
	ActionTierB = "b"
	ActionTierC = "c"
)

// The states of a change (AgentChangeStateEnum). A run of a tier A action
// is applied at once; a tier B or C one is proposed, and stays so until a
// person approves (applied) or declines it, or it expires.
const (
	ActionStateApplied  = "applied"
	ActionStateProposed = "proposed"
	ActionStateDeclined = "declined"
	ActionStateExpired  = "expired"
)

// StaffAction is one action the connected AI app may run now: its MCP
// tool name, title and description in the request's language, tier, the
// consent scope it needs, the MCP hints only Django knows (whether it
// changes or removes what exists, whether calling it again changes
// nothing more, whether it only reads and runs on the read route) and
// the JSON Schema (2020-12) of its arguments.
type StaffAction struct {
	Name            string                     `json:"name"`
	Title           string                     `json:"title"`
	Description     string                     `json:"description"`
	Tier            string                     `json:"tier"`
	Scope           string                     `json:"scope"`
	DestructiveHint bool                       `json:"destructiveHint"`
	IdempotentHint  bool                       `json:"idempotentHint"`
	ReadOnlyHint    bool                       `json:"readOnlyHint"`
	InputSchema     map[string]json.RawMessage `json:"inputSchema"`
}

// UnmarshalJSON refuses an action without any of the three hints: Django
// declares all three on every action, and a hint read as false where it
// was never sent would misstate what the action does or which route it
// runs on.
func (a *StaffAction) UnmarshalJSON(b []byte) error {
	type plain StaffAction
	var raw struct {
		plain
		DestructiveHint *bool `json:"destructiveHint"`
		IdempotentHint  *bool `json:"idempotentHint"`
		ReadOnlyHint    *bool `json:"readOnlyHint"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	for _, h := range []struct {
		name string
		val  *bool
	}{
		{"destructiveHint", raw.DestructiveHint},
		{"idempotentHint", raw.IdempotentHint},
		{"readOnlyHint", raw.ReadOnlyHint},
	} {
		if h.val == nil {
			return fmt.Errorf("django: action %q lacks %s", raw.Name, h.name)
		}
	}
	*a = StaffAction(raw.plain)
	a.DestructiveHint, a.IdempotentHint, a.ReadOnlyHint =
		*raw.DestructiveHint, *raw.IdempotentHint, *raw.ReadOnlyHint
	return nil
}

// StaffActionCatalogue is the store's catalogue filtered to what the token
// and the person's role may use. Version is over the whole catalogue, the
// same value as StaffProfile.ActionsVersion.
type StaffActionCatalogue struct {
	Version string        `json:"version"`
	Actions []StaffAction `json:"actions"`
}

// StaffActionArgs are an action's arguments, sent as the tool call gave
// them.
type StaffActionArgs map[string]json.RawMessage

// StaffActionRun is a run's answer, one of two by State: applied (200)
// names the record of the change (Change) and the action's own output
// (Result); proposed (202) has changed nothing yet, Change is the
// proposal's id, and a person decides it on AdminURL before ExpiresAt.
type StaffActionRun struct {
	Action    string                     `json:"action"`
	Tier      string                     `json:"tier"`
	State     string                     `json:"state"`
	Change    string                     `json:"change"`
	Result    map[string]json.RawMessage `json:"result"`
	ExpiresAt string                     `json:"expiresAt"`
	AdminURL  string                     `json:"adminUrl"`
}

// StaffProposal is how a proposed change stands. Django answers it only
// to the person and the AI app that proposed it.
type StaffProposal struct {
	Action    string `json:"action"`
	State     string `json:"state"`
	Change    string `json:"change"`
	ExpiresAt string `json:"expiresAt"`
	AdminURL  string `json:"adminUrl"`
}

// StaffActionRead is a read action's answer: no change record and no
// state, only the action's name and what it found (Result).
type StaffActionRead struct {
	Action string                     `json:"action"`
	Result map[string]json.RawMessage `json:"result"`
}

// StaffActions reads the actions token may run.
func (c *Client) StaffActions(
	ctx context.Context, host, lang, token string,
) (*StaffActionCatalogue, error) {
	var out StaffActionCatalogue
	err := c.get(ctx, request{
		path:     "/agent/staff/actions",
		host:     host,
		language: lang,
		headers:  bearerHeaders(token),
		out:      &out,
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// RunStaffAction runs the action name with args, the tool call's
// arguments, once: a write is never sent again by the transport.
func (c *Client) RunStaffAction(
	ctx context.Context, host, lang, token, name string,
	args StaffActionArgs,
) (*StaffActionRun, error) {
	if args == nil {
		args = StaffActionArgs{}
	}
	var out StaffActionRun
	err := c.send(ctx, http.MethodPost, request{
		path:     "/agent/staff/actions/{name}",
		rawPath:  "/agent/staff/actions/" + url.PathEscape(name),
		host:     host,
		language: lang,
		headers:  bearerHeaders(token),
		body:     args,
		out:      &out,
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// StaffProposal reads how the proposal id, a UUID, stands.
func (c *Client) StaffProposal(
	ctx context.Context, host, lang, token, id string,
) (*StaffProposal, error) {
	var out StaffProposal
	err := c.get(ctx, request{
		path:     "/agent/staff/proposals/{id}",
		rawPath:  "/agent/staff/proposals/" + url.PathEscape(id),
		host:     host,
		language: lang,
		headers:  bearerHeaders(token),
		out:      &out,
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// ReadStaffAction runs the read-only action name with args on Django's
// read route. Sent once through c.send, as the client's other read-only
// POSTs are (LookupOrder, Quote, BuilderPublishCheck): the transport
// retries only GETs, and a failed read is reported as unavailable so the
// caller may retry.
func (c *Client) ReadStaffAction(
	ctx context.Context, host, lang, token, name string,
	args StaffActionArgs,
) (*StaffActionRead, error) {
	if args == nil {
		args = StaffActionArgs{}
	}
	var out StaffActionRead
	err := c.send(ctx, http.MethodPost, request{
		path:     "/agent/staff/actions/{name}/read",
		rawPath:  "/agent/staff/actions/" + url.PathEscape(name) + "/read",
		host:     host,
		language: lang,
		headers:  bearerHeaders(token),
		body:     args,
		out:      &out,
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// issuerMetadata is the part of an RFC 8414 authorization server metadata
// document the gateway reads.
type issuerMetadata struct {
	ScopesSupported []string `json:"scopes_supported"`
}

// StaffIssuerScopes reads the scopes the platform's staff issuer, served
// on connectHost, lets a client ask for (its RFC 8414 metadata's
// scopes_supported: Django's STAFF_CLIENT_SCOPES). The document is at the
// host's root, outside the API, and is read in the cluster.
func (c *Client) StaffIssuerScopes(
	ctx context.Context, connectHost string,
) ([]string, error) {
	var out issuerMetadata
	err := c.get(ctx, request{
		path:   "/.well-known/oauth-authorization-server",
		host:   connectHost,
		atRoot: true,
		out:    &out,
	})
	if err != nil {
		return nil, err
	}
	return out.ScopesSupported, nil
}
