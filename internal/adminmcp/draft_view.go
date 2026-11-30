package adminmcp

import (
	"context"
	_ "embed"
	"errors"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/storefront"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/tenant"
)

// The draft view is an MCP Apps view (extension io.modelcontextprotocol/ui,
// spec 2026-01-26,
// https://github.com/modelcontextprotocol/ext-apps/blob/main/specification/2026-01-26/apps.mdx):
// a host that runs MCP Apps renders a page tool's result in it, and a
// client that does not ignores the tool's _meta and reads the result as
// text, as before ("Resource Discovery": text-only fallback).
//
// The view shows the draft through the store's share-preview link —
// directly when preview_link was called, or on demand via preview_link
// when the person presses Show preview after an edit — and offers Keep
// (no call: the draft stays a draft) and Undo (list_versions, then
// restore_version on the version the write replaced). It calls no other
// tool, and nothing here publishes.
const (
	draftViewURI = "ui://admin/draft-preview"
	// draftViewMIME is the only type the spec defines for a view
	// ("Content Requirements").
	draftViewMIME = "text/html;profile=mcp-app"
)

//go:embed draft_view.html
var draftViewHTML string

// draftViewTool is a page tool's _meta: the view its result is shown in
// ("Resource Discovery", McpUiToolMeta). Visibility is left at the spec's
// default, model and app, so the view can call the tools it needs.
var draftViewTool = mcp.Meta{"ui": uiToolMeta{ResourceURI: draftViewURI}}

type uiToolMeta struct {
	ResourceURI string `json:"resourceUri"`
}

// uiResourceMeta is the view's _meta.ui on resources/read
// (UIResourceMeta): its CSP and the host's border.
type uiResourceMeta struct {
	CSP           uiResourceCSP `json:"csp"`
	PrefersBorder bool          `json:"prefersBorder"`
}

// uiResourceCSP declares the one origin the view reaches: the store's own
// storefront, where its share-preview page lives, as a nested frame. The
// view's script and style are inline, so it declares no resource, connect
// or base-uri domain, and the host's restrictive default holds for them
// (McpUiResourceCsp).
type uiResourceCSP struct {
	FrameDomains []string `json:"frameDomains"`
}

// draftViewMeta is the store's view metadata. The share-preview link is
// built on the store's primary domain (previewLink), so that is the origin
// it may frame.
func draftViewMeta(t *tenant.Tenant) mcp.Meta {
	return mcp.Meta{"ui": uiResourceMeta{
		CSP: uiResourceCSP{
			FrameDomains: []string{storefront.Origin(t.PrimaryHost())},
		},
		PrefersBorder: true,
	}}
}

// addDraftView registers the view on the store's admin server.
func addDraftView(srv *mcp.Server) {
	srv.AddResource(&mcp.Resource{
		URI:      draftViewURI,
		Name:     "draft_preview",
		Title:    "Draft preview",
		MIMEType: draftViewMIME,
		Description: "Shows a page draft an edit made, through the " +
			"store's share-preview link, with Keep and Undo. Never " +
			"publishes.",
	}, readDraftView)
}

func readDraftView(
	ctx context.Context, _ *mcp.ReadResourceRequest,
) (*mcp.ReadResourceResult, error) {
	t, ok := tenant.FromContext(ctx)
	if !ok {
		return nil, errors.New(
			"internal error: request is missing store context; retry")
	}
	return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{
		URI:      draftViewURI,
		MIMEType: draftViewMIME,
		Text:     draftViewHTML,
		Meta:     draftViewMeta(t),
	}}}, nil
}
