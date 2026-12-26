package adminmcp

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/obs"
)

// bareToken is a staff token whose /agent/staff/me names no scopes.
const bareToken = "bare-staff-token"

// emptyProposal is the one proposal emptyStoreDjango holds.
const emptyProposal = "019b1c2e-7a4f-7c3d-9e21-5b8a0d4f6c13"

// emptyStoreDjango answers /agent/staff/* as a store with nothing to
// list: goodToken is granted every scope, bareToken's profile carries no
// scopes at all, and a list inside an object is left out, as a missing
// field decodes the same as Django's null.
func emptyStoreDjango(t *testing.T) *django.Client {
	t.Helper()
	report := `{"start":"2026-10-01","end":"2026-10-31","bucket":null,` +
		`"currency":"EUR","total":{"period":null}}`
	emptyDoc := `{"key":"page:about","kind":"page","draftRevision":1,` +
		`"updatedAt":"2026-11-28T00:00:00Z","updatedBy":null,` +
		`"publishedVersion":null,"hasUnpublishedChanges":true,` +
		`"draft":{"sections":{"hero_1":{"type":"hero_banner@3","settings":{}}},"order":["hero_1"]},` +
		`"i18n":{},"draftCatalogueHash":"h1"}`
	emptyTheme := `{"key":"theme","kind":"theme","draftRevision":1,` +
		`"updatedAt":"2026-11-28T00:00:00Z","updatedBy":null,` +
		`"publishedVersion":null,"hasUnpublishedChanges":true,` +
		`"draft":{"settings":{"colors":{"light":{},"dark":{}}},"sections":{},"order":[]},` +
		`"i18n":{},"draftCatalogueHash":"h1"}`
	emptyCat := `{"catalogue":{"hash":"h1","blocks":[` +
		`{"type":"hero_banner","version":3,"schema":{"type":"object"},"translatable":["/heading"],"refs":{},"linkRefs":[],"kinds":["section"],"children":{"allowed":[]},"presets":[{"id":"default"}]}],` +
		`"documentKinds":{"page":{"schema":{"type":"object"},"translatable":["/seoTitle"]},"theme":{"schema":{"type":"object"},"translatable":[]}},` +
		`"templates":["home"],"iconSets":{"lucide":["zap"]},"$defs":{},"childGroups":{}},` +
		`"limits":{"maxSectionsPerDocument":40,"maxBlocksPerNode":30,"maxDepth":4,"maxDocumentBytes":524288},` +
		`"languages":{"base":"el","overlays":["en"],"served":["el","en"]}}`
	answers := map[string]string{
		"/api/v1/agent/staff/orders":                              `[]`,
		"/api/v1/agent/staff/orders/7":                            `{"id":7,"uuid":"u","total":0}`,
		"/api/v1/agent/staff/sales":                               report,
		"/api/v1/agent/staff/profit":                              report,
		"/api/v1/agent/staff/products":                            `[]`,
		"/api/v1/agent/staff/customers":                           `[]`,
		"/api/v1/agent/staff/reviews":                             `[]`,
		"/api/v1/agent/staff/messages":                            `[]`,
		"/api/v1/builder/documents":                               `{"count":0,"results":[]}`,
		"/api/v1/builder/documents/page:about":                    emptyDoc,
		"/api/v1/builder/documents/page:about/draft":              emptyDoc,
		"/api/v1/builder/documents/page:launch/draft":             emptyDoc,
		"/api/v1/builder/documents/page:about/versions":           `{"count":0,"results":[]}`,
		"/api/v1/builder/documents/page:about/versions/1/restore": emptyDoc,
		"/api/v1/builder/documents/theme":                         emptyTheme,
		"/api/v1/builder/documents/theme/draft":                   emptyTheme,
		"/api/v1/builder/catalogue":                               emptyCat,
		"/api/v1/builder/link-search":                             `{"results":[]}`,
		"/api/v1/builder/media":                                   `{"count":0,"results":[]}`,
		"/api/v1/builder/brand-guide":                             `{"revision":0,"formOfAddress":"formal","neverTranslate":[],"languages":{},"servedLanguages":["el"]}`,
		"/api/v1/builder/brain/search":                            `{"kinds":[],"results":[]}`,
		"/api/v1/builder/brain/reviews":                           `{"count":0,"average":null,"distribution":{},"excerpts":[]}`,
		"/api/v1/builder/publish/check":                           `{"ok":true,"changed":[],"problems":[]}`,
		"/api/v1/builder/preview-links":                           `{"id":1,"token":"tok","expiresAt":"2026-11-28T01:00:00Z"}`,
		"/api/v1/agent/staff/proposals/" + emptyProposal: `{"action":"a",` +
			`"state":"proposed","change":"` + emptyProposal + `",` +
			`"expiresAt":"2026-11-28T01:00:00Z","adminUrl":"https://a.test/"}`,
	}
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			auth := r.Header.Get("Authorization")
			if auth != "Bearer "+goodToken && auth != "Bearer "+bareToken {
				w.Header().Set("WWW-Authenticate", `Bearer realm="agent-staff"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if serveEmptyCatalogue(w, r) {
				return
			}
			if r.URL.Path == "/api/v1/agent/staff/me" {
				profile := map[string]any{"email": "owner@acme.test",
					"role": "owner", "roleDisplay": "Owner",
					"storeName": "Acme", "storeDomain": "shop.acme.test"}
				if auth == "Bearer "+goodToken {
					scopes := []map[string]any{}
					for _, s := range testScopes {
						scopes = append(scopes, map[string]any{"scope": s,
							"description": s, "granted": true, "allowed": true})
					}
					profile["scopes"] = scopes
				}
				_ = json.NewEncoder(w).Encode(profile)
				return
			}
			body, ok := answers[r.URL.Path]
			if !ok {
				t.Errorf("unexpected call %s", r.URL.Path)
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = w.Write([]byte(body))
		}))
	t.Cleanup(srv.Close)
	return django.New(srv.URL+"/api/v1", "api.acme.test", "secret",
		5*time.Second, quietLog(), obs.NewMetrics())
}

// nullLists lists the paths where value has null for a list its schema
// declares.
func nullLists(path string, schema map[string]any, value any) []string {
	types, _ := schema["type"].([]any)
	if t, ok := schema["type"].(string); ok {
		types = []any{t}
	}
	if value == nil {
		if slices.Contains(types, any("array")) {
			return []string{path}
		}
		return nil
	}
	var out []string
	switch v := value.(type) {
	case map[string]any:
		props, _ := schema["properties"].(map[string]any)
		for k, member := range v {
			sub, _ := props[k].(map[string]any)
			out = append(out, nullLists(path+"."+k, sub, member)...)
		}
	case []any:
		items, _ := schema["items"].(map[string]any)
		for i, member := range v {
			out = append(out,
				nullLists(fmt.Sprintf("%s[%d]", path, i), items, member)...)
		}
	}
	return out
}

func connectAs(t *testing.T, dj *django.Client, token string) *mcp.ClientSession {
	t.Helper()
	return connectTo(t, stack(dj, acme()), token)
}

// A list a tool has nothing for is [], never null, as on /mcp: an app
// iterating it must not have to guard against a missing list. Each tool
// is called once against a store with nothing to list, and whoami again
// for a connection whose profile names no scopes. A new tool fails here
// until it is called too.
func TestToolOutputsListNothingAsEmptyArrays(t *testing.T) {
	args := map[string]map[string]any{
		"whoami": {}, "list_orders": {}, "get_order": {"orderId": 7},
		"sales_report": {}, "profit_report": {}, "list_products": {},
		"find_customers": {}, "list_reviews": {}, "list_messages": {},
		"list_pages": {}, "get_page": {"page": "page:about"},
		"list_blocks": {"page": "page:about"}, "get_block": {"type": "hero_banner"},
		"find_link_targets": {"query": "mug"}, "find_media": {},
		"find_icons":      {"query": "cart"},
		"get_brand_guide": {},
		"search_store":    {"query": "mug"},
		"review_summary":  {},
		"check_page":      {"pages": []string{"page:about"}},
		"list_versions":   {"page": "page:about"},
		"preview_link":    {"pages": []map[string]any{{"page": "page:about", "revision": 1}}},
		"create_page":     {"key": "page:launch", "title": map[string]any{"el": "Έναρξη", "en": "Launch"}},
		"add_section":     {"page": "page:about", "revision": 1, "type": "hero_banner"},
		"update_section":  {"page": "page:about", "revision": 1, "id": "hero_1", "disabled": true},
		"move_section":    {"page": "page:about", "revision": 1, "id": "hero_1", "to": 0},
		"remove_section":  {"page": "page:about", "revision": 1, "id": "hero_1"},
		"set_texts":       {"page": "page:about", "revision": 1, "id": "hero_1", "texts": map[string]any{"/heading": map[string]any{"el": "Hi"}}},
		"set_theme":       {"revision": 1, "radius": "0.5rem"},
		"restore_version": {"page": "page:about", "revision": 1, "number": 1},
		"proposal_status": {"change": emptyProposal},
	}
	dj := emptyStoreDjango(t)
	granted := connectAs(t, dj, goodToken)
	bare := connectAs(t, dj, bareToken)
	listed, err := granted.ListTools(t.Context(), nil)
	require.NoError(t, err)

	check := func(
		t *testing.T, session *mcp.ClientSession, tool *mcp.Tool,
	) {
		in, ok := args[tool.Name]
		require.True(t, ok, "call the new tool %s here", tool.Name)
		res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
			Name: tool.Name, Arguments: in,
		})
		require.NoError(t, err)
		require.False(t, res.IsError, "%v", res.Content)
		raw, err := json.Marshal(res.StructuredContent)
		require.NoError(t, err)
		var out any
		require.NoError(t, json.Unmarshal(raw, &out))
		schemaJSON, err := json.Marshal(tool.OutputSchema)
		require.NoError(t, err)
		var schema map[string]any
		require.NoError(t, json.Unmarshal(schemaJSON, &schema))
		assert.Empty(t, nullLists("$", schema, out), "%s", raw)
	}
	for _, tool := range listed.Tools {
		t.Run(tool.Name, func(t *testing.T) { check(t, granted, tool) })
		if tool.Name == "whoami" {
			t.Run("whoami without scopes", func(t *testing.T) {
				check(t, bare, tool)
			})
		}
	}
}

// No tool sends null for a list, so no output schema says it may: each
// list is an array (mcptool.OutputSchema), as on /mcp. The SDK checks
// every result against its schema.
func TestOutputSchemasDeclareNoNullableList(t *testing.T) {
	session := connectAs(t, emptyStoreDjango(t), goodToken)
	listed, err := session.ListTools(t.Context(), nil)
	require.NoError(t, err)
	require.NotEmpty(t, listed.Tools)
	for _, tool := range listed.Tools {
		require.NotNil(t, tool.OutputSchema, tool.Name)
		raw, err := json.Marshal(tool.OutputSchema)
		require.NoError(t, err)
		assert.NotContains(t, string(raw), `["null","array"]`, tool.Name)
	}
}
