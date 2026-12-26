package adminmcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/mcptool"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/tenant"
)

// The page editor's assistant runs this package's page tools for a person
// signed in to the store's editor. Its reads go to Django with the
// editor's session (StaffBearer), and every write lands in a copy of the
// edited document held for the turn (EditorTurn), never in Django: the
// person keeps a change in the editor, which saves it itself.

// The assistant's modes.
const (
	// EditorChange edits the turn's copy.
	EditorChange = "change"
	// EditorIdeas offers alternative versions of the selected node
	// (offer_ideas) and edits nothing.
	EditorIdeas = "ideas"
)

// maxIdeas is how many versions one offer_ideas call may offer.
const maxIdeas = 3

// The page tools the assistant is offered: the reads in both modes, the
// draft writes in EditorChange. Not offered: the documents' list, the
// publish check, versions, share links and the theme.
var (
	editorReads = []string{
		"get_page", "list_blocks", "get_block", "find_link_targets",
		"find_media", findIconsTool, "search_store", "review_summary",
	}
	editorWrites = []string{
		"add_section", "update_section", "move_section", "remove_section",
		"set_texts",
	}
)

// Editor serves the assistant's tools, one server per mode, built once:
// what differs per turn rides the turn's context (WithEditorTurn).
type Editor struct {
	change, ideas *mcp.Server
	h             *handlers
}

// NewEditor builds the assistant's servers. d.Django serves the builder
// reads; d.Site is not used.
func NewEditor(d Deps) *Editor {
	h := &handlers{deps: d, cats: newCatalogueCache(),
		surface: editorSurface{dj: d.Django}}
	rec := mcptool.Recorder{Server: mcptool.ServerBuilderAssistant,
		Log: d.Log, Metrics: d.Metrics}

	change := newEditorServer(d)
	addTools(change, rec, h, func(name string) bool {
		return slices.Contains(editorReads, name) ||
			slices.Contains(editorWrites, name)
	})
	ideas := newEditorServer(d)
	addTools(ideas, rec, h, func(name string) bool {
		return slices.Contains(editorReads, name)
	})
	mcptool.Add(ideas, rec, &mcp.Tool{
		Name:        "offer_ideas",
		Annotations: mcptool.Adds("Offer ideas"),
		Description: "Offer the person one to three alternative versions " +
			"of the selected section or block, for them to choose from. " +
			"Each idea replaces the block's non-text settings and its " +
			"texts, written in each of get_page's languages (its " +
			"optionalLanguages may be left out); " +
			"its child blocks stay as they are. Each idea is checked as " +
			"update_section and set_texts check a change; an invalid one " +
			"is refused with its problems under /ideas/<n>, and nothing is " +
			"offered until every idea is valid. Nothing is saved.",
	}, h.offerIdeas)
	return &Editor{change: change, ideas: ideas, h: h}
}

func newEditorServer(d Deps) *mcp.Server {
	return mcp.NewServer(&mcp.Implementation{
		Name:    "builder-assistant",
		Version: d.Version,
	}, &mcp.ServerOptions{
		Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}},
	})
}

// SectionType is a block type a document may hold as a top-level section,
// with what the storefront says it looks like and when to use it (empty
// when the catalogue carries none).
type SectionType struct {
	Type    string
	Purpose string
}

// SectionTypes are the top-level section types the turn's document may
// hold, in the catalogue's order, and the most sections the store lets one
// document hold. A failure is the store's, as the Django client reports it
// (errors.Is django.ErrUnauthorized, django.ErrForbidden and the like).
func (e *Editor) SectionTypes(
	ctx context.Context, t *tenant.Tenant, turn *EditorTurn,
) ([]SectionType, int, error) {
	ctx = WithEditorTurn(ctx, turn)
	p := e.h.surface.pages(ctx, t, django.Language(ctx, t.TenantConfig), nil)
	cat, err := e.h.catalogue(ctx, t, p)
	if err != nil {
		return nil, 0, err
	}
	return sectionTypes(cat.blocks, turn.key), childLimit(cat, nil), nil
}

// SectionTypesIn are SectionTypes for the document key, read from a
// block catalogue as the storefront publishes it (the `catalogue` member
// of Django's builder/catalogue, or a catalogue file Django pins), for a
// tool that plans outside a store (cmd/plan-eval).
func SectionTypesIn(catalogue []byte, key string) ([]SectionType, error) {
	blocks, err := blocksIn(catalogue)
	if err != nil {
		return nil, err
	}
	types := sectionTypes(blocks, key)
	if len(types) == 0 {
		return nil, fmt.Errorf("adminmcp: the catalogue has no section "+
			"type %q can hold", key)
	}
	return types, nil
}

func sectionTypes(blocks []catalogueBlock, key string) []SectionType {
	var types []SectionType
	for _, b := range blocks {
		if !b.Deprecated && slices.Contains(b.Kinds, "section") &&
			placementAllowed(&b, key) {
			types = append(types, SectionType{Type: b.Type, Purpose: b.Purpose})
		}
	}
	return types
}

// Server is the server of mode (EditorChange or EditorIdeas).
func (e *Editor) Server(mode string) *mcp.Server {
	if mode == EditorIdeas {
		return e.ideas
	}
	return e.change
}

// Idea is one version offer_ideas offered: the whole document with it
// applied.
type Idea struct {
	Title   string
	Summary string
	Draft   json.RawMessage
	I18n    json.RawMessage
}

// ErrEditorDocument is a document, a document key or a selected node an
// editor's turn cannot start from.
var ErrEditorDocument = errors.New("adminmcp: editor document")

// EditorTurn is one turn of the assistant: the copy of the document it
// works on, the node the person selected, what it offered, and the
// editor's session its reads carry. Tool calls run one after another, but
// a call the turn gave up on can still be running when the turn reads the
// copy, so it is guarded.
type EditorTurn struct {
	key, kind string
	// node is the selected section or block; "" for the whole document.
	node     string
	nodeType string
	auth     django.Auth
	staff    *Staff
	// held are the icon names of the copy as the turn started. The editor
	// saves what the turn proposes onto the stored draft, so a name the
	// turn replaced may come back in it.
	held heldIcons

	mu       sync.Mutex
	revision int64
	draft    json.RawMessage
	i18n     json.RawMessage
	ideas    []Idea
}

// NewEditorTurn starts a turn on the editor's working copy of the
// document key (draft and i18n as the draft save takes them), with node
// selected ("" for none), for a person holding role whose session is
// auth. A key that is no page, template or group, a document that does
// not decode, or a node it does not hold is ErrEditorDocument.
func NewEditorTurn(
	key string, draft, i18n json.RawMessage, node string,
	auth django.Auth, role string,
) (*EditorTurn, error) {
	kind, name := parseDocumentKey(key)
	switch {
	case kind != "page" && kind != "template" && kind != "group",
		name == "":
		return nil, fmt.Errorf("%w: key %q", ErrEditorDocument, key)
	}
	doc, err := decodeDraft(draft)
	if err != nil || len(draft) == 0 || string(draft) == "null" {
		return nil, fmt.Errorf("%w: draft", ErrEditorDocument)
	}
	texts, err := decodeI18n(i18n)
	if err != nil {
		return nil, fmt.Errorf("%w: i18n", ErrEditorDocument)
	}
	var nodeType string
	if node != "" {
		loc, found := findNode(doc, node)
		if !found {
			return nil, fmt.Errorf("%w: node %q", ErrEditorDocument, node)
		}
		nodeType = bareBlockType(loc.node.Type)
	}
	// The copy is kept as the tools write it, so every proposal has one
	// shape.
	draftRaw, err := json.Marshal(doc)
	if err != nil {
		return nil, err
	}
	i18nRaw, err := json.Marshal(texts)
	if err != nil {
		return nil, err
	}
	return &EditorTurn{
		key: key, kind: kind, node: node, nodeType: nodeType, auth: auth,
		held:  doc.held,
		staff: &Staff{Profile: editorProfile(role)},
		// The editor sends no revision: the copy's own starts at 1 and
		// moves with each save, so the tools' revision checks hold.
		revision: 1, draft: draftRaw, i18n: i18nRaw,
	}, nil
}

// editorProfile is the person as the page tools check them: their role,
// and both builder scopes, which an editor's session holds whenever the
// role may edit drafts (the assistant refuses any other).
func editorProfile(role string) *django.StaffProfile {
	return &django.StaffProfile{
		Role: role, RoleDisplay: role,
		Scopes: []django.StaffScope{
			{Scope: ScopeBuilderRead, Granted: true, Allowed: true},
			{Scope: ScopeBuilderWrite, Granted: true, Allowed: true},
		},
	}
}

// Key is the document the turn edits.
func (e *EditorTurn) Key() string { return e.key }

// Node is the selected node and its bare block type; both "" for none.
func (e *EditorTurn) Node() (id, blockType string) {
	return e.node, e.nodeType
}

// Revision is the copy's revision: it moves by one with each save.
func (e *EditorTurn) Revision() int64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.revision
}

// Document is the copy as the turn's writes left it.
func (e *EditorTurn) Document() (draft, i18n json.RawMessage) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.draft, e.i18n
}

// Ideas are the versions the last successful offer_ideas offered.
func (e *EditorTurn) Ideas() []Idea {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.ideas
}

type editorTurnKey struct{}

// WithEditorTurn puts turn on ctx, the base context of the bridge its
// tools run through.
func WithEditorTurn(ctx context.Context, turn *EditorTurn) context.Context {
	return context.WithValue(ctx, editorTurnKey{}, turn)
}

func editorTurnFrom(ctx context.Context) (*EditorTurn, bool) {
	turn, ok := ctx.Value(editorTurnKey{}).(*EditorTurn)
	return turn, ok
}

// editorSurface is the editor's assistant: the person is the turn's, and
// a document is the turn's copy.
type editorSurface struct{ dj *django.Client }

func (editorSurface) staff(ctx context.Context) (*Staff, bool) {
	turn, ok := editorTurnFrom(ctx)
	if !ok {
		return nil, false
	}
	return turn.staff, true
}

func (e editorSurface) pages(
	ctx context.Context, t *tenant.Tenant, lang string, _ *Staff,
) pages {
	turn, _ := editorTurnFrom(ctx)
	reads := storeReads{dj: e.dj, host: t.Domain, lang: lang,
		auth: turn.auth}
	return editorPages{storeReads: reads, turn: turn}
}

// accessGated: the store's editor has no switch of its own here; a 404
// is what it says.
func (editorSurface) accessGated() bool { return false }

// draftView: the editor shows its own canvas; its server serves no view.
func (editorSurface) draftView() mcp.Meta { return nil }

// brandGuideCue: the editor's assistant already receives the brand guide in
// its system prompt and is not offered get_brand_guide.
func (editorSurface) brandGuideCue() string {
	return "follow the STORE BRAND GUIDE in the instructions for the " +
		"store's voice and protected terms"
}

// editorPages are the assistant's: the catalogue, link targets and media
// come from the store with the editor's session, and the edited document
// is the turn's copy, whose save stays in it. Nothing here reaches a
// Django write route.
type editorPages struct {
	storeReads
	turn *EditorTurn
}

func (p editorPages) otherDocument() *mcptool.ToolError {
	return &mcptool.ToolError{Code: mcptool.CodeNotFound,
		Hint: fmt.Sprintf("this conversation edits only the page %q; "+
			"read and change that one", p.turn.key)}
}

func (p editorPages) BuilderDocument(
	_ context.Context, key string,
) (*django.BuilderDocumentDetail, error) {
	if key != p.turn.key {
		return nil, p.otherDocument()
	}
	p.turn.mu.Lock()
	defer p.turn.mu.Unlock()
	return p.turn.detailLocked(), nil
}

// readDraft keeps the names of the turn's start, not of the copy as the
// turn has changed it since.
func (p editorPages) readDraft(raw json.RawMessage) (*draftDoc, error) {
	doc, err := decodeDraft(raw)
	if err != nil {
		return nil, err
	}
	doc.held = p.turn.held
	return doc, nil
}

// SaveBuilderDraft replaces the copy with body when revision is the
// copy's (else a revision conflict, as Django answers) and the change
// stays inside the selected node, and moves the revision by one.
func (p editorPages) SaveBuilderDraft(
	_ context.Context, key string, revision int64,
	body django.BuilderDraftWrite,
) (*django.BuilderDocumentDetail, error) {
	if key != p.turn.key {
		return nil, p.otherDocument()
	}
	turn := p.turn
	turn.mu.Lock()
	defer turn.mu.Unlock()
	if revision != turn.revision {
		return nil, &django.BuilderRevisionConflict{
			Code:            django.CodeRevisionConflict,
			Detail:          "the page changed since that revision",
			CurrentRevision: turn.revision,
		}
	}
	if turn.node != "" {
		within, err := changedOnlyWithin(turn.node,
			turn.draft, turn.i18n, body.Draft, body.I18n)
		if err != nil {
			return nil, err
		}
		if !within {
			return nil, &mcptool.ToolError{
				Code: mcptool.CodeOutsideSelection,
				Hint: fmt.Sprintf("the person selected %q: change only it "+
					"and its child blocks, never move or remove it; nothing "+
					"was changed", turn.node),
			}
		}
	}
	turn.draft, turn.i18n = body.Draft, body.I18n
	turn.revision++
	return turn.detailLocked(), nil
}

func (e *EditorTurn) detailLocked() *django.BuilderDocumentDetail {
	summary := django.BuilderDocumentSummary{
		Key: e.key, Kind: e.kind, DraftRevision: e.revision,
	}
	return &django.BuilderDocumentDetail{
		BuilderDocumentSummary: summary, Draft: e.draft, I18n: e.i18n,
	}
}

// changedOnlyWithin reports whether after differs from before only inside
// node and its descendants: the node keeps its place among its siblings,
// and no other node, setting or text moved.
func changedOnlyWithin(
	node string, beforeDraft, beforeI18n, afterDraft, afterI18n json.RawMessage,
) (bool, error) {
	before, beforeTexts, err := decodeDocument(beforeDraft, beforeI18n)
	if err != nil {
		return false, err
	}
	after, afterTexts, err := decodeDocument(afterDraft, afterI18n)
	if err != nil {
		return false, err
	}
	was, found := findNode(before, node)
	if !found {
		return false, nil
	}
	is, found := findNode(after, node)
	if !found {
		return false, nil
	}
	inside := map[string]bool{}
	for _, id := range collectSubtreeIDs(node, was.node) {
		inside[id] = true
	}
	for _, id := range collectSubtreeIDs(node, is.node) {
		inside[id] = true
	}
	// The node itself is masked out of both; what remains must be equal,
	// its place in its parent's order included.
	was.siblings[node] = &draftNode{}
	is.siblings[node] = &draftNode{}
	for _, texts := range []draftI18n{beforeTexts, afterTexts} {
		for lang, byNode := range texts {
			for id := range inside {
				delete(byNode, id)
			}
			if len(byNode) == 0 {
				delete(texts, lang)
			}
		}
	}
	same, err := sameJSON(before, after)
	if err != nil || !same {
		return false, err
	}
	return sameJSON(beforeTexts, afterTexts)
}

func decodeDocument(
	draft, i18n json.RawMessage,
) (*draftDoc, draftI18n, error) {
	doc, err := decodeDraft(draft)
	if err != nil {
		return nil, nil, err
	}
	texts, err := decodeI18n(i18n)
	if err != nil {
		return nil, nil, err
	}
	return doc, texts, nil
}

// sameJSON compares a and b as encoding/json writes them: map keys
// sorted, so equal values encode alike.
func sameJSON(a, b any) (bool, error) {
	ra, err := json.Marshal(a)
	if err != nil {
		return false, err
	}
	rb, err := json.Marshal(b)
	if err != nil {
		return false, err
	}
	return string(ra) == string(rb), nil
}

// IdeaIn is one version offer_ideas offers.
type IdeaIn struct {
	Title    string                       `json:"title" jsonschema:"a few words naming the idea, in the person's language"`
	Summary  string                       `json:"summary" jsonschema:"one sentence on what it changes, in the person's language"`
	Settings map[string]any               `json:"settings" jsonschema:"the block's non-text settings, replacing its current ones (get_page shows them; get_block gives the schema)"`
	Texts    map[string]map[string]string `json:"texts" jsonschema:"the block's translatable fields: pointer to language-keyed text, each in every one of get_page's languages (its optionalLanguages may be left out), e.g. {\"/heading\":{\"el\":\"...\"}}"`
}

type OfferIdeasIn struct {
	Ideas []IdeaIn `json:"ideas" jsonschema:"one to three alternative versions of the selected block"`
}

type OfferIdeasOut struct {
	Offered int `json:"offered"`
}

// offerIdeas applies each idea to its own copy of the turn's document,
// checked as update_section and set_texts check a change, and offers
// them all once every one is valid.
func (h *handlers) offerIdeas(
	ctx context.Context, _ *mcp.CallToolRequest, in OfferIdeasIn,
) (*mcp.CallToolResult, OfferIdeasOut, error) {
	t, _, p, err := h.pagesCall(ctx, ScopeBuilderWrite)
	if err != nil {
		return nil, OfferIdeasOut{}, err
	}
	turn, ok := editorTurnFrom(ctx)
	if !ok || turn.node == "" {
		return nil, OfferIdeasOut{}, &mcptool.ToolError{
			Code: mcptool.CodeInvalid,
			Hint: "no section or block is selected; ideas need one"}
	}
	if len(in.Ideas) == 0 || len(in.Ideas) > maxIdeas {
		return nil, OfferIdeasOut{}, &mcptool.ToolError{
			Code: mcptool.CodeInvalid,
			Hint: fmt.Sprintf("offer between 1 and %d ideas", maxIdeas)}
	}
	cat, err := h.catalogue(ctx, t, p)
	if err != nil {
		return nil, OfferIdeasOut{}, h.upstreamErr(ctx, err,
			"catalogue not found")
	}
	baseDraft, baseI18n := turn.Document()
	_, nodeType := turn.Node()
	cat, b, err := h.blockDef(ctx, t, p, cat, nodeType)
	if err != nil {
		return nil, OfferIdeasOut{}, err
	}

	ideas := make([]Idea, 0, len(in.Ideas))
	var probs []mcptool.Problem
	for i, idea := range in.Ideas {
		built, ideaProbs, err := applyIdea(cat, b, turn.node, idea,
			baseDraft, baseI18n, turn.held)
		if err != nil {
			return nil, OfferIdeasOut{}, catalogueBrokenErr(
				"the store's block catalogue has an invalid schema; " +
					"nothing was offered; retry shortly")
		}
		at := "/ideas/" + strconv.Itoa(i)
		for _, pr := range ideaProbs {
			pr.Path = at + pr.Path
			probs = append(probs, pr)
		}
		ideas = append(ideas, built)
	}
	if len(probs) > 0 {
		return nil, OfferIdeasOut{}, &mcptool.ToolError{
			Code:     mcptool.CodeInvalid,
			Problems: probs,
			Hint: "fix each idea from its path (get_block gives the " +
				"schema) and offer them again; nothing was offered",
		}
	}
	turn.mu.Lock()
	turn.ideas = ideas
	turn.mu.Unlock()
	return nil, OfferIdeasOut{Offered: len(ideas)}, nil
}

// applyIdea is the document with idea applied to node, block b, or what
// is wrong with it, each problem's path under the idea; held are the icon
// names it may use whatever the catalogue lists. An error is a catalogue
// whose schema does not compile.
func applyIdea(
	cat *parsedCatalogue, b *catalogueBlock, node string, idea IdeaIn,
	baseDraft, baseI18n json.RawMessage, held heldIcons,
) (Idea, []mcptool.Problem, error) {
	var probs []mcptool.Problem
	if idea.Title == "" {
		probs = append(probs, mcptool.Problem{Path: "/title",
			Code: "required", Message: "an idea needs a title"})
	}
	if idea.Summary == "" {
		probs = append(probs, mcptool.Problem{Path: "/summary",
			Code: "required", Message: "an idea needs a summary"})
	}
	if ptr, hit := patchTouchesTranslatable(
		"", idea.Settings, b.Translatable); hit {
		return Idea{}, append(probs, mcptool.Problem{
			Path:    "/settings" + ptr,
			Code:    "translatable_setting",
			Message: ptr + " is a translatable text field; pass it in texts",
		}), nil
	}
	// An idea replaces the block's texts in every language, so each text
	// it gives comes in the base and every language the store serves
	// (requiredLanguages): one left out
	// would keep no text of its own and show the old version's, or none.
	// A language the store does not serve is never shown, so it may be
	// left out.
	for _, ptr := range slices.Sorted(maps.Keys(idea.Texts)) {
		if !slices.Contains(b.Translatable, ptr) {
			continue
		}
		for _, lang := range cat.requiredLanguages() {
			if strings.TrimSpace(idea.Texts[ptr][lang]) == "" {
				probs = append(probs, mcptool.Problem{
					Path:    "/texts" + ptr + "/" + lang,
					Code:    "missing_language",
					Message: fmt.Sprintf("%s needs its text in %s too", ptr, lang),
				})
			}
		}
	}
	draft, i18n, err := decodeDocument(baseDraft, baseI18n)
	if err != nil {
		return Idea{}, nil, err
	}
	loc, _ := findNode(draft, node)
	loc.node.Settings = cloneMap(idea.Settings)
	// The idea's texts replace the node's own, in every language.
	for lang, byNode := range i18n {
		delete(byNode, node)
		if len(byNode) == 0 {
			delete(i18n, lang)
		}
	}
	if tprobs := applyTexts(node, loc.node.Settings, i18n, idea.Texts,
		b.Translatable, cat.languages.Base,
		cat.languages.Overlays); len(tprobs) > 0 {
		for _, pr := range tprobs {
			pr.Path = "/texts" + pr.Path
			probs = append(probs, pr)
		}
		return Idea{}, probs, nil
	}
	sprobs, err := cat.validateSettings("block:"+b.Type, b.Schema,
		loc.node.Settings, held)
	if err != nil {
		return Idea{}, nil, err
	}
	for _, pr := range sprobs {
		pr.Path = "/settings" + pr.Path
		probs = append(probs, pr)
	}
	oprobs, err := validateOverlayTexts(cat, "block:"+b.Type, b.Schema,
		loc.node.Settings, node, i18n, idea.Texts, cat.languages.Base,
		held)
	if err != nil {
		return Idea{}, nil, err
	}
	probs = append(probs, oprobs...)
	if len(probs) > 0 {
		return Idea{}, probs, nil
	}
	draftRaw, err := json.Marshal(draft)
	if err != nil {
		return Idea{}, nil, err
	}
	i18nRaw, err := json.Marshal(i18n)
	if err != nil {
		return Idea{}, nil, err
	}
	return Idea{Title: idea.Title, Summary: idea.Summary,
		Draft: draftRaw, I18n: i18nRaw}, nil, nil
}
