package adminmcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"golang.org/x/sync/singleflight"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/httpmw"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/mcptool"
)

const (
	catalogueTTL        = 5 * time.Minute
	maxCachedCatalogues = 512
)

type catalogueChildren struct {
	// Allowed are the block types that may go inside, a group's written
	// out; Written is the list as the catalogue writes it, a group by its
	// name ("@element").
	Allowed  []string `json:"allowed"`
	Written  []string `json:"-"`
	MaxDepth *int     `json:"maxDepth,omitempty"`
}

type cataloguePresetBlock struct {
	Type     string                 `json:"type"`
	Settings map[string]any         `json:"settings,omitempty"`
	Blocks   []cataloguePresetBlock `json:"blocks,omitempty"`
}

type cataloguePreset struct {
	ID       string                 `json:"id"`
	Settings map[string]any         `json:"settings,omitempty"`
	Blocks   []cataloguePresetBlock `json:"blocks,omitempty"`
}

type catalogueBlock struct {
	Type    string `json:"type"`
	Version int    `json:"version"`
	// Purpose is what the block looks like and when to use it, in the
	// storefront's words (its defineBlock's purpose). Shown when the
	// catalogue carries it; the storefront enforces that it does.
	Purpose      string            `json:"purpose"`
	Schema       json.RawMessage   `json:"schema"`
	Translatable []string          `json:"translatable"`
	Refs         map[string]string `json:"refs"`
	LinkRefs     []string          `json:"linkRefs"`
	Data         map[string]any    `json:"data,omitempty"`
	Limits       map[string]int    `json:"limits,omitempty"`
	Children     catalogueChildren `json:"children"`
	// Static names the block's static parts: slot -> the block type of
	// the one child in it, whose id is derived (staticPartID). A part may
	// be hidden, never removed or moved; it is not in Children.Allowed.
	Static    map[string]string `json:"static,omitempty"`
	Kinds     []string          `json:"kinds"`
	Groups    []string          `json:"groups"`
	Templates []string          `json:"templates"`
	// acceptedBy names the groups that take this section without its being
	// a group's own; refusedBy the page types that list what they take
	// (templateAccepts) and leave it out.
	acceptedBy, refusedBy []string
	// AnchorOf holds page names and group document keys. Django keeps
	// their working part at the top level, once and shown.
	AnchorOf   []string          `json:"anchorOf,omitempty"`
	Deprecated bool              `json:"deprecated,omitempty"`
	Presets    []cataloguePreset `json:"presets"`
}

// staticSlot is the slot of this block, at parentID, whose static part
// childID is; "" for a child a person added.
func (b *catalogueBlock) staticSlot(parentID, childID string) string {
	for slot := range b.Static {
		if staticPartID(parentID, slot) == childID {
			return slot
		}
	}
	return ""
}

func (b *catalogueBlock) defaultPreset() *cataloguePreset {
	for i := range b.Presets {
		if b.Presets[i].ID == "default" {
			return &b.Presets[i]
		}
	}
	return nil
}

type catalogueActionShades struct {
	Light string `json:"light"`
	Dark  string `json:"dark"`
}

type catalogueDocumentKind struct {
	Schema       json.RawMessage        `json:"schema"`
	Translatable []string               `json:"translatable"`
	LinkRefs     []string               `json:"linkRefs"`
	ActionShades *catalogueActionShades `json:"actionShades,omitempty"`
}

// designCatalogue is the storefront's catalogue parsed, less the blocks
// Django left out for the features a store has off. Stores that are sent the
// same one share it, with the schemas compiled from it.
type designCatalogue struct {
	// digest is of all that was parsed. The storefront's own hash would not
	// tell two stores apart: it is the same whatever Django left out.
	digest        [sha256.Size]byte
	hash          string
	blocks        []catalogueBlock
	byType        map[string]*catalogueBlock
	groups        map[string][]string
	documentKinds map[string]*catalogueDocumentKind
	templates     []string
	// icons are nil for a catalogue without iconSets.
	icons *iconIndex

	schemaMu sync.Mutex
	schemas  map[string]*jsonschema.Schema
}

// parsedCatalogue is one store's catalogue: its design's, and the limits and
// languages of its own.
type parsedCatalogue struct {
	*designCatalogue
	limits    django.BuilderCatalogueLimits
	languages django.BuilderCatalogueLanguages
}

// requiredLanguages are the languages every text is written in: the base,
// where the draft's settings live, then each overlay the store serves.
func (p *parsedCatalogue) requiredLanguages() []string {
	out := []string{p.languages.Base}
	for _, lang := range p.languages.Overlays {
		if slices.Contains(p.languages.Served, lang) {
			out = append(out, lang)
		}
	}
	return out
}

// optionalLanguages are the overlays the store does not serve: a text may
// be written in them, never needs to be, as the storefront never shows
// them.
func (p *parsedCatalogue) optionalLanguages() []string {
	out := []string{}
	for _, lang := range p.languages.Overlays {
		if !slices.Contains(p.languages.Served, lang) {
			out = append(out, lang)
		}
	}
	return out
}

// parseCatalogue is raw parsed. known answers the design's catalogue
// already parsed from the same content, or nil.
func parseCatalogue(
	raw *django.BuilderCatalogue,
	known func(digest [sha256.Size]byte) *designCatalogue,
) (*parsedCatalogue, error) {
	if raw.Languages.Base == "" {
		return nil, errors.New("adminmcp: catalogue is missing languages.base")
	}
	if len(raw.Languages.Served) == 0 {
		return nil, errors.New("adminmcp: catalogue is missing languages.served")
	}
	content, err := json.Marshal(raw.Catalogue)
	if err != nil {
		return nil, fmt.Errorf("adminmcp: catalogue: %w", err)
	}
	digest := sha256.Sum256(content)
	design := known(digest)
	if design == nil {
		if design, err = parseDesign(&raw.Catalogue); err != nil {
			return nil, fmt.Errorf("adminmcp: %w", err)
		}
		design.digest = digest
	}
	return &parsedCatalogue{
		designCatalogue: design,
		limits:          raw.Limits,
		languages:       raw.Languages,
	}, nil
}

func parseDesign(c *django.BuilderCataloguePayload) (*designCatalogue, error) {
	blocks, groups, err := readBlocks(c)
	if err != nil {
		return nil, err
	}
	icons, err := newIconIndex(c.IconSets, c.Icons)
	if err != nil {
		return nil, err
	}
	d := &designCatalogue{
		icons:         icons,
		hash:          c.Hash,
		blocks:        blocks,
		byType:        make(map[string]*catalogueBlock, len(blocks)),
		groups:        groups,
		documentKinds: map[string]*catalogueDocumentKind{},
		templates:     c.Templates,
		schemas:       map[string]*jsonschema.Schema{},
	}
	for i := range d.blocks {
		d.byType[d.blocks[i].Type] = &d.blocks[i]
	}
	for _, name := range slices.Sorted(maps.Keys(c.GroupAnchors)) {
		typ := c.GroupAnchors[name]
		b := d.byType[typ]
		if b == nil {
			return nil, fmt.Errorf("catalogue: group %s names unknown anchor %s", name, typ)
		}
		b.AnchorOf = append(b.AnchorOf, "group:"+name)
	}
	// Django leaves a block whose feature is off out of blocks, not out of
	// the lists that name it, so a name without a block is no fault here.
	for name, types := range c.GroupAccepts {
		for _, typ := range types {
			if b := d.byType[typ]; b != nil {
				b.acceptedBy = append(b.acceptedBy, name)
			}
		}
	}
	for name, types := range c.TemplateAccepts {
		for i := range d.blocks {
			if b := &d.blocks[i]; !slices.Contains(types, b.Type) {
				b.refusedBy = append(b.refusedBy, name)
			}
		}
	}
	if len(c.DocumentKinds) > 0 {
		if err := json.Unmarshal(c.DocumentKinds, &d.documentKinds); err != nil {
			return nil, fmt.Errorf("decode catalogue documentKinds: %w", err)
		}
	}
	for name, kind := range d.documentKinds {
		if kind == nil {
			continue
		}
		// A document's own settings name no shape.
		if _, err := (&shortForm{}).fullSchema(kind.Schema); err != nil {
			return nil, fmt.Errorf("catalogue documentKind %s: %w", name, err)
		}
	}
	return d, nil
}

// compileSchema lazily compiles a block or document-kind JSON Schema (draft
// 2020-12) keyed by key (e.g. "block:hero_banner" or "kind:theme").
func (p *designCatalogue) compileSchema(
	key string, raw json.RawMessage,
) (*jsonschema.Schema, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	p.schemaMu.Lock()
	defer p.schemaMu.Unlock()
	if s, ok := p.schemas[key]; ok {
		return s, nil
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	c := jsonschema.NewCompiler()
	if p.icons != nil {
		c.RegisterVocabulary(p.icons.vocabulary())
		c.AssertVocabs()
	}
	url := "https://builder.grooveshop.internal/" + p.hash + "/" + key + ".json"
	if err := c.AddResource(url, doc); err != nil {
		return nil, err
	}
	s, err := c.Compile(url)
	if err != nil {
		return nil, err
	}
	p.schemas[key] = s
	return s, nil
}

// validateSettings are the problems of settings against the schema of key.
// held are the icon names the stored draft holds already (draftDoc.held), none
// for a new document.
func (p *designCatalogue) validateSettings(
	key string, rawSchema json.RawMessage, settings map[string]any,
	held heldIcons,
) ([]mcptool.Problem, error) {
	trimmed := bytes.TrimSpace(rawSchema)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil, fmt.Errorf("adminmcp: catalogue %s has no schema", key)
	}
	s, err := p.compileSchema(key, trimmed)
	if err != nil {
		return nil, fmt.Errorf("adminmcp: compile schema %s: %w", key, err)
	}
	if settings == nil {
		settings = map[string]any{}
	}
	if err := s.Validate(settings); err != nil {
		if ve, ok := errors.AsType[*jsonschema.ValidationError](err); ok {
			return p.schemaProblems(ve, held), nil
		}
		return []mcptool.Problem{{
			Path:   "",
			Code:   "invalid_settings",
			Detail: mcptool.MarkUntrusted("page", err.Error()),
		}}, nil
	}
	return nil, nil
}

func catalogueBrokenErr(hint string) *mcptool.ToolError {
	return &mcptool.ToolError{
		Code:       mcptool.CodeUnavailable,
		RetryAfter: mcptool.UnavailableRetryAfter,
		Hint:       hint,
	}
}

// schemaProblems are ve's problems. An icon name no set has is one of its
// own, unless the document holds it already; a text that has not the shape of
// a name is invalid_settings alone.
func (p *designCatalogue) schemaProblems(
	ve *jsonschema.ValidationError, held heldIcons,
) []mcptool.Problem {
	leaves := schemaErrorLeaves(ve)
	misshapen := map[string]bool{}
	for _, leaf := range leaves {
		if _, ok := leaf.ErrorKind.(*unknownIcon); !ok {
			misshapen[instancePointer(leaf)] = true
		}
	}
	var out []mcptool.Problem
	for _, leaf := range leaves {
		path := instancePointer(leaf)
		e, ok := leaf.ErrorKind.(*unknownIcon)
		switch {
		case !ok:
			out = append(out, mcptool.Problem{
				Path:   path,
				Code:   "invalid_settings",
				Detail: mcptool.MarkUntrusted("page", leaf.Error()),
			})
		case !misshapen[path] && !held[e.name]:
			out = append(out, p.icons.problem(path, e))
		}
	}
	return out
}

// schemaErrorLeaves are the errors of ve that have no cause of their own.
func schemaErrorLeaves(
	ve *jsonschema.ValidationError,
) []*jsonschema.ValidationError {
	if len(ve.Causes) == 0 {
		return []*jsonschema.ValidationError{ve}
	}
	var out []*jsonschema.ValidationError
	for _, cause := range ve.Causes {
		out = append(out, schemaErrorLeaves(cause)...)
	}
	return out
}

// instancePointer is where in the settings ve is, as a JSON pointer.
func instancePointer(ve *jsonschema.ValidationError) string {
	var path strings.Builder
	for _, tok := range ve.InstanceLocation {
		path.WriteString("/" + escapePointerToken(tok))
	}
	return path.String()
}

// validateNodeTree validates n and every descendant against its own block
// schema, prefixing child problem paths with /blocks/<id>.
func (p *designCatalogue) validateNodeTree(
	n *draftNode, prefix string, held heldIcons,
) ([]mcptool.Problem, error) {
	bare := bareBlockType(n.Type)
	b, ok := p.byType[bare]
	if !ok {
		return nil, fmt.Errorf("adminmcp: block type %q is not in catalogue", bare)
	}
	probs, err := p.validateSettings("block:"+b.Type, b.Schema, n.Settings, held)
	if err != nil {
		return nil, err
	}
	if prefix != "" {
		for i := range probs {
			probs[i].Path = prefix + probs[i].Path
		}
	}
	for _, cid := range n.BlockOrder {
		child, ok := n.Blocks[cid]
		if !ok || child == nil {
			continue
		}
		childPrefix := prefix + "/blocks/" + escapePointerToken(cid)
		cprobs, err := p.validateNodeTree(child, childPrefix, held)
		if err != nil {
			return nil, err
		}
		probs = append(probs, cprobs...)
	}
	return probs, nil
}

// catalogueSource is where a cache miss fetches the store's catalogue.
type catalogueSource interface {
	BuilderCatalogue(ctx context.Context) (*django.BuilderCatalogue, error)
}

type cachedCatalogue struct {
	cat     *parsedCatalogue
	expires time.Time
	// refetched marks a catalogue fetched because a block was missing from
	// the one before: a block still missing is one the store does not offer,
	// and asks for no further fetch until the entry expires.
	refetched bool
}

// catalogueCache holds one catalogue per store schema for catalogueTTL,
// bounded at maxCachedCatalogues like serverCache; the stores of one design
// hold the same designCatalogue. Concurrent fetches for one store share one
// request to Django.
type catalogueCache struct {
	mu      sync.Mutex
	entries map[string]cachedCatalogue
	gen     map[string]uint64
	flight  singleflight.Group
}

func newCatalogueCache() *catalogueCache {
	return &catalogueCache{
		entries: map[string]cachedCatalogue{},
		gen:     map[string]uint64{},
	}
}

func (c *catalogueCache) get(
	ctx context.Context, p catalogueSource, schema string,
) (*parsedCatalogue, error) {
	c.mu.Lock()
	if e, ok := c.entries[schema]; ok && time.Now().Before(e.expires) {
		c.mu.Unlock()
		return e.cat, nil
	}
	c.mu.Unlock()
	return c.fetch(ctx, p, schema, false)
}

// refresh answers the catalogue to use after seen lacked a block: the one
// another call fetched since, else a new fetch. When seen was itself such a
// refetch it answers seen, so a block the store does not offer costs one
// fetch per catalogue, not one per call.
func (c *catalogueCache) refresh(
	ctx context.Context, p catalogueSource, schema string, seen *parsedCatalogue,
) (*parsedCatalogue, error) {
	c.mu.Lock()
	e, ok := c.entries[schema]
	live := ok && time.Now().Before(e.expires)
	switch {
	case live && e.cat != seen:
		c.mu.Unlock()
		return e.cat, nil
	case live && e.refetched:
		c.mu.Unlock()
		return seen, nil
	}
	delete(c.entries, schema)
	c.gen[schema]++
	c.mu.Unlock()
	return c.fetch(ctx, p, schema, true)
}

func (c *catalogueCache) fetch(
	ctx context.Context, p catalogueSource, schema string, refetched bool,
) (*parsedCatalogue, error) {
	c.mu.Lock()
	startGen := c.gen[schema]
	c.mu.Unlock()
	key := fmt.Sprintf("%s/%d/%t", schema, startGen, refetched)
	v, err, _ := c.flight.Do(key, func() (any, error) {
		// Shared by every caller waiting on this fetch: one caller giving up
		// must not fail the others.
		// The server's shutdown still cuts it (httpmw.UntilShutdown), as it
		// cuts every tool.
		fetchCtx, stop := httpmw.UntilShutdown(context.WithoutCancel(ctx))
		defer stop()
		raw, err := p.BuilderCatalogue(fetchCtx)
		if err != nil {
			return nil, err
		}
		parsed, err := parseCatalogue(raw, c.design)
		if err != nil {
			return nil, err
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		// Another store of the design may have parsed it meanwhile.
		if held := c.heldDesign(parsed.digest); held != nil {
			parsed.designCatalogue = held
		}
		if c.gen[schema] == startGen {
			if len(c.entries) >= maxCachedCatalogues {
				c.entries = map[string]cachedCatalogue{}
			}
			c.entries[schema] = cachedCatalogue{
				cat:       parsed,
				expires:   time.Now().Add(catalogueTTL),
				refetched: refetched,
			}
		}
		return parsed, nil
	})
	if err != nil {
		return nil, err
	}
	return v.(*parsedCatalogue), nil
}

// design is the catalogue of this digest that some store's entry holds, an
// expired one's too: the same content parses to the same catalogue.
func (c *catalogueCache) design(digest [sha256.Size]byte) *designCatalogue {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.heldDesign(digest)
}

// heldDesign is design for a caller that holds c.mu.
func (c *catalogueCache) heldDesign(digest [sha256.Size]byte) *designCatalogue {
	for _, e := range c.entries {
		if e.cat.digest == digest {
			return e.cat.designCatalogue
		}
	}
	return nil
}

func (c *catalogueCache) drop(schema string) {
	c.mu.Lock()
	delete(c.entries, schema)
	c.gen[schema]++
	c.mu.Unlock()
}

// isStaleCatalogueErr reports whether Django rejected a draft because the
// storefront deployed newer block definitions.
func isStaleCatalogueErr(err error) bool {
	if inv, ok := errors.AsType[*django.BuilderDocumentInvalid](err); ok {
		for _, p := range inv.Problems {
			switch p.Code {
			case django.CodeUnknownBlockType,
				django.CodeUnknownBlockVersion,
				django.CodeBlockVersionOutdated:
				return true
			}
		}
	}
	return false
}
