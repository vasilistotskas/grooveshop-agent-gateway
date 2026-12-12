package adminmcp

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/mcptool"
)

const (
	// pageKeyPrefix starts the key of a page; the other documents (the
	// theme, groups, templates) are fixed and never created by an app.
	pageKeyPrefix = "page:"
	// pageTitlePointer is the page setting create_page's title is written
	// to: the page's SEO title, the one the editor's new-page form asks for.
	pageTitlePointer = "/seoTitle"
	// codeTooManyPages is Django's problem when a store holds the most
	// pages it may (BUILDER_MAX_PAGES).
	codeTooManyPages = "too_many_pages"
	codeInvalidKey   = "invalid_key"
)

// servedSlug is a slug the storefront serves and Django keeps: lowercase
// letters, digits and hyphens (customPageSlug.ts), starting with a letter or
// digit and 1 to 64 long (Django's document key), checked before any call.
var servedSlug = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

// answeredSegments are the first path segments something other than a
// custom page answers on a storefront host: a page keyed after one is
// never served at /<slug>. Mirrors RESERVED_SEGMENTS and SUPPORTED_LOCALES
// of the storefront's isCustomPageSlug (shared/utils/customPageSlug.ts),
// which the gateway cannot read; the storefront's code wins. The page
// types a static route renders (STATIC_LAYOUT_ROUTES) are not copied: the
// store's catalogue lists them as its templates, and slugServed reads
// those. Django's key pattern refuses none of this (django#1011).
var answeredSegments = map[string]struct{}{
	// app/pages
	"about": {}, "alerts": {}, "account": {}, "blog": {}, "cart": {},
	"checkout": {}, "contact": {}, "cookies-policy": {}, "email": {},
	"feedback": {}, "gift-cards": {}, "info": {}, "loyalty-program": {},
	"newsletter": {}, "offers": {}, "privacy-policy": {}, "products": {},
	"return-policy": {}, "search": {}, "terms-of-use": {}, "vision": {},
	"what-is-microlearning": {}, "why-microlearning": {},
	// server/routes and server/api
	"auth": {}, "api": {},
	// public/
	"img": {}, "maps": {}, "platform-favicon": {}, "screenshots": {},
	// the agent gateway
	"acp": {}, "chat": {}, "feeds": {}, "mcp": {},
	// the locale prefixes
	"el": {}, "en": {},
}

// slugServed is isCustomPageSlug: whether the storefront serves a page
// with this slug at /<slug>. templates are the catalogue's, the page types
// that have a route of their own.
func slugServed(slug string, templates []string) bool {
	_, taken := answeredSegments[slug]
	return servedSlug.MatchString(slug) && !taken &&
		!slices.Contains(templates, slug)
}

type CreatePageIn struct {
	Key      string            `json:"key" jsonschema:"the new page's key: page: and a slug of lowercase letters, digits and hyphens, e.g. page:delivery"`
	Title    map[string]string `json:"title" jsonschema:"the page's title (its SEO title, at most 70 characters) in each of get_page's languages: the store's base language and every one it serves, e.g. {\"el\":\"...\",\"en\":\"...\"}"`
	Sections []NewSectionIn    `json:"sections,omitempty" jsonschema:"the page's first sections, in order, each as add_section takes one (type, settings, texts, blocks)"`
}

type CreatePageOut struct {
	Page     string        `json:"page"`
	Revision int64         `json:"revision"`
	Path     string        `json:"path"`
	Sections []OutlineNode `json:"sections"`
	Next     string        `json:"next"`
}

func (h *handlers) createPage(
	ctx context.Context, _ *mcp.CallToolRequest, in CreatePageIn,
) (*mcp.CallToolResult, CreatePageOut, error) {
	t, _, p, err := h.pagesCall(ctx, ScopeBuilderWrite)
	if err != nil {
		return nil, CreatePageOut{}, err
	}
	if !strings.HasPrefix(in.Key, pageKeyPrefix) {
		return nil, CreatePageOut{}, &mcptool.ToolError{
			Code: mcptool.CodeInvalid,
			Problems: []mcptool.Problem{{
				Path:    "/key",
				Code:    codeInvalidKey,
				Message: "a new page's key starts with page:",
			}},
			Hint: invalidKeyHint,
		}
	}
	cat, err := h.catalogue(ctx, t, p)
	if err != nil {
		return nil, CreatePageOut{}, h.upstreamErr(ctx, err, "catalogue not found")
	}
	if slug, ok := strings.CutPrefix(in.Key, pageKeyPrefix); ok && !slugServed(slug, cat.templates) {
		return nil, CreatePageOut{}, &mcptool.ToolError{
			Code: mcptool.CodeInvalid,
			Problems: []mcptool.Problem{{
				Path: "/key",
				Code: codeInvalidKey,
				Message: fmt.Sprintf("the storefront cannot serve a page at /%s: "+
					"a slug is lowercase letters, digits and hyphens only, and "+
					"not an address the store already answers (its own routes, "+
					"a language code, or a page type such as home)", slug),
			}},
			Hint: invalidKeyHint,
		}
	}
	kind := cat.documentKinds["page"]
	if kind == nil {
		return nil, CreatePageOut{}, catalogueBrokenErr(
			"the store's catalogue has no page settings; nothing was saved; retry shortly")
	}

	draft := &draftDoc{
		Settings: map[string]any{},
		Sections: map[string]*draftNode{},
		Order:    []string{},
	}
	i18n := draftI18n{}
	if probs, err := writeTitle(cat, kind, in.Title, draft.Settings, i18n); err != nil {
		return nil, CreatePageOut{}, err
	} else if len(probs) > 0 {
		return nil, CreatePageOut{}, &mcptool.ToolError{
			Code:     mcptool.CodeInvalid,
			Problems: probs,
			Hint: "give the title in every language get_page would list " +
				"for this store (the base language and each it serves), " +
				"within 70 characters",
		}
	}

	if limit := childLimit(cat, nil); limit > 0 && len(in.Sections) > limit {
		return nil, CreatePageOut{}, &mcptool.ToolError{
			Code: mcptool.CodeInvalid,
			Problems: []mcptool.Problem{{
				Path:    "/sections",
				Code:    "too_many_blocks",
				Message: fmt.Sprintf("a page holds at most %d sections", limit),
			}},
			Hint: "a page cannot hold more sections than this, however they are added: combine or drop sections",
		}
	}
	used := map[string]struct{}{}
	for i, spec := range in.Sections {
		at := "/sections/" + strconv.Itoa(i)
		var b *catalogueBlock
		cat, b, err = h.sectionBlock(ctx, t, p, cat, spec.Type, "/type")
		if err != nil {
			return nil, CreatePageOut{}, within(at, err)
		}
		if !slices.Contains(b.Kinds, "section") ||
			!placementAllowed(b.Groups, b.Templates, in.Key) {
			return nil, CreatePageOut{}, &mcptool.ToolError{
				Code: mcptool.CodeInvalid,
				Problems: []mcptool.Problem{{
					Path: at + "/type",
					Code: "block_not_allowed_here",
					Message: fmt.Sprintf("block %q cannot be placed as a top-level section in %q",
						spec.Type, in.Key),
				}},
				Hint: "call list_blocks for a page to see allowed sections",
			}
		}
		id, node, err := newSection(cat, b, spec, used, i18n)
		if err != nil {
			return nil, CreatePageOut{}, within(at, err)
		}
		draft.Sections[id] = node
		draft.Order = append(draft.Order, id)
	}

	outline := make([]OutlineNode, 0, len(draft.Order))
	for _, id := range draft.Order {
		node, err := h.outlineNode(ctx, t, p, cat, id, draft.Sections[id], i18n)
		if err != nil {
			return nil, CreatePageOut{}, err
		}
		outline = append(outline, node)
	}
	saved, err := h.saveDraft(ctx, t, p, in.Key, newDocumentRevision, draft, i18n)
	if err != nil {
		return nil, CreatePageOut{}, h.createPageErr(ctx, err)
	}
	out := CreatePageOut{
		Page:     in.Key,
		Revision: saved.DraftRevision,
		Sections: outline,
		Next: "a draft only: nothing is live and an app cannot publish it. " +
			"Add the rest with add_section from this revision, check it " +
			"with check_page, and share it with preview_link; a person " +
			"publishes it in the editor.",
	}
	out.Path = "/" + strings.TrimPrefix(in.Key, pageKeyPrefix)
	out.Next += " Once published it is served at " + out.Path + "."
	return nil, out, nil
}

// newDocumentRevision is the If-Match of a document that does not exist
// yet (Django's NEW_DOCUMENT_REVISION): a save against it creates the page.
const newDocumentRevision = 0

const invalidKeyHint = "a page's key is page: and a slug of 1 to 64 " +
	"lowercase letters, digits and hyphens, starting with a letter or " +
	"digit, that is not a route, language code or page type the store " +
	"already answers (blog, cart, home, en...): the page is served at /<slug>"

// writeTitle puts title (language to text, the page's SEO title) into the
// page's settings and its overlay, owing every language a text is written
// in, and checks it against the page kind's schema as a save is. The
// problems it answers name the caller's own field, /title.
func writeTitle(
	cat *parsedCatalogue, kind *catalogueDocumentKind,
	title map[string]string, settings map[string]any, i18n draftI18n,
) ([]mcptool.Problem, error) {
	var probs []mcptool.Problem
	for _, lang := range cat.requiredLanguages() {
		if strings.TrimSpace(title[lang]) == "" {
			probs = append(probs, mcptool.Problem{
				Path:    "/title/" + lang,
				Code:    "missing_language",
				Message: fmt.Sprintf("the title is owed in %q", lang),
			})
		}
	}
	if len(probs) > 0 {
		return probs, nil
	}
	texts := map[string]map[string]string{pageTitlePointer: title}
	if applied := applyTexts(documentNodeID, settings, i18n, texts,
		kind.Translatable, cat.languages.Base, cat.languages.Overlays); len(applied) > 0 {
		for i := range applied {
			applied[i].Path = "/title"
		}
		return applied, nil
	}
	const schemaKey = "kind:page"
	found, err := cat.validateSettings(schemaKey, kind.Schema, settings)
	if err != nil {
		return nil, catalogueBrokenErr(
			"the store's page catalogue has an invalid schema; nothing was saved; retry shortly")
	}
	overlay, err := validateOverlayTexts(cat, schemaKey, kind.Schema,
		settings, documentNodeID, i18n, texts, cat.languages.Base)
	if err != nil {
		return nil, catalogueBrokenErr(
			"the store's page catalogue has an invalid schema; nothing was saved; retry shortly")
	}
	for _, pr := range append(found, overlay...) {
		switch {
		case pr.Path == pageTitlePointer:
			pr.Path = "/title/" + cat.languages.Base
		case strings.HasPrefix(pr.Path, "/texts/"+escapePointerToken(pageTitlePointer)+"/"):
			pr.Path = "/title/" + pr.Path[strings.LastIndex(pr.Path, "/")+1:]
		}
		probs = append(probs, pr)
	}
	return probs, nil
}

// within names the problems of err (a refusal of one section) by that
// section's place in the page, where the caller wrote it.
func within(at string, err error) error {
	te, ok := errors.AsType[*mcptool.ToolError](err)
	if !ok {
		return err
	}
	for i := range te.Problems {
		te.Problems[i].Path = at + te.Problems[i].Path
	}
	return te
}

// createPageErr is upstreamErr for the save that creates a page: a 409 is
// a key in use, not a stale revision, and the store's page limit and a key
// it refuses say what to do about them.
func (h *handlers) createPageErr(ctx context.Context, err error) error {
	if c, ok := errors.AsType[*django.BuilderRevisionConflict](err); ok {
		return &mcptool.ToolError{
			Code: mcptool.CodeConflict,
			Hint: fmt.Sprintf("a page with this key already exists (at "+
				"revision %d): choose another key, or work on that page "+
				"with get_page and add_section; nothing was saved",
				c.CurrentRevision),
		}
	}
	err = h.upstreamErr(ctx, err, "page not found; call list_pages")
	te, ok := errors.AsType[*mcptool.ToolError](err)
	if !ok {
		return err
	}
	for _, pr := range te.Problems {
		switch pr.Code {
		case codeTooManyPages:
			te.Hint = "the store has as many pages as it may hold; tell the " +
				"person: a page they no longer need can be deleted in the " +
				"editor (an app cannot delete one); or add to an existing " +
				"page with get_page and add_section; nothing was saved"
		case codeInvalidKey:
			te.Hint = invalidKeyHint
		}
	}
	return err
}
