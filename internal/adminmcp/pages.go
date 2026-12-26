package adminmcp

import (
	"context"
	"encoding/json"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/tenant"
)

// pages is what the page tools read a store's builder documents and
// catalogue through, and save a draft through, for one call: its store,
// language and credential are bound in. On /mcp/admin every call goes to
// the store (storePages); for the editor's assistant a document is the
// turn's copy and its save stays in it (editorPages).
type pages interface {
	BuilderDocument(
		ctx context.Context, key string,
	) (*django.BuilderDocumentDetail, error)
	SaveBuilderDraft(
		ctx context.Context, key string, revision int64,
		body django.BuilderDraftWrite,
	) (*django.BuilderDocumentDetail, error)
	// readDraft decodes a document's draft as BuilderDocument gave it, with
	// the icon names a write may keep whatever the catalogue lists: those
	// of the draft Django compares a save with.
	readDraft(raw json.RawMessage) (*draftDoc, error)
	BuilderCatalogue(ctx context.Context) (*django.BuilderCatalogue, error)
	BuilderLinkSearch(
		ctx context.Context, query, kinds, locale string,
	) (*django.BuilderLinkSearchResult, error)
	BuilderMedia(
		ctx context.Context, search string, page, pageSize int,
	) (*django.Page[django.BuilderMediaAsset], error)
	GetBrandGuide(ctx context.Context) (*django.BuilderBrandGuide, error)
	BuilderBrainSearch(
		ctx context.Context, query, kinds, locale string, limit *int,
	) (*django.BuilderBrainSearchResult, error)
	BuilderBrainReviews(
		ctx context.Context, product *int64, query, locale string,
	) (*django.BuilderBrainReviewSummary, error)
}

// builderReads are the store's builder reads both surfaces send to
// Django: the catalogue, link targets and media.
type builderReads interface {
	BuilderCatalogue(
		ctx context.Context, host, lang string, auth django.Auth,
	) (*django.BuilderCatalogue, error)
	BuilderLinkSearch(
		ctx context.Context, host, lang string, auth django.Auth,
		query, kinds, locale string,
	) (*django.BuilderLinkSearchResult, error)
	BuilderMedia(
		ctx context.Context, host, lang string, auth django.Auth,
		search string, page, pageSize int,
	) (*django.Page[django.BuilderMediaAsset], error)
	GetBrandGuide(
		ctx context.Context, host, lang string, auth django.Auth,
	) (*django.BuilderBrandGuide, error)
	BuilderBrainSearch(
		ctx context.Context, host, lang string, auth django.Auth,
		query, kinds, locale string, limit *int,
	) (*django.BuilderBrainSearchResult, error)
	BuilderBrainReviews(
		ctx context.Context, host, lang string, auth django.Auth,
		product *int64, query, locale string,
	) (*django.BuilderBrainReviewSummary, error)
}

// storeReads sends the builder reads to Django with one call's store,
// language and credential.
type storeReads struct {
	dj         builderReads
	host, lang string
	auth       django.Auth
}

func (s storeReads) BuilderCatalogue(
	ctx context.Context,
) (*django.BuilderCatalogue, error) {
	return s.dj.BuilderCatalogue(ctx, s.host, s.lang, s.auth)
}

func (s storeReads) BuilderLinkSearch(
	ctx context.Context, query, kinds, locale string,
) (*django.BuilderLinkSearchResult, error) {
	return s.dj.BuilderLinkSearch(ctx, s.host, s.lang, s.auth,
		query, kinds, locale)
}

func (s storeReads) BuilderMedia(
	ctx context.Context, search string, page, pageSize int,
) (*django.Page[django.BuilderMediaAsset], error) {
	return s.dj.BuilderMedia(ctx, s.host, s.lang, s.auth,
		search, page, pageSize)
}

func (s storeReads) GetBrandGuide(
	ctx context.Context,
) (*django.BuilderBrandGuide, error) {
	return s.dj.GetBrandGuide(ctx, s.host, s.lang, s.auth)
}

func (s storeReads) BuilderBrainSearch(
	ctx context.Context, query, kinds, locale string, limit *int,
) (*django.BuilderBrainSearchResult, error) {
	return s.dj.BuilderBrainSearch(ctx, s.host, s.lang, s.auth,
		query, kinds, locale, limit)
}

func (s storeReads) BuilderBrainReviews(
	ctx context.Context, product *int64, query, locale string,
) (*django.BuilderBrainReviewSummary, error) {
	return s.dj.BuilderBrainReviews(ctx, s.host, s.lang, s.auth,
		product, query, locale)
}

// storePages reads and saves the store's own drafts.
type storePages struct {
	storeReads
	dj *django.Client
}

func (s storePages) BuilderDocument(
	ctx context.Context, key string,
) (*django.BuilderDocumentDetail, error) {
	return s.dj.BuilderDocument(ctx, s.host, s.lang, s.auth, key)
}

// readDraft: what was read is what Django holds.
func (storePages) readDraft(raw json.RawMessage) (*draftDoc, error) {
	return decodeDraft(raw)
}

func (s storePages) SaveBuilderDraft(
	ctx context.Context, key string, revision int64,
	body django.BuilderDraftWrite,
) (*django.BuilderDocumentDetail, error) {
	return s.dj.SaveBuilderDraft(ctx, s.host, s.lang, s.auth, key,
		revision, body)
}

// surface is what the two servers the page tools serve differ in: who
// the call is, and where its pages are.
type surface interface {
	// staff is the call's verified person.
	staff(ctx context.Context) (*Staff, bool)
	// pages are the call's pages.
	pages(ctx context.Context, t *tenant.Tenant, lang string, s *Staff) pages
	// accessGated: the store can switch the surface off, and Django then
	// answers 404 on every route (upstreamErr).
	accessGated() bool
	// draftView is the _meta a page tool that changes or shares a draft
	// declares: the MCP Apps view its result is shown in. /mcp/admin
	// always declares it (a stateless server cannot see whether the
	// client runs MCP Apps; one that does not ignores it); nil on a
	// surface that serves no view, the editor's.
	draftView() mcp.Meta
	// brandGuideCue tells the model where to get the store's brand guide
	// in shared tool descriptions: /mcp/admin tells it to call
	// get_brand_guide; the editor's assistant already has the STORE BRAND
	// GUIDE in its instructions.
	brandGuideCue() string
}

// adminSurface is /mcp/admin: the AI app's bearer, verified by
// RequireStaff, reads and writes the store's own drafts.
type adminSurface struct{ dj *django.Client }

func (adminSurface) staff(ctx context.Context) (*Staff, bool) {
	return staffFrom(ctx)
}

func (a adminSurface) pages(
	_ context.Context, t *tenant.Tenant, lang string, s *Staff,
) pages {
	reads := storeReads{dj: a.dj, host: t.Domain, lang: lang,
		auth: django.Bearer(s.Bearer)}
	return storePages{storeReads: reads, dj: a.dj}
}

func (adminSurface) accessGated() bool { return true }

// draftView: an AI app on /mcp/admin may be an MCP Apps host
// (draft_view.go).
func (adminSurface) draftView() mcp.Meta { return draftViewTool }

func (adminSurface) brandGuideCue() string {
	return "call get_brand_guide first to follow the store's voice and " +
		"protected terms"
}
