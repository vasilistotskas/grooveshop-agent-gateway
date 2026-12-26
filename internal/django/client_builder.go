package django

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
)

// Builder error codes returned by Django's page-builder staff routes
// (src/builder/errors.py, src/builder/validation.py).
const (
	CodeRevisionConflict       = "revision_conflict"
	CodeInvalidDocument        = "invalid_document"
	CodeAgentCannotPublish     = "agent_cannot_publish"
	CodeAgentCannotChangeMedia = "agent_cannot_change_media"
	CodeStorefrontUnavailable  = "storefront_unavailable"
	CodeInvalidCatalogue       = "invalid_catalogue"
	CodeUnknownBlockType       = "unknown_block_type"
	CodeUnknownBlockVersion    = "unknown_block_version"
	CodeBlockVersionOutdated   = "block_version_outdated"
	CodeAnchorMissing          = "anchor_missing"
	CodeAnchorHidden           = "anchor_hidden"
	CodeAnchorRepeated         = "anchor_repeated"
	CodeInvalidBrainSearch     = "invalid_brain_search"
	CodeInvalidReviewSummary   = "invalid_review_summary"
	CodeSearchUnavailable      = "search_unavailable"
)

// BuilderStaff is a staff actor as the builder API names them.
type BuilderStaff struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

// BuilderDocumentSummary is one entry from GET /builder/documents.
type BuilderDocumentSummary struct {
	Key                   string        `json:"key"`
	Kind                  string        `json:"kind"`
	DraftRevision         int64         `json:"draftRevision"`
	UpdatedAt             string        `json:"updatedAt"`
	UpdatedBy             *BuilderStaff `json:"updatedBy"`
	PublishedVersion      *int64        `json:"publishedVersion"`
	HasUnpublishedChanges bool          `json:"hasUnpublishedChanges"`
}

// BuilderDocumentDetail is a builder document with its draft tree and
// per-language overlay. Draft and I18n carry the storefront's own keys
// untouched, so they stay json.RawMessage here.
type BuilderDocumentDetail struct {
	BuilderDocumentSummary
	Draft              json.RawMessage `json:"draft"`
	I18n               json.RawMessage `json:"i18n"`
	DraftCatalogueHash string          `json:"draftCatalogueHash"`
}

// BuilderDraftWrite is the body of PUT /builder/documents/{key}/draft.
type BuilderDraftWrite struct {
	Draft json.RawMessage `json:"draft"`
	I18n  json.RawMessage `json:"i18n,omitempty"`
}

// BuilderVersion is one entry from GET /builder/documents/{key}/versions.
type BuilderVersion struct {
	Number       int64         `json:"number"`
	Kind         string        `json:"kind"`
	RestoredFrom *int64        `json:"restoredFrom"`
	Note         string        `json:"note"`
	CreatedAt    string        `json:"createdAt"`
	CreatedBy    *BuilderStaff `json:"createdBy"`
	Agent        *string       `json:"agent"`
}

// BuilderCatalogueLimits are the store-wide caps from GET /builder/catalogue.
type BuilderCatalogueLimits struct {
	MaxSectionsPerDocument int `json:"maxSectionsPerDocument"`
	MaxBlocksPerNode       int `json:"maxBlocksPerNode"`
	MaxDepth               int `json:"maxDepth"`
	MaxDocumentBytes       int `json:"maxDocumentBytes"`
}

// BuilderCataloguePayload is the storefront's catalogue payload as Django
// serves it under GET /builder/catalogue. Only hash and blocks are fixed in
// Django's OpenAPI schema. Document kinds, templates, group anchors and
// the sections groups and page types accept come from the storefront and are
// decoded in adminmcp. Defs and ChildGroups are the shapes
// and the lists of block types the blocks name (adminmcp.shortForm). IconSets are the names an icon setting may hold, by set ("lucide":
// ["zap", …] is i-lucide-zap), nil in a catalogue that lists none, and Icons
// the ones a shop usually takes.
type BuilderCataloguePayload struct {
	Hash            string              `json:"hash"`
	Blocks          []json.RawMessage   `json:"blocks"`
	DocumentKinds   json.RawMessage     `json:"documentKinds" contract:"undocumented"`
	Templates       []string            `json:"templates" contract:"undocumented"`
	GroupAnchors    map[string]string   `json:"groupAnchors" contract:"undocumented"`
	GroupAccepts    map[string][]string `json:"groupAccepts" contract:"undocumented"`
	TemplateAccepts map[string][]string `json:"templateAccepts" contract:"undocumented"`

	Defs        map[string]json.RawMessage `json:"$defs" contract:"undocumented"`
	ChildGroups map[string][]string        `json:"childGroups" contract:"undocumented"`

	Icons    []BuilderCatalogueIcon `json:"icons" contract:"undocumented"`
	IconSets map[string][]string    `json:"iconSets" contract:"undocumented"`
}

// BuilderCatalogueIcon is one usual icon of the catalogue, its whole name and
// what it is called in each language.
type BuilderCatalogueIcon struct {
	Name   string            `json:"name"`
	Labels map[string]string `json:"labels"`
}

// BuilderCatalogueLanguages are the draft text languages from
// GET /builder/catalogue: draft settings are written in Base and its i18n
// overlay holds only Overlays, whatever the store's own default locale.
// Served are the languages the store serves (its availableLocales, or its
// default alone): a text needs writing only in those.
type BuilderCatalogueLanguages struct {
	Base     string   `json:"base"`
	Overlays []string `json:"overlays"`
	Served   []string `json:"served"`
}

// BuilderCatalogue is the response of GET /builder/catalogue.
type BuilderCatalogue struct {
	Catalogue BuilderCataloguePayload   `json:"catalogue"`
	Limits    BuilderCatalogueLimits    `json:"limits"`
	Languages BuilderCatalogueLanguages `json:"languages"`
}

// BuilderProblem is one validation or publish-check issue from Django.
type BuilderProblem struct {
	Document *string `json:"document"`
	Path     string  `json:"path"`
	Code     string  `json:"code"`
	Message  string  `json:"message"`
}

// BuilderPublishCheckRequest is the body of POST /builder/publish/check.
type BuilderPublishCheckRequest struct {
	Documents []string `json:"documents"`
}

// BuilderPublishCheckResult is the response of POST /builder/publish/check.
type BuilderPublishCheckResult struct {
	Ok       bool             `json:"ok"`
	Changed  []string         `json:"changed"`
	Problems []BuilderProblem `json:"problems"`
}

// BuilderLinkSearchItem is one candidate target from GET /builder/link-search.
type BuilderLinkSearchItem struct {
	Kind   string          `json:"kind"`
	ID     json.RawMessage `json:"id" contract:"untyped"`
	Label  *string         `json:"label"`
	Slug   string          `json:"slug"`
	Active bool            `json:"active"`
	Source string          `json:"source,omitempty"`
}

// BuilderLinkSearchResult is the response of GET /builder/link-search.
type BuilderLinkSearchResult struct {
	Results []BuilderLinkSearchItem `json:"results"`
}

// BuilderMediaAsset is one item from GET /builder/media.
type BuilderMediaAsset struct {
	ID     int64             `json:"id"`
	Path   string            `json:"path"`
	Width  int               `json:"width"`
	Height int               `json:"height"`
	Alt    map[string]string `json:"alt"`
}

// BuilderPreviewLinkCreate is the body of POST /builder/preview-links.
// Revisions names the draft revision each document was reviewed at, which
// Django requires (#856).
type BuilderPreviewLinkCreate struct {
	Documents []string         `json:"documents"`
	Revisions map[string]int64 `json:"revisions"`
	Note      string           `json:"note,omitempty"`
}

// BuilderPreviewLinkCreated is the response of POST /builder/preview-links.
type BuilderPreviewLinkCreated struct {
	ID        int64  `json:"id"`
	Token     string `json:"token"`
	ExpiresAt string `json:"expiresAt"`
}

// BuilderRevisionConflict is a 409 revision_conflict from a builder write or
// share-preview creation whose expected revision is stale.
type BuilderRevisionConflict struct {
	Detail          string        `json:"detail"`
	Code            string        `json:"code"`
	CurrentRevision int64         `json:"currentRevision"`
	UpdatedBy       *BuilderStaff `json:"updatedBy"`
	UpdatedAt       string        `json:"updatedAt"`
}

func (e *BuilderRevisionConflict) Error() string {
	return fmt.Sprintf("django: builder revision conflict (current %d): %s",
		e.CurrentRevision, e.Detail)
}

func (e *BuilderRevisionConflict) Unwrap() error { return ErrConflict }

// BuilderDocumentInvalid is a 400 invalid_document listing every problem
// Django found in the draft or preview request.
type BuilderDocumentInvalid struct {
	Detail   string           `json:"detail"`
	Code     string           `json:"code"`
	Problems []BuilderProblem `json:"errors"`
}

func (e *BuilderDocumentInvalid) Error() string {
	return fmt.Sprintf("django: invalid builder document (%d problem(s)): %s",
		len(e.Problems), e.Detail)
}

func (e *BuilderDocumentInvalid) Unwrap() error { return ErrValidation }

func decodeBuilderErr(err error) error {
	apiErr, ok := errors.AsType[*APIError](err)
	if !ok {
		return err
	}
	if errors.Is(err, ErrConflict) && apiErr.Code == CodeRevisionConflict {
		var c BuilderRevisionConflict
		if json.Unmarshal(apiErr.Body, &c) == nil && c.Code == CodeRevisionConflict {
			return &c
		}
	}
	if errors.Is(err, ErrValidation) && apiErr.Code == CodeInvalidDocument {
		var inv BuilderDocumentInvalid
		if json.Unmarshal(apiErr.Body, &inv) == nil && inv.Code == CodeInvalidDocument {
			return &inv
		}
	}
	return err
}

func builderIfMatchHeaders(auth Auth, revision int64) map[string]string {
	h := auth.headers()
	h["If-Match"] = fmt.Sprintf(`"%d"`, revision)
	return h
}

func (c *Client) BuilderDocuments(
	ctx context.Context, host, lang string, auth Auth,
	kind string, page, pageSize int,
) (*Page[BuilderDocumentSummary], error) {
	q := url.Values{}
	if kind != "" {
		q.Set("kind", kind)
	}
	if page > 0 {
		q.Set("page", strconv.Itoa(page))
	}
	if pageSize > 0 {
		q.Set("pageSize", strconv.Itoa(pageSize))
	}
	var out Page[BuilderDocumentSummary]
	err := c.get(ctx, request{
		path:     "/builder/documents",
		host:     host,
		language: lang,
		query:    q,
		headers:  auth.headers(),
		out:      &out,
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) BuilderDocument(
	ctx context.Context, host, lang string, auth Auth, key string,
) (*BuilderDocumentDetail, error) {
	var out BuilderDocumentDetail
	err := c.get(ctx, request{
		path:     "/builder/documents/{key}",
		rawPath:  "/builder/documents/" + url.PathEscape(key),
		host:     host,
		language: lang,
		headers:  auth.headers(),
		out:      &out,
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) SaveBuilderDraft(
	ctx context.Context, host, lang string, auth Auth, key string,
	revision int64, body BuilderDraftWrite,
) (*BuilderDocumentDetail, error) {
	var out BuilderDocumentDetail
	err := c.send(ctx, http.MethodPut, request{
		path:     "/builder/documents/{key}/draft",
		rawPath:  "/builder/documents/" + url.PathEscape(key) + "/draft",
		host:     host,
		language: lang,
		headers:  builderIfMatchHeaders(auth, revision),
		body:     body,
		out:      &out,
	})
	if err != nil {
		return nil, decodeBuilderErr(err)
	}
	return &out, nil
}

func (c *Client) BuilderVersions(
	ctx context.Context, host, lang string, auth Auth, key string,
	pageSize int,
) (*Page[BuilderVersion], error) {
	q := url.Values{}
	if pageSize > 0 {
		q.Set("pageSize", strconv.Itoa(pageSize))
	}
	var out Page[BuilderVersion]
	err := c.get(ctx, request{
		path:     "/builder/documents/{key}/versions",
		rawPath:  "/builder/documents/" + url.PathEscape(key) + "/versions",
		host:     host,
		language: lang,
		query:    q,
		headers:  auth.headers(),
		out:      &out,
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) RestoreBuilderVersion(
	ctx context.Context, host, lang string, auth Auth, key string,
	number, revision int64,
) (*BuilderDocumentDetail, error) {
	var out BuilderDocumentDetail
	err := c.send(ctx, http.MethodPost, request{
		path: "/builder/documents/{key}/versions/{number}/restore",
		rawPath: fmt.Sprintf("/builder/documents/%s/versions/%d/restore",
			url.PathEscape(key), number),
		host:     host,
		language: lang,
		headers:  builderIfMatchHeaders(auth, revision),
		out:      &out,
	})
	if err != nil {
		return nil, decodeBuilderErr(err)
	}
	return &out, nil
}

func (c *Client) BuilderCatalogue(
	ctx context.Context, host, lang string, auth Auth,
) (*BuilderCatalogue, error) {
	var out BuilderCatalogue
	err := c.get(ctx, request{
		path:     "/builder/catalogue",
		host:     host,
		language: lang,
		headers:  auth.headers(),
		out:      &out,
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) BuilderPublishCheck(
	ctx context.Context, host, lang string, auth Auth,
	body BuilderPublishCheckRequest,
) (*BuilderPublishCheckResult, error) {
	var out BuilderPublishCheckResult
	err := c.send(ctx, http.MethodPost, request{
		path:     "/builder/publish/check",
		host:     host,
		language: lang,
		headers:  auth.headers(),
		body:     body,
		out:      &out,
	})
	if err != nil {
		return nil, decodeBuilderErr(err)
	}
	return &out, nil
}

func (c *Client) BuilderLinkSearch(
	ctx context.Context, host, lang string, auth Auth,
	query, kinds, locale string,
) (*BuilderLinkSearchResult, error) {
	q := url.Values{}
	if query != "" {
		q.Set("q", query)
	}
	if kinds != "" {
		q.Set("kinds", kinds)
	}
	if locale != "" {
		q.Set("locale", locale)
	}
	var out BuilderLinkSearchResult
	err := c.get(ctx, request{
		path:     "/builder/link-search",
		host:     host,
		language: lang,
		query:    q,
		headers:  auth.headers(),
		out:      &out,
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) BuilderMedia(
	ctx context.Context, host, lang string, auth Auth,
	search string, page, pageSize int,
) (*Page[BuilderMediaAsset], error) {
	q := url.Values{}
	if search != "" {
		q.Set("search", search)
	}
	if page > 0 {
		q.Set("page", strconv.Itoa(page))
	}
	if pageSize > 0 {
		q.Set("pageSize", strconv.Itoa(pageSize))
	}
	var out Page[BuilderMediaAsset]
	err := c.get(ctx, request{
		path:     "/builder/media",
		host:     host,
		language: lang,
		query:    q,
		headers:  auth.headers(),
		out:      &out,
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) CreateBuilderPreviewLink(
	ctx context.Context, host, lang string, auth Auth,
	body BuilderPreviewLinkCreate,
) (*BuilderPreviewLinkCreated, error) {
	var out BuilderPreviewLinkCreated
	err := c.send(ctx, http.MethodPost, request{
		path:     "/builder/preview-links",
		host:     host,
		language: lang,
		headers:  auth.headers(),
		body:     body,
		out:      &out,
	})
	if err != nil {
		return nil, decodeBuilderErr(err)
	}
	return &out, nil
}

// BuilderStaffSession is who a builder session token belongs to, read
// again now (GET /builder/staff-session): the page editor's session the
// editor's assistant runs for.
type BuilderStaffSession struct {
	Staff BuilderSessionStaff `json:"staff"`
}

// BuilderSessionStaff is the person behind a builder session: their id
// and their role in the store (Django's TenantMembershipRole values, or
// "superuser").
type BuilderSessionStaff struct {
	ID   int64  `json:"id"`
	Role string `json:"role"`
}

// BuilderStaffSession verifies an editor's session token. Django answers
// 401 for a token that is no session (expired, ended) and 403 for a person
// who no longer holds a role in the store.
func (c *Client) BuilderStaffSession(
	ctx context.Context, host, lang string, auth Auth,
) (*BuilderStaffSession, error) {
	var out BuilderStaffSession
	err := c.get(ctx, request{
		path:     "/builder/staff-session",
		host:     host,
		language: lang,
		headers:  auth.headers(),
		out:      &out,
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// BuilderBrandGuideLanguage is one language's writing guidance from
// GET /builder/brand-guide; readers treat the zero value as not set.
type BuilderBrandGuideLanguage struct {
	About    string   `json:"about"`
	Tone     string   `json:"tone"`
	Avoid    string   `json:"avoid"`
	Examples []string `json:"examples"`
}

// BuilderBrandGuide is the store's brand guide from GET /builder/brand-guide.
// Only the fields the gateway reads are decoded; limits, updatedAt and
// updatedBy belong to the editor's settings panel.
type BuilderBrandGuide struct {
	Revision        int64                                `json:"revision"`
	FormOfAddress   string                               `json:"formOfAddress"`
	NeverTranslate  []string                             `json:"neverTranslate"`
	Languages       map[string]BuilderBrandGuideLanguage `json:"languages"`
	ServedLanguages []string                             `json:"servedLanguages"`
}

// GetBrandGuide reads the store's brand guide. When no guide has been saved
// yet, Django answers 200 with Revision 0 and empty Languages.
func (c *Client) GetBrandGuide(
	ctx context.Context, host, lang string, auth Auth,
) (*BuilderBrandGuide, error) {
	var out BuilderBrandGuide
	err := c.get(ctx, request{
		path:     "/builder/brand-guide",
		host:     host,
		language: lang,
		headers:  auth.headers(),
		out:      &out,
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// BuilderBrainRef is a reference returned by GET /builder/brain/search and
// GET /builder/brain/reviews: a valid builder link setting ({ref: ...}).
type BuilderBrainRef struct {
	Kind string          `json:"kind"`
	ID   json.RawMessage `json:"id" contract:"untyped"`
}

// BuilderBrainHit is one hit from GET /builder/brain/search.
type BuilderBrainHit struct {
	Kind    string          `json:"kind"`
	Ref     BuilderBrainRef `json:"ref"`
	Title   string          `json:"title"`
	Snippet string          `json:"snippet"`
	Locale  string          `json:"locale"`
	Source  string          `json:"source,omitempty"`
}

// BuilderBrainSearchResult is the response of GET /builder/brain/search.
type BuilderBrainSearchResult struct {
	Kinds   []string          `json:"kinds"`
	Results []BuilderBrainHit `json:"results"`
}

// BuilderBrainSearch runs one federated search over the store's products,
// blog posts, released builder pages and content pages.
func (c *Client) BuilderBrainSearch(
	ctx context.Context, host, lang string, auth Auth,
	query, kinds, locale string, limit *int,
) (*BuilderBrainSearchResult, error) {
	q := url.Values{}
	q.Set("q", query)
	if kinds != "" {
		q.Set("kinds", kinds)
	}
	if locale != "" {
		q.Set("locale", locale)
	}
	if limit != nil {
		q.Set("limit", strconv.Itoa(*limit))
	}
	var out BuilderBrainSearchResult
	err := c.get(ctx, request{
		path:     "/builder/brain/search",
		host:     host,
		language: lang,
		query:    q,
		headers:  auth.headers(),
		out:      &out,
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// BuilderBrainReviewExcerpt is one redacted customer review excerpt from
// GET /builder/brain/reviews.
type BuilderBrainReviewExcerpt struct {
	Rating  float64         `json:"rating"`
	Text    string          `json:"text"`
	Locale  string          `json:"locale"`
	Month   string          `json:"month"`
	Product BuilderBrainRef `json:"product"`
}

// BuilderBrainReviewSummary is the response of GET /builder/brain/reviews.
type BuilderBrainReviewSummary struct {
	Count        int                         `json:"count"`
	Average      *float64                    `json:"average"`
	Distribution map[string]int              `json:"distribution"`
	Excerpts     []BuilderBrainReviewExcerpt `json:"excerpts"`
}

// BuilderBrainReviews reads approved, published review aggregates and
// redacted excerpts for visible products.
func (c *Client) BuilderBrainReviews(
	ctx context.Context, host, lang string, auth Auth,
	product *int64, query, locale string,
) (*BuilderBrainReviewSummary, error) {
	q := url.Values{}
	if product != nil {
		q.Set("product", strconv.FormatInt(*product, 10))
	}
	if query != "" {
		q.Set("q", query)
	}
	if locale != "" {
		q.Set("locale", locale)
	}
	var out BuilderBrainReviewSummary
	err := c.get(ctx, request{
		path:     "/builder/brain/reviews",
		host:     host,
		language: lang,
		query:    q,
		headers:  auth.headers(),
		out:      &out,
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}
