package adminmcp

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/storefront"
)

// The tools that change or share a draft name the draft view; no other
// tool does (spec 2026-01-26, "Resource Discovery": _meta.ui.resourceUri).
func TestThePageToolsShowTheirDraftInTheView(t *testing.T) {
	f := &fakeDjango{granted: Scopes}
	session := connect(t, stack(f.serve(t), acme()))

	listed, err := session.ListTools(t.Context(), nil)
	require.NoError(t, err)

	withView := []string{"preview_link", "add_section", "update_section",
		"move_section", "remove_section", "set_texts", "set_theme",
		"restore_version"}
	for _, tool := range listed.Tools {
		if !slices.Contains(withView, tool.Name) {
			assert.Nil(t, tool.Meta, tool.Name)
			continue
		}
		raw, err := json.Marshal(tool.Meta)
		require.NoError(t, err)
		// Visibility stays the spec's default (model and app): the view
		// calls preview_link, list_versions and restore_version itself.
		assert.JSONEq(t, `{"ui":{"resourceUri":"`+draftViewURI+`"}}`,
			string(raw), tool.Name)
	}
}

// The view is an HTML5 document of the spec's one type, whose CSP declares
// the store's own preview origin as a frame and nothing else; another
// store's view declares that store's origin.
func TestTheDraftViewDeclaresOnlyTheStoresPreviewOrigin(t *testing.T) {
	f := &fakeDjango{granted: Scopes}
	dj := f.serve(t)

	other := acme()
	other.SchemaName = "alpha"
	other.PrimaryDomain = "Alpha.Example.Test"
	other.Domain = "www.alpha.example.test"

	for _, c := range []struct {
		name   string
		origin string
		store  func() *mcp.ClientSession
	}{
		{"acme", "https://shop.acme.test", func() *mcp.ClientSession {
			return connect(t, stack(dj, acme()))
		}},
		{"alpha on its primary domain", "https://alpha.example.test",
			func() *mcp.ClientSession {
				return connect(t, stack(dj, other))
			}},
	} {
		session := c.store()

		resources, err := session.ListResources(t.Context(), nil)
		require.NoError(t, err, c.name)
		require.Len(t, resources.Resources, 1, c.name)
		assert.Equal(t, draftViewURI, resources.Resources[0].URI, c.name)
		assert.Equal(t, "text/html;profile=mcp-app",
			resources.Resources[0].MIMEType, c.name)

		read, err := session.ReadResource(t.Context(),
			&mcp.ReadResourceParams{URI: draftViewURI})
		require.NoError(t, err, c.name)
		require.Len(t, read.Contents, 1, c.name)
		content := read.Contents[0]
		assert.Equal(t, draftViewURI, content.URI, c.name)
		assert.Equal(t, "text/html;profile=mcp-app", content.MIMEType, c.name)
		assert.True(t, strings.HasPrefix(content.Text, "<!doctype html>"),
			c.name)

		raw, err := json.Marshal(content.Meta)
		require.NoError(t, err)
		assert.JSONEq(t, `{"ui":{"csp":{"frameDomains":["`+c.origin+`"]},`+
			`"prefersBorder":true}}`, string(raw), c.name)
	}
}

// The view's script calls only the tools Keep and Undo need, each served
// here and none a publish: preview_link, list_versions and
// restore_version. Keep calls nothing.
func TestTheDraftViewCallsOnlyOurDraftTools(t *testing.T) {
	calls := regexp.MustCompile(`callTool\("([a-z_]+)"`).
		FindAllStringSubmatch(draftViewHTML, -1)
	require.NotEmpty(t, calls)
	called := map[string]bool{}
	for _, c := range calls {
		called[c[1]] = true
	}
	assert.Equal(t, map[string]bool{"preview_link": true,
		"list_versions": true, "restore_version": true}, called)
	// Every other request it sends is the host's own (ui/*), never one
	// the host would forward to this server.
	requests := regexp.MustCompile(`request\("([a-z/_-]+)"`).
		FindAllStringSubmatch(draftViewHTML, -1)
	for _, r := range requests {
		assert.True(t, r[1] == "tools/call" || strings.HasPrefix(r[1], "ui/"),
			r[1])
	}

	f := &fakeDjango{granted: Scopes}
	session := connect(t, stack(f.serve(t), acme()))
	listed, err := session.ListTools(t.Context(), nil)
	require.NoError(t, err)
	served := map[string]bool{}
	for _, tool := range listed.Tools {
		served[tool.Name] = true
	}
	for name := range called {
		assert.True(t, served[name], name)
	}
}

// A preview link is built on the origin the view's CSP declares.
func TestThePreviewLinkIsOnTheViewsFrameOrigin(t *testing.T) {
	tn := acme()
	link := storefront.NewSite("el").Links(tn.PrimaryHost(), "en").
		BuilderPreview("tok", "page:about")
	raw, err := json.Marshal(draftViewMeta(tn))
	require.NoError(t, err)
	var meta struct {
		UI struct {
			CSP struct {
				FrameDomains []string `json:"frameDomains"`
			} `json:"csp"`
		} `json:"ui"`
	}
	require.NoError(t, json.Unmarshal(raw, &meta))
	require.Len(t, meta.UI.CSP.FrameDomains, 1)
	assert.True(t, strings.HasPrefix(link, meta.UI.CSP.FrameDomains[0]+"/"),
		link)
}

// The editor's assistant shows its own canvas: its tools name no view,
// and its servers serve none.
func TestTheEditorsToolsNameNoView(t *testing.T) {
	e := NewEditor(Deps{Log: quietLog()})
	for _, mode := range []string{EditorChange, EditorIdeas} {
		server, client := mcp.NewInMemoryTransports()
		_, err := e.Server(mode).Connect(t.Context(), server, nil)
		require.NoError(t, err)
		session, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).
			Connect(t.Context(), client, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = session.Close() })

		listed, err := session.ListTools(t.Context(), nil)
		require.NoError(t, err)
		for _, tool := range listed.Tools {
			assert.Nil(t, tool.Meta, mode+" "+tool.Name)
		}
		assert.Nil(t, session.InitializeResult().Capabilities.Resources, mode)
	}
}
