package adminmcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/mcptool"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/tenant"
)

const (
	listPagesPageSize = 100
	listPagesMaxPages = 20
)

func staffName(s *django.BuilderStaff) *mcptool.Untrusted {
	if s == nil {
		return nil
	}
	return mcptool.MarkUntrusted("staff", s.Name)
}

func (h *handlers) catalogue(
	ctx context.Context, t *tenant.Tenant, p pages,
) (*parsedCatalogue, error) {
	return h.cats.get(ctx, p, t.SchemaName)
}

func (h *handlers) outlineNode(
	ctx context.Context, t *tenant.Tenant, p pages,
	cat *parsedCatalogue, id string, n *draftNode, i18n draftI18n,
) (OutlineNode, error) {
	built, unknown := buildOutlineNode(id, n, i18n, cat, cat.languages.Base)
	if len(unknown) == 0 {
		return built, nil
	}
	// Refetched once: a cached catalogue may predate a storefront deploy.
	cat, err := h.cats.refresh(ctx, p, t.SchemaName, cat)
	if err != nil {
		return OutlineNode{}, h.upstreamErr(ctx, err, "catalogue not found")
	}
	built, unknown = buildOutlineNode(id, n, i18n, cat, cat.languages.Base)
	if len(unknown) == 0 {
		return built, nil
	}
	return OutlineNode{}, notOfferedErr(unknown)
}

// blockDef answers the catalogue entry of bare after refetching the
// catalogue once (a cached copy may predate a storefront deploy); a type
// still missing is one the store does not offer.
func (h *handlers) blockDef(
	ctx context.Context, t *tenant.Tenant, p pages,
	seen *parsedCatalogue, bare string,
) (*parsedCatalogue, *catalogueBlock, error) {
	cat, b, err := h.offeredBlock(ctx, t, p, seen, bare)
	if err != nil {
		return nil, nil, err
	}
	if b == nil {
		return nil, nil, notOfferedErr([]string{bare})
	}
	return cat, b, nil
}

// offeredBlock is the catalogue entry of the block type bare, read again
// when seen does not hold it (a feature switched on since); nil when the
// store does not offer it.
func (h *handlers) offeredBlock(
	ctx context.Context, t *tenant.Tenant, p pages,
	seen *parsedCatalogue, bare string,
) (*parsedCatalogue, *catalogueBlock, error) {
	if b := seen.byType[bare]; b != nil {
		return seen, b, nil
	}
	cat, err := h.cats.refresh(ctx, p, t.SchemaName, seen)
	if err != nil {
		return nil, nil, h.upstreamErr(ctx, err, "catalogue not found")
	}
	return cat, cat.byType[bare], nil
}

// notOfferedErr refuses a write on a block the store does not offer (its
// feature is off, or the storefront no longer defines it): Django would
// refuse the save too, and only removing the block changes that.
func notOfferedErr(types []string) *mcptool.ToolError {
	probs := make([]mcptool.Problem, 0, len(types))
	for _, bt := range types {
		probs = append(probs, mcptool.Problem{
			Path:    "/id",
			Code:    "block_not_offered",
			Message: fmt.Sprintf("this store does not offer block type %q", bt),
		})
	}
	return &mcptool.ToolError{
		Code:     mcptool.CodeInvalid,
		Problems: probs,
		Hint: "the block's store feature is off or the storefront no longer " +
			"defines it; remove it with remove_section, or ask the person " +
			"to switch the feature on; nothing was saved",
	}
}

// refuseStaticPart refuses moving or removing the node id at loc when it
// is a static part of its parent: the section draws it in its own place,
// and Django refuses a section without it (static_child_missing). Under a
// parent the store does not offer, whose parts the catalogue no longer
// names, any child is refused, pointing at the parent, which can go.
func (h *handlers) refuseStaticPart(
	ctx context.Context, t *tenant.Tenant, p pages, loc *nodeLoc, id string,
) error {
	if loc.parent == nil {
		return nil
	}
	cat, err := h.catalogue(ctx, t, p)
	if err != nil {
		return h.upstreamErr(ctx, err, "catalogue not found")
	}
	parentType := bareBlockType(loc.parent.Type)
	_, parent, err := h.offeredBlock(ctx, t, p, cat, parentType)
	if err != nil {
		return err
	}
	if parent == nil {
		return &mcptool.ToolError{
			Code: mcptool.CodeInvalid,
			Problems: []mcptool.Problem{{
				Path: "/id",
				Code: "parent_not_offered",
				Message: fmt.Sprintf("%q is inside %q, a %q block this "+
					"store does not offer", id, loc.parentID, parentType),
			}},
			Hint: fmt.Sprintf("remove %q as a whole with remove_section, "+
				"or ask the person to switch its feature on; nothing was "+
				"saved", loc.parentID),
		}
	}
	slot := parent.staticSlot(loc.parentID, id)
	if slot == "" {
		return nil
	}
	return &mcptool.ToolError{
		Code: mcptool.CodeInvalid,
		Problems: []mcptool.Problem{{
			Path: "/id",
			Code: "static_part",
			Message: fmt.Sprintf("%q is the %s part of its section: it can "+
				"be hidden, never moved or removed", id, slot),
		}},
		Hint: "hide it with update_section and disabled: true, or move or " +
			"remove its whole section; nothing was saved",
	}
}

func (h *handlers) saveDraft(
	ctx context.Context, t *tenant.Tenant, p pages, page string,
	revision int64, draft *draftDoc, i18n draftI18n,
) (*django.BuilderDocumentDetail, error) {
	draftRaw, err := json.Marshal(draft)
	if err != nil {
		return nil, err
	}
	i18nRaw, err := json.Marshal(i18n)
	if err != nil {
		return nil, err
	}
	saved, err := p.SaveBuilderDraft(ctx, page, revision,
		django.BuilderDraftWrite{Draft: draftRaw, I18n: i18nRaw})
	if err != nil {
		if isStaleCatalogueErr(err) {
			h.cats.drop(t.SchemaName)
		}
		return nil, err
	}
	return saved, nil
}

// --- Read tools ---

type ListPagesIn struct {
	Kind string `json:"kind,omitempty" jsonschema:"optional filter: page, template, group or theme"`
}

type PageSummary struct {
	Key                   string             `json:"key"`
	Kind                  string             `json:"kind"`
	Revision              int64              `json:"revision"`
	Published             bool               `json:"published"`
	HasUnpublishedChanges bool               `json:"hasUnpublishedChanges"`
	UpdatedAt             string             `json:"updatedAt"`
	UpdatedBy             *mcptool.Untrusted `json:"updatedBy"`
}

type ListPagesOut struct {
	Pages     []PageSummary `json:"pages"`
	Truncated bool          `json:"truncated,omitempty"`
}

func (h *handlers) listPages(
	ctx context.Context, _ *mcp.CallToolRequest, in ListPagesIn,
) (*mcp.CallToolResult, ListPagesOut, error) {
	t, lang, staff, err := h.call(ctx, ScopeBuilderRead)
	if err != nil {
		return nil, ListPagesOut{}, err
	}
	out := ListPagesOut{Pages: []PageSummary{}}
	for pageNum := 1; ; pageNum++ {
		page, err := h.deps.Django.BuilderDocuments(
			ctx, t.Domain, lang, django.Bearer(staff.Bearer), in.Kind, pageNum, listPagesPageSize)
		if err != nil {
			return nil, ListPagesOut{}, h.upstreamErr(ctx, err, "no pages found")
		}
		for _, d := range page.Results {
			out.Pages = append(out.Pages, PageSummary{
				Key:                   d.Key,
				Kind:                  d.Kind,
				Revision:              d.DraftRevision,
				Published:             d.PublishedVersion != nil,
				HasUnpublishedChanges: d.HasUnpublishedChanges,
				UpdatedAt:             d.UpdatedAt,
				UpdatedBy:             staffName(d.UpdatedBy),
			})
		}
		hasMore := (page.TotalPages > 0 && pageNum < page.TotalPages) ||
			(page.TotalPages == 0 && int64(len(out.Pages)) < page.Count)
		if !hasMore || len(page.Results) == 0 {
			break
		}
		if pageNum >= listPagesMaxPages {
			out.Truncated = true
			break
		}
	}
	return nil, out, nil
}

type PageIn struct {
	Page string `json:"page" jsonschema:"document key: page:<slug>, template:<name>, group:<name> or theme"`
}

type OutlineNode struct {
	ID       string                                   `json:"id"`
	Type     string                                   `json:"type"`
	Disabled bool                                     `json:"disabled"`
	Settings map[string]any                           `json:"settings"`
	Texts    map[string]map[string]*mcptool.Untrusted `json:"texts"`
	Blocks   []any                                    `json:"blocks"`
	// Slot names the static part of its parent this block is: made with
	// its section, it can be hidden, never removed or moved.
	Slot string `json:"slot,omitempty" jsonschema:"this block is its section's fixed part in this slot (e.g. secondaryButton is the second button): change it with update_section and set_texts by its id, hide it with disabled, never remove or move it"`
	// AnchorOf is the block's own (catalogueBlock.AnchorOf).
	AnchorOf []string `json:"anchorOf,omitempty" jsonschema:"working part of the named page or of the store's header or footer (both appear on every page). Keep it visible exactly once. It may move"`
	// Unavailable marks a block this store does not offer (its feature is
	// off, or the storefront no longer defines it), shown without its copy.
	Unavailable bool `json:"unavailable,omitempty" jsonschema:"this store does not offer the block type (feature off or no longer defined); only remove_section can change it"`
}

type PageOutlineOut struct {
	Key               string                                   `json:"key"`
	Kind              string                                   `json:"kind"`
	Revision          int64                                    `json:"revision"`
	DefaultLanguage   string                                   `json:"defaultLanguage"`
	Languages         []string                                 `json:"languages" jsonschema:"the draft's base language and each language the store serves: write every text you add or change in each"`
	OptionalLanguages []string                                 `json:"optionalLanguages" jsonschema:"languages the store does not serve: a text may be written in them but never needs to be"`
	UpdatedAt         string                                   `json:"updatedAt"`
	UpdatedBy         *mcptool.Untrusted                       `json:"updatedBy"`
	Settings          map[string]any                           `json:"settings"`
	Texts             map[string]map[string]*mcptool.Untrusted `json:"texts"`
	Sections          []OutlineNode                            `json:"sections"`
}

func (h *handlers) getPage(
	ctx context.Context, _ *mcp.CallToolRequest, in PageIn,
) (*mcp.CallToolResult, PageOutlineOut, error) {
	t, _, p, err := h.pagesCall(ctx, ScopeBuilderRead)
	if err != nil {
		return nil, PageOutlineOut{}, err
	}
	doc, err := p.BuilderDocument(ctx, in.Page)
	if err != nil {
		return nil, PageOutlineOut{}, h.upstreamErr(ctx, err,
			"no page with that key; call list_pages to see available pages")
	}
	cat, err := h.catalogue(ctx, t, p)
	if err != nil {
		return nil, PageOutlineOut{}, h.upstreamErr(ctx, err, "catalogue not found")
	}
	draft, err := p.readDraft(doc.Draft)
	if err != nil {
		return nil, PageOutlineOut{}, h.upstreamErr(ctx, err, "could not read draft")
	}
	i18n, err := decodeI18n(doc.I18n)
	if err != nil {
		return nil, PageOutlineOut{}, h.upstreamErr(ctx, err, "could not read translations")
	}

	var docTranslatable []string
	if dk := cat.documentKinds[doc.Kind]; dk != nil {
		docTranslatable = dk.Translatable
	}
	docSettings, docTexts := splitSettingsAndTexts(
		documentNodeID, draft.Settings, i18n, docTranslatable, cat.languages.Base)

	outline := func(cat *parsedCatalogue) ([]OutlineNode, bool) {
		out := make([]OutlineNode, 0, len(draft.Order))
		complete := true
		for _, id := range draft.Order {
			if sec, ok := draft.Sections[id]; ok {
				built, unknown := buildOutlineNode(id, sec, i18n, cat, cat.languages.Base)
				complete = complete && len(unknown) == 0
				out = append(out, built)
			}
		}
		return out, complete
	}
	sections, complete := outline(cat)
	if !complete {
		// Refetched once: a cached catalogue may predate a storefront
		// deploy. A block still missing is one the store does not offer,
		// and comes back opaque, so the rest of the page stays readable.
		cat, err = h.cats.refresh(ctx, p, t.SchemaName, cat)
		if err != nil {
			return nil, PageOutlineOut{}, h.upstreamErr(ctx, err, "catalogue not found")
		}
		sections, _ = outline(cat)
	}
	return nil, PageOutlineOut{
		Key:               doc.Key,
		Kind:              doc.Kind,
		Revision:          doc.DraftRevision,
		DefaultLanguage:   cat.languages.Base,
		Languages:         cat.requiredLanguages(),
		OptionalLanguages: cat.optionalLanguages(),
		UpdatedAt:         doc.UpdatedAt,
		UpdatedBy:         staffName(doc.UpdatedBy),
		Settings:          docSettings,
		Texts:             docTexts,
		Sections:          sections,
	}, nil
}

type BlockChildrenSummary struct {
	Allowed  []string `json:"allowed"`
	MaxDepth *int     `json:"maxDepth,omitempty"`
}

type BlockSummary struct {
	Type         string               `json:"type"`
	Purpose      string               `json:"purpose,omitempty" jsonschema:"what the block looks like and when to use it"`
	Kinds        []string             `json:"kinds"`
	AnchorOf     []string             `json:"anchorOf,omitempty" jsonschema:"pages or groups whose working part this is. The store's header and footer appear on every page. Each document keeps its working part visible exactly once"`
	Children     BlockChildrenSummary `json:"children"`
	Limits       map[string]int       `json:"limits"`
	Translatable []string             `json:"translatable"`
	Refs         map[string]string    `json:"refs"`
	Presets      []string             `json:"presets"`
}

type DocumentKindSummary struct {
	Translatable []string `json:"translatable"`
}

// BlockGroup is a list of blocks that children.allowed names whole, as
// "@<name>".
type BlockGroup struct {
	Name    string `json:"name"`
	Count   int    `json:"count" jsonschema:"how many block types it holds"`
	Purpose string `json:"purpose"`
}

type ListBlocksIn struct {
	Page  string `json:"page" jsonschema:"document key: page:<slug>, template:<name>, group:<name> or theme"`
	Group string `json:"group,omitempty" jsonschema:"the name of one of groups, with or without its @, to list the blocks it holds instead of the page's sections"`
}

type ListBlocksOut struct {
	Blocks       []BlockSummary                `json:"blocks"`
	Groups       []BlockGroup                  `json:"groups,omitempty" jsonschema:"the lists of blocks that a children.allowed entry @<name> stands for, each listed by calling again with group"`
	DocumentKind DocumentKindSummary           `json:"documentKind"`
	Limits       django.BuilderCatalogueLimits `json:"limits"`
}

// reach is the block types a person can place starting with those of start:
// start itself, the types a block's children.allowed names one by one and
// the types of its fixed parts, at any depth. A group is not walked into:
// its name is in the second result, and a type reached only through it is
// not in the first. A deprecated type is in neither.
func (d *designCatalogue) reach(
	start []string,
) (types map[string]bool, groups map[string]bool) {
	types, groups = map[string]bool{}, map[string]bool{}
	queue := slices.Clone(start)
	for len(queue) > 0 {
		typ := queue[0]
		queue = queue[1:]
		b := d.byType[typ]
		if b == nil || b.Deprecated || types[typ] {
			continue
		}
		types[typ] = true
		for _, entry := range b.Children.Written {
			if name, isGroup := strings.CutPrefix(entry, groupPrefix); isGroup {
				groups[name] = true
				continue
			}
			queue = append(queue, entry)
		}
		queue = slices.AppendSeq(queue, maps.Values(b.Static))
	}
	return types, groups
}

// blockGroups are the groups named, in the order of their names.
func (d *designCatalogue) blockGroups(names map[string]bool) []BlockGroup {
	out := make([]BlockGroup, 0, len(names))
	for _, name := range slices.Sorted(maps.Keys(names)) {
		count := 0
		for _, typ := range d.groups[name] {
			if !d.byType[typ].Deprecated {
				count++
			}
		}
		out = append(out, BlockGroup{
			Name:  name,
			Count: count,
			Purpose: fmt.Sprintf("the blocks that go inside any block whose "+
				"children.allowed has %s%s, for what no section does: "+
				"list them with group %q", groupPrefix, name, name),
		})
	}
	return out
}

func (h *handlers) listBlocks(
	ctx context.Context, _ *mcp.CallToolRequest, in ListBlocksIn,
) (*mcp.CallToolResult, ListBlocksOut, error) {
	t, _, p, err := h.pagesCall(ctx, ScopeBuilderRead)
	if err != nil {
		return nil, ListBlocksOut{}, err
	}
	cat, err := h.catalogue(ctx, t, p)
	if err != nil {
		return nil, ListBlocksOut{}, h.upstreamErr(ctx, err, "catalogue not found")
	}

	// The sections this document may hold, or the blocks of one group, then
	// every block that goes inside them.
	var start []string
	if in.Group != "" {
		// children.allowed shows a group as "@<name>", so either is asked for.
		members, ok := cat.groups[strings.TrimPrefix(in.Group, groupPrefix)]
		if !ok {
			return nil, ListBlocksOut{}, unknownGroupErr(cat, in.Group)
		}
		start = members
	} else {
		for _, b := range cat.blocks {
			if slices.Contains(b.Kinds, "section") &&
				placementAllowed(&b, in.Page) {
				start = append(start, b.Type)
			}
		}
	}
	included, groups := cat.reach(start)

	blocks := make([]BlockSummary, 0, len(included))
	for _, b := range cat.blocks {
		if !included[b.Type] {
			continue
		}
		kinds := b.Kinds
		if kinds == nil {
			kinds = []string{}
		}
		allowed := b.Children.Written
		if allowed == nil {
			allowed = []string{}
		}
		translatable := b.Translatable
		if translatable == nil {
			translatable = []string{}
		}
		refs := b.Refs
		if refs == nil {
			refs = map[string]string{}
		}
		limits := b.Limits
		if limits == nil {
			limits = map[string]int{}
		}
		presets := make([]string, 0, len(b.Presets))
		for _, p := range b.Presets {
			presets = append(presets, p.ID)
		}
		blocks = append(blocks, BlockSummary{
			Type:         b.Type,
			Purpose:      b.Purpose,
			Kinds:        kinds,
			AnchorOf:     b.AnchorOf,
			Children:     BlockChildrenSummary{Allowed: allowed, MaxDepth: b.Children.MaxDepth},
			Limits:       limits,
			Translatable: translatable,
			Refs:         refs,
			Presets:      presets,
		})
	}

	kind, _ := parseDocumentKey(in.Page)
	docTranslatable := []string{}
	if dk := cat.documentKinds[kind]; dk != nil && dk.Translatable != nil {
		docTranslatable = dk.Translatable
	}
	return nil, ListBlocksOut{
		Blocks:       blocks,
		Groups:       cat.blockGroups(groups),
		DocumentKind: DocumentKindSummary{Translatable: docTranslatable},
		Limits:       cat.limits,
	}, nil
}

// unknownGroupErr refuses a group the catalogue does not have, naming
// those it has.
func unknownGroupErr(cat *parsedCatalogue, name string) *mcptool.ToolError {
	hint := "this store's blocks have no groups; leave group out"
	if len(cat.groups) > 0 {
		hint = "the groups are: " +
			strings.Join(slices.Sorted(maps.Keys(cat.groups)), ", ")
	}
	return &mcptool.ToolError{
		Code: mcptool.CodeInvalid,
		Problems: []mcptool.Problem{{
			Path:    "/group",
			Code:    "unknown_group",
			Message: fmt.Sprintf("no group is called %q", name),
		}},
		Hint: hint,
	}
}

type GetBlockIn struct {
	Type string `json:"type" jsonschema:"bare block type name, e.g. hero_banner or faq"`
}

type GetBlockOut struct {
	Type          string            `json:"type"`
	Purpose       string            `json:"purpose,omitempty" jsonschema:"what the block looks like and when to use it"`
	AnchorOf      []string          `json:"anchorOf,omitempty" jsonschema:"pages or groups whose working part this is. The store's header and footer appear on every page. Each document keeps its working part visible exactly once"`
	Version       int               `json:"version"`
	Schema        map[string]any    `json:"schema"`
	Translatable  []string          `json:"translatable"`
	Refs          map[string]string `json:"refs"`
	LinkRefs      []string          `json:"linkRefs"`
	Data          map[string]any    `json:"data,omitempty"`
	DefaultPreset map[string]any    `json:"defaultPreset,omitempty"`
	Parts         map[string]string `json:"parts,omitempty" jsonschema:"the block's fixed parts: slot name to the block type of the part in it; add_section makes them, and each can be hidden but never removed or moved"`
}

func (h *handlers) getBlock(
	ctx context.Context, _ *mcp.CallToolRequest, in GetBlockIn,
) (*mcp.CallToolResult, GetBlockOut, error) {
	t, _, p, err := h.pagesCall(ctx, ScopeBuilderRead)
	if err != nil {
		return nil, GetBlockOut{}, err
	}
	cat, err := h.catalogue(ctx, t, p)
	if err != nil {
		return nil, GetBlockOut{}, h.upstreamErr(ctx, err, "catalogue not found")
	}
	b, ok := cat.byType[in.Type]
	if !ok {
		// Refetched once: a block a storefront deploy or a feature just
		// switched on added is offered at once, not after the cache expires.
		cat, err = h.cats.refresh(ctx, p, t.SchemaName, cat)
		if err != nil {
			return nil, GetBlockOut{}, h.upstreamErr(ctx, err, "catalogue not found")
		}
		b, ok = cat.byType[in.Type]
	}
	if !ok {
		return nil, GetBlockOut{}, &mcptool.ToolError{
			Code: mcptool.CodeNotFound,
			Hint: "unknown block type; call list_blocks to see what this store offers",
		}
	}
	var schema map[string]any
	if len(b.Schema) == 0 {
		return nil, GetBlockOut{}, catalogueBrokenErr(
			"the store's block catalogue has no schema for this block; retry shortly")
	}
	if err := json.Unmarshal(b.Schema, &schema); err != nil || schema == nil {
		return nil, GetBlockOut{}, catalogueBrokenErr(
			"the store's block catalogue has an invalid schema; retry shortly")
	}
	if cat.icons != nil {
		noteIcons(schema)
	}
	translatable := b.Translatable
	if translatable == nil {
		translatable = []string{}
	}
	refs := b.Refs
	if refs == nil {
		refs = map[string]string{}
	}
	linkRefs := b.LinkRefs
	if linkRefs == nil {
		linkRefs = []string{}
	}
	var defPreset map[string]any
	if p := b.defaultPreset(); p != nil {
		raw, err := json.Marshal(p)
		if err != nil {
			return nil, GetBlockOut{}, catalogueBrokenErr(
				"the store's block catalogue has an invalid default preset; retry shortly")
		}
		if err := json.Unmarshal(raw, &defPreset); err != nil {
			return nil, GetBlockOut{}, catalogueBrokenErr(
				"the store's block catalogue has an invalid default preset; retry shortly")
		}
	}
	return nil, GetBlockOut{
		Type:          b.Type,
		Purpose:       b.Purpose,
		AnchorOf:      b.AnchorOf,
		Version:       b.Version,
		Schema:        schema,
		Translatable:  translatable,
		Refs:          refs,
		LinkRefs:      linkRefs,
		Data:          b.Data,
		DefaultPreset: defPreset,
		Parts:         b.Static,
	}, nil
}

type FindLinkTargetsIn struct {
	Query string   `json:"query" jsonschema:"text to search in label or slug"`
	Kinds []string `json:"kinds,omitempty" jsonschema:"optional filter: product, category, page, contentPage, blogPost, blogCategory"`
}

type LinkTarget struct {
	Kind  string             `json:"kind"`
	ID    any                `json:"id"`
	Label *mcptool.Untrusted `json:"label,omitempty"`
	Slug  string             `json:"slug"`
}

type FindLinkTargetsOut struct {
	Results []LinkTarget `json:"results"`
}

func decodeLinkTargetID(raw json.RawMessage) any {
	var n int64
	if json.Unmarshal(raw, &n) == nil {
		return n
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return strings.TrimSpace(string(raw))
}

func (h *handlers) findLinkTargets(
	ctx context.Context, _ *mcp.CallToolRequest, in FindLinkTargetsIn,
) (*mcp.CallToolResult, FindLinkTargetsOut, error) {
	_, lang, p, err := h.pagesCall(ctx, ScopeBuilderRead)
	if err != nil {
		return nil, FindLinkTargetsOut{}, err
	}
	res, err := p.BuilderLinkSearch(
		ctx, in.Query, strings.Join(in.Kinds, ","), lang)
	if err != nil {
		return nil, FindLinkTargetsOut{}, h.upstreamErr(ctx, err, "no link targets found")
	}
	out := FindLinkTargetsOut{Results: make([]LinkTarget, 0, len(res.Results))}
	for _, r := range res.Results {
		var label string
		if r.Label != nil {
			label = *r.Label
		}
		out.Results = append(out.Results, LinkTarget{
			Kind:  r.Kind,
			ID:    decodeLinkTargetID(r.ID),
			Label: mcptool.MarkUntrusted("store", label),
			Slug:  r.Slug,
		})
	}
	return nil, out, nil
}

type FindMediaIn struct {
	Query string `json:"query,omitempty" jsonschema:"search in file name or alt text"`
	Limit int    `json:"limit,omitempty" jsonschema:"maximum assets to return"`
}

type MediaAssetOut struct {
	ID     int64                         `json:"id"`
	Alt    map[string]*mcptool.Untrusted `json:"alt"`
	Width  int                           `json:"width"`
	Height int                           `json:"height"`
}

type FindMediaOut struct {
	Assets []MediaAssetOut `json:"assets"`
}

func (h *handlers) findMedia(
	ctx context.Context, _ *mcp.CallToolRequest, in FindMediaIn,
) (*mcp.CallToolResult, FindMediaOut, error) {
	_, _, p, err := h.pagesCall(ctx, ScopeBuilderRead)
	if err != nil {
		return nil, FindMediaOut{}, err
	}
	page, err := p.BuilderMedia(ctx, in.Query, 0, in.Limit)
	if err != nil {
		return nil, FindMediaOut{}, h.upstreamErr(ctx, err, "no media assets found")
	}
	out := FindMediaOut{Assets: make([]MediaAssetOut, 0, len(page.Results))}
	for _, a := range page.Results {
		alt := make(map[string]*mcptool.Untrusted, len(a.Alt))
		for code, txt := range a.Alt {
			if u := mcptool.MarkUntrusted("media", txt); u != nil {
				alt[code] = u
			}
		}
		out.Assets = append(out.Assets, MediaAssetOut{
			ID:     a.ID,
			Alt:    alt,
			Width:  a.Width,
			Height: a.Height,
		})
	}
	return nil, out, nil
}

type BrandGuideLanguageOut struct {
	About    *mcptool.Untrusted   `json:"about,omitempty"`
	Tone     *mcptool.Untrusted   `json:"tone,omitempty"`
	Avoid    *mcptool.Untrusted   `json:"avoid,omitempty"`
	Examples []*mcptool.Untrusted `json:"examples"`
}

type BrandGuideOut struct {
	Revision        int64                            `json:"revision"`
	FormOfAddress   string                           `json:"formOfAddress"`
	NeverTranslate  []*mcptool.Untrusted             `json:"neverTranslate"`
	Languages       map[string]BrandGuideLanguageOut `json:"languages"`
	ServedLanguages []string                         `json:"servedLanguages"`
}

func (h *handlers) getBrandGuide(
	ctx context.Context, _ *mcp.CallToolRequest, _ struct{},
) (*mcp.CallToolResult, BrandGuideOut, error) {
	_, _, p, err := h.pagesCall(ctx, ScopeBuilderRead)
	if err != nil {
		return nil, BrandGuideOut{}, err
	}
	g, err := p.GetBrandGuide(ctx)
	if err != nil {
		return nil, BrandGuideOut{}, h.upstreamErr(ctx, err,
			"brand guide not found")
	}
	neverTranslate := make([]*mcptool.Untrusted, 0, len(g.NeverTranslate))
	for _, term := range g.NeverTranslate {
		if u := mcptool.MarkUntrusted("brand_guide", term); u != nil {
			neverTranslate = append(neverTranslate, u)
		}
	}
	languages := make(map[string]BrandGuideLanguageOut, len(g.Languages))
	for code, entry := range g.Languages {
		examples := make([]*mcptool.Untrusted, 0, len(entry.Examples))
		for _, ex := range entry.Examples {
			if u := mcptool.MarkUntrusted("brand_guide", ex); u != nil {
				examples = append(examples, u)
			}
		}
		languages[code] = BrandGuideLanguageOut{
			About:    mcptool.MarkUntrusted("brand_guide", entry.About),
			Tone:     mcptool.MarkUntrusted("brand_guide", entry.Tone),
			Avoid:    mcptool.MarkUntrusted("brand_guide", entry.Avoid),
			Examples: examples,
		}
	}
	return nil, BrandGuideOut{
		Revision:       g.Revision,
		FormOfAddress:  g.FormOfAddress,
		NeverTranslate: neverTranslate,
		Languages:      languages,
		ServedLanguages: append(make([]string, 0, len(g.ServedLanguages)),
			g.ServedLanguages...),
	}, nil
}

// brainToolParams maps the query parameters Django's brain routes name in a
// refusal to the tool arguments that set them, so the hint names an
// argument the model can correct.
var brainToolParams = map[string]string{"q": "query"}

// asToolParam renames the refused parameter of Django's error to the tool
// argument names maps it to; other errors and names pass unchanged.
func asToolParam(err error, names map[string]string) error {
	if apiErr, ok := errors.AsType[*django.APIError](err); ok {
		if name, ok := names[apiErr.Param]; ok {
			apiErr.Param = name
		}
	}
	return err
}

type SearchStoreIn struct {
	Query string   `json:"query" jsonschema:"text to search in the store's products, blog posts, pages and content pages (at most 200 characters)"`
	Kinds []string `json:"kinds,omitempty" jsonschema:"optional filter: product, blogPost, page, contentPage"`
	Limit *int     `json:"limit,omitempty" jsonschema:"maximum total results, from 1 to 10 (omitted uses the store's default)"`
}

type BrainRefOut struct {
	Kind string `json:"kind"`
	ID   any    `json:"id"`
}

type SearchStoreHitOut struct {
	Kind    string             `json:"kind"`
	Ref     BrainRefOut        `json:"ref"`
	Title   *mcptool.Untrusted `json:"title,omitempty"`
	Snippet *mcptool.Untrusted `json:"snippet,omitempty"`
	Locale  string             `json:"locale"`
	Source  string             `json:"source,omitempty"`
}

type SearchStoreOut struct {
	Kinds   []string            `json:"kinds"`
	Results []SearchStoreHitOut `json:"results"`
}

func (h *handlers) searchStore(
	ctx context.Context, _ *mcp.CallToolRequest, in SearchStoreIn,
) (*mcp.CallToolResult, SearchStoreOut, error) {
	_, lang, p, err := h.pagesCall(ctx, ScopeBuilderRead)
	if err != nil {
		return nil, SearchStoreOut{}, err
	}
	res, err := p.BuilderBrainSearch(
		ctx, in.Query, strings.Join(in.Kinds, ","), lang, in.Limit)
	if err != nil {
		return nil, SearchStoreOut{}, h.upstreamErr(ctx,
			asToolParam(err, brainToolParams), "store search not available")
	}
	kinds := append(make([]string, 0, len(res.Kinds)), res.Kinds...)
	results := make([]SearchStoreHitOut, 0, len(res.Results))
	for _, r := range res.Results {
		results = append(results, SearchStoreHitOut{
			Kind: r.Kind,
			Ref: BrainRefOut{
				Kind: r.Ref.Kind,
				ID:   decodeLinkTargetID(r.Ref.ID),
			},
			Title:   mcptool.MarkUntrusted("store", r.Title),
			Snippet: mcptool.MarkUntrusted("store", r.Snippet),
			Locale:  r.Locale,
			Source:  r.Source,
		})
	}
	return nil, SearchStoreOut{Kinds: kinds, Results: results}, nil
}

type ReviewSummaryIn struct {
	Product *int64 `json:"product,omitempty" jsonschema:"optional positive product id to filter reviews"`
	Query   string `json:"query,omitempty" jsonschema:"optional text the review comment contains, 2 to 200 characters (phone numbers and email addresses are refused)"`
	Locale  string `json:"locale,omitempty" jsonschema:"optional language code to filter totals and excerpts; omitted includes every language"`
}

type ReviewExcerptOut struct {
	Rating  float64            `json:"rating"`
	Text    *mcptool.Untrusted `json:"text,omitempty"`
	Locale  string             `json:"locale"`
	Month   string             `json:"month"`
	Product BrainRefOut        `json:"product"`
}

type ReviewSummaryOut struct {
	Count        int                `json:"count"`
	Average      *float64           `json:"average"`
	Distribution map[string]int     `json:"distribution"`
	Excerpts     []ReviewExcerptOut `json:"excerpts"`
}

func reviewsOff() *mcptool.ToolError {
	return &mcptool.ToolError{
		Code: mcptool.CodeUnsupported,
		Hint: "product reviews are switched off in this store",
	}
}

func (h *handlers) reviewSummary(
	ctx context.Context, _ *mcp.CallToolRequest, in ReviewSummaryIn,
) (*mcp.CallToolResult, ReviewSummaryOut, error) {
	t, _, p, err := h.pagesCall(ctx, ScopeBuilderRead)
	if err != nil {
		return nil, ReviewSummaryOut{}, err
	}
	if !t.Features.ProductReviews {
		return nil, ReviewSummaryOut{}, reviewsOff()
	}
	res, err := p.BuilderBrainReviews(ctx, in.Product, in.Query, in.Locale)
	if err != nil {
		// Without a product, Django's 404 is its reviews gate: the store
		// switched reviews off after this pod read its features.
		if apiErr, ok := errors.AsType[*django.APIError](err); ok &&
			apiErr.Status == http.StatusNotFound && in.Product == nil {
			return nil, ReviewSummaryOut{}, reviewsOff()
		}
		return nil, ReviewSummaryOut{}, h.upstreamErr(ctx,
			asToolParam(err, brainToolParams),
			"product not found or not visible in the store")
	}
	dist := res.Distribution
	if dist == nil {
		dist = map[string]int{}
	}
	excerpts := make([]ReviewExcerptOut, 0, len(res.Excerpts))
	for _, ex := range res.Excerpts {
		excerpts = append(excerpts, ReviewExcerptOut{
			Rating: ex.Rating,
			Text:   mcptool.MarkUntrusted("review", ex.Text),
			Locale: ex.Locale,
			Month:  ex.Month,
			Product: BrainRefOut{
				Kind: ex.Product.Kind,
				ID:   decodeLinkTargetID(ex.Product.ID),
			},
		})
	}
	return nil, ReviewSummaryOut{
		Count:        res.Count,
		Average:      res.Average,
		Distribution: dist,
		Excerpts:     excerpts,
	}, nil
}

type CheckPageIn struct {
	Pages []string `json:"pages" jsonschema:"document keys to check for publishing, e.g. [\"page:about\"]"`
}

type CheckPageOut struct {
	Ok       bool              `json:"ok"`
	Changed  []string          `json:"changed"`
	Problems []mcptool.Problem `json:"problems"`
}

func (h *handlers) checkPage(
	ctx context.Context, _ *mcp.CallToolRequest, in CheckPageIn,
) (*mcp.CallToolResult, CheckPageOut, error) {
	t, lang, staff, err := h.call(ctx, ScopeBuilderWrite)
	if err != nil {
		return nil, CheckPageOut{}, err
	}
	if len(in.Pages) == 0 {
		return nil, CheckPageOut{}, &mcptool.ToolError{
			Code: mcptool.CodeInvalid,
			Hint: "name at least one page key to check",
		}
	}
	res, err := h.deps.Django.BuilderPublishCheck(
		ctx, t.Domain, lang, django.Bearer(staff.Bearer),
		django.BuilderPublishCheckRequest{Documents: in.Pages})
	if err != nil {
		return nil, CheckPageOut{}, h.upstreamErr(ctx, err,
			"one or more pages were not found; call list_pages")
	}
	changed := res.Changed
	if changed == nil {
		changed = []string{}
	}
	problems := make([]mcptool.Problem, 0, len(res.Problems))
	for _, p := range res.Problems {
		var pg string
		if p.Document != nil {
			pg = *p.Document
		}
		problems = append(problems, mcptool.Problem{
			Page:   pg,
			Path:   p.Path,
			Code:   p.Code,
			Detail: mcptool.MarkUntrusted("store", p.Message),
		})
	}
	return nil, CheckPageOut{
		Ok:       res.Ok,
		Changed:  changed,
		Problems: problems,
	}, nil
}

type VersionSummary struct {
	Number    int64              `json:"number"`
	Kind      string             `json:"kind"`
	CreatedAt string             `json:"createdAt"`
	By        *mcptool.Untrusted `json:"by"`
	Agent     *mcptool.Untrusted `json:"agent"`
	Note      *mcptool.Untrusted `json:"note,omitempty"`
}

// appName marks the AI app's name, which the app chose when it
// registered, as untrusted; nil for a person's version.
func appName(agent *string) *mcptool.Untrusted {
	if agent == nil {
		return nil
	}
	return mcptool.MarkUntrusted("app", *agent)
}

type ListVersionsOut struct {
	Versions []VersionSummary `json:"versions"`
}

func (h *handlers) listVersions(
	ctx context.Context, _ *mcp.CallToolRequest, in PageIn,
) (*mcp.CallToolResult, ListVersionsOut, error) {
	t, lang, staff, err := h.call(ctx, ScopeBuilderRead)
	if err != nil {
		return nil, ListVersionsOut{}, err
	}
	page, err := h.deps.Django.BuilderVersions(
		ctx, t.Domain, lang, django.Bearer(staff.Bearer), in.Page, 50)
	if err != nil {
		return nil, ListVersionsOut{}, h.upstreamErr(ctx, err,
			"no page with that key; call list_pages")
	}
	out := ListVersionsOut{Versions: make([]VersionSummary, 0, len(page.Results))}
	for _, v := range page.Results {
		out.Versions = append(out.Versions, VersionSummary{
			Number:    v.Number,
			Kind:      v.Kind,
			CreatedAt: v.CreatedAt,
			By:        staffName(v.CreatedBy),
			Agent:     appName(v.Agent),
			Note:      mcptool.MarkUntrusted("staff", v.Note),
		})
	}
	return nil, out, nil
}

type PreviewLinkPageIn struct {
	Page     string `json:"page" jsonschema:"document key, e.g. page:about or template:home"`
	Revision int64  `json:"revision" jsonschema:"draft revision from your last read or write"`
}

type PreviewLinkIn struct {
	Pages []PreviewLinkPageIn `json:"pages" jsonschema:"documents and their reviewed revisions to freeze in the preview link"`
}

type PreviewLinkOut struct {
	URL       string `json:"url"`
	ExpiresAt string `json:"expiresAt"`
}

func (h *handlers) previewLink(
	ctx context.Context, _ *mcp.CallToolRequest, in PreviewLinkIn,
) (*mcp.CallToolResult, PreviewLinkOut, error) {
	t, lang, staff, err := h.call(ctx, ScopeBuilderWrite)
	if err != nil {
		return nil, PreviewLinkOut{}, err
	}
	if len(in.Pages) == 0 {
		return nil, PreviewLinkOut{}, &mcptool.ToolError{
			Code: mcptool.CodeInvalid,
			Hint: "name at least one page and its revision to share a preview",
		}
	}
	docs := make([]string, 0, len(in.Pages))
	revs := make(map[string]int64, len(in.Pages))
	for _, p := range in.Pages {
		if prev, seen := revs[p.Page]; seen {
			if prev != p.Revision {
				return nil, PreviewLinkOut{}, &mcptool.ToolError{
					Code: mcptool.CodeInvalid,
					Hint: "name each page once",
				}
			}
			continue
		}
		docs = append(docs, p.Page)
		revs[p.Page] = p.Revision
	}
	created, err := h.deps.Django.CreateBuilderPreviewLink(
		ctx, t.Domain, lang, django.Bearer(staff.Bearer),
		django.BuilderPreviewLinkCreate{
			Documents: docs,
			Revisions: revs,
		})
	if err != nil {
		return nil, PreviewLinkOut{}, h.upstreamErr(ctx, err,
			"one or more pages were not found; call list_pages")
	}
	firstPage := docs[0]
	for _, d := range docs {
		if strings.HasPrefix(d, "page:") || strings.HasPrefix(d, "template:") {
			firstPage = d
			break
		}
	}
	return nil, PreviewLinkOut{
		URL:       h.deps.Site.Links(t.PrimaryHost(), lang).BuilderPreview(created.Token, firstPage),
		ExpiresAt: created.ExpiresAt,
	}, nil
}

// --- Write tools ---

type NodeWriteOut struct {
	Page     string      `json:"page"`
	Revision int64       `json:"revision"`
	Node     OutlineNode `json:"node"`
}

type AddSectionIn struct {
	Page     string `json:"page" jsonschema:"document key, e.g. page:about"`
	Revision int64  `json:"revision" jsonschema:"draft revision from your last read or write"`
	NewSectionIn
	At     *int   `json:"at,omitempty" jsonschema:"0-based insertion index; omitted appends to the end"`
	Parent string `json:"parent,omitempty" jsonschema:"parent node id when adding a child block"`
}

// parentType is the catalogue entry of the node add_section adds a child
// to; nil for a top-level section.
func parentType(
	parent string, cat *parsedCatalogue, draft *draftDoc,
) *catalogueBlock {
	if parent == "" {
		return nil
	}
	loc, found := findNode(draft, parent)
	if !found {
		return nil
	}
	return cat.byType[bareBlockType(loc.node.Type)]
}

// childLimit is how many entries a list may hold: the document's sections
// (parent nil) or a block's children, the block's own maxBlocks and the
// store's maxBlocksPerNode, whichever is lower; 0 for no limit.
func childLimit(cat *parsedCatalogue, parent *catalogueBlock) int {
	if parent == nil {
		return cat.limits.MaxSectionsPerDocument
	}
	limit := cat.limits.MaxBlocksPerNode
	if own, ok := parent.Limits["maxBlocks"]; ok && own > 0 &&
		(limit <= 0 || own < limit) {
		limit = own
	}
	return limit
}

// levelsBelow is how many levels of blocks the node id may hold: what the
// store's maxDepth leaves under it, tightened by the maxDepth of the node and
// of each block it is in, as Django counts them (builder/validation.py).
func levelsBelow(cat *parsedCatalogue, draft *draftDoc, id string) int {
	var find func(nodes map[string]*draftNode, room int) (int, bool)
	find = func(nodes map[string]*draftNode, room int) (int, bool) {
		for nodeID, n := range nodes {
			if n == nil {
				continue
			}
			own := room
			if b := cat.byType[bareBlockType(n.Type)]; b != nil &&
				b.Children.MaxDepth != nil && *b.Children.MaxDepth > 0 {
				own = min(own, *b.Children.MaxDepth)
			}
			if nodeID == id {
				return own, true
			}
			if below, ok := find(n.Blocks, own-1); ok {
				return below, true
			}
		}
		return 0, false
	}
	below, _ := find(draft.Sections, cat.limits.MaxDepth-1)
	return below
}

// levels is how many levels n takes: its own and those of its blocks.
func levels(n *draftNode) int {
	below := 0
	for _, child := range n.Blocks {
		if child != nil {
			below = max(below, levels(child))
		}
	}
	return 1 + below
}

// sectionBlock is the catalogue entry of the block type typ for a section
// the caller asked for at path, read again once when seen lacks it (a
// storefront deploy or a feature just switched on added it); a type the
// store still does not offer is refused.
func (h *handlers) sectionBlock(
	ctx context.Context, t *tenant.Tenant, p pages, seen *parsedCatalogue,
	typ, path string,
) (*parsedCatalogue, *catalogueBlock, error) {
	cat, b, err := h.offeredBlock(ctx, t, p, seen, typ)
	if err != nil {
		return nil, nil, err
	}
	if b == nil {
		return nil, nil, &mcptool.ToolError{
			Code: mcptool.CodeInvalid,
			Problems: []mcptool.Problem{{
				Path:    path,
				Code:    django.CodeUnknownBlockType,
				Message: fmt.Sprintf("unknown block type %q", typ),
			}},
			Hint: "call list_blocks to see available blocks for this page",
		}
	}
	return cat, b, nil
}

// NewSectionIn is a section's start: what add_section and create_page
// take to make one.
type NewSectionIn struct {
	Type     string                       `json:"type" jsonschema:"bare block type name from list_blocks"`
	Settings map[string]any               `json:"settings,omitempty" jsonschema:"non-text settings merged onto the default preset"`
	Texts    map[string]map[string]string `json:"texts,omitempty" jsonschema:"translatable pointers to language-keyed text, in each of get_page's languages (its optionalLanguages may be left out), e.g. {\"/heading\":{\"el\":\"...\"}}"`
	Blocks   []AddBlockIn                 `json:"blocks,omitempty" jsonschema:"child blocks to start with, in order, replacing the default preset's; needed when the preset's children have required text (e.g. faq items)"`
}

// newSection makes the node of block b from in, with its texts in i18n,
// its ids unused so far (used grows by them), checked against the
// catalogue as a save is: the section is not placed, nor are its limits
// among its siblings checked. It answers the node's id.
func newSection(
	cat *parsedCatalogue, b *catalogueBlock, in NewSectionIn,
	used map[string]struct{}, i18n draftI18n, held heldIcons,
) (string, *draftNode, error) {
	if in.Settings != nil {
		if ptr, hit := patchTouchesTranslatable("", in.Settings, b.Translatable); hit {
			return "", nil, &mcptool.ToolError{
				Code: mcptool.CodeInvalid,
				Problems: []mcptool.Problem{{
					Path:    ptr,
					Code:    "translatable_setting",
					Message: ptr + " is a translatable text field",
				}},
				Hint: "pass translatable text fields in texts instead of settings",
			}
		}
	}

	newID := uniqueNodeID(b.Type, used)
	node, err := instantiateBlock(cat, b.Type, newID, in.Settings, nil, used)
	if err != nil {
		return "", nil, &mcptool.ToolError{
			Code: mcptool.CodeInvalid,
			Hint: err.Error(),
		}
	}

	if len(in.Texts) > 0 {
		if probs := applyTexts(newID, node.Settings, i18n, in.Texts,
			b.Translatable, cat.languages.Base, cat.languages.Overlays); len(probs) > 0 {
			return "", nil, &mcptool.ToolError{
				Code:     mcptool.CodeInvalid,
				Problems: probs,
				Hint:     "check translatable pointers with get_block and languages with get_page",
			}
		}
	}

	var childIDs []string
	if in.Blocks != nil {
		ids, probs := startBlocks(cat, b, newID, node, in.Blocks, used, i18n)
		if len(probs) > 0 {
			return "", nil, &mcptool.ToolError{
				Code:     mcptool.CodeInvalid,
				Problems: probs,
				Hint:     "call get_block for the child types, settings and text fields",
			}
		}
		childIDs = ids
	}

	probs, err := cat.validateNodeTree(node, "", held)
	if err != nil {
		return "", nil, catalogueBrokenErr(
			"the store's block catalogue has an invalid schema; nothing was saved; retry shortly")
	}
	overlayProbs, err := validateOverlayTexts(
		cat, "block:"+b.Type, b.Schema, node.Settings,
		newID, i18n, in.Texts, cat.languages.Base, held)
	if err != nil {
		return "", nil, catalogueBrokenErr(
			"the store's block catalogue has an invalid schema; nothing was saved; retry shortly")
	}
	probs = append(probs, overlayProbs...)
	for i, cid := range childIDs {
		cb := cat.byType[in.Blocks[i].Type]
		cprobs, err := validateOverlayTexts(
			cat, "block:"+cb.Type, cb.Schema, node.Blocks[cid].Settings,
			cid, i18n, in.Blocks[i].Texts, cat.languages.Base, held)
		if err != nil {
			return "", nil, catalogueBrokenErr(
				"the store's block catalogue has an invalid schema; nothing was saved; retry shortly")
		}
		for j := range cprobs {
			cprobs[j].Path = "/blocks/" + escapePointerToken(cid) + cprobs[j].Path
		}
		probs = append(probs, cprobs...)
	}
	if len(probs) > 0 {
		// Name a child by its place in blocks, which the caller wrote,
		// rather than by the id generated for it.
		for i, cid := range childIDs {
			from := "/blocks/" + escapePointerToken(cid)
			to := "/blocks/" + strconv.Itoa(i)
			for j := range probs {
				if probs[j].Path == from || strings.HasPrefix(probs[j].Path, from+"/") {
					probs[j].Path = to + strings.TrimPrefix(probs[j].Path, from)
				}
			}
		}
		hint := "call get_block for the schema"
		if in.Blocks == nil && len(node.BlockOrder) > 0 {
			hint = "call get_block for the schema; if the problems are in /blocks, " +
				"the default preset's child blocks need settings: pass blocks " +
				"with each child's type, settings and texts"
		}
		return "", nil, &mcptool.ToolError{
			Code:     mcptool.CodeInvalid,
			Problems: probs,
			Hint:     hint,
		}
	}

	return newID, node, nil
}

// AddBlockIn is one child block add_section starts a new block with.
type AddBlockIn struct {
	Type     string                       `json:"type" jsonschema:"bare block type the parent allows as a child (get_block)"`
	Settings map[string]any               `json:"settings,omitempty" jsonschema:"non-text settings merged onto the child's default preset"`
	Texts    map[string]map[string]string `json:"texts,omitempty" jsonschema:"translatable pointers to language-keyed text, in each of get_page's languages (its optionalLanguages may be left out)"`
}

func (h *handlers) addSection(
	ctx context.Context, _ *mcp.CallToolRequest, in AddSectionIn,
) (*mcp.CallToolResult, NodeWriteOut, error) {
	t, _, p, err := h.pagesCall(ctx, ScopeBuilderWrite)
	if err != nil {
		return nil, NodeWriteOut{}, err
	}
	cat, err := h.catalogue(ctx, t, p)
	if err != nil {
		return nil, NodeWriteOut{}, h.upstreamErr(ctx, err, "catalogue not found")
	}
	cat, b, err := h.sectionBlock(ctx, t, p, cat, in.Type, "/type")
	if err != nil {
		return nil, NodeWriteOut{}, err
	}

	doc, err := p.BuilderDocument(ctx, in.Page)
	if err != nil {
		return nil, NodeWriteOut{}, h.upstreamErr(ctx, err,
			"no page with that key; call list_pages")
	}
	draft, err := p.readDraft(doc.Draft)
	if err != nil {
		return nil, NodeWriteOut{}, h.upstreamErr(ctx, err, "could not read draft")
	}
	i18n, err := decodeI18n(doc.I18n)
	if err != nil {
		return nil, NodeWriteOut{}, h.upstreamErr(ctx, err, "could not read translations")
	}

	var targetOrder *[]string
	var targetMap map[string]*draftNode
	if in.Parent == "" {
		if !slices.Contains(b.Kinds, "section") || !placementAllowed(b, in.Page) {
			return nil, NodeWriteOut{}, &mcptool.ToolError{
				Code: mcptool.CodeInvalid,
				Problems: []mcptool.Problem{{
					Path:    "/type",
					Code:    "block_not_allowed_here",
					Message: fmt.Sprintf("block %q cannot be placed as a top-level section in %q", in.Type, in.Page),
				}},
				Hint: "call list_blocks for this page to see allowed sections",
			}
		}
		targetOrder = &draft.Order
		targetMap = draft.Sections
	} else {
		parentLoc, found := findNode(draft, in.Parent)
		if !found {
			return nil, NodeWriteOut{}, &mcptool.ToolError{
				Code: mcptool.CodeNotFound,
				Hint: "parent section not found; call get_page to see current ids",
			}
		}
		parentBlock := cat.byType[bareBlockType(parentLoc.node.Type)]
		if !slices.Contains(b.Kinds, "block") ||
			parentBlock == nil || !slices.Contains(parentBlock.Children.Allowed, in.Type) {
			return nil, NodeWriteOut{}, &mcptool.ToolError{
				Code: mcptool.CodeInvalid,
				Problems: []mcptool.Problem{{
					Path:    "/type",
					Code:    "child_not_allowed",
					Message: fmt.Sprintf("block %q is not allowed inside %q", in.Type, bareBlockType(parentLoc.node.Type)),
				}},
				Hint: "call list_blocks to see allowed child blocks",
			}
		}
		if parentLoc.node.Blocks == nil {
			parentLoc.node.Blocks = map[string]*draftNode{}
		}
		targetOrder = &parentLoc.node.BlockOrder
		targetMap = parentLoc.node.Blocks
	}

	// The store's limits (GET /builder/catalogue) are checked here, as
	// Django checks them on the save: the editor's assistant saves into a
	// copy, which Django never sees.
	if limit := childLimit(cat, parentType(in.Parent, cat, draft)); limit > 0 &&
		len(*targetOrder) >= limit {
		return nil, NodeWriteOut{}, &mcptool.ToolError{
			Code: mcptool.CodeInvalid,
			Problems: []mcptool.Problem{{
				Path:    "/parent",
				Code:    "too_many_blocks",
				Message: fmt.Sprintf("this list already holds its limit of %d", limit),
			}},
			Hint: "remove or reuse an existing section or block instead",
		}
	}

	idx := len(*targetOrder)
	if in.At != nil {
		if *in.At < 0 || *in.At > len(*targetOrder) {
			return nil, NodeWriteOut{}, &mcptool.ToolError{
				Code: mcptool.CodeInvalid,
				Hint: fmt.Sprintf("at must be between 0 and %d", len(*targetOrder)),
			}
		}
		idx = *in.At
	}

	newID, node, err := newSection(cat, b, in.NewSectionIn,
		collectNodeIDs(draft), i18n, draft.held)
	if err != nil {
		return nil, NodeWriteOut{}, err
	}

	room, at := cat.limits.MaxDepth, "/type"
	if in.Parent != "" {
		room, at = levelsBelow(cat, draft, in.Parent), "/parent"
	}
	if cat.limits.MaxDepth > 0 && levels(node) > room {
		return nil, NodeWriteOut{}, &mcptool.ToolError{
			Code: mcptool.CodeInvalid,
			Problems: []mcptool.Problem{{
				Path: at,
				Code: "max_depth_exceeded",
				Message: fmt.Sprintf("%s would nest too deep here: a page "+
					"holds at most %d levels, its sections the first, and "+
					"a block may set fewer (maxDepth)",
					in.Type, cat.limits.MaxDepth),
			}},
			Hint: "add it to a block nearer the top of the page, or with " +
				"fewer blocks in it",
		}
	}

	targetMap[newID] = node
	*targetOrder = slices.Insert(*targetOrder, idx, newID)

	// Outlined before the save: a block the catalogue no longer defines is
	// refused with nothing written, never after a write that landed.
	nodeOut, err := h.outlineNode(ctx, t, p, cat, newID, node, i18n)
	if err != nil {
		return nil, NodeWriteOut{}, err
	}
	saved, err := h.saveDraft(ctx, t, p, in.Page, in.Revision, draft, i18n)
	if err != nil {
		return nil, NodeWriteOut{}, h.upstreamErr(ctx, err, "page not found; call list_pages")
	}
	return nil, NodeWriteOut{
		Page:     in.Page,
		Revision: saved.DraftRevision,
		Node:     nodeOut,
	}, nil
}

type UpdateSectionIn struct {
	Page     string         `json:"page" jsonschema:"document key, e.g. page:about"`
	Revision int64          `json:"revision" jsonschema:"draft revision from your last read or write"`
	ID       string         `json:"id" jsonschema:"section or block id from get_page"`
	Settings map[string]any `json:"settings,omitempty" jsonschema:"RFC 7386 merge patch of non-text settings"`
	Disabled *bool          `json:"disabled,omitempty" jsonschema:"hide or show this section"`
}

func (h *handlers) updateSection(
	ctx context.Context, _ *mcp.CallToolRequest, in UpdateSectionIn,
) (*mcp.CallToolResult, NodeWriteOut, error) {
	t, _, p, err := h.pagesCall(ctx, ScopeBuilderWrite)
	if err != nil {
		return nil, NodeWriteOut{}, err
	}
	cat, err := h.catalogue(ctx, t, p)
	if err != nil {
		return nil, NodeWriteOut{}, h.upstreamErr(ctx, err, "catalogue not found")
	}
	doc, err := p.BuilderDocument(ctx, in.Page)
	if err != nil {
		return nil, NodeWriteOut{}, h.upstreamErr(ctx, err, "page not found; call list_pages")
	}
	draft, err := p.readDraft(doc.Draft)
	if err != nil {
		return nil, NodeWriteOut{}, h.upstreamErr(ctx, err, "could not read draft")
	}
	i18n, err := decodeI18n(doc.I18n)
	if err != nil {
		return nil, NodeWriteOut{}, h.upstreamErr(ctx, err, "could not read translations")
	}
	loc, found := findNode(draft, in.ID)
	if !found {
		return nil, NodeWriteOut{}, &mcptool.ToolError{
			Code: mcptool.CodeNotFound,
			Hint: "section not found; call get_page to see current ids",
		}
	}

	bare := bareBlockType(loc.node.Type)
	b := cat.byType[bare]
	if in.Settings != nil {
		if b == nil {
			cat, b, err = h.blockDef(ctx, t, p, cat, bare)
			if err != nil {
				return nil, NodeWriteOut{}, err
			}
		}
		if ptr, hit := patchTouchesTranslatable("", in.Settings, b.Translatable); hit {
			return nil, NodeWriteOut{}, &mcptool.ToolError{
				Code: mcptool.CodeInvalid,
				Problems: []mcptool.Problem{{
					Path:    ptr,
					Code:    "translatable_setting",
					Message: ptr + " is a translatable text field",
				}},
				Hint: "use set_texts to change translatable text fields",
			}
		}
		merged := mergePatch(loc.node.Settings, in.Settings)
		probs, err := cat.validateSettings("block:"+b.Type, b.Schema, merged,
			draft.held)
		if err != nil {
			return nil, NodeWriteOut{}, catalogueBrokenErr(
				"the store's block catalogue has an invalid schema; nothing was saved; retry shortly")
		}
		if len(probs) > 0 {
			return nil, NodeWriteOut{}, &mcptool.ToolError{
				Code:     mcptool.CodeInvalid,
				Problems: probs,
				Hint:     "call get_block for the schema",
			}
		}
		loc.node.Settings = merged
	}
	if in.Disabled != nil {
		loc.node.Disabled = *in.Disabled
	}

	// Outlined before the save: a block the catalogue no longer defines is
	// refused with nothing written, never after a write that landed.
	nodeOut, err := h.outlineNode(ctx, t, p, cat, in.ID, loc.node, i18n)
	if err != nil {
		return nil, NodeWriteOut{}, err
	}
	saved, err := h.saveDraft(ctx, t, p, in.Page, in.Revision, draft, i18n)
	if err != nil {
		return nil, NodeWriteOut{}, h.upstreamErr(ctx, err, "page not found; call list_pages")
	}
	return nil, NodeWriteOut{
		Page:     in.Page,
		Revision: saved.DraftRevision,
		Node:     nodeOut,
	}, nil
}

type MoveSectionIn struct {
	Page     string `json:"page" jsonschema:"document key, e.g. page:about"`
	Revision int64  `json:"revision" jsonschema:"draft revision from your last read or write"`
	ID       string `json:"id" jsonschema:"section or block id from get_page"`
	To       int    `json:"to" jsonschema:"0-based target index within its parent's list"`
}

func (h *handlers) moveSection(
	ctx context.Context, _ *mcp.CallToolRequest, in MoveSectionIn,
) (*mcp.CallToolResult, NodeWriteOut, error) {
	t, _, p, err := h.pagesCall(ctx, ScopeBuilderWrite)
	if err != nil {
		return nil, NodeWriteOut{}, err
	}
	cat, err := h.catalogue(ctx, t, p)
	if err != nil {
		return nil, NodeWriteOut{}, h.upstreamErr(ctx, err, "catalogue not found")
	}
	doc, err := p.BuilderDocument(ctx, in.Page)
	if err != nil {
		return nil, NodeWriteOut{}, h.upstreamErr(ctx, err, "page not found; call list_pages")
	}
	draft, err := p.readDraft(doc.Draft)
	if err != nil {
		return nil, NodeWriteOut{}, h.upstreamErr(ctx, err, "could not read draft")
	}
	i18n, err := decodeI18n(doc.I18n)
	if err != nil {
		return nil, NodeWriteOut{}, h.upstreamErr(ctx, err, "could not read translations")
	}
	loc, found := findNode(draft, in.ID)
	if !found {
		return nil, NodeWriteOut{}, &mcptool.ToolError{
			Code: mcptool.CodeNotFound,
			Hint: "section not found; call get_page to see current ids",
		}
	}
	if err := h.refuseStaticPart(ctx, t, p, loc, in.ID); err != nil {
		return nil, NodeWriteOut{}, err
	}
	order := *loc.order
	from := slices.Index(order, in.ID)
	if from < 0 {
		return nil, NodeWriteOut{}, &mcptool.ToolError{
			Code: mcptool.CodeNotFound,
			Hint: "section not listed in parent order; call get_page",
		}
	}
	if in.To < 0 || in.To >= len(order) {
		return nil, NodeWriteOut{}, &mcptool.ToolError{
			Code: mcptool.CodeInvalid,
			Hint: fmt.Sprintf("to must be between 0 and %d", len(order)-1),
		}
	}
	order = slices.Delete(order, from, from+1)
	order = slices.Insert(order, in.To, in.ID)
	*loc.order = order

	// Outlined before the save: a block the catalogue no longer defines is
	// refused with nothing written, never after a write that landed.
	nodeOut, err := h.outlineNode(ctx, t, p, cat, in.ID, loc.node, i18n)
	if err != nil {
		return nil, NodeWriteOut{}, err
	}
	saved, err := h.saveDraft(ctx, t, p, in.Page, in.Revision, draft, i18n)
	if err != nil {
		return nil, NodeWriteOut{}, h.upstreamErr(ctx, err, "page not found; call list_pages")
	}
	return nil, NodeWriteOut{
		Page:     in.Page,
		Revision: saved.DraftRevision,
		Node:     nodeOut,
	}, nil
}

type RemoveSectionIn struct {
	Page     string `json:"page" jsonschema:"document key, e.g. page:about"`
	Revision int64  `json:"revision" jsonschema:"draft revision from your last read or write"`
	ID       string `json:"id" jsonschema:"section or block id from get_page"`
}

type RemoveSectionOut struct {
	Page      string `json:"page"`
	Revision  int64  `json:"revision"`
	RemovedID string `json:"removedId"`
}

func (h *handlers) removeSection(
	ctx context.Context, _ *mcp.CallToolRequest, in RemoveSectionIn,
) (*mcp.CallToolResult, RemoveSectionOut, error) {
	t, _, p, err := h.pagesCall(ctx, ScopeBuilderWrite)
	if err != nil {
		return nil, RemoveSectionOut{}, err
	}
	doc, err := p.BuilderDocument(ctx, in.Page)
	if err != nil {
		return nil, RemoveSectionOut{}, h.upstreamErr(ctx, err, "page not found; call list_pages")
	}
	draft, err := p.readDraft(doc.Draft)
	if err != nil {
		return nil, RemoveSectionOut{}, h.upstreamErr(ctx, err, "could not read draft")
	}
	i18n, err := decodeI18n(doc.I18n)
	if err != nil {
		return nil, RemoveSectionOut{}, h.upstreamErr(ctx, err, "could not read translations")
	}
	loc, found := findNode(draft, in.ID)
	if !found {
		return nil, RemoveSectionOut{}, &mcptool.ToolError{
			Code: mcptool.CodeNotFound,
			Hint: "section not found; call get_page to see current ids",
		}
	}

	if err := h.refuseStaticPart(ctx, t, p, loc, in.ID); err != nil {
		return nil, RemoveSectionOut{}, err
	}

	removedIDs := collectSubtreeIDs(in.ID, loc.node)
	delete(loc.siblings, in.ID)
	*loc.order = slices.DeleteFunc(*loc.order, func(s string) bool { return s == in.ID })
	for langCode, byNode := range i18n {
		for _, rid := range removedIDs {
			delete(byNode, rid)
		}
		if len(byNode) == 0 {
			delete(i18n, langCode)
		}
	}

	saved, err := h.saveDraft(ctx, t, p, in.Page, in.Revision, draft, i18n)
	if err != nil {
		return nil, RemoveSectionOut{}, h.upstreamErr(ctx, err, "page not found; call list_pages")
	}
	return nil, RemoveSectionOut{
		Page:      in.Page,
		Revision:  saved.DraftRevision,
		RemovedID: in.ID,
	}, nil
}

type SetTextsIn struct {
	Page     string                       `json:"page" jsonschema:"document key, e.g. page:about"`
	Revision int64                        `json:"revision" jsonschema:"draft revision from your last read or write"`
	ID       string                       `json:"id" jsonschema:"node id from get_page, or \"@document\" for SEO/page root texts"`
	Texts    map[string]map[string]string `json:"texts" jsonschema:"pointer to language-keyed text, in get_page's languages or its optionalLanguages, e.g. {\"/heading\":{\"el\":\"...\"}}"`
}

type SetTextsOut struct {
	Page     string                                   `json:"page"`
	Revision int64                                    `json:"revision"`
	ID       string                                   `json:"id"`
	Texts    map[string]map[string]*mcptool.Untrusted `json:"texts"`
}

func applyTexts(
	nodeID string, settings map[string]any, i18n draftI18n,
	texts map[string]map[string]string, translatable []string,
	baseLang string, overlays []string,
) []mcptool.Problem {
	var probs []mcptool.Problem
	for ptr, byLang := range texts {
		if !slices.Contains(translatable, ptr) {
			probs = append(probs, mcptool.Problem{
				Path:    ptr,
				Code:    "untranslatable_setting",
				Message: ptr + " is not a translatable field",
			})
			continue
		}
		for langCode := range byLang {
			if langCode != baseLang && !slices.Contains(overlays, langCode) {
				probs = append(probs, mcptool.Problem{
					Path:    ptr,
					Code:    "unknown_locale",
					Message: fmt.Sprintf("language %q is not enabled for this store", langCode),
				})
			}
		}
	}
	if len(probs) > 0 {
		return probs
	}
	for ptr, byLang := range texts {
		for langCode, val := range byLang {
			if langCode == baseLang {
				setAtPointer(settings, ptr, val)
				continue
			}
			if i18n[langCode] == nil {
				i18n[langCode] = map[string]map[string]any{}
			}
			if i18n[langCode][nodeID] == nil {
				i18n[langCode][nodeID] = map[string]any{}
			}
			i18n[langCode][nodeID][ptr] = val
		}
	}
	return nil
}

// startBlocks replaces node's preset children with blocks, each built from
// its own default preset with the caller's settings and texts, and keeps
// its static parts, which count towards its limit. It answers the new
// children's ids in the order of blocks, or what is wrong with blocks,
// each problem named by its place there (/blocks/<i>).
func startBlocks(
	cat *parsedCatalogue, parent *catalogueBlock, nodeID string,
	node *draftNode, blocks []AddBlockIn, used map[string]struct{},
	i18n draftI18n,
) ([]string, []mcptool.Problem) {
	var probs []mcptool.Problem
	if limit := childLimit(cat, parent); limit > 0 &&
		len(blocks)+len(parent.Static) > limit {
		msg := fmt.Sprintf("%s holds at most %d blocks", parent.Type, limit)
		if len(parent.Static) > 0 {
			msg += fmt.Sprintf(", %d of them its fixed parts", len(parent.Static))
		}
		probs = append(probs, mcptool.Problem{
			Path:    "/blocks",
			Code:    "too_many_blocks",
			Message: msg,
		})
	}
	for i, in := range blocks {
		at := "/blocks/" + strconv.Itoa(i)
		cb, ok := cat.byType[in.Type]
		if !ok || !slices.Contains(cb.Kinds, "block") ||
			!slices.Contains(parent.Children.Allowed, in.Type) {
			probs = append(probs, mcptool.Problem{
				Path:    at + "/type",
				Code:    "child_not_allowed",
				Message: fmt.Sprintf("block %q is not allowed inside %q", in.Type, parent.Type),
			})
			continue
		}
		if ptr, hit := patchTouchesTranslatable("", in.Settings, cb.Translatable); hit {
			probs = append(probs, mcptool.Problem{
				Path:    at + "/settings" + ptr,
				Code:    "translatable_setting",
				Message: ptr + " is a translatable text field; pass it in texts",
			})
		}
	}
	if len(probs) > 0 {
		return nil, probs
	}

	parts := slices.DeleteFunc(slices.Clone(node.BlockOrder), func(cid string) bool {
		return parent.staticSlot(nodeID, cid) == ""
	})
	kept := node.Blocks
	node.Blocks = make(map[string]*draftNode, len(blocks)+len(parts))
	node.BlockOrder = make([]string, 0, len(blocks)+len(parts))
	ids := make([]string, 0, len(blocks))
	for i, in := range blocks {
		cid := uniqueNodeID(in.Type, used)
		child, err := instantiateBlock(cat, in.Type, cid, in.Settings, nil, used)
		if err != nil {
			return nil, []mcptool.Problem{{
				Path: "/blocks/" + strconv.Itoa(i), Code: "invalid", Message: err.Error(),
			}}
		}
		cb := cat.byType[in.Type]
		if tprobs := applyTexts(cid, child.Settings, i18n, in.Texts,
			cb.Translatable, cat.languages.Base, cat.languages.Overlays); len(tprobs) > 0 {
			for j := range tprobs {
				tprobs[j].Path = "/blocks/" + strconv.Itoa(i) + "/texts" + tprobs[j].Path
			}
			probs = append(probs, tprobs...)
			continue
		}
		node.Blocks[cid] = child
		node.BlockOrder = append(node.BlockOrder, cid)
		ids = append(ids, cid)
	}
	if len(probs) > 0 {
		return nil, probs
	}
	for _, pid := range parts {
		node.Blocks[pid] = kept[pid]
		node.BlockOrder = append(node.BlockOrder, pid)
	}
	return ids, nil
}

// validateOverlayTexts checks every non-base language edited in texts: that
// language's overlay applied onto a copy of baseSettings must pass
// rawSchema. Like Django's overlay check, it reports only what fails under a
// pointer edited in that language, named where the caller wrote it
// (/texts/<pointer>/<language>), so a base problem is not repeated per
// language.
func validateOverlayTexts(
	cat *parsedCatalogue, schemaKey string, rawSchema json.RawMessage,
	baseSettings map[string]any, nodeID string, i18n draftI18n,
	texts map[string]map[string]string, baseLang string, held heldIcons,
) ([]mcptool.Problem, error) {
	edited := map[string][]string{}
	for ptr, byLang := range texts {
		for langCode := range byLang {
			if langCode != baseLang {
				edited[langCode] = append(edited[langCode], ptr)
			}
		}
	}
	langs := slices.Sorted(maps.Keys(edited))

	var all []mcptool.Problem
	for _, langCode := range langs {
		tmp := cloneMap(baseSettings)
		for ptr, val := range i18n[langCode][nodeID] {
			setAtPointer(tmp, ptr, val)
		}
		probs, err := cat.validateSettings(schemaKey, rawSchema, tmp, held)
		if err != nil {
			return nil, err
		}
		for _, p := range probs {
			for _, ptr := range edited[langCode] {
				if p.Path == ptr || strings.HasPrefix(p.Path, ptr+"/") {
					p.Path = "/texts/" + escapePointerToken(ptr) + "/" + langCode
					all = append(all, p)
					break
				}
			}
		}
	}
	return all, nil
}

func (h *handlers) setTexts(
	ctx context.Context, _ *mcp.CallToolRequest, in SetTextsIn,
) (*mcp.CallToolResult, SetTextsOut, error) {
	t, _, p, err := h.pagesCall(ctx, ScopeBuilderWrite)
	if err != nil {
		return nil, SetTextsOut{}, err
	}
	cat, err := h.catalogue(ctx, t, p)
	if err != nil {
		return nil, SetTextsOut{}, h.upstreamErr(ctx, err, "catalogue not found")
	}
	doc, err := p.BuilderDocument(ctx, in.Page)
	if err != nil {
		return nil, SetTextsOut{}, h.upstreamErr(ctx, err, "page not found; call list_pages")
	}
	draft, err := p.readDraft(doc.Draft)
	if err != nil {
		return nil, SetTextsOut{}, h.upstreamErr(ctx, err, "could not read draft")
	}
	i18n, err := decodeI18n(doc.I18n)
	if err != nil {
		return nil, SetTextsOut{}, h.upstreamErr(ctx, err, "could not read translations")
	}

	var targetSettings map[string]any
	var translatable []string
	var schemaKey string
	var rawSchema json.RawMessage

	if in.ID == documentNodeID {
		dk := cat.documentKinds[doc.Kind]
		if dk == nil {
			// The storefront gives roots to some kinds only (a group has
			// no settings of its own, Django's _check_root): a fact of the
			// kind, not a stale catalogue, so retrying cannot help.
			return nil, SetTextsOut{}, &mcptool.ToolError{
				Code: mcptool.CodeInvalid,
				Problems: []mcptool.Problem{{
					Path:    "/id",
					Code:    "document_settings_not_allowed",
					Message: fmt.Sprintf("a %s document has no texts of its own", doc.Kind),
				}},
				Hint: "set the texts of one of its sections or blocks instead; call get_page for their ids",
			}
		}
		if draft.Settings == nil {
			draft.Settings = map[string]any{}
		}
		targetSettings = draft.Settings
		translatable = dk.Translatable
		schemaKey = "kind:" + doc.Kind
		rawSchema = dk.Schema
	} else {
		loc, found := findNode(draft, in.ID)
		if !found {
			return nil, SetTextsOut{}, &mcptool.ToolError{
				Code: mcptool.CodeNotFound,
				Hint: "section not found; call get_page to see current ids",
			}
		}
		bare := bareBlockType(loc.node.Type)
		b := cat.byType[bare]
		if b == nil {
			cat, b, err = h.blockDef(ctx, t, p, cat, bare)
			if err != nil {
				return nil, SetTextsOut{}, err
			}
		}
		translatable = b.Translatable
		schemaKey = "block:" + b.Type
		rawSchema = b.Schema
		targetSettings = loc.node.Settings
	}

	if probs := applyTexts(in.ID, targetSettings, i18n, in.Texts,
		translatable, cat.languages.Base, cat.languages.Overlays); len(probs) > 0 {
		return nil, SetTextsOut{}, &mcptool.ToolError{
			Code:     mcptool.CodeInvalid,
			Problems: probs,
			Hint:     "check translatable pointers with get_block and languages with get_page",
		}
	}

	probs, err := cat.validateSettings(schemaKey, rawSchema, targetSettings,
		draft.held)
	if err != nil {
		return nil, SetTextsOut{}, catalogueBrokenErr(
			"the store's block catalogue has an invalid schema; nothing was saved; retry shortly")
	}
	overlayProbs, err := validateOverlayTexts(
		cat, schemaKey, rawSchema, targetSettings,
		in.ID, i18n, in.Texts, cat.languages.Base, draft.held)
	if err != nil {
		return nil, SetTextsOut{}, catalogueBrokenErr(
			"the store's block catalogue has an invalid schema; nothing was saved; retry shortly")
	}
	probs = append(probs, overlayProbs...)
	if len(probs) > 0 {
		return nil, SetTextsOut{}, &mcptool.ToolError{
			Code:     mcptool.CodeInvalid,
			Problems: probs,
			Hint:     "call get_block for the schema",
		}
	}

	saved, err := h.saveDraft(ctx, t, p, in.Page, in.Revision, draft, i18n)
	if err != nil {
		return nil, SetTextsOut{}, h.upstreamErr(ctx, err, "page not found; call list_pages")
	}
	_, renderedTexts := splitSettingsAndTexts(
		in.ID, targetSettings, i18n, translatable, cat.languages.Base)
	return nil, SetTextsOut{
		Page:     in.Page,
		Revision: saved.DraftRevision,
		ID:       in.ID,
		Texts:    renderedTexts,
	}, nil
}

type ThemeSchemeIn struct {
	Primary   string   `json:"primary,omitempty" jsonschema:"hex colour #RRGGBB; generates the 11-shade primary scale"`
	Secondary string   `json:"secondary,omitempty" jsonschema:"hex colour #RRGGBB; generates the 11-shade secondary scale"`
	Neutral   string   `json:"neutral,omitempty" jsonschema:"hex colour #RRGGBB; generates the 11-shade neutral scale"`
	Action    string   `json:"action,omitempty" jsonschema:"hex colour #RRGGBB for primary buttons and links"`
	Accent    string   `json:"accent,omitempty" jsonschema:"hex colour #RRGGBB for accents"`
	Success   string   `json:"success,omitempty" jsonschema:"hex colour #RRGGBB"`
	Warning   string   `json:"warning,omitempty" jsonschema:"hex colour #RRGGBB"`
	Error     string   `json:"error,omitempty" jsonschema:"hex colour #RRGGBB"`
	Info      string   `json:"info,omitempty" jsonschema:"hex colour #RRGGBB"`
	Liked     string   `json:"liked,omitempty" jsonschema:"hex colour #RRGGBB"`
	Ground    string   `json:"ground,omitempty" jsonschema:"hex colour #RRGGBB for the muted ground of a page's sections; omit to keep, or name \"ground\" in reset to use the design's own"`
	Ink       string   `json:"ink,omitempty" jsonschema:"hex colour #RRGGBB for the dark ground of a page's sections; omit to keep, or name \"ink\" in reset to use the design's own"`
	Reset     []string `json:"reset,omitempty" jsonschema:"optional colours to give back to the design (removes the override): \"ground\" and/or \"ink\""`
}

type ThemeFontsIn struct {
	Sans    string `json:"sans,omitempty" jsonschema:"body font key"`
	Display string `json:"display,omitempty" jsonschema:"heading font key"`
	Mono    string `json:"mono,omitempty" jsonschema:"monospace font key"`
}

type SetThemeIn struct {
	Revision  int64          `json:"revision" jsonschema:"draft revision of the theme document"`
	Light     *ThemeSchemeIn `json:"light,omitempty" jsonschema:"light colour scheme overrides"`
	Dark      *ThemeSchemeIn `json:"dark,omitempty" jsonschema:"dark colour scheme overrides"`
	Fonts     *ThemeFontsIn  `json:"fonts,omitempty" jsonschema:"font family overrides"`
	Radius    string         `json:"radius,omitempty" jsonschema:"corner radius token"`
	Container string         `json:"container,omitempty" jsonschema:"container width preset"`
}

type SetThemeOut struct {
	Page     string         `json:"page"`
	Revision int64          `json:"revision"`
	Settings map[string]any `json:"settings"`
	Hint     string         `json:"hint"`
}

func applyThemeScheme(
	scheme map[string]any, name string, in *ThemeSchemeIn, actionShade string,
) *mcptool.ToolError {
	var probs []mcptool.Problem
	checkHex := func(field, val string) bool {
		if val == "" {
			return false
		}
		if !hexColorRe.MatchString(val) {
			probs = append(probs, mcptool.Problem{
				Path:    "/colors/" + name + "/" + field,
				Code:    "invalid_settings",
				Message: fmt.Sprintf("%q is not a #RRGGBB hex colour", val),
			})
			return false
		}
		return true
	}

	hasPrimary := checkHex("primary", in.Primary)
	hasSecondary := checkHex("secondary", in.Secondary)
	hasNeutral := checkHex("neutral", in.Neutral)
	hasAction := checkHex("action", in.Action)
	plainFields := []struct {
		field string
		val   string
	}{
		{"accent", in.Accent},
		{"success", in.Success},
		{"warning", in.Warning},
		{"error", in.Error},
		{"info", in.Info},
		{"liked", in.Liked},
		{"ground", in.Ground},
		{"ink", in.Ink},
	}
	for _, f := range plainFields {
		checkHex(f.field, f.val)
	}
	hasResetErr := false
	seenReset := map[string]bool{}
	for i, field := range in.Reset {
		switch field {
		case "ground", "ink":
			if seenReset[field] {
				continue
			}
			seenReset[field] = true
			if (field == "ground" && in.Ground != "") ||
				(field == "ink" && in.Ink != "") {
				hasResetErr = true
				probs = append(probs, mcptool.Problem{
					Path:    "/colors/" + name + "/" + field,
					Code:    "invalid_settings",
					Message: field + " cannot be both set and reset in the same call",
				})
			}
		default:
			hasResetErr = true
			probs = append(probs, mcptool.Problem{
				Path:    "/colors/" + name + "/reset/" + strconv.Itoa(i),
				Code:    "invalid_settings",
				Message: fmt.Sprintf("%q cannot be reset; only ground and ink are optional", field),
			})
		}
	}
	if len(probs) > 0 {
		hint := "provide colours as 6-digit hex strings (#RRGGBB)"
		if hasResetErr {
			hint = `provide colours as 6-digit hex strings (#RRGGBB); reset takes only "ground" and/or "ink" and cannot reset a colour set in the same call`
		}
		return &mcptool.ToolError{
			Code:     mcptool.CodeInvalid,
			Problems: probs,
			Hint:     hint,
		}
	}

	if hasAction {
		scheme["action"] = strings.ToLower(in.Action)
		scheme["actionLinked"] = false
	}
	if hasPrimary {
		if !withScaleColour(scheme, "primary", in.Primary, actionShade) {
			return &mcptool.ToolError{
				Code: mcptool.CodeInvalid,
				Problems: []mcptool.Problem{{
					Path:    "/colors/" + name + "/action",
					Code:    "missing_action_shades",
					Message: "catalogue has no actionShades for " + name,
				}},
				Hint: "the storefront this store runs does not say which shade its action colour takes; update the storefront",
			}
		}
	}
	if hasSecondary {
		withScaleColour(scheme, "secondary", in.Secondary, actionShade)
	}
	if hasNeutral {
		withScaleColour(scheme, "neutral", in.Neutral, actionShade)
	}
	for _, f := range plainFields {
		if f.val != "" {
			scheme[f.field] = strings.ToLower(f.val)
		}
	}
	for field := range seenReset {
		delete(scheme, field)
	}
	return nil
}

func (h *handlers) setTheme(
	ctx context.Context, _ *mcp.CallToolRequest, in SetThemeIn,
) (*mcp.CallToolResult, SetThemeOut, error) {
	t, _, p, err := h.pagesCall(ctx, ScopeBuilderWrite)
	if err != nil {
		return nil, SetThemeOut{}, err
	}
	cat, err := h.catalogue(ctx, t, p)
	if err != nil {
		return nil, SetThemeOut{}, h.upstreamErr(ctx, err, "catalogue not found")
	}
	themeRoot := cat.documentKinds["theme"]
	if themeRoot == nil || len(themeRoot.Schema) == 0 {
		return nil, SetThemeOut{}, catalogueBrokenErr(
			"the store's catalogue has no theme definition; nothing was saved; retry shortly")
	}
	doc, err := p.BuilderDocument(ctx, "theme")
	if err != nil {
		return nil, SetThemeOut{}, h.upstreamErr(ctx, err, "theme document not found")
	}
	draft, err := p.readDraft(doc.Draft)
	if err != nil {
		return nil, SetThemeOut{}, h.upstreamErr(ctx, err, "could not read theme draft")
	}
	i18n, err := decodeI18n(doc.I18n)
	if err != nil {
		return nil, SetThemeOut{}, h.upstreamErr(ctx, err, "could not read theme translations")
	}

	settings := cloneMap(draft.Settings)
	var lightShade, darkShade string
	if themeRoot.ActionShades != nil {
		lightShade = themeRoot.ActionShades.Light
		darkShade = themeRoot.ActionShades.Dark
	}

	if in.Light != nil || in.Dark != nil {
		colors, _ := settings["colors"].(map[string]any)
		if colors == nil {
			colors = map[string]any{}
			settings["colors"] = colors
		}
		if in.Light != nil {
			scheme, _ := colors["light"].(map[string]any)
			if scheme == nil {
				scheme = map[string]any{}
				colors["light"] = scheme
			}
			if toolErr := applyThemeScheme(scheme, "light", in.Light, lightShade); toolErr != nil {
				return nil, SetThemeOut{}, toolErr
			}
		}
		if in.Dark != nil {
			scheme, _ := colors["dark"].(map[string]any)
			if scheme == nil {
				scheme = map[string]any{}
				colors["dark"] = scheme
			}
			if toolErr := applyThemeScheme(scheme, "dark", in.Dark, darkShade); toolErr != nil {
				return nil, SetThemeOut{}, toolErr
			}
		}
	}

	if in.Fonts != nil {
		fonts, _ := settings["fonts"].(map[string]any)
		if fonts == nil {
			fonts = map[string]any{}
			settings["fonts"] = fonts
		}
		if in.Fonts.Sans != "" {
			fonts["sans"] = in.Fonts.Sans
		}
		if in.Fonts.Display != "" {
			fonts["display"] = in.Fonts.Display
		}
		if in.Fonts.Mono != "" {
			fonts["mono"] = in.Fonts.Mono
		}
	}
	if in.Radius != "" {
		settings["radius"] = in.Radius
	}
	if in.Container != "" {
		settings["container"] = in.Container
	}

	schemaProbs, err := cat.validateSettings("kind:theme", themeRoot.Schema,
		settings, draft.held)
	if err != nil {
		return nil, SetThemeOut{}, catalogueBrokenErr(
			"the store's theme catalogue has an invalid schema; nothing was saved; retry shortly")
	}
	if len(schemaProbs) > 0 {
		return nil, SetThemeOut{}, &mcptool.ToolError{
			Code:     mcptool.CodeInvalid,
			Problems: schemaProbs,
			Hint:     "fix the invalid theme fields from the paths",
		}
	}

	draft.Settings = settings
	saved, err := h.saveDraft(ctx, t, p, "theme", in.Revision, draft, i18n)
	if err != nil {
		return nil, SetThemeOut{}, h.upstreamErr(ctx, err, "theme document not found")
	}
	return nil, SetThemeOut{
		Page:     "theme",
		Revision: saved.DraftRevision,
		Settings: settings,
		Hint:     `call check_page(["theme"]) to check colour contrast before asking the person to publish`,
	}, nil
}

type RestoreVersionIn struct {
	Page     string `json:"page" jsonschema:"document key, e.g. page:about"`
	Revision int64  `json:"revision" jsonschema:"current draft revision from your last read or write"`
	Number   int64  `json:"number" jsonschema:"version number from list_versions to restore as the draft"`
}

type RestoreVersionOut struct {
	Page     string `json:"page"`
	Revision int64  `json:"revision"`
}

func (h *handlers) restoreVersion(
	ctx context.Context, _ *mcp.CallToolRequest, in RestoreVersionIn,
) (*mcp.CallToolResult, RestoreVersionOut, error) {
	t, lang, staff, err := h.call(ctx, ScopeBuilderWrite)
	if err != nil {
		return nil, RestoreVersionOut{}, err
	}
	restored, err := h.deps.Django.RestoreBuilderVersion(
		ctx, t.Domain, lang, django.Bearer(staff.Bearer), in.Page, in.Number, in.Revision)
	if err != nil {
		return nil, RestoreVersionOut{}, h.upstreamErr(ctx, err,
			"page or version not found; call list_versions")
	}
	return nil, RestoreVersionOut{
		Page:     in.Page,
		Revision: restored.DraftRevision,
	}, nil
}
