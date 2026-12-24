package adminmcp

import (
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
)

// A static part's id is derived as the storefront's staticChildId and
// Django's storefront.static_child_id derive it, held to their shared
// vector: an id the three disagree on is a part Django finds missing.
func TestAStaticPartsIdIsDerivedAsTheStorefrontAndDjangoDeriveIt(t *testing.T) {
	assert.Equal(t, "hero_1-primaryButton", staticPartID("hero_1", "primaryButton"))
	assert.Equal(t, "da37972c3984141c_secondaryButton",
		staticPartID("hero_showcase_"+strings.Repeat("x", 46), "secondaryButton"))

	fits := strings.Repeat("a", maxNodeIDLength-len("-cta"))
	assert.Equal(t, fits+"-cta", staticPartID(fits, "cta"),
		"a plain id of exactly 64 characters stays plain")
	hashed := staticPartID(fits+"a", "cta")
	assert.Regexp(t, `^[0-9a-f]{16}_cta$`, hashed,
		"one character more gives the hashed form")
}

// showcaseDoc is page:about with a hero_showcase section whose five parts
// are in place, the first button with a label in both languages.
func showcaseDoc(t *testing.T) []byte {
	t.Helper()
	doc := map[string]any{
		"key": "page:about", "kind": "page", "draftRevision": 7,
		"updatedAt": "2026-12-02T10:00:00Z", "updatedBy": nil,
		"publishedVersion": 3, "hasUnpublishedChanges": true,
		"draft": map[string]any{
			"sections": map[string]any{
				"hero_1": map[string]any{"type": "hero_banner@5",
					"settings": map[string]any{"heading": "Καλώς ήρθατε"}},
				"show_1": map[string]any{
					"type":     "hero_showcase@4",
					"settings": map[string]any{},
					"blocks": map[string]any{
						"show_1-primaryButton": map[string]any{
							"type":     "button@1",
							"settings": map[string]any{"label": "Αγορά"}},
						"show_1-secondaryButton": map[string]any{
							"type": "button@1", "settings": map[string]any{}},
						"show_1-image": map[string]any{
							"type": "image@1", "settings": map[string]any{}},
						"show_1-search": map[string]any{
							"type": "search@1", "settings": map[string]any{}},
						"show_1-extras": map[string]any{
							"type":     "element_group@1",
							"settings": map[string]any{}},
					},
					"blockOrder": []string{
						"show_1-primaryButton", "show_1-secondaryButton",
						"show_1-image", "show_1-search", "show_1-extras"},
				},
			},
			"order": []string{"hero_1", "show_1"},
		},
		"i18n": map[string]any{"en": map[string]any{
			"show_1-primaryButton": map[string]any{"/label": "Shop"}}},
		"draftCatalogueHash": "abc123",
	}
	raw, err := json.Marshal(doc)
	require.NoError(t, err)
	return raw
}

func lastPut(t *testing.T, f *builderFake) (draftDoc, draftI18n) {
	t.Helper()
	var body struct {
		Draft draftDoc  `json:"draft"`
		I18n  draftI18n `json:"i18n"`
	}
	reqs := f.recorded()
	for _, req := range slices.Backward(reqs) {
		if req.Method == http.MethodPut {
			require.NoError(t, json.Unmarshal([]byte(req.Body), &body))
			return body.Draft, body.I18n
		}
	}
	require.FailNow(t, "no draft was saved")
	return draftDoc{}, nil
}

func callOK(
	t *testing.T, s *mcp.ClientSession, name string, args map[string]any,
) map[string]any {
	t.Helper()
	res, err := s.CallTool(t.Context(), &mcp.CallToolParams{
		Name: name, Arguments: args})
	require.NoError(t, err)
	require.False(t, res.IsError, "%v", res.Content)
	raw, err := json.Marshal(res.StructuredContent)
	require.NoError(t, err)
	var out map[string]any
	require.NoError(t, json.Unmarshal(raw, &out))
	return out
}

// get_block names a block's fixed parts, and get_page shows each part
// under its section by its slot, so "the second button" has an id.
func TestTheStaticPartsAreShownBySlot(t *testing.T) {
	f := newBuilderFake(t)
	f.docBody = showcaseDoc(t)
	session := connect(t, stack(f.serve(t), acme()))

	block := callOK(t, session, "get_block", map[string]any{"type": "hero_showcase"})
	assert.Equal(t, map[string]any{
		"primaryButton": "button", "secondaryButton": "button",
		"image": "image", "search": "search", "extras": "element_group",
	}, block["parts"])
	assert.NotContains(t, callOK(t, session, "get_block",
		map[string]any{"type": "faq_item"}), "parts",
		"a block without parts names none")

	page := callOK(t, session, "get_page", map[string]any{"page": "page:about"})
	var show map[string]any
	for _, s := range page["sections"].([]any) {
		if sec := s.(map[string]any); sec["id"] == "show_1" {
			show = sec
		}
	}
	require.NotNil(t, show)
	parts := map[string][2]string{}
	for _, b := range show["blocks"].([]any) {
		part := b.(map[string]any)
		parts[part["id"].(string)] = [2]string{
			part["slot"].(string), part["type"].(string)}
	}
	assert.Equal(t, map[string][2]string{
		"show_1-primaryButton":   {"primaryButton", "button"},
		"show_1-secondaryButton": {"secondaryButton", "button"},
		"show_1-image":           {"image", "image"},
		"show_1-search":          {"search", "search"},
		"show_1-extras":          {"extras", "element_group"},
	}, parts)
}

// add_section makes a block's parts with it, each from its block's default
// preset under its derived id: Django refuses a section without them
// (static_child_missing).
func TestAddSectionMakesTheStaticParts(t *testing.T) {
	f := newBuilderFake(t)
	// No recorded section's default preset sets anything, so give one a
	// setting to see the preset applied.
	f.catBody = showcaseWithPresetSettings(t)
	session := connect(t, stack(f.serve(t), acme()))

	out := callOK(t, session, "add_section", map[string]any{
		"page": "page:about", "revision": 7, "type": "hero_showcase",
		"texts": map[string]any{"/heading": map[string]any{
			"el": "Νέα σεζόν", "en": "New season"}}})

	draft, _ := lastPut(t, f)
	id := draft.Order[len(draft.Order)-1]
	sec := draft.Sections[id]
	require.NotNil(t, sec)
	assert.Equal(t, "hero_showcase@4", sec.Type)
	assert.Equal(t, map[string]any{
		"heading": "Νέα σεζόν", "showAddToCart": true}, sec.Settings,
		"the section's own default preset, then the text given")
	wantParts := []struct{ slot, ref string }{
		{"extras", "element_group@1"},
		{"image", "image@1"},
		{"primaryButton", "button@1"},
		{"search", "search@1"},
		{"secondaryButton", "button@1"},
	}
	require.Len(t, sec.BlockOrder, len(wantParts))
	for i, want := range wantParts {
		pid := id + "-" + want.slot
		assert.Equal(t, pid, sec.BlockOrder[i])
		require.Contains(t, sec.Blocks, pid)
		assert.Equal(t, want.ref, sec.Blocks[pid].Type)
		assert.Empty(t, sec.Blocks[pid].Settings,
			"the part's default preset is empty")
	}

	node := out["node"].(map[string]any)
	var slots []string
	for _, b := range node["blocks"].([]any) {
		slots = append(slots, b.(map[string]any)["slot"].(string))
	}
	assert.Equal(t, []string{"extras", "image", "primaryButton", "search",
		"secondaryButton"}, slots)
}

// showcaseWithPresetSettings is the fixture's catalogue with a setting on
// hero_showcase's default preset.
func showcaseWithPresetSettings(t *testing.T) []byte {
	t.Helper()
	var cat map[string]any
	require.NoError(t, json.Unmarshal(loadFixture(t, "builder_catalogue.json"), &cat))
	for _, b := range cat["catalogue"].(map[string]any)["blocks"].([]any) {
		if block := b.(map[string]any); block["type"] == "hero_showcase" {
			block["presets"] = []any{map[string]any{"id": "default",
				"settings": map[string]any{"showAddToCart": true}}}
		}
	}
	raw, err := json.Marshal(cat)
	require.NoError(t, err)
	return raw
}

// faqWithPart is the fixture's catalogue with a fixed cta button on faq and
// faq's maxBlocks at limit.
func faqWithPart(t *testing.T, limit int) []byte {
	t.Helper()
	var cat map[string]any
	require.NoError(t, json.Unmarshal(loadFixture(t, "builder_catalogue.json"), &cat))
	for _, b := range cat["catalogue"].(map[string]any)["blocks"].([]any) {
		if block := b.(map[string]any); block["type"] == "faq" {
			block["static"] = map[string]any{"cta": "button"}
			block["limits"] = map[string]any{"maxBlocks": limit}
		}
	}
	raw, err := json.Marshal(cat)
	require.NoError(t, err)
	return raw
}

// Starting a block with its own children replaces the preset's children,
// never its parts, and the parts count towards its limit, as Django counts
// them.
func TestStartingBlocksKeepsTheStaticParts(t *testing.T) {
	item := func(q string) map[string]any {
		return map[string]any{"type": "faq_item", "texts": map[string]any{
			"/question": map[string]any{"el": q, "en": q},
			"/answer":   map[string]any{"el": "Ναι.", "en": "Yes."}}}
	}

	f := newBuilderFake(t)
	f.catBody = faqWithPart(t, 2)
	session := connect(t, stack(f.serve(t), acme()))
	callOK(t, session, "add_section", map[string]any{
		"page": "page:about", "revision": 7, "type": "faq",
		"blocks": []any{item("Α;")}})
	draft, _ := lastPut(t, f)
	id := draft.Order[len(draft.Order)-1]
	sec := draft.Sections[id]
	require.Len(t, sec.BlockOrder, 2)
	assert.True(t, strings.HasPrefix(sec.BlockOrder[0], "faq_item_"))
	assert.Equal(t, id+"-cta", sec.BlockOrder[1])
	assert.Equal(t, "button@1", sec.Blocks[id+"-cta"].Type)
	assert.Len(t, sec.Blocks, 2)

	res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name: "add_section", Arguments: map[string]any{
			"page": "page:about", "revision": 7, "type": "faq",
			"blocks": []any{item("Α;"), item("Β;")}}})
	require.NoError(t, err)
	e := toolError(t, res)
	require.NotEmpty(t, e.Problems)
	assert.Equal(t, "too_many_blocks", e.Problems[0].Code)
	assert.Contains(t, e.Problems[0].Message, "1 of them its fixed parts")
	assert.Equal(t, int32(1), f.putCalls.Load(), "the refused add saved nothing")
}

// A part is hidden, never moved or removed, on /mcp/admin and in the
// editor alike; its section moves and goes with its parts.
func TestAStaticPartIsHiddenNeverMovedOrRemoved(t *testing.T) {
	refused := []struct {
		tool string
		args map[string]any
	}{
		{"move_section", map[string]any{"id": "show_1-secondaryButton", "to": 0}},
		{"remove_section", map[string]any{"id": "show_1-secondaryButton"}},
	}
	with := func(args map[string]any, revision int) map[string]any {
		out := map[string]any{"page": "page:about", "revision": revision}
		maps.Copy(out, args)
		return out
	}

	t.Run("mcp admin", func(t *testing.T) {
		f := newBuilderFake(t)
		f.docBody = showcaseDoc(t)
		session := connect(t, stack(f.serve(t), acme()))
		for _, c := range refused {
			res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
				Name: c.tool, Arguments: with(c.args, 7)})
			require.NoError(t, err)
			e := toolError(t, res)
			require.Len(t, e.Problems, 1, c.tool)
			assert.Equal(t, "static_part", e.Problems[0].Code)
			assert.Equal(t, "/id", e.Problems[0].Path)
			assert.Contains(t, e.Problems[0].Message, "secondaryButton")
		}
		assert.Zero(t, f.putCalls.Load())

		callOK(t, session, "update_section", with(map[string]any{
			"id": "show_1-secondaryButton", "disabled": true,
			"settings": map[string]any{"variant": "outline"}}, 7))
		draft, _ := lastPut(t, f)
		part := draft.Sections["show_1"].Blocks["show_1-secondaryButton"]
		assert.True(t, part.Disabled, "a part is hidden")
		assert.Equal(t, "outline", part.Settings["variant"])

		callOK(t, session, "move_section", with(map[string]any{"id": "show_1", "to": 0}, 7))
		draft, _ = lastPut(t, f)
		assert.Equal(t, []string{"show_1", "hero_1"}, draft.Order)
		assert.Len(t, draft.Sections["show_1"].Blocks, 5, "the section moves with its parts")

		callOK(t, session, "remove_section", with(map[string]any{"id": "show_1"}, 7))
		draft, i18n := lastPut(t, f)
		assert.Equal(t, []string{"hero_1"}, draft.Order)
		assert.NotContains(t, i18n["en"], "show_1-primaryButton",
			"the parts' texts go with their section")
	})

	t.Run("editor", func(t *testing.T) {
		f := newBuilderFake(t)
		var doc struct {
			Draft json.RawMessage `json:"draft"`
			I18n  json.RawMessage `json:"i18n"`
		}
		require.NoError(t, json.Unmarshal(showcaseDoc(t), &doc))
		turn, err := NewEditorTurn("page:about", doc.Draft, doc.I18n, "",
			django.StaffBearer(editorSession), "owner")
		require.NoError(t, err)
		br, _ := editorBridge(t, f.serve(t), EditorChange, turn)
		for _, c := range refused {
			res := callEditor(t, br, c.tool, with(c.args, 1))
			assert.True(t, res.Failed, c.tool)
			assert.Contains(t, res.Text, "static_part")
		}
		assert.Equal(t, int64(1), turn.Revision(), "nothing was saved")

		res := callEditor(t, br, "update_section", with(map[string]any{
			"id": "show_1-primaryButton", "disabled": true}, 1))
		require.False(t, res.Failed, res.Text)
		draft, _ := turn.Document()
		saved, err := decodeDraft(draft)
		require.NoError(t, err)
		assert.True(t, saved.Sections["show_1"].Blocks["show_1-primaryButton"].Disabled)
	})
}

// A child of a block the store no longer offers may be one of its parts,
// which the catalogue no longer names: moving or removing it alone is
// refused, naming the parent, and the parent itself can still go.
func TestAChildOfABlockNotOfferedPointsAtItsParent(t *testing.T) {
	f := newBuilderFake(t)
	f.docBody = []byte(`{
		"key":"page:about","kind":"page","draftRevision":7,
		"updatedAt":"2026-12-02T10:00:00Z","updatedBy":null,
		"publishedVersion":null,"hasUnpublishedChanges":true,
		"draft":{
			"sections":{"gone_1":{"type":"gone_block@1","settings":{},
				"blocks":{"faq_item_x":{"type":"faq_item@1","settings":{}}},
				"blockOrder":["faq_item_x"]}},
			"order":["gone_1"]
		},
		"i18n":{},
		"draftCatalogueHash":"abc123"
	}`)
	session := connect(t, stack(f.serve(t), acme()))
	args := map[string]any{"page": "page:about", "revision": 7}

	for _, c := range []struct {
		tool string
		args map[string]any
	}{
		{"remove_section", map[string]any{"id": "faq_item_x"}},
		{"move_section", map[string]any{"id": "faq_item_x", "to": 0}},
	} {
		maps.Copy(c.args, args)
		res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
			Name: c.tool, Arguments: c.args})
		require.NoError(t, err)
		e := toolError(t, res)
		require.Len(t, e.Problems, 1, c.tool)
		assert.Equal(t, "parent_not_offered", e.Problems[0].Code, c.tool)
		assert.Contains(t, e.Problems[0].Message, "gone_1", c.tool)
		assert.Contains(t, e.Hint, "gone_1", c.tool)
		assert.Contains(t, e.Hint, "remove_section", c.tool)
		assert.NotRegexp(t, `\bmove_section`, e.Hint, c.tool+": the parent cannot be moved")
	}
	assert.Zero(t, f.putCalls.Load())

	callOK(t, session, "remove_section", map[string]any{
		"page": "page:about", "revision": 7, "id": "gone_1"})
	draft, _ := lastPut(t, f)
	assert.Empty(t, draft.Order)
}
