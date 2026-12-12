package django

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
)

// The store's actions (/api/v1/agent/staff/actions, Django's
// agent.actions): every write an AI app may make on /mcp/admin beside the
// page builder's drafts, declared once in Django, which checks the scope,
// the role's permissions and the input on every run.

// Error codes of the action routes (src/agent/actions/views.py). A role
// without the action's permissions is DRF's own permission_denied.
const (
	CodeUnknownAction    = "unknown_action"
	CodeScopeNotGranted  = "scope_not_granted"
	CodePermissionDenied = "permission_denied"
)

// The tiers of an action (AgentActionTierEnum): A changes nothing a
// customer sees (a draft), B changes what customers see, C reaches people
// outside the store. B and C are confirmed by a person (django#987).
const (
	ActionTierA = "a"
	ActionTierB = "b"
	ActionTierC = "c"
)

// ActionStateApplied is a run that changed the store
// (AgentChangeStateEnum).
const ActionStateApplied = "applied"

// StaffAction is one action the connected AI app may run now: its MCP
// tool name, title and description in the request's language, tier, the
// consent scope it needs, the MCP hints only Django knows (whether it
// changes or removes what exists, whether calling it again changes
// nothing more) and the JSON Schema (2020-12) of its arguments.
type StaffAction struct {
	Name            string                     `json:"name"`
	Title           string                     `json:"title"`
	Description     string                     `json:"description"`
	Tier            string                     `json:"tier"`
	Scope           string                     `json:"scope"`
	DestructiveHint bool                       `json:"destructiveHint"`
	IdempotentHint  bool                       `json:"idempotentHint"`
	InputSchema     map[string]json.RawMessage `json:"inputSchema"`
}

// UnmarshalJSON refuses an action without either hint: Django declares
// both on every action, and a hint read as false where it was never sent
// would tell a client an action destroys nothing.
func (a *StaffAction) UnmarshalJSON(b []byte) error {
	type plain StaffAction
	var raw struct {
		plain
		DestructiveHint *bool `json:"destructiveHint"`
		IdempotentHint  *bool `json:"idempotentHint"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	for name, hint := range map[string]*bool{
		"destructiveHint": raw.DestructiveHint,
		"idempotentHint":  raw.IdempotentHint,
	} {
		if hint == nil {
			return fmt.Errorf("django: action %q lacks %s", raw.Name, name)
		}
	}
	*a = StaffAction(raw.plain)
	a.DestructiveHint, a.IdempotentHint = *raw.DestructiveHint,
		*raw.IdempotentHint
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

// StaffActionResult is a run's answer: the record of the change (Change)
// and the action's own output (Result).
type StaffActionResult struct {
	Action string                     `json:"action"`
	Tier   string                     `json:"tier"`
	State  string                     `json:"state"`
	Change string                     `json:"change"`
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
) (*StaffActionResult, error) {
	if args == nil {
		args = StaffActionArgs{}
	}
	var out StaffActionResult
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
