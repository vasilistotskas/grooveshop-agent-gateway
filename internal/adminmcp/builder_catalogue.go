package adminmcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	Allowed  []string `json:"allowed"`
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
	// AnchorOf names the pages whose working part this section is (the
	// contact page's form): such a page holds it exactly once, shown,
	// which Django enforces (anchor_missing, anchor_hidden,
	// anchor_repeated).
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

type parsedCatalogue struct {
	hash          string
	blocks        []catalogueBlock
	byType        map[string]*catalogueBlock
	documentKinds map[string]*catalogueDocumentKind
	templates     []string
	limits        django.BuilderCatalogueLimits
	languages     django.BuilderCatalogueLanguages

	schemaMu sync.Mutex
	schemas  map[string]*jsonschema.Schema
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

func parseCatalogue(raw *django.BuilderCatalogue) (*parsedCatalogue, error) {
	if raw.Languages.Base == "" {
		return nil, errors.New("adminmcp: catalogue is missing languages.base")
	}
	if len(raw.Languages.Served) == 0 {
		return nil, errors.New("adminmcp: catalogue is missing languages.served")
	}
	p := &parsedCatalogue{
		hash:          raw.Catalogue.Hash,
		blocks:        make([]catalogueBlock, 0, len(raw.Catalogue.Blocks)),
		byType:        make(map[string]*catalogueBlock, len(raw.Catalogue.Blocks)),
		documentKinds: map[string]*catalogueDocumentKind{},
		templates:     raw.Catalogue.Templates,
		limits:        raw.Limits,
		languages:     raw.Languages,
		schemas:       map[string]*jsonschema.Schema{},
	}
	for _, bRaw := range raw.Catalogue.Blocks {
		var b catalogueBlock
		if err := json.Unmarshal(bRaw, &b); err != nil {
			return nil, fmt.Errorf("adminmcp: decode catalogue block: %w", err)
		}
		p.blocks = append(p.blocks, b)
	}
	for i := range p.blocks {
		p.byType[p.blocks[i].Type] = &p.blocks[i]
	}
	if len(raw.Catalogue.DocumentKinds) > 0 {
		if err := json.Unmarshal(raw.Catalogue.DocumentKinds, &p.documentKinds); err != nil {
			return nil, fmt.Errorf("adminmcp: decode catalogue documentKinds: %w", err)
		}
	}
	return p, nil
}

// compileSchema lazily compiles a block or document-kind JSON Schema (draft
// 2020-12) keyed by key (e.g. "block:hero_banner" or "kind:theme").
func (p *parsedCatalogue) compileSchema(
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

func (p *parsedCatalogue) validateSettings(
	key string, rawSchema json.RawMessage, settings map[string]any,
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
			return collectSchemaProblems(ve), nil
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

func collectSchemaProblems(ve *jsonschema.ValidationError) []mcptool.Problem {
	if len(ve.Causes) == 0 {
		path := ""
		if len(ve.InstanceLocation) > 0 {
			escaped := make([]string, len(ve.InstanceLocation))
			for i, tok := range ve.InstanceLocation {
				escaped[i] = escapePointerToken(tok)
			}
			path = "/" + strings.Join(escaped, "/")
		}
		return []mcptool.Problem{{
			Path:   path,
			Code:   "invalid_settings",
			Detail: mcptool.MarkUntrusted("page", ve.Error()),
		}}
	}
	var out []mcptool.Problem
	for _, cause := range ve.Causes {
		out = append(out, collectSchemaProblems(cause)...)
	}
	return out
}

// validateNodeTree validates n and every descendant against its own block
// schema, prefixing child problem paths with /blocks/<id>.
func (p *parsedCatalogue) validateNodeTree(
	n *draftNode, prefix string,
) ([]mcptool.Problem, error) {
	bare := bareBlockType(n.Type)
	b, ok := p.byType[bare]
	if !ok {
		return nil, fmt.Errorf("adminmcp: block type %q is not in catalogue", bare)
	}
	probs, err := p.validateSettings("block:"+b.Type, b.Schema, n.Settings)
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
		cprobs, err := p.validateNodeTree(child, childPrefix)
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

// catalogueCache holds one parsed catalogue per store schema for catalogueTTL,
// bounded at maxCachedCatalogues like serverCache. Concurrent fetches for one
// store share one request to Django.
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
		parsed, err := parseCatalogue(raw)
		if err != nil {
			return nil, err
		}
		c.mu.Lock()
		defer c.mu.Unlock()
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
