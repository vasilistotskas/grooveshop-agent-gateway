//go:build integration

package integration

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/adminmcp"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/config"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/obs"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/server"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/tenant"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/ucp"
)

type bearerRT struct{ token string }

func (b bearerRT) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}

func TestAdminBuilderFlowEndToEnd(t *testing.T) {
	const staffToken = "staff-builder-token"

	catRaw, err := os.ReadFile(fixturePath("builder_catalogue.json"))
	require.NoError(t, err)
	docRaw, err := os.ReadFile(fixturePath("builder_document.json"))
	require.NoError(t, err)
	docsRaw, err := os.ReadFile(fixturePath("builder_documents.json"))
	require.NoError(t, err)
	checkRaw, err := os.ReadFile(fixturePath("builder_publish_check.json"))
	require.NoError(t, err)
	actionsRaw, err := os.ReadFile(fixturePath("staff_actions.json"))
	require.NoError(t, err)
	appliedRaw, err := os.ReadFile(fixturePath("staff_action_applied.json"))
	require.NoError(t, err)
	issuerRaw, err := os.ReadFile(fixturePath("staff_issuer_metadata.json"))
	require.NoError(t, err)
	var issuer struct {
		ScopesSupported []string `json:"scopes_supported"`
	}
	require.NoError(t, json.Unmarshal(issuerRaw, &issuer))
	// What /mcp/admin names: the issuer's scopes but a refresh token's,
	// which a resource never names (MCP 2026-07-28, "Refresh Tokens").
	resourceScopes := slices.DeleteFunc(slices.Clone(issuer.ScopesSupported),
		func(s string) bool { return s == "offline_access" })
	var ran []string

	var mu sync.Mutex
	var currentRev int64 = 7
	currentDoc := docRaw

	djSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/tenant/resolve" {
			raw, err := os.ReadFile(fixturePath("tenant_resolve_demostore.json"))
			assert.NoError(t, err)
			var cfg map[string]any
			assert.NoError(t, json.Unmarshal(raw, &cfg))
			cfg["features"].(map[string]any)["staffAiAccess"] = true
			_ = json.NewEncoder(w).Encode(cfg)
			return
		}
		if r.URL.Path == "/.well-known/oauth-authorization-server" {
			assert.Equal(t, "connect.grooveshop.test",
				r.Header.Get("X-Forwarded-Host"))
			_, _ = w.Write(issuerRaw)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+staffToken {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"detail":"Invalid token."}`))
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/agent/staff/me":
			// The recorded catalogue's action is under Django's test
			// scope, which a test patches into its scope tables.
			scopes := make([]map[string]any, 0, len(issuer.ScopesSupported)+1)
			for _, s := range slices.Concat(issuer.ScopesSupported,
				[]string{"admin:test:write"}) {
				scopes = append(scopes, map[string]any{
					"scope": s, "description": s, "granted": true, "allowed": true,
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"email": "owner@demostore.test", "role": "owner",
				"roleDisplay": "Owner", "storeName": "Demo Store",
				"storeDomain": "demostore.test", "scopes": scopes,
				"actionsVersion": "73e657ef04d70b4f",
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/agent/staff/actions":
			_, _ = w.Write(actionsRaw)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/agent/staff/actions/set_alert_level":
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			ran = append(ran, string(body))
			mu.Unlock()
			_, _ = w.Write(appliedRaw)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/builder/documents":
			_, _ = w.Write(docsRaw)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/builder/documents/page:about":
			mu.Lock()
			_, _ = w.Write(currentDoc)
			mu.Unlock()
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/builder/catalogue":
			_, _ = w.Write(catRaw)
		case r.Method == http.MethodPut && r.URL.Path == "/api/v1/builder/documents/page:about/draft":
			body, _ := io.ReadAll(r.Body)
			var payload map[string]any
			assert.NoError(t, json.Unmarshal(body, &payload))
			mu.Lock()
			currentRev++
			updated, _ := json.Marshal(map[string]any{
				"key": "page:about", "kind": "page", "draftRevision": currentRev,
				"updatedAt":        "2026-11-28T10:30:00Z",
				"updatedBy":        map[string]any{"id": 1, "name": "Alice Owner"},
				"publishedVersion": 3, "hasUnpublishedChanges": true,
				"draft": payload["draft"], "i18n": payload["i18n"],
				"draftCatalogueHash": "abc123",
			})
			currentDoc = updated
			mu.Unlock()
			_, _ = w.Write(updated)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/builder/publish/check":
			_, _ = w.Write(checkRaw)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/builder/preview-links":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":5,"token":"int-tok","expiresAt":"2026-11-28T11:30:00Z"}`))
		default:
			t.Errorf("unexpected django call %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(djSrv.Close)

	log := slog.New(slog.DiscardHandler)
	metrics := obs.NewMetrics()
	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1"})
	t.Cleanup(func() { _ = rdb.Close() })
	dj := django.New(djSrv.URL+"/api/v1", "api.example.test", "test-secret",
		5*time.Second, log, metrics)
	res := tenant.NewResolver(dj, rdb, time.Minute, time.Minute, log, metrics)
	kek := make([]byte, 32)
	keys, err := ucp.NewKeys(rdb, kek)
	require.NoError(t, err)
	gw := httptest.NewServer(server.New(server.Deps{
		Cfg: config.Config{
			SigningKeyKEK:           testKEK(t),
			TenantCacheTTL:          time.Minute,
			StorefrontDefaultLocale: "el",
			StaffConnectHost:        "connect.grooveshop.test",
			RateLimitPerMin:         6000,
			RateLimitBurst:          1000,
			RedisRoomBytes:          testRoom,
		},
		Log:      log,
		Metrics:  metrics,
		Redis:    rdb,
		Django:   dj,
		Resolver: res,
		Keys:     keys,
		Version:  "test",
	}))
	t.Cleanup(gw.Close)

	session, err := mcp.NewClient(&mcp.Implementation{Name: "int-test"}, nil).
		Connect(t.Context(), &mcp.StreamableClientTransport{
			Endpoint:   gw.URL + adminmcp.Path,
			HTTPClient: &http.Client{Transport: bearerRT{staffToken}},
		}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() })

	// 1. Read page outline
	getRes, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name: "get_page", Arguments: map[string]any{"page": "page:about"},
	})
	require.NoError(t, err)
	require.False(t, getRes.IsError, "%v", getRes.Content)

	// 2. Add a section
	addRes, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name: "add_section",
		Arguments: map[string]any{
			"page": "page:about", "revision": 7, "type": "faq",
			"blocks": []map[string]any{{
				"type": "faq_item",
				"texts": map[string]any{
					"/question": map[string]any{"el": "Πότε;", "en": "When?"},
					"/answer":   map[string]any{"el": "Αύριο.", "en": "Tomorrow."},
				},
			}},
		},
	})
	require.NoError(t, err)
	require.False(t, addRes.IsError, "%v", addRes.Content)
	rawAdd, _ := json.Marshal(addRes.StructuredContent)
	var added adminmcp.NodeWriteOut
	require.NoError(t, json.Unmarshal(rawAdd, &added))
	assert.Equal(t, int64(8), added.Revision)
	assert.True(t, strings.HasPrefix(added.Node.ID, "faq_"))

	// 3. Set texts on the newly added section
	textRes, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name: "set_texts",
		Arguments: map[string]any{
			"page": "page:about", "revision": 8, "id": added.Node.ID,
			"texts": map[string]any{
				"/heading": map[string]any{"el": "Ερωτήσεις", "en": "Questions"},
			},
		},
	})
	require.NoError(t, err)
	require.False(t, textRes.IsError, "%v", textRes.Content)

	// 4. Create a preview link with reviewed revision
	prevRes, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name: "preview_link",
		Arguments: map[string]any{
			"pages": []map[string]any{{"page": "page:about", "revision": 9}},
		},
	})
	require.NoError(t, err)
	require.False(t, prevRes.IsError, "%v", prevRes.Content)
	rawPrev, _ := json.Marshal(prevRes.StructuredContent)
	var prev adminmcp.PreviewLinkOut
	require.NoError(t, json.Unmarshal(rawPrev, &prev))
	assert.Contains(t, prev.URL, "/_builder/preview/int-tok?page=about")

	// 5. Run one of the store's own actions, listed from its catalogue
	actRes, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      "set_alert_level",
		Arguments: map[string]any{"product": 4, "level": 2},
	})
	require.NoError(t, err)
	require.False(t, actRes.IsError, "%s",
		actRes.Content[0].(*mcp.TextContent).Text)
	mu.Lock()
	assert.Equal(t, []string{`{"level":2,"product":4}`}, ran)
	mu.Unlock()

	// 6. An anonymous call is challenged with the issuer's scopes, and
	// the metadata names them
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		gw.URL+adminmcp.Path, strings.NewReader(`{}`))
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	assert.Contains(t, resp.Header.Get("WWW-Authenticate"),
		`scope="`+strings.Join(resourceScopes, " ")+`"`)
	req, err = http.NewRequestWithContext(t.Context(), http.MethodGet,
		gw.URL+"/.well-known/oauth-protected-resource"+adminmcp.Path, nil)
	require.NoError(t, err)
	resp, err = http.DefaultClient.Do(req)
	require.NoError(t, err)
	var doc struct {
		ScopesSupported []string `json:"scopes_supported"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&doc))
	_ = resp.Body.Close()
	assert.Equal(t, resourceScopes, doc.ScopesSupported)
}
