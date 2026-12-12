package adminmcp

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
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
// is: its actions come from Django's catalogue alone.
const actionScope = "admin:test:write"

// issuerScopes are what the tests' staff issuer publishes: the gateway's
// own, a scope none of its tools needs, and offline_access.
var issuerScopes = append(append([]string{}, testScopes...),
	actionScope, "offline_access")

const (
	testConnectHost    = "connect.platform.test"
	issuerMetadataPath = "/.well-known/oauth-authorization-server"
	actionsPath        = "/api/v1/agent/staff/actions"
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

// actionsDjango verifies goodToken as an owner whose token holds the
// scopes in granted, lists catalogue while the token holds actionScope
// (none otherwise, as Django filters it), and answers a run with
// runStatus and runBody. It records each run and counts the catalogue
// reads.
type actionsDjango struct {
	granted []string
	// barred: the role no longer opens actionScope, though the catalogue
	// still lists its action (a role changed since it was read).
	barred    bool
	catalogue []byte
	version   string
	runStatus int
	runBody   []byte

	mu             sync.Mutex
	runs           []string
	runPaths       []string
	catalogueReads atomic.Int32
}

func (f *actionsDjango) serve(t *testing.T) *django.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer "+goodToken {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.URL.Path == "/api/v1/agent/staff/me":
				scopes := []map[string]any{}
				for _, s := range append(append([]string{}, testScopes...),
					actionScope) {
					scopes = append(scopes, map[string]any{
						"scope": s, "description": s,
						"allowed": !f.barred || s != actionScope,
						"granted": strings.Contains(
							" "+strings.Join(f.granted, " ")+" ", " "+s+" "),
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
				if !strings.Contains(strings.Join(f.granted, " "),
					actionScope) {
					_, _ = w.Write([]byte(emptyCatalogue))
					return
				}
				_, _ = w.Write(f.catalogue)
			case r.Method == http.MethodPost &&
				strings.HasPrefix(r.URL.Path, actionsPath+"/"):
				var body json.RawMessage
				_ = json.NewDecoder(r.Body).Decode(&body)
				f.mu.Lock()
				f.runs = append(f.runs, string(body))
				f.runPaths = append(f.runPaths, r.URL.Path)
				f.mu.Unlock()
				w.WriteHeader(f.runStatus)
				_, _ = w.Write(f.runBody)
			default:
				t.Errorf("unexpected call %s %s", r.Method, r.URL.Path)
				w.WriteHeader(http.StatusNotFound)
			}
		}))
	t.Cleanup(srv.Close)
	return django.New(srv.URL+"/api/v1", "api.acme.test", "secret",
		5*time.Second, quietLog(), obs.NewMetrics())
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
		granted:   []string{ScopeCatalog, actionScope},
		catalogue: recordedFixture(t, "staff_actions.json"),
		version:   "5f0c3a9e1b7d2c48",
		runStatus: http.StatusOK,
		runBody:   recordedFixture(t, "staff_action_applied.json"),
	}
}

// Each action of the catalogue is a tool: its name, Django's title and
// description, its arguments' JSON Schema as Django wrote it, and a tier A
// action's hints (it adds, destroys nothing, reaches no one outside).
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
	assert.Equal(t, new(false), tool.Annotations.DestructiveHint)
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

// Django lists only what the token's scopes and the person's role allow:
// a token without the action's scope sees no tool for it, and a call
// to it is refused as an unknown tool, Django never asked to run it.
func TestATokenWithoutTheActionsScopeHasNoToolForIt(t *testing.T) {
	f := alertLevelDjango(t)
	f.granted = []string{ScopeCatalog}
	session := adminSession(t, f.serve(t))

	assert.Nil(t, toolNamed(t, session, "set_alert_level"))
	res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      "set_alert_level",
		Arguments: map[string]any{"product": 4, "level": 2},
	})
	if err == nil {
		assert.True(t, res.IsError)
	}
	assert.Empty(t, f.runs)
}

// An entry this server cannot serve is left out: a tier B or C action
// needs a person's confirmation (django#987), a name one of the server's
// own tools has would shadow it, and arguments whose schema is not an
// object are no tool's.
func TestACatalogueEntryThisServerCannotServeIsNotListed(t *testing.T) {
	entry := func(name, tier, schemaType string) map[string]any {
		return map[string]any{"name": name, "title": name,
			"description": name, "tier": tier, "scope": actionScope,
			"inputSchema": map[string]any{"type": schemaType}}
	}
	cat, err := json.Marshal(map[string]any{"version": "v2",
		"actions": []any{
			entry("publish_post", django.ActionTierB, "object"),
			entry("email_customers", django.ActionTierC, "object"),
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
	for _, gone := range []string{"publish_post", "email_customers",
		"bad_arguments"} {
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

	require.Equal(t, []string{actionsPath + "/set_alert_level"}, f.runPaths)
	assert.JSONEq(t, `{"product":4,"level":2,"alertWindow":`+
		`{"startsAt":"2026-12-20T00:00:00Z","reasonCode":"season"}}`,
		f.runs[0])
	var out ActionOut
	raw, err := json.Marshal(res.StructuredContent)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &out))
	assert.Equal(t, "set_alert_level", out.Action)
	assert.Equal(t, django.ActionStateApplied, out.State)
	assert.Equal(t, "019b1c2e-7a4f-7c3d-9e21-5b8a0d4f6c12", out.Change)
	assert.Equal(t, map[string]any{"id": float64(4),
		"lowStockThreshold": float64(2)}, out.Result)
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
	assert.Empty(t, f.runs)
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
			assert.Len(t, f.runs, 1, "sent once, never again")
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

// The issuer's scopes are read once and kept; an issuer that cannot be
// read, or that publishes no scope, leaves the challenge unanswered for
// now rather than send a client to consent to a list the gateway made up.
func TestTheIssuersScopesAreReadOnceAndNeverMadeUp(t *testing.T) {
	var reads atomic.Int32
	body := `{"scopes_supported":["admin:orders:read","admin:blog:write"]}`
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

// A run the store did not apply at once is never reported as done.
func TestARunTheStoreDidNotApplyIsNotReportedAsDone(t *testing.T) {
	f := alertLevelDjango(t)
	f.runBody = []byte(`{"action":"set_alert_level","tier":"a",` +
		`"state":"proposed","change":"019b1c2e-7a4f-7c3d-9e21-5b8a0d4f6c12",` +
		`"result":{}}`)
	session := adminSession(t, f.serve(t))

	res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name: "set_alert_level", Arguments: map[string]any{
			"product": 4, "level": 2}})
	require.NoError(t, err)
	require.True(t, res.IsError)
	e := toolError(t, res)
	assert.Equal(t, mcptool.CodeUnavailable, e.Code)
	assert.Contains(t, e.Hint, `"proposed"`)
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
	assert.Empty(t, f.runs)
}
