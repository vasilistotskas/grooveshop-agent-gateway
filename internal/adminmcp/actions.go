package adminmcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	googlejsonschema "github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/sync/singleflight"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/httpmw"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/identity"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/mcptool"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/tenant"
)

// The store's actions (django#986, gateway#287): every write beside the
// page builder's drafts and every registry read is declared once in
// Django, which lists the ones a token may run (GET /agent/staff/actions)
// and runs writes at POST /agent/staff/actions/<name> and reads at POST
// /agent/staff/actions/<name>/read, checking the scope, the role and the
// input itself. /mcp/admin offers each listed action as a tool, so a new
// action needs no gateway release.
//
// A tier A action applies at once (a draft: nothing a customer sees
// changes). A tier B or C one is only proposed, for a person to approve
// (proposals.go).

const (
	actionSetTTL        = 5 * time.Minute
	maxCachedActionSets = 512
)

// actionResultNote is said by every tier A write tool: its result is the
// store's record, which can hold text anyone wrote.
var actionResultNote = mcptool.UntrustedNote("The action's result " +
	"(what it made or changed, as the store recorded it)")

// actionReadResultNote is said by every read action tool: its result is
// the store's data, which can hold text anyone wrote.
var actionReadResultNote = mcptool.UntrustedNote("The action's result " +
	"(what it found in the store)")

// actionTool is one catalogue action, its arguments' schema resolved.
type actionTool struct {
	action django.StaffAction
	schema *googlejsonschema.Schema
}

// actionSet is the actions one token may run. key is what it is cached
// under; id names its content, which the server cache keys on: the
// catalogue's version and the names listed. Sets of two keys may share an
// id, and so a server: a tool finds its request's set on the context.
type actionSet struct {
	key   string
	id    string
	tools []actionTool
}

type cachedActionSet struct {
	set     *actionSet
	expires time.Time
}

// actionCache holds the action sets: one per store, language, catalogue
// version, role and the scopes the token both holds and may use, which
// together decide what Django lists. A set lives actionSetTTL, since a
// store feature an action needs is not in the key: one switched on or
// off shows within it. Concurrent fetches of one key share one request.
//
// drops counts the sets dropped: a fetch that started before a drop
// keeps its answer out of the cache, which may hold what was just found
// stale. It is one counter, never one per key, so it never grows; a drop
// is rare (an action Django no longer has), and a fetch it overlaps is
// only not kept.
type actionCache struct {
	log     *slog.Logger
	mu      sync.Mutex
	entries map[string]cachedActionSet
	drops   uint64
	flight  singleflight.Group
}

func newActionCache(log *slog.Logger) *actionCache {
	return &actionCache{
		log:     log,
		entries: map[string]cachedActionSet{},
	}
}

// actionSetKey is the cache key of what staff may run in t, in lang.
func actionSetKey(t *tenant.Tenant, lang string, p *django.StaffProfile) string {
	open := make([]string, 0, len(p.Scopes))
	for _, s := range p.Scopes {
		if s.Granted && s.Allowed {
			open = append(open, s.Scope)
		}
	}
	slices.Sort(open)
	return strings.Join([]string{t.SchemaName, lang, p.ActionsVersion,
		p.Role, strings.Join(open, " ")}, "\x00")
}

func (c *actionCache) get(
	ctx context.Context, dj *django.Client, t *tenant.Tenant, staff *Staff,
) (*actionSet, error) {
	lang := django.Language(ctx, t.TenantConfig)
	key := actionSetKey(t, lang, staff.Profile)
	c.mu.Lock()
	if e, ok := c.entries[key]; ok && time.Now().Before(e.expires) {
		c.mu.Unlock()
		return e.set, nil
	}
	startDrops := c.drops
	c.mu.Unlock()
	v, err, _ := c.flight.Do(fmt.Sprintf("%s\x00%d", key, startDrops),
		func() (any, error) {
			// Shared by every caller waiting on it, so one caller giving
			// up must not fail the others; the shutdown cut ends it.
			fetchCtx, stop := httpmw.UntilShutdown(context.WithoutCancel(ctx))
			defer stop()
			cat, err := dj.StaffActions(fetchCtx, t.Domain, lang,
				staff.Bearer)
			if err != nil {
				return nil, err
			}
			set := c.parse(ctx, key, cat)
			c.mu.Lock()
			defer c.mu.Unlock()
			if c.drops == startDrops {
				if len(c.entries) >= maxCachedActionSets {
					c.entries = map[string]cachedActionSet{}
				}
				c.entries[key] = cachedActionSet{set: set,
					expires: time.Now().Add(actionSetTTL)}
			}
			return set, nil
		})
	if err != nil {
		return nil, err
	}
	return v.(*actionSet), nil
}

// drop forgets the set under key: Django no longer has one of its
// actions.
func (c *actionCache) drop(key string) {
	c.mu.Lock()
	delete(c.entries, key)
	c.drops++
	c.mu.Unlock()
}

// parse keeps the entries this server can offer, logging each it leaves
// out: a tier it does not know, a name one of its own tools has, or
// arguments whose schema does not resolve.
func (c *actionCache) parse(
	ctx context.Context, key string, cat *django.StaffActionCatalogue,
) *actionSet {
	set := &actionSet{key: key}
	names := []string{cat.Version}
	own := ownToolNames()
	for _, a := range cat.Actions {
		reason := ""
		var schema *googlejsonschema.Schema
		switch {
		case a.Tier != django.ActionTierA && a.Tier != django.ActionTierB &&
			a.Tier != django.ActionTierC:
			reason = "a tier this server does not know"
		case own[a.Name]:
			reason = "one of this server's own tools has its name"
		default:
			var err error
			if schema, err = argumentsSchema(a.InputSchema); err != nil {
				reason = err.Error()
			}
		}
		if reason != "" {
			c.log.WarnContext(ctx, "store action not offered",
				slog.String(mcptool.KeyServer, mcptool.ServerAdmin),
				slog.String("action", a.Name),
				slog.String("tier", a.Tier),
				slog.String("reason", reason))
			continue
		}
		set.tools = append(set.tools, actionTool{action: a, schema: schema})
		names = append(names, a.Name)
	}
	set.id = strings.Join(names, " ")
	return set
}

// argumentsSchema is an action's input schema, resolved as the SDK
// resolves a tool's: one that does not resolve would fail the tool's
// registration. MCP requires a tool's arguments to be an object.
func argumentsSchema(
	raw map[string]json.RawMessage,
) (*googlejsonschema.Schema, error) {
	doc, err := json.Marshal(raw)
	if err != nil {
		return nil, fmt.Errorf("its input schema: %w", err)
	}
	var s googlejsonschema.Schema
	if err := json.Unmarshal(doc, &s); err != nil {
		return nil, fmt.Errorf("its input schema: %w", err)
	}
	if s.Type != "object" {
		return nil, errors.New("its input schema is not an object")
	}
	if _, err := s.Resolve(&googlejsonschema.ResolveOptions{
		ValidateDefaults: true,
	}); err != nil {
		return nil, fmt.Errorf("its input schema: %w", err)
	}
	return &s, nil
}

// ownToolNames are the names of the tools /mcp/admin serves itself.
var ownToolNames = sync.OnceValue(func() map[string]bool {
	names := map[string]bool{}
	addTools(nil, mcptool.Recorder{}, &handlers{surface: adminSurface{}},
		func(name string) bool {
			names[name] = true
			return false
		})
	return names
})

type actionSetKeyCtx struct{}

func actionSetFrom(ctx context.Context) *actionSet {
	set, _ := ctx.Value(actionSetKeyCtx{}).(*actionSet)
	return set
}

// withActions reads the actions the staff credential may run before the
// MCP handler picks the request's server, which lists them as tools. A
// request with no credential on it has none.
func withActions(
	cache *actionCache, dj *django.Client, log *slog.Logger,
	next http.Handler,
) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t, tOK := tenant.FromContext(r.Context())
		staff, sOK := staffFrom(r.Context())
		if r.Method != http.MethodPost || !tOK || !sOK {
			next.ServeHTTP(w, r)
			return
		}
		set, err := cache.get(r.Context(), dj, t, staff)
		if err != nil {
			refuseActions(w, r, log, t, err)
			return
		}
		next.ServeHTTP(w, r.WithContext(
			context.WithValue(r.Context(), actionSetKeyCtx{}, set)))
	})
}

// refuseActions answers a request whose actions could not be read as
// RequireStaff answers a token it could not verify.
func refuseActions(
	w http.ResponseWriter, r *http.Request, log *slog.Logger,
	t *tenant.Tenant, err error,
) {
	metadata := ResourceMetadataURL(t)
	switch {
	case errors.Is(err, django.ErrUnauthorized):
		identity.Refuse(w, r, log, mcptool.ServerAdmin, metadata,
			identity.ErrInvalidToken)
		return
	case errors.Is(err, django.ErrNotFound), errors.Is(err, django.ErrThrottled):
		identity.Refuse(w, r, log, mcptool.ServerAdmin, metadata, err)
		return
	case !errors.Is(err, context.Canceled):
		log.ErrorContext(r.Context(), "store actions unavailable",
			slog.String(mcptool.KeyServer, mcptool.ServerAdmin),
			slog.String("error", err.Error()))
	}
	httpmw.WriteJSONError(w, http.StatusServiceUnavailable,
		"store temporarily unavailable")
}

// ActionOut is a write run's answer: the record of the change, and either
// the action's own output (an applied change), as JSON text marked
// untrusted because it is the store's data, which can hold text a customer
// or anyone else wrote, or where and until when someone on the store's
// team approves it (a proposed one).
type ActionOut struct {
	Action    string             `json:"action"`
	State     string             `json:"state" jsonschema:"applied, or proposed: nothing has changed until someone on the store's team approves it"`
	Change    string             `json:"change" jsonschema:"the store's record of this change, the proposal's id while it is proposed"`
	Result    *mcptool.Untrusted `json:"result,omitempty" jsonschema:"what the action made or changed, as JSON text"`
	ExpiresAt string             `json:"expiresAt,omitempty" jsonschema:"after this a proposed change can no longer be approved"`
	AdminURL  string             `json:"adminUrl,omitempty" jsonschema:"where someone on the store's team approves or declines a proposed change, after signing in to the store's admin"`
	Note      string             `json:"note,omitempty" jsonschema:"what to do about a proposed change"`
}

// ActionReadOut is a read action's answer: no change record and no
// state, only the action's name and what it found, as JSON text marked
// untrusted: it is the store's data, which can hold text anyone wrote.
type ActionReadOut struct {
	Action string             `json:"action"`
	Result *mcptool.Untrusted `json:"result" jsonschema:"what the action found, as JSON text"`
}

// addActionTools registers each action in set as a tool, routing reads
// to Django's read endpoint and writes to the run endpoint.
func addActionTools(
	srv *mcp.Server, rec mcptool.Recorder, h *handlers,
	cache *actionCache, set *actionSet,
) {
	for _, tool := range set.tools {
		a := tool.action
		if a.ReadOnlyHint {
			mcptool.Add(srv, rec, &mcp.Tool{
				Name:        a.Name,
				Annotations: actionAnnotations(a),
				Description: a.Description + actionReadResultNote,
				InputSchema: tool.schema,
			}, h.readAction(cache, a))
			continue
		}
		note := actionResultNote
		if a.Tier != django.ActionTierA {
			note = actionProposalNote
		}
		mcptool.Add(srv, rec, &mcp.Tool{
			Name:        a.Name,
			Annotations: actionAnnotations(a),
			Description: a.Description + note,
			InputSchema: tool.schema,
		}, h.runAction(cache, a))
	}
}

// actionAnnotations are an action's MCP hints: a read sets ReadOnlyHint
// and omits DestructiveHint (meaningful only when ReadOnlyHint is false;
// IdempotentHint is a plain bool in the SDK without omitempty and cannot
// be omitted, so Django's hint is kept); a write passes Django's
// destructive hint as it is, and its idempotent hint only in tier A: each
// call of another tier adds a proposal. Open-world follows the tier (C
// reaches people outside the store).
func actionAnnotations(a django.StaffAction) *mcp.ToolAnnotations {
	if a.ReadOnlyHint {
		return &mcp.ToolAnnotations{
			Title:          a.Title,
			ReadOnlyHint:   true,
			IdempotentHint: a.IdempotentHint,
			OpenWorldHint:  new(a.Tier == django.ActionTierC),
		}
	}
	return &mcp.ToolAnnotations{
		Title:           a.Title,
		DestructiveHint: new(a.DestructiveHint),
		IdempotentHint:  a.IdempotentHint && a.Tier == django.ActionTierA,
		OpenWorldHint:   new(a.Tier == django.ActionTierC),
	}
}

// readAction runs a read-only action through Django's read route with
// the tool call's arguments as they came: Django validates them, and its
// refusals are passed on.
func (h *handlers) readAction(
	cache *actionCache, a django.StaffAction,
) mcp.ToolHandlerFor[django.StaffActionArgs, ActionReadOut] {
	return func(
		ctx context.Context, _ *mcp.CallToolRequest, in django.StaffActionArgs,
	) (*mcp.CallToolResult, ActionReadOut, error) {
		t, lang, staff, err := h.call(ctx, a.Scope)
		if err != nil {
			return nil, ActionReadOut{}, err
		}
		res, err := h.deps.Django.ReadStaffAction(ctx, t.Domain, lang,
			staff.Bearer, a.Name, in)
		if err != nil {
			return nil, ActionReadOut{}, h.actionErr(ctx, cache, a, err)
		}
		if res.Result == nil {
			res.Result = map[string]json.RawMessage{}
		}
		result, err := json.Marshal(res.Result)
		if err != nil {
			return nil, ActionReadOut{}, &mcptool.ToolError{
				Code:       mcptool.CodeUnavailable,
				RetryAfter: mcptool.UnavailableRetryAfter,
				Hint: "the store's answer could not be read; retry once, " +
					"then try again later"}
		}
		return nil, ActionReadOut{Action: res.Action,
			Result: mcptool.MarkUntrusted(resultSource, string(result))}, nil
	}
}

// runAction runs a through Django with the tool call's arguments as they
// came: Django validates them, and its refusals are passed on. Django's
// answer, not the listed tier, says whether the change was applied or
// only proposed. A call that carries a request state or input responses
// comes back from an approval request and runs nothing (resumeProposal):
// this server never asks for input without a state.
func (h *handlers) runAction(
	cache *actionCache, a django.StaffAction,
) mcp.ToolHandlerFor[django.StaffActionArgs, ActionOut] {
	return func(
		ctx context.Context, req *mcp.CallToolRequest,
		in django.StaffActionArgs,
	) (*mcp.CallToolResult, ActionOut, error) {
		t, lang, staff, err := h.call(ctx, a.Scope)
		if err != nil {
			return nil, ActionOut{}, err
		}
		if req.Params.RequestState != "" || len(req.Params.InputResponses) > 0 {
			return h.resumeProposal(ctx, req, t, lang, staff, a, in)
		}
		res, err := h.deps.Django.RunStaffAction(ctx, t.Domain, lang,
			staff.Bearer, a.Name, in)
		if err != nil {
			return nil, ActionOut{}, h.actionErr(ctx, cache, a, err)
		}
		switch res.State {
		case django.ActionStateApplied:
		case django.ActionStateProposed:
			return h.proposed(req, t, lang, staff, a, in, res)
		default:
			return nil, ActionOut{}, &mcptool.ToolError{
				Code: mcptool.CodeUnavailable,
				Hint: fmt.Sprintf("the store answered %q, which this "+
					"server does not handle; tell the person to check the "+
					"change in the store's admin", res.State),
			}
		}
		if res.Result == nil {
			res.Result = map[string]json.RawMessage{}
		}
		result, err := json.Marshal(res.Result)
		if err != nil {
			return nil, ActionOut{}, &mcptool.ToolError{
				Code: mcptool.CodeUnavailable,
				Hint: fmt.Sprintf("the store made this change (record %s) "+
					"but its result could not be read; do not call it "+
					"again", res.Change)}
		}
		return nil, ActionOut{Action: res.Action, State: res.State,
			Change: res.Change,
			Result: mcptool.MarkUntrusted(resultSource, string(result))}, nil
	}
}

// resultSource names the store as the source of an action's result.
const resultSource = "store"

// outcomeUnknown answers a run whose answer was lost: Django commits a
// change before it writes the answer, so the change may have been made.
var outcomeUnknown = &mcptool.ToolError{Code: mcptool.CodeOutcomeUnknown,
	Hint: "the store's answer was lost, so this change may or may not " +
		"have been made; check the store (read what the action changes, " +
		"or ask the person to look in the store's admin) before calling " +
		"it again"}

// proposalUnknown answers a lost answer to an action that is only
// proposed: reading what it changes cannot show a waiting proposal.
var proposalUnknown = &mcptool.ToolError{Code: mcptool.CodeOutcomeUnknown,
	Hint: "the store's answer was lost, so this change may or may not be " +
		"waiting as a proposal; reading what it changes will not show " +
		"that. Ask the person to look in " + aiChangesList + " before " +
		"this is called again"}

// actionErr is upstreamErr for an action: Django's own code for a
// refusal the agent may explain (a scope not granted, a role without the
// permission, an action gone, arguments refused, a conflict), with its
// detail and what to do next. Only a 4xx is a refusal: for a write, any
// other failure after the run was sent (no answer, a 5xx, an answer that
// could not be read) leaves its outcome unknown, never "retry"; for a
// read, nothing changed, so it falls through to upstreamErr's ordinary
// unavailable error.
func (h *handlers) actionErr(
	ctx context.Context, cache *actionCache, a django.StaffAction, err error,
) error {
	apiErr, ok := errors.AsType[*django.APIError](err)
	if !ok || apiErr.Status >= http.StatusInternalServerError {
		switch {
		case a.ReadOnlyHint:
			return h.upstreamErr(ctx, err, actionNotFound)
		case a.Tier != django.ActionTierA:
			return proposalUnknown
		}
		return outcomeUnknown
	}
	if apiErr.Code == "" {
		return h.upstreamErr(ctx, err, actionNotFound)
	}
	refusal := func(hint string) error {
		return &mcptool.ToolError{Code: apiErr.Code, Detail: apiErr.Detail,
			Hint: hint}
	}
	switch {
	case errors.Is(err, django.ErrNotFound) &&
		apiErr.Code == django.CodeUnknownAction:
		// The set this request was served from: one server may serve
		// several sets that list the same actions.
		if set := actionSetFrom(ctx); set != nil {
			cache.drop(set.key)
		}
		return refusal("the store no longer has this action; list the " +
			"tools again")
	case errors.Is(err, django.ErrForbidden):
		switch apiErr.Code {
		case django.CodeScopeNotGranted:
			return refusal("this connection was not given this; to use " +
				"it, disconnect and connect the store again, and approve " +
				"it on the consent page")
		case django.CodePermissionDenied:
			return refusal("the person's role in the store does not " +
				"allow this; tell them, and that the store's owner " +
				"decides roles")
		}
	case errors.Is(err, django.ErrValidation):
		problems := fieldProblems(apiErr.FieldErrors())
		if len(problems) == 0 {
			return refusal("correct the arguments from the detail and " +
				"try again")
		}
		// The store's messages are in the problems, marked untrusted;
		// its detail repeats them unmarked, so it is left out.
		return &mcptool.ToolError{Code: apiErr.Code,
			Detail:   "the store refused some of the arguments",
			Problems: problems,
			Hint:     "correct the arguments from the problems and try again"}
	case apiErr.Code == django.CodeTooManyProposals:
		return refusal("too many changes this app asked for are waiting; " +
			"nothing was proposed. Ask the person to have them approved or " +
			"declined in " + aiChangesList + ", then call this again")
	case errors.Is(err, django.ErrConflict):
		return refusal("the store reported a conflict; read the current " +
			"state, then try again")
	}
	return h.upstreamErr(ctx, err, actionNotFound)
}

const actionNotFound = "the store has switched off what this needs, or " +
	"what it names does not exist"

// fieldProblems are a validation error's fields as problems, each at its
// path; the message is the store's and can quote what was sent, so it is
// marked untrusted.
func fieldProblems(fields []django.FieldError) []mcptool.Problem {
	problems := make([]mcptool.Problem, 0, len(fields))
	for _, f := range fields {
		problems = append(problems, mcptool.Problem{Path: f.Path,
			Code: f.Code, Detail: mcptool.MarkUntrusted("store", f.Message)})
	}
	return problems
}
