package adminmcp

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/mcptool"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/obs"
)

// testScopes are the scopes the tests' Django lists on /agent/staff/me.
var testScopes = []string{
	ScopeOrders, ScopeSales, ScopeProfit, ScopeCatalog,
	ScopeCustomers, ScopeReviews, ScopeMessages,
	ScopeBuilderRead, ScopeBuilderWrite,
}

// actionScope is a write scope no gateway tool needs, as a new area's
// is: its actions come from Django's catalogue alone. readActionScope is
// a registry read scope.
const (
	actionScope     = "admin:test:write"
	readActionScope = "admin:blog:read"
)

// resourceScopes are the scopes /mcp/admin names: the gateway's own and
// scopes none of its own tools need.
var resourceScopes = append(append([]string{}, testScopes...),
	actionScope, readActionScope)

// issuerScopes are what the tests' staff issuer publishes: resourceScopes
// and offline_access, which a resource never names.
var issuerScopes = append(append([]string{}, resourceScopes...),
	"offline_access")

const (
	testConnectHost    = "connect.platform.test"
	issuerMetadataPath = "/.well-known/oauth-authorization-server"
	actionsPath        = "/api/v1/agent/staff/actions"
	proposalsPath      = "/api/v1/agent/staff/proposals/"
	emptyCatalogue     = `{"version":"v0","actions":[]}`
)

// serveIssuerMetadata answers the staff issuer's RFC 8414 metadata.
func serveIssuerMetadata(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"issuer":           "https://" + testConnectHost,
		"scopes_supported": issuerScopes,
	})
}

// serveEmptyCatalogue answers the action catalogue with no action, as a
// store without any does; it reports whether the request was for it.
func serveEmptyCatalogue(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodGet || r.URL.Path != actionsPath {
		return false
	}
	_, _ = w.Write([]byte(emptyCatalogue))
	return true
}

// recordedFixture is a response recorded from Django
// (testdata/fixtures/django).
func recordedFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("../../testdata/fixtures/django/" + name)
	require.NoError(t, err)
	return b
}

// scopelessToken is a second person's token, granted the same scopes as
// goodToken but actionScope.
const scopelessToken = "scopeless-staff-token"

// actionsDjango verifies goodToken as an owner whose token holds the
// scopes in granted, and scopelessToken as one whose token holds them
// but actionScope. It lists catalogue to a token that holds actionScope
// and an empty one to any other, as Django filters it (staleListing: to
// every token, as a list read before a change would), and answers a run
// with runStatus and runBody, or runAnswer when set. It records each run
// and counts the catalogue reads.
type actionsDjango struct {
	granted []string
	// barred: the role no longer opens actionScope, though the catalogue
	// still lists its action (a role changed since it was read).
	barred       bool
	staleListing bool
	catalogue    []byte
	version      string
	runStatus    int
	runBody      []byte
	runAnswer    func(http.ResponseWriter)
	// timeout is the client's; 5 s when zero.
	timeout time.Duration
	// catalogueGate, when set, holds every catalogue read until closed.
	catalogueGate chan struct{}

	// proposalStatus and proposalBody answer every proposal read; 200
	// when proposalStatus is zero. proposalReads records the paths.
	proposalStatus int
	proposalBody   []byte

	mu             sync.Mutex
	runs           []string
	runPaths       []string
	proposalReads  []string
	catalogueReads atomic.Int32
}

// read is a copy of the proposal paths Django was asked for.
func (f *actionsDjango) read() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.proposalReads)
}

// sent is a copy of the runs Django received and their paths, read
// under the lock the handler writes them with.
func (f *actionsDjango) sent() (bodies, paths []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.runs), slices.Clone(f.runPaths)
}

// grantedTo is what the token holds; nil for a token Django refuses.
func (f *actionsDjango) grantedTo(auth string) []string {
	switch auth {
	case "Bearer " + goodToken:
		return f.granted
	case "Bearer " + scopelessToken:
		return slices.DeleteFunc(slices.Clone(f.granted),
			func(s string) bool { return s == actionScope })
	}
	return nil
}

func (f *actionsDjango) serve(t *testing.T) *django.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			granted := f.grantedTo(r.Header.Get("Authorization"))
			if granted == nil {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.URL.Path == "/api/v1/agent/staff/me":
				scopes := []map[string]any{}
				for _, s := range resourceScopes {
					scopes = append(scopes, map[string]any{
						"scope": s, "description": s,
						"allowed": !f.barred || s != actionScope,
						"granted": slices.Contains(granted, s),
					})
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"email": "owner@acme.test", "role": "owner",
					"roleDisplay": "Owner", "storeName": "Acme",
					"storeDomain": "shop.acme.test", "scopes": scopes,
					"actionsVersion": f.version,
				})
			case r.Method == http.MethodGet && r.URL.Path == actionsPath:
				f.catalogueReads.Add(1)
				if f.catalogueGate != nil {
					<-f.catalogueGate
				}
				if !f.staleListing && !slices.Contains(granted, actionScope) {
					_, _ = w.Write([]byte(emptyCatalogue))
					return
				}
				_, _ = w.Write(f.catalogue)
			case r.Method == http.MethodGet &&
				strings.HasPrefix(r.URL.Path, proposalsPath):
				f.mu.Lock()
				f.proposalReads = append(f.proposalReads, r.URL.Path)
				f.mu.Unlock()
				if f.proposalStatus != 0 {
					w.WriteHeader(f.proposalStatus)
				}
				_, _ = w.Write(f.proposalBody)
			case r.Method == http.MethodPost &&
				strings.HasPrefix(r.URL.Path, actionsPath+"/"):
				var body json.RawMessage
				_ = json.NewDecoder(r.Body).Decode(&body)
				f.mu.Lock()
				f.runs = append(f.runs, string(body))
				f.runPaths = append(f.runPaths, r.URL.Path)
				f.mu.Unlock()
				if f.runAnswer != nil {
					f.runAnswer(w)
					return
				}
				w.WriteHeader(f.runStatus)
				_, _ = w.Write(f.runBody)
			default:
				t.Errorf("unexpected call %s %s", r.Method, r.URL.Path)
				w.WriteHeader(http.StatusNotFound)
			}
		}))
	t.Cleanup(srv.Close)
	timeout := f.timeout
	if timeout == 0 {
		timeout = 5 * time.Second
	}
	return django.New(srv.URL+"/api/v1", "api.acme.test", "secret",
		timeout, quietLog(), obs.NewMetrics())
}

// runsOf is the bodies of the runs f received.
func runsOf(f *actionsDjango) []string {
	runs, _ := f.sent()
	return runs
}

// connectTo connects to h with token.
func connectTo(
	t *testing.T, h http.Handler, token string,
) *mcp.ClientSession {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).
		Connect(t.Context(), &mcp.StreamableClientTransport{
			Endpoint:   srv.URL + Path,
			HTTPClient: &http.Client{Transport: bearer{token}},
		}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() })
	return session
}

// adminSession connects to /mcp/admin served by dj, as routes.go mounts
// it.
func adminSession(t *testing.T, dj *django.Client) *mcp.ClientSession {
	t.Helper()
	return connect(t, stack(dj, acme()))
}

func toolNamed(
	t *testing.T, session *mcp.ClientSession, name string,
) *mcp.Tool {
	t.Helper()
	listed, err := session.ListTools(t.Context(), nil)
	require.NoError(t, err)
	for _, tool := range listed.Tools {
		if tool.Name == name {
			return tool
		}
	}
	return nil
}

func alertLevelDjango(t *testing.T) *actionsDjango {
	t.Helper()
	return &actionsDjango{
		granted:   []string{ScopeCatalog, actionScope, readActionScope},
		catalogue: recordedFixture(t, "staff_actions.json"),
		version:   "73e657ef04d70b4f",
		runStatus: http.StatusOK,
		runBody:   recordedFixture(t, "staff_action_applied.json"),
	}
}

func listPostsDjango(t *testing.T) *actionsDjango {
	t.Helper()
	f := alertLevelDjango(t)
	f.runBody = recordedFixture(t, "staff_action_read.json")
	return f
}

// Each action of the catalogue is a tool: its name, Django's title and
// description, its arguments' JSON Schema as Django wrote it, and the
// hints Django declares for it (the recorded action changes what exists,
// and again changes nothing more); a tier A action reaches no one outside.
func TestTheStoresActionsAreListedAsTools(t *testing.T) {
	f := alertLevelDjango(t)
	session := adminSession(t, f.serve(t))

	tool := toolNamed(t, session, "set_alert_level")
	require.NotNil(t, tool)
	assert.Equal(t, "Set a product's low-stock alert level", tool.Title)
	assert.True(t, strings.HasPrefix(tool.Description,
		"Sets the stock level at which the team is alerted."))
	require.NotNil(t, tool.Annotations)
	assert.Equal(t, tool.Title, tool.Annotations.Title)
	assert.False(t, tool.Annotations.ReadOnlyHint)
	assert.Equal(t, new(true), tool.Annotations.DestructiveHint)
	assert.True(t, tool.Annotations.IdempotentHint)
	assert.Equal(t, new(false), tool.Annotations.OpenWorldHint)

	var listed, recorded struct {
		InputSchema map[string]any `json:"inputSchema"`
	}
	raw, err := json.Marshal(tool)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &listed))
	var cat struct {
		Actions []struct {
			InputSchema map[string]any `json:"inputSchema"`
		} `json:"actions"`
	}
	require.NoError(t, json.Unmarshal(f.catalogue, &cat))
	recorded.InputSchema = cat.Actions[0].InputSchema
	assert.Equal(t, recorded.InputSchema["properties"],
		listed.InputSchema["properties"])
	assert.Equal(t, recorded.InputSchema["required"],
		listed.InputSchema["required"])
	assert.Equal(t, recorded.InputSchema["$defs"], listed.InputSchema["$defs"])

	// The server's own tools are still there.
	assert.NotNil(t, toolNamed(t, session, "whoami"))
}

// The hints are Django's, as declared, and open-world follows the tier:
// an action that only adds says so, one that changes says so. A
// catalogue whose action lacks a hint is not read at all: a hint read as
// false where none was sent would say the action destroys nothing.
func TestAnActionsHintsAreDjangos(t *testing.T) {
	entry := func(
		name string, destructive, idempotent, readOnly bool,
	) map[string]any {
		return map[string]any{"name": name, "title": name,
			"description": name, "tier": django.ActionTierA,
			"scope": actionScope, "destructiveHint": destructive,
			"idempotentHint": idempotent, "readOnlyHint": readOnly,
			"inputSchema": map[string]any{"type": "object"}}
	}
	cat, err := json.Marshal(map[string]any{"version": "v3",
		"actions": []any{
			entry("tag_product", false, false, false),
			entry("rename_tag", true, true, false),
			entry("find_tags", false, true, true),
		}})
	require.NoError(t, err)
	f := alertLevelDjango(t)
	f.catalogue = cat
	session := adminSession(t, f.serve(t))

	adds := toolNamed(t, session, "tag_product")
	require.NotNil(t, adds)
	assert.False(t, adds.Annotations.ReadOnlyHint)
	assert.Equal(t, new(false), adds.Annotations.DestructiveHint)
	assert.False(t, adds.Annotations.IdempotentHint)
	assert.Equal(t, new(false), adds.Annotations.OpenWorldHint)
	changes := toolNamed(t, session, "rename_tag")
	require.NotNil(t, changes)
	assert.False(t, changes.Annotations.ReadOnlyHint)
	assert.Equal(t, new(true), changes.Annotations.DestructiveHint)
	assert.True(t, changes.Annotations.IdempotentHint)
	reads := toolNamed(t, session, "find_tags")
	require.NotNil(t, reads)
	assert.True(t, reads.Annotations.ReadOnlyHint)
	assert.Nil(t, reads.Annotations.DestructiveHint,
		"destructiveHint is omitted for a read-only tool")
	assert.True(t, reads.Annotations.IdempotentHint)
	assert.Equal(t, new(false), reads.Annotations.OpenWorldHint)

	for _, missing := range []string{"destructiveHint", "readOnlyHint"} {
		unstated := entry("unstated", false, false, false)
		delete(unstated, missing)
		cat, err = json.Marshal(map[string]any{"version": "v4",
			"actions": []any{unstated}})
		require.NoError(t, err)
		g := alertLevelDjango(t)
		g.catalogue = cat
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, Path,
			strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
		req.Header.Set("Authorization", "Bearer "+goodToken)
		stack(g.serve(t), acme()).ServeHTTP(rec, req)
		assert.Equal(t, http.StatusServiceUnavailable, rec.Code, missing)
	}
}

// Two people on one pod: the set read for a token that holds the
// action's scope is never served to one that does not, whose own read
// lists nothing, and whose call to the action never reaches the store.
func TestATokenWithoutTheActionsScopeIsNeverServedAnotherTokensSet(
	t *testing.T,
) {
	f := alertLevelDjango(t)
	h := stack(f.serve(t), acme())
	owner := connectTo(t, h, goodToken)
	other := connectTo(t, h, scopelessToken)

	require.NotNil(t, toolNamed(t, owner, "set_alert_level"))
	assert.Nil(t, toolNamed(t, other, "set_alert_level"))
	assert.Equal(t, int32(2), f.catalogueReads.Load(), "one read each")
	res, err := other.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      "set_alert_level",
		Arguments: map[string]any{"product": 4, "level": 2},
	})
	if err == nil {
		assert.True(t, res.IsError)
	}
	assert.Empty(t, runsOf(f))
}

// A list read before the token lost the scope still names the action:
// the call is refused before the store is asked.
func TestAnActionsScopeNotGrantedIsRefusedFirst(t *testing.T) {
	f := alertLevelDjango(t)
	f.staleListing = true
	session := connectTo(t, stack(f.serve(t), acme()), scopelessToken)

	res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name: "set_alert_level", Arguments: map[string]any{
			"product": 4, "level": 2}})
	require.NoError(t, err)
	require.True(t, res.IsError)
	assert.Equal(t, mcptool.CodeNotGranted, toolError(t, res).Code)
	assert.Empty(t, runsOf(f))
}

// An entry this server cannot serve is left out: a tier B or C action
// is of a tier this server does not know, a name one of the server's
// own tools has would shadow it, and arguments whose schema is not an
// object are no tool's.
func TestACatalogueEntryThisServerCannotServeIsNotListed(t *testing.T) {
	entry := func(name, tier, schemaType string) map[string]any {
		return map[string]any{"name": name, "title": name,
			"description": name, "tier": tier, "scope": actionScope,
			"destructiveHint": true, "idempotentHint": false,
			"readOnlyHint": false,
			"inputSchema":  map[string]any{"type": schemaType}}
	}
	cat, err := json.Marshal(map[string]any{"version": "v2",
		"actions": []any{
			entry("publish_post", "d", "object"),
			entry("whoami", django.ActionTierA, "object"),
			entry("bad_arguments", django.ActionTierA, "array"),
			entry("tag_product", django.ActionTierA, "object"),
		}})
	require.NoError(t, err)
	f := alertLevelDjango(t)
	f.catalogue = cat
	session := adminSession(t, f.serve(t))

	listed, err := session.ListTools(t.Context(), nil)
	require.NoError(t, err)
	names := map[string]int{}
	for _, tool := range listed.Tools {
		names[tool.Name]++
	}
	assert.Equal(t, 1, names["tag_product"])
	assert.Equal(t, 1, names["whoami"], "the server's own, once")
	for _, gone := range []string{"publish_post", "bad_arguments"} {
		assert.Zero(t, names[gone], gone)
	}
	whoami := toolNamed(t, session, "whoami")
	require.NotNil(t, whoami)
	assert.Equal(t, mcptool.ReadOnly("Who is connected"), whoami.Annotations)
}

// A call sends the arguments to the action's run endpoint as the tool
// call gave them, and answers the record of the change and the action's
// output.
func TestAnActionRunsThroughDjangoWithItsArguments(t *testing.T) {
	f := alertLevelDjango(t)
	session := adminSession(t, f.serve(t))

	res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name: "set_alert_level",
		Arguments: map[string]any{"product": 4, "level": 2,
			"alertWindow": map[string]any{
				"startsAt": "2026-12-20T00:00:00Z", "reasonCode": "season"}},
	})
	require.NoError(t, err)
	require.False(t, res.IsError, "%v", res.Content)

	runs, paths := f.sent()
	require.Equal(t, []string{actionsPath + "/set_alert_level"}, paths)
	assert.JSONEq(t, `{"product":4,"level":2,"alertWindow":`+
		`{"startsAt":"2026-12-20T00:00:00Z","reasonCode":"season"}}`,
		runs[0])
	var out ActionOut
	raw, err := json.Marshal(res.StructuredContent)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &out))
	assert.Equal(t, "set_alert_level", out.Action)
	assert.Equal(t, django.ActionStateApplied, out.State)
	assert.Equal(t, "019b1c2e-7a4f-7c3d-9e21-5b8a0d4f6c12", out.Change)
	require.NotNil(t, out.Result)
	assert.True(t, out.Result.Untrusted, "the store's data, marked")
	assert.Equal(t, "store", out.Result.Source)
	assert.JSONEq(t, `{"id":4,"lowStockThreshold":2}`, out.Result.Text)
}

// Arguments that do not fit the action's schema are refused before
// Django is asked.
func TestArgumentsOutsideTheActionsSchemaNeverReachTheStore(t *testing.T) {
	f := alertLevelDjango(t)
	session := adminSession(t, f.serve(t))

	for _, args := range []map[string]any{
		{"product": 4},
		{"product": 4, "level": -1},
		{"product": 4, "level": 2,
			"alertWindow": map[string]any{"reasonCode": "season"}},
	} {
		res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
			Name: "set_alert_level", Arguments: args})
		require.NoError(t, err)
		assert.True(t, res.IsError, "%v", args)
	}
	assert.Empty(t, runsOf(f))
}

// Django's refusals reach the agent with Django's code and detail and
// what to do next; a validation error's fields are problems at their
// paths, the store's message marked untrusted.
func TestDjangosRefusalsOfARunArePassedOn(t *testing.T) {
	for _, tc := range []struct {
		name, fixture, code, hint string
		status                    int
		problems                  []string
	}{
		{name: "invalid", fixture: "staff_action_invalid.json",
			status: http.StatusBadRequest, code: "invalid",
			hint: "correct the arguments",
			problems: []string{"invalid /alertWindow/startsAt",
				"min_value /level", "required /product"}},
		{name: "scope not granted",
			fixture: "staff_action_scope_not_granted.json",
			status:  http.StatusForbidden, code: "scope_not_granted",
			hint: "connect the store again"},
		{name: "role", fixture: "staff_action_permission_denied.json",
			status: http.StatusForbidden, code: "permission_denied",
			hint: "role"},
		{name: "unknown", fixture: "staff_action_unknown.json",
			status: http.StatusNotFound, code: "unknown_action",
			hint: "list the tools again"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := alertLevelDjango(t)
			f.runStatus, f.runBody = tc.status, recordedFixture(t, tc.fixture)
			session := adminSession(t, f.serve(t))

			res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
				Name:      "set_alert_level",
				Arguments: map[string]any{"product": 4, "level": 2},
			})
			require.NoError(t, err)
			require.True(t, res.IsError)
			e := toolError(t, res)
			assert.Equal(t, tc.code, e.Code)
			assert.NotEmpty(t, e.Detail)
			assert.Contains(t, e.Hint, tc.hint)
			var problems []string
			for _, p := range e.Problems {
				problems = append(problems, p.Code+" "+p.Path)
				require.NotNil(t, p.Detail)
				assert.True(t, p.Detail.Untrusted)
			}
			assert.Equal(t, tc.problems, problems)
			if len(e.Problems) > 0 {
				// The store's messages appear only in the problems,
				// marked: nowhere else in the answer.
				outside := e
				outside.Problems = nil
				text := outside.Error()
				for _, p := range e.Problems {
					assert.NotContains(t, text, p.Detail.Text)
				}
			}
			assert.Len(t, runsOf(f), 1, "sent once, never again")
		})
	}
}

// An action Django no longer has drops the cached catalogue, so the next
// request lists the store's actions as they are now.
func TestAnActionGoneReadsTheCatalogueAgain(t *testing.T) {
	f := alertLevelDjango(t)
	f.runStatus = http.StatusNotFound
	f.runBody = recordedFixture(t, "staff_action_unknown.json")
	session := adminSession(t, f.serve(t))

	_, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name: "set_alert_level", Arguments: map[string]any{
			"product": 4, "level": 2}})
	require.NoError(t, err)
	before := f.catalogueReads.Load()
	_, err = session.ListTools(t.Context(), nil)
	require.NoError(t, err)
	assert.Equal(t, before+1, f.catalogueReads.Load())
	_, err = session.ListTools(t.Context(), nil)
	require.NoError(t, err)
	assert.Equal(t, before+1, f.catalogueReads.Load(), "cached again")
}

// One catalogue read serves every request of one store, language,
// catalogue version, role and open scope set; any of them changing is
// another set.
func TestActionSetsAreCachedPerStoreVersionRoleAndScopes(t *testing.T) {
	f := alertLevelDjango(t)
	dj := f.serve(t)
	cache := newActionCache(quietLog())
	profile := func(version, role string, scopes ...string) *Staff {
		p := &django.StaffProfile{Role: role, ActionsVersion: version}
		for _, s := range scopes {
			p.Scopes = append(p.Scopes, django.StaffScope{Scope: s,
				Granted: true, Allowed: true})
		}
		return &Staff{Bearer: goodToken, Profile: p}
	}
	get := func(s *Staff) *actionSet {
		set, err := cache.get(t.Context(), dj, acme(), s)
		require.NoError(t, err)
		return set
	}

	first := get(profile("v1", "owner", ScopeCatalog, actionScope))
	assert.Same(t, first, get(profile("v1", "owner", actionScope,
		ScopeCatalog)), "scope order does not matter")
	assert.Equal(t, int32(1), f.catalogueReads.Load())
	get(profile("v2", "owner", ScopeCatalog, actionScope))
	get(profile("v1", "admin", ScopeCatalog, actionScope))
	get(profile("v1", "owner", ScopeCatalog))
	other := acme()
	other.SchemaName = "alpha"
	_, err := cache.get(t.Context(), dj, other,
		profile("v1", "owner", ScopeCatalog, actionScope))
	require.NoError(t, err)
	assert.Equal(t, int32(5), f.catalogueReads.Load())
}

// A set dropped while it was being read is not kept: the read may have
// started before Django lost the action.
func TestASetDroppedWhileReadIsNotKept(t *testing.T) {
	f := alertLevelDjango(t)
	f.catalogueGate = make(chan struct{})
	dj := f.serve(t)
	cache := newActionCache(quietLog())
	p := &django.StaffProfile{Role: "owner", ActionsVersion: "v1",
		Scopes: []django.StaffScope{{Scope: actionScope, Granted: true,
			Allowed: true}}}
	staff := &Staff{Bearer: goodToken, Profile: p}

	done := make(chan error)
	go func() {
		_, err := cache.get(t.Context(), dj, acme(), staff)
		done <- err
	}()
	require.Eventually(t, func() bool {
		return f.catalogueReads.Load() == 1
	}, 5*time.Second, 5*time.Millisecond)
	cache.drop(actionSetKey(acme(), "el", p))
	close(f.catalogueGate)
	require.NoError(t, <-done)

	_, err := cache.get(t.Context(), dj, acme(), staff)
	require.NoError(t, err)
	assert.Equal(t, int32(2), f.catalogueReads.Load(), "read again")
}

// The key counts a scope only while the token holds it AND the role
// opens it, as Django's catalogue does: a granted scope the role does not
// open lists what no scope lists.
func TestTheActionSetKeyCountsOnlyScopesTheRoleOpens(t *testing.T) {
	profile := func(scopes ...django.StaffScope) *django.StaffProfile {
		return &django.StaffProfile{Role: "staff", ActionsVersion: "v1",
			Scopes: scopes}
	}
	open := django.StaffScope{Scope: actionScope, Granted: true,
		Allowed: true}
	closed := django.StaffScope{Scope: actionScope, Granted: true}
	notGranted := django.StaffScope{Scope: actionScope, Allowed: true}

	none := actionSetKey(acme(), "el", profile())
	assert.Equal(t, none, actionSetKey(acme(), "el", profile(closed)))
	assert.Equal(t, none, actionSetKey(acme(), "el", profile(notGranted)))
	assert.NotEqual(t, none, actionSetKey(acme(), "el", profile(open)))
	assert.NotEqual(t, actionSetKey(acme(), "el", profile(open)),
		actionSetKey(acme(), "en", profile(open)), "the language")
}

// A run whose answer was lost may have changed the store, since Django
// commits before it answers: a timeout, a dropped connection, a 5xx or a
// 200 that cannot be read is outcome_unknown, never "retry", and the run
// is sent once.
func TestARunWhoseAnswerWasLostIsOutcomeUnknown(t *testing.T) {
	for _, tc := range []struct {
		name    string
		timeout time.Duration
		answer  func(http.ResponseWriter)
	}{
		{name: "timeout", timeout: 200 * time.Millisecond,
			answer: func(http.ResponseWriter) { time.Sleep(time.Second) }},
		{name: "connection reset", answer: func(w http.ResponseWriter) {
			conn, _, err := http.NewResponseController(w).Hijack()
			if err == nil {
				_ = conn.Close()
			}
		}},
		{name: "5xx", answer: func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusBadGateway)
		}},
		{name: "a 200 that cannot be read", answer: func(w http.ResponseWriter) {
			_, _ = w.Write([]byte(`{"action":`))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := alertLevelDjango(t)
			f.timeout, f.runAnswer = tc.timeout, tc.answer
			session := adminSession(t, f.serve(t))

			res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
				Name: "set_alert_level", Arguments: map[string]any{
					"product": 4, "level": 2}})
			require.NoError(t, err)
			require.True(t, res.IsError)
			e := toolError(t, res)
			assert.Equal(t, mcptool.CodeOutcomeUnknown, e.Code)
			assert.Contains(t, e.Hint, "check the store")
			assert.NotContains(t, e.Hint, "retry")
			assert.Zero(t, e.RetryAfter)
			assert.Len(t, runsOf(f), 1, "sent once")
		})
	}
}

// The catalogue unreadable leaves the request unanswered as a token
// Django could not verify is: an outage is 503, a token Django no longer
// takes the challenge.
func TestACatalogueThatCannotBeReadIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		want   int
	}{
		{"outage", http.StatusBadGateway, http.StatusServiceUnavailable},
		{"token refused", http.StatusUnauthorized, http.StatusUnauthorized},
		{"throttled", http.StatusTooManyRequests, http.StatusTooManyRequests},
		{"access off", http.StatusNotFound, http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(
				func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					if r.URL.Path == actionsPath {
						w.WriteHeader(tc.status)
						_, _ = w.Write([]byte(`{"detail":"no"}`))
						return
					}
					_ = json.NewEncoder(w).Encode(map[string]any{
						"email": "owner@acme.test", "role": "owner",
						"roleDisplay": "Owner", "storeName": "Acme",
						"storeDomain": "shop.acme.test",
						"scopes":      []any{}, "actionsVersion": "v1"})
				}))
			t.Cleanup(srv.Close)
			dj := django.New(srv.URL+"/api/v1", "api.acme.test", "secret",
				time.Second, quietLog(), obs.NewMetrics())

			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, Path,
				strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
			req.Header.Set("Authorization", "Bearer "+goodToken)
			stack(dj, acme()).ServeHTTP(rec, req)

			assert.Equal(t, tc.want, rec.Code)
			if tc.want == http.StatusUnauthorized {
				assert.Contains(t, rec.Header().Get("WWW-Authenticate"),
					`error="invalid_token"`)
			}
		})
	}
}

// The issuer's scopes are read once and kept, less offline_access, which
// a resource never names (MCP 2026-07-28, "Refresh Tokens"); an issuer
// that cannot be read, or that publishes no other scope, leaves the
// challenge unanswered for now rather than send a client to consent to a
// list the gateway made up.
func TestTheIssuersScopesAreReadOnceAndNeverMadeUp(t *testing.T) {
	var reads atomic.Int32
	body := `{"scopes_supported":["admin:orders:read","offline_access",` +
		`"admin:blog:write"]}`
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, issuerMetadataPath, r.URL.Path,
				"read at the host's root")
			assert.Equal(t, testConnectHost, r.Header.Get("X-Forwarded-Host"))
			reads.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		}))
	t.Cleanup(srv.Close)
	dj := django.New(srv.URL+"/api/v1", "api.acme.test", "secret",
		time.Second, quietLog(), obs.NewMetrics())

	issuer := NewStaffIssuer(dj, testConnectHost)
	for range 3 {
		scopes, err := issuer.Scopes(t.Context())
		require.NoError(t, err)
		assert.Equal(t, []string{"admin:orders:read", "admin:blog:write"},
			scopes)
	}
	assert.Equal(t, int32(1), reads.Load())

	for _, tc := range []struct {
		name, body string
		status     int
	}{
		{"no scopes", `{"scopes_supported":[]}`, http.StatusOK},
		{"only a refresh token's", `{"scopes_supported":["offline_access"]}`,
			http.StatusOK},
		{"outage", `{}`, http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, status = tc.body, tc.status
			rec := httptest.NewRecorder()
			stack(dj, acme()).ServeHTTP(rec, httptest.NewRequest(
				http.MethodPost, Path, strings.NewReader(`{}`)))
			assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
			assert.Empty(t, rec.Header().Get("WWW-Authenticate"))

			kept, err := issuer.Scopes(t.Context())
			require.NoError(t, err, "a list already read is kept")
			assert.Len(t, kept, 2)
		})
	}
}

// A run answered with a state this server does not handle is never
// reported as done.
func TestARunTheStoreDidNotApplyIsNotReportedAsDone(t *testing.T) {
	f := alertLevelDjango(t)
	f.runBody = []byte(`{"action":"set_alert_level","tier":"a",` +
		`"state":"declined","change":"019b1c2e-7a4f-7c3d-9e21-5b8a0d4f6c12",` +
		`"result":{}}`)
	session := adminSession(t, f.serve(t))

	res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name: "set_alert_level", Arguments: map[string]any{
			"product": 4, "level": 2}})
	require.NoError(t, err)
	require.True(t, res.IsError)
	e := toolError(t, res)
	assert.Equal(t, mcptool.CodeUnavailable, e.Code)
	assert.Contains(t, e.Hint, `"declined"`)
}

// A scope the person's role no longer opens is refused before the store
// is asked, as for the server's own tools.
func TestAnActionsScopeTheRoleDoesNotOpenIsRefusedFirst(t *testing.T) {
	f := alertLevelDjango(t)
	f.barred = true
	session := adminSession(t, f.serve(t))

	res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name: "set_alert_level", Arguments: map[string]any{
			"product": 4, "level": 2}})
	require.NoError(t, err)
	require.True(t, res.IsError)
	assert.Equal(t, mcptool.CodeNotAllowed, toolError(t, res).Code)
	assert.Empty(t, runsOf(f))
}

// A read action sends its arguments to Django's read route and answers
// with the action and the untrusted result, carrying no change record or
// state; a write action never calls the read route.
func TestAReadActionRunsOnTheReadRouteWithItsArguments(t *testing.T) {
	f := listPostsDjango(t)
	session := adminSession(t, f.serve(t))

	tool := toolNamed(t, session, "list_posts")
	require.NotNil(t, tool)
	require.NotNil(t, tool.Annotations)
	assert.True(t, tool.Annotations.ReadOnlyHint)
	assert.Nil(t, tool.Annotations.DestructiveHint)
	assert.True(t, tool.Annotations.IdempotentHint)
	assert.Equal(t, new(false), tool.Annotations.OpenWorldHint)

	res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name: "list_posts",
		Arguments: map[string]any{
			"state": "draft", "search": "autumn", "limit": 10, "offset": 0,
		},
	})
	require.NoError(t, err)
	require.False(t, res.IsError, "%v", res.Content)

	runs, paths := f.sent()
	require.Equal(t, []string{actionsPath + "/list_posts/read"}, paths)
	assert.JSONEq(t, `{"state":"draft","search":"autumn","limit":10,"offset":0}`,
		runs[0])

	var rawMap map[string]any
	raw, err := json.Marshal(res.StructuredContent)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &rawMap))
	assert.NotContains(t, rawMap, "state")
	assert.NotContains(t, rawMap, "change")

	var out ActionReadOut
	require.NoError(t, json.Unmarshal(raw, &out))
	assert.Equal(t, "list_posts", out.Action)
	require.NotNil(t, out.Result)
	assert.True(t, out.Result.Untrusted, "the store's data, marked")
	assert.Equal(t, "store", out.Result.Source)
	assert.JSONEq(t, `{"count":1,"results":[{"id":7,"slug":"autumn-roast",`+
		`"title":"Autumn roast","state":"draft","category":2,`+
		`"publishedAt":null,"updatedAt":"2026-12-12T10:15:00Z"}]}`,
		out.Result.Text)
}

// Django's refusals of a read action map exactly as for a write: 400
// with fields as untrusted problems, 403 scope_not_granted, 403
// permission_denied, and 404 unknown_action (which drops the cached
// catalogue).
func TestDjangosRefusalsOfAReadActionArePassedOn(t *testing.T) {
	for _, tc := range []struct {
		name, fixture, code, hint string
		status                    int
		problems                  []string
	}{
		{name: "invalid", fixture: "staff_action_invalid.json",
			status: http.StatusBadRequest, code: "invalid",
			hint: "correct the arguments",
			problems: []string{"invalid /alertWindow/startsAt",
				"min_value /level", "required /product"}},
		{name: "scope not granted",
			fixture: "staff_action_scope_not_granted.json",
			status:  http.StatusForbidden, code: "scope_not_granted",
			hint: "connect the store again"},
		{name: "role", fixture: "staff_action_permission_denied.json",
			status: http.StatusForbidden, code: "permission_denied",
			hint: "role"},
		{name: "unknown", fixture: "staff_action_unknown.json",
			status: http.StatusNotFound, code: "unknown_action",
			hint: "list the tools again"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := listPostsDjango(t)
			f.runStatus, f.runBody = tc.status, recordedFixture(t, tc.fixture)
			session := adminSession(t, f.serve(t))

			res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
				Name:      "list_posts",
				Arguments: map[string]any{"state": "draft"},
			})
			require.NoError(t, err)
			require.True(t, res.IsError)
			e := toolError(t, res)
			assert.Equal(t, tc.code, e.Code)
			assert.NotEmpty(t, e.Detail)
			assert.Contains(t, e.Hint, tc.hint)
			var problems []string
			for _, p := range e.Problems {
				problems = append(problems, p.Code+" "+p.Path)
				require.NotNil(t, p.Detail)
				assert.True(t, p.Detail.Untrusted)
			}
			assert.Equal(t, tc.problems, problems)
			_, paths := f.sent()
			assert.Equal(t, []string{actionsPath + "/list_posts/read"}, paths)
		})
	}
}

// A read action changes nothing, so a lost answer (timeout, connection
// reset, 5xx or unreadable 200) is unavailable with retryAfter, never
// outcome_unknown.
func TestAReadActionWhoseAnswerWasLostIsUnavailable(t *testing.T) {
	for _, tc := range []struct {
		name    string
		timeout time.Duration
		answer  func(http.ResponseWriter)
	}{
		{name: "timeout", timeout: 200 * time.Millisecond,
			answer: func(http.ResponseWriter) { time.Sleep(time.Second) }},
		{name: "connection reset", answer: func(w http.ResponseWriter) {
			conn, _, err := http.NewResponseController(w).Hijack()
			if err == nil {
				_ = conn.Close()
			}
		}},
		{name: "5xx", answer: func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusBadGateway)
		}},
		{name: "a 200 that cannot be read", answer: func(w http.ResponseWriter) {
			_, _ = w.Write([]byte(`{"action":`))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := listPostsDjango(t)
			f.timeout, f.runAnswer = tc.timeout, tc.answer
			session := adminSession(t, f.serve(t))

			res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
				Name:      "list_posts",
				Arguments: map[string]any{"state": "draft"},
			})
			require.NoError(t, err)
			require.True(t, res.IsError)
			e := toolError(t, res)
			assert.Equal(t, mcptool.CodeUnavailable, e.Code)
			assert.NotEqual(t, mcptool.CodeOutcomeUnknown, e.Code)
			assert.Equal(t, mcptool.UnavailableRetryAfter, e.RetryAfter)
			assert.Contains(t, e.Hint, "retry")
			_, paths := f.sent()
			assert.Equal(t, []string{actionsPath + "/list_posts/read"}, paths)
		})
	}
}
