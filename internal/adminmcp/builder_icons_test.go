package adminmcp

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/mcptool"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/modelloop"
)

// fixtureIcons is the icon index of builder_catalogue.json, whose iconSets and
// usual icons are the storefront's own.
func fixtureIcons(t *testing.T) (*iconIndex, []django.BuilderCatalogueIcon) {
	t.Helper()
	var cat django.BuilderCatalogue
	require.NoError(t,
		json.Unmarshal(loadFixture(t, "builder_catalogue.json"), &cat))
	ix, err := newIconIndex(cat.Catalogue.IconSets, cat.Catalogue.Icons)
	require.NoError(t, err)
	return ix, cat.Catalogue.Icons
}

func TestASearchFindsIconsByWords(t *testing.T) {
	ix, usual := fixtureIcons(t)

	carts := []string{
		"i-lucide-shopping-cart", "i-lucide-shopping-cart-minus",
		"i-lucide-shopping-cart-plus", "i-lucide-carton",
		"i-lucide-carton-off",
	}
	shields := []string{
		"i-lucide-shield", "i-fa6-solid-shield",
		"i-heroicons-shield-check", "i-lucide-shield-check",
	}
	trucks := []string{
		"i-heroicons-truck", "i-lucide-truck", "i-lucide-hand-truck",
		"i-lucide-truck-electric",
	}
	for query, want := range map[string][]string{
		// A whole word before the start of another, in any case and number.
		"cart":  carts,
		"Carts": carts,
		// Every word is asked for.
		"shopping cart": carts[:3],
		// The usual icons first among equals, then the plainest name.
		"truck": trucks,
		// A whole name, as a setting or Iconify writes it, is its words:
		// of a set the catalogue lists, or one made up.
		"i-lucide-truck":    trucks,
		"I-Lucide-Truck":    trucks,
		"lucide:truck":      trucks,
		"`i-mdi-truck`":     trucks,
		"i-fa6-solid-truck": trucks,
		// Any punctuation parts words.
		"truck.":        trucks,
		"shopping_cart": carts[:3],
		// A decomposed accent is part of its letter.
		"ασπι\u0301δες": shields,
		// Greek is what the catalogue carries: the usual icons' names.
		"ασπίδες": shields,
		"ΑΣΠΙΔΑ":  shields,
		"δώρα":    {},
		"ξψ":      {},
	} {
		assert.Equal(t, want, ix.find(query), query)
	}

	// A set's name is no word of its icons, "solid" of fa6-solid neither.
	assert.Empty(t, ix.find("solid desktop"))

	// A usual icon is before a plainer name that is not one.
	assert.Equal(t, []string{
		"i-heroicons-shield-check", "i-lucide-shield-check", "i-lucide-check",
	}, ix.find("check")[:3])

	// With no words, the usual ones as the catalogue lists them, and never
	// more than maxFoundIcons of any search.
	first := make([]string, 0, maxFoundIcons)
	for _, u := range usual[:maxFoundIcons] {
		first = append(first, u.Name)
	}
	assert.Equal(t, first, ix.find(""))
	assert.Len(t, ix.find("a"), maxFoundIcons)
}

// The words are compared as the editor's picker compares them
// (app/utils/builderIcons.ts in the storefront).
func TestAWordIsComparedWithoutItsEnding(t *testing.T) {
	for word, want := range map[string]string{
		"carts": "cart", "boxes": "box", "dishes": "dish", "gas": "gas",
		"glass": "glass", "cherry": "cherri", "cherries": "cherri",
		"cookie": "cooki", "cookies": "cooki", "key": "key",
		"Δώρα": "δωρ", "δώρων": "δωρ", "καφέδες": "καφ", "καφές": "καφ",
		"μηνύματα": "μηνυμ", "μήνυμα": "μηνυμ", "τηλέφωνο": "τηλεφων",
		"ήλιος": "ηλι",
	} {
		assert.Equal(t, want, iconTerm(word), word)
	}
}

// Django's rule (builder/icons.py, tests/unit/builder/test_icons.py).
func TestTheNearestNamesShareTheMostWords(t *testing.T) {
	ix, err := newIconIndex(map[string][]string{
		"fa6-solid": {"robot"},
		"lucide": {"check-2", "shopping-bag", "shopping-basket",
			"shopping-cart", "shopping-cart-off", "zap"},
	}, nil)
	require.NoError(t, err)

	for name, want := range map[string][]string{
		"i-lucide-shopping-cart-full": {
			"i-lucide-shopping-cart", "i-lucide-shopping-cart-off",
			"i-lucide-shopping-bag", "i-lucide-shopping-basket",
		},
		// Numbers are no words.
		"i-lucide-gear-2": nil,
		"i-lucide-zap\n":  {"i-lucide-zap"},
	} {
		assert.Equal(t, want, ix.near(name), name)
	}
}

// editCatalogue is builder_catalogue.json with change made to its catalogue.
func editCatalogue(t *testing.T, change func(catalogue map[string]any)) []byte {
	t.Helper()
	var raw map[string]any
	require.NoError(t,
		json.Unmarshal(loadFixture(t, "builder_catalogue.json"), &raw))
	change(raw["catalogue"].(map[string]any))
	out, err := json.Marshal(raw)
	require.NoError(t, err)
	return out
}

// faqItemWithAnIcon gives faq_item an icon setting, so that a new section and
// its children can name one.
func faqItemWithAnIcon(catalogue map[string]any) {
	for _, b := range catalogue["blocks"].([]any) {
		block := b.(map[string]any)
		if block["type"] != "faq_item" {
			continue
		}
		props := block["schema"].(map[string]any)["properties"].(map[string]any)
		props["icon"] = map[string]any{"type": "string", "format": iconFormat}
	}
}

// heldDocument is builder_document.json with a button holding an icon no set
// has.
func heldDocument(t *testing.T) []byte {
	t.Helper()
	var doc map[string]any
	require.NoError(t,
		json.Unmarshal(loadFixture(t, "builder_document.json"), &doc))
	hero := doc["draft"].(map[string]any)["sections"].(map[string]any)["hero_1"]
	button := hero.(map[string]any)["blocks"].(map[string]any)["hero_1-primaryButton"]
	button.(map[string]any)["settings"] = map[string]any{"icon": "i-lucide-gone"}
	out, err := json.Marshal(doc)
	require.NoError(t, err)
	return out
}

func setIcon(
	t *testing.T, session *mcp.ClientSession, id, name string,
) *mcp.CallToolResult {
	t.Helper()
	res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name: "update_section",
		Arguments: map[string]any{"page": "page:about", "revision": 7,
			"id": id, "settings": map[string]any{"icon": name}},
	})
	require.NoError(t, err)
	return res
}

func TestAnIconNoSetHasIsRefusedBeforeTheSave(t *testing.T) {
	f := newBuilderFake(t)
	session := connect(t, stack(f.serve(t), acme()))

	e := toolError(t, setIcon(t, session, "hero_1-primaryButton",
		"i-lucide-delivery-truck"))
	assert.Equal(t, mcptool.CodeInvalid, e.Code)
	assert.Equal(t, []mcptool.Problem{{
		Path: "/icon",
		Code: "unknown_icon",
		Message: `there is no icon called "i-lucide-delivery-truck"; ` +
			"close names: i-heroicons-truck, i-lucide-truck, " +
			"i-lucide-hand-truck, i-lucide-truck-electric; " +
			"find one with find_icons",
	}}, e.Problems)

	// One sharing no word has nothing to suggest.
	e = toolError(t, setIcon(t, session, "hero_1-primaryButton",
		"i-lucide-xyzzy"))
	require.Len(t, e.Problems, 1)
	assert.Equal(t, `there is no icon called "i-lucide-xyzzy"; `+
		"find one with find_icons", e.Problems[0].Message)

	// A text without the shape of a name is the schema's problem alone.
	e = toolError(t, setIcon(t, session, "hero_1-primaryButton", "Truck"))
	require.Len(t, e.Problems, 1)
	assert.Equal(t, "invalid_settings", e.Problems[0].Code)
	assert.Equal(t, "/icon", e.Problems[0].Path)
	assert.Zero(t, f.putCalls.Load(), "nothing refused may be saved")

	// A name of a set is saved.
	res := setIcon(t, session, "hero_1-primaryButton", "i-lucide-truck")
	assert.False(t, res.IsError, "%v", res.Content)
	assert.Equal(t, int32(1), f.putCalls.Load())
}

func TestAnIconThePageHoldsIsLeftAlone(t *testing.T) {
	f := newBuilderFake(t)
	f.docBody = heldDocument(t)
	session := connect(t, stack(f.serve(t), acme()))

	// Where it is, and used again on the same page.
	for _, id := range []string{"hero_1-primaryButton", "hero_1-secondaryButton"} {
		res := setIcon(t, session, id, "i-lucide-gone")
		assert.False(t, res.IsError, "%v", res.Content)
	}
	// And by a change of the button's texts.
	res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name: "set_texts",
		Arguments: map[string]any{"page": "page:about", "revision": 7,
			"id":    "hero_1-primaryButton",
			"texts": map[string]any{"/label": map[string]any{"el": "Δες", "en": "See"}}},
	})
	require.NoError(t, err)
	assert.False(t, res.IsError, "%v", res.Content)
	assert.Equal(t, int32(3), f.putCalls.Load())

	// It lets no other unknown name in.
	e := toolError(t, setIcon(t, session, "hero_1-primaryButton",
		"i-lucide-also-gone"))
	require.Len(t, e.Problems, 1)
	assert.Equal(t, "unknown_icon", e.Problems[0].Code)
	assert.Equal(t, int32(3), f.putCalls.Load())
}

// A new section and a new page are checked as a change is, each child by its
// place in blocks.
func TestANewBlocksIconIsChecked(t *testing.T) {
	f := newBuilderFake(t)
	f.catBody = editCatalogue(t, faqItemWithAnIcon)
	session := connect(t, stack(f.serve(t), acme()))
	section := func(icon string) map[string]any {
		text := map[string]any{"el": "α", "en": "a"}
		return map[string]any{"type": "faq",
			"texts": map[string]any{"/heading": text},
			"blocks": []map[string]any{{"type": "faq_item",
				"settings": map[string]any{"icon": icon},
				"texts":    map[string]any{"/question": text, "/answer": text}}}}
	}

	add := section("i-lucide-nope")
	add["page"], add["revision"] = "page:about", 7
	for name, call := range map[string]struct {
		args map[string]any
		path string
	}{
		"add_section": {add, "/blocks/0/icon"},
		"create_page": {map[string]any{"key": "page:launch",
			"title":    map[string]any{"el": "Έναρξη", "en": "Launch"},
			"sections": []map[string]any{section("i-lucide-nope")}},
			"/sections/0/blocks/0/icon"},
	} {
		res, err := session.CallTool(t.Context(),
			&mcp.CallToolParams{Name: name, Arguments: call.args})
		require.NoError(t, err)
		e := toolError(t, res)
		require.Len(t, e.Problems, 1, name)
		assert.Equal(t, call.path, e.Problems[0].Path, name)
		assert.Equal(t, "unknown_icon", e.Problems[0].Code, name)
	}
	assert.Zero(t, f.putCalls.Load())
}

func TestAnIdeasIconIsChecked(t *testing.T) {
	f := newBuilderFake(t)
	f.catBody = editCatalogue(t, faqItemWithAnIcon)
	br, _ := editorBridge(t, f.serve(t), EditorIdeas, editorTurnOn(t, "q_1"))
	idea := func(icon string) map[string]any {
		return map[string]any{"ideas": []map[string]any{{
			"title": "t", "summary": "s",
			"settings": map[string]any{"icon": icon},
			"texts": map[string]any{
				"/question": map[string]any{"el": "α", "en": "a"},
				"/answer":   map[string]any{"el": "β", "en": "b"},
			}}}}
	}

	res := callEditor(t, br, "offer_ideas", idea("i-lucide-nope"))
	assert.True(t, res.Failed)
	assert.Contains(t, res.Text,
		`"path":"/ideas/0/settings/icon","code":"unknown_icon"`)

	res = callEditor(t, br, "offer_ideas", idea("i-lucide-truck"))
	assert.False(t, res.Failed, res.Text)
}

// A storefront from before iconSets: nothing to check a name against, and
// nothing to search.
func TestACatalogueWithoutIconSetsChecksNoName(t *testing.T) {
	f := newBuilderFake(t)
	f.catBody = editCatalogue(t, func(c map[string]any) { delete(c, "iconSets") })
	session := connect(t, stack(f.serve(t), acme()))

	res := setIcon(t, session, "hero_1-primaryButton", "i-lucide-nope")
	assert.False(t, res.IsError, "%v", res.Content)
	assert.Equal(t, int32(1), f.putCalls.Load())

	res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name: "find_icons", Arguments: map[string]any{"query": "truck"}})
	require.NoError(t, err)
	assert.Equal(t, mcptool.CodeNotFound, toolError(t, res).Code)
	assert.NotContains(t, buttonIcon(t, session)["description"], "find_icons")
}

func buttonIcon(t *testing.T, session *mcp.ClientSession) map[string]any {
	t.Helper()
	res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name: "get_block", Arguments: map[string]any{"type": "button"}})
	require.NoError(t, err)
	require.False(t, res.IsError, "%v", res.Content)
	schema := structured[GetBlockOut](t, res).Schema
	return schema["properties"].(map[string]any)["icon"].(map[string]any)
}

func TestAnIconSettingSaysWhereItsNamesAre(t *testing.T) {
	f := newBuilderFake(t)
	session := connect(t, stack(f.serve(t), acme()))

	assert.Equal(t, "An icon of the Lucide set, written i-lucide-<name>, "+
		"for example i-lucide-shield-check. "+
		"An icon: find its name with find_icons.",
		buttonIcon(t, session)["description"])

	res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name: "find_icons", Arguments: map[string]any{"query": "shopping cart"}})
	require.NoError(t, err)
	require.False(t, res.IsError, "%v", res.Content)
	got := structured[FindIconsOut](t, res).Icons
	assert.True(t, slices.Equal(got, []string{
		"i-lucide-shopping-cart", "i-lucide-shopping-cart-minus",
		"i-lucide-shopping-cart-plus",
	}), "%v", got)
}

// The editor saves what a turn proposes onto the stored draft, so a name
// the turn replaced may come back in it.
func TestAnIconTheTurnStartedWithStaysAllowed(t *testing.T) {
	f := newBuilderFake(t)
	doc := heldDocument(t)
	var held struct {
		Draft json.RawMessage `json:"draft"`
		I18n  json.RawMessage `json:"i18n"`
	}
	require.NoError(t, json.Unmarshal(doc, &held))
	turn, err := NewEditorTurn("page:about", held.Draft, held.I18n, "",
		django.StaffBearer(editorSession), "owner")
	require.NoError(t, err)
	br, _ := editorBridge(t, f.serve(t), EditorChange, turn)
	set := func(revision int, id, name string) modelloop.Answer {
		return callEditor(t, br, "update_section", map[string]any{
			"page": "page:about", "revision": revision, "id": id,
			"settings": map[string]any{"icon": name}})
	}

	res := set(1, "hero_1-primaryButton", "i-lucide-truck")
	require.False(t, res.Failed, res.Text)
	res = set(2, "hero_1-secondaryButton", "i-lucide-gone")
	assert.False(t, res.Failed, res.Text)

	// Still no other unknown name.
	res = set(3, "hero_1-primaryButton", "i-lucide-also-gone")
	assert.True(t, res.Failed)
	assert.Contains(t, res.Text, "unknown_icon")
}

// Only the icon format is asserted: a schema's other formats describe a
// setting, as they do for Django and the storefront.
func TestNoOtherFormatIsAsserted(t *testing.T) {
	raw := smallCatalogue(`{"type":"string"}`, `{}`, `{"element":[]}`, noKinds)
	raw.IconSets = map[string][]string{"lucide": {"zap"}}
	d, err := parseDesign(raw)
	require.NoError(t, err)

	probs, err := d.validateSettings("block:box", json.RawMessage(
		`{"type":"object","properties":{
			"icon":{"type":"string","format":"builder-icon"},
			"mail":{"type":"string","format":"email"},
			"url":{"type":"string","format":"uri"},
			"day":{"type":"string","format":"date"}}}`),
		map[string]any{"icon": "i-lucide-gone", "mail": "none",
			"url": "none", "day": "none"}, nil)

	require.NoError(t, err)
	require.Len(t, probs, 1)
	assert.Equal(t, "/icon", probs[0].Path)
}
