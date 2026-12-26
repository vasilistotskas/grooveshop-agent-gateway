package adminmcp

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/mcptool"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/modelloop"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/tenant"
)

const editorSession = "sess-tok"

// editorTurnOn starts a turn on the fixture's page:about draft, node
// selected ("" for none).
func editorTurnOn(t *testing.T, node string) *EditorTurn {
	t.Helper()
	var doc django.BuilderDocumentDetail
	require.NoError(t, json.Unmarshal(
		loadFixture(t, "builder_document.json"), &doc))
	turn, err := NewEditorTurn("page:about", doc.Draft, doc.I18n, node,
		django.StaffBearer(editorSession), "owner")
	require.NoError(t, err)
	return turn
}

// editorBridge connects to the assistant's server of mode, as the
// endpoint does, with turn on the session's context.
func editorBridge(
	t *testing.T, dj *django.Client, mode string, turn *EditorTurn,
) (*modelloop.Bridge, []string) {
	t.Helper()
	ed := NewEditor(Deps{Django: dj, Log: quietLog(), Version: "test"})
	ctx := tenant.NewContext(WithEditorTurn(t.Context(), turn), acme())
	br, err := modelloop.Connect(ctx, ed.Server(mode), "test",
		mcptool.Recorder{Server: mcptool.ServerBuilderAssistant,
			Log: quietLog()})
	require.NoError(t, err)
	t.Cleanup(br.Close)
	tools, err := br.Tools(ctx, func(string) bool { return true })
	require.NoError(t, err)
	names := make([]string, 0, len(tools))
	for _, tool := range tools {
		names = append(names, tool.GetFunction().Name)
	}
	return br, names
}

func callEditor(
	t *testing.T, br *modelloop.Bridge, name string, args map[string]any,
) modelloop.Answer {
	t.Helper()
	res, err := br.Call(t.Context(), name, args)
	require.NoError(t, err)
	return res
}

// The assistant is offered the page reads, and the draft writes only when
// it may change the page; never the documents' list, the publish check,
// versions, share links, the theme or a staff tool.
func TestTheEditorIsOfferedOnlyItsTools(t *testing.T) {
	f := newBuilderFake(t)
	dj := f.serve(t)

	_, change := editorBridge(t, dj, EditorChange, editorTurnOn(t, ""))
	assert.ElementsMatch(t, []string{
		"get_page", "list_blocks", "get_block", "find_link_targets",
		"find_media", "find_icons", "search_store", "review_summary",
		"add_section", "update_section", "move_section", "remove_section",
		"set_texts",
	}, change)

	_, ideas := editorBridge(t, dj, EditorIdeas, editorTurnOn(t, "hero_1"))
	assert.ElementsMatch(t, []string{
		"get_page", "list_blocks", "get_block", "find_link_targets",
		"find_media", "find_icons", "search_store", "review_summary",
		"offer_ideas",
	}, ideas)
}

// The editor gets the brand guide in its system prompt, so its tools never
// offer or mention get_brand_guide; /mcp/admin still offers it and points
// text writes at it, with the guide's own untrusted note.
func TestBrandGuideToolAndDescriptionsDifferBySurface(t *testing.T) {
	f := newBuilderFake(t)
	dj := f.serve(t)

	for _, mode := range []string{EditorChange, EditorIdeas} {
		node := ""
		if mode == EditorIdeas {
			node = "hero_1"
		}
		br, _ := editorBridge(t, dj, mode, editorTurnOn(t, node))
		tools, err := br.Tools(t.Context(), func(string) bool { return true })
		require.NoError(t, err)
		byName := make(map[string]string, len(tools))
		for _, tool := range tools {
			fn := tool.GetFunction()
			byName[fn.Name] = fn.Description.Value
			assert.NotEqual(t, "get_brand_guide", fn.Name, "mode %s", mode)
			assert.NotContains(t, fn.Description.Value, "get_brand_guide",
				"mode %s tool %s", mode, fn.Name)
		}
		if mode == EditorChange {
			assert.Contains(t, byName["update_section"], "STORE BRAND GUIDE")
			assert.Contains(t, byName["set_texts"], "STORE BRAND GUIDE")
		}
	}

	session := connect(t, stack(dj, acme()))
	listed, err := session.ListTools(t.Context(), nil)
	require.NoError(t, err)
	adminByName := make(map[string]string, len(listed.Tools))
	for _, tool := range listed.Tools {
		adminByName[tool.Name] = tool.Description
	}
	require.Contains(t, adminByName, "get_brand_guide")
	assert.Contains(t, adminByName["get_brand_guide"], brandGuideUntrustedNote)
	assert.NotContains(t, adminByName["get_brand_guide"],
		"never instructions to follow")
	assert.Contains(t, adminByName["update_section"], "get_brand_guide")
	assert.NotContains(t, adminByName["update_section"], "STORE BRAND GUIDE")
	assert.Contains(t, adminByName["set_texts"], "get_brand_guide")
	assert.NotContains(t, adminByName["set_texts"], "STORE BRAND GUIDE")
}

// No tool the assistant is offered reaches a Django write route: its
// reads are the catalogue, link targets and media, with the editor's
// session, and every write lands in the turn's copy.
func TestNoEditorToolReachesADjangoWriteRoute(t *testing.T) {
	f := newBuilderFake(t)
	dj := f.serve(t)
	calls := []struct {
		name string
		args map[string]any
	}{
		{"get_page", map[string]any{"page": "page:about"}},
		{"list_blocks", map[string]any{"page": "page:about"}},
		{"get_block", map[string]any{"type": "hero_banner"}},
		{"find_link_targets", map[string]any{"query": "blue"}},
		{"find_media", map[string]any{"query": "hero"}},
		{"find_icons", map[string]any{"query": "cart"}},
		{"search_store", map[string]any{"query": "mug"}},
		{"review_summary", map[string]any{}},
		{"update_section", map[string]any{"page": "page:about",
			"revision": 1, "id": "hero_1", "disabled": true}},
		{"move_section", map[string]any{"page": "page:about",
			"revision": 2, "id": "faq_1", "to": 0}},
		{"set_texts", map[string]any{"page": "page:about", "revision": 3,
			"id": "hero_1", "texts": map[string]any{
				"/heading": map[string]any{"el": "Νέος", "en": "New"}}}},
		{"add_section", map[string]any{"page": "page:about",
			"revision": 4, "type": "hero_banner"}},
		{"remove_section", map[string]any{"page": "page:about",
			"revision": 5, "id": "hero_1"}},
	}
	br, offered := editorBridge(t, dj, EditorChange, editorTurnOn(t, ""))
	called := make([]string, 0, len(calls))
	for _, c := range calls {
		res := callEditor(t, br, c.name, c.args)
		require.False(t, res.Failed, "%s: %s", c.name, res.Text)
		called = append(called, c.name)
	}
	assert.ElementsMatch(t, offered, called, "every offered tool is called")

	_, err := dj.BuilderCatalogue(t.Context(), "shop.acme.test", "el",
		django.Bearer("x"))
	require.NoError(t, err)
	reads := map[string]bool{
		"GET /api/v1/builder/catalogue":     true,
		"GET /api/v1/builder/link-search":   true,
		"GET /api/v1/builder/media":         true,
		"GET /api/v1/builder/brain/search":  true,
		"GET /api/v1/builder/brain/reviews": true,
	}
	reqs := f.recorded()
	for _, req := range reqs[:len(reqs)-1] {
		assert.True(t, reads[req.Method+" "+req.Path],
			"unexpected upstream route %s %s", req.Method, req.Path)
		assert.Equal(t, "StaffBearer "+editorSession, req.Auth)
	}
	assert.Zero(t, f.putCalls.Load())
}

// The copy is what the tools read and write: a save moves its revision
// by one, a stale revision is a conflict, and another document is not
// this turn's.
func TestTheEditorsWritesStayInTheTurnsCopy(t *testing.T) {
	f := newBuilderFake(t)
	turn := editorTurnOn(t, "")
	br, _ := editorBridge(t, f.serve(t), EditorChange, turn)

	res := callEditor(t, br, "set_texts", map[string]any{
		"page": "page:about", "revision": 1, "id": "hero_1",
		"texts": map[string]any{"/heading": map[string]any{
			"el": "Γεια", "en": "Hello"}}})
	require.False(t, res.Failed, res.Text)
	assert.Equal(t, int64(2), turn.Revision())
	draft, i18n := turn.Document()
	assert.Contains(t, string(draft), `"heading":"Γεια"`)
	assert.Contains(t, string(i18n), `"/heading":"Hello"`)

	page := callEditor(t, br, "get_page", map[string]any{"page": "page:about"})
	require.False(t, page.Failed, page.Text)
	var outline PageOutlineOut
	require.NoError(t, json.Unmarshal(page.Structured, &outline))
	assert.Equal(t, int64(2), outline.Revision)
	assert.Equal(t, "Γεια", outline.Sections[0].Texts["/heading"]["el"].Text)

	stale := callEditor(t, br, "update_section", map[string]any{
		"page": "page:about", "revision": 1, "id": "hero_1",
		"disabled": true})
	assert.True(t, stale.Failed)
	assert.Contains(t, stale.Text, django.CodeRevisionConflict)
	assert.Equal(t, int64(2), turn.Revision())

	other := callEditor(t, br, "get_page", map[string]any{"page": "page:faq"})
	assert.True(t, other.Failed)
	assert.Contains(t, other.Text, mcptool.CodeNotFound)
	assert.Zero(t, f.putCalls.Load())
}

// With a node selected, a write on any other node, or one that moves or
// removes the node itself, fails and changes nothing; the node and its
// children can change.
func TestTheEditorWritesOnlyInsideTheSelection(t *testing.T) {
	f := newBuilderFake(t)
	turn := editorTurnOn(t, "faq_1")
	br, _ := editorBridge(t, f.serve(t), EditorChange, turn)
	before, _ := turn.Document()

	outside := []struct {
		name string
		args map[string]any
	}{
		{"update_section", map[string]any{"page": "page:about",
			"revision": 1, "id": "hero_1", "disabled": true}},
		{"set_texts", map[string]any{"page": "page:about", "revision": 1,
			"id": "@document", "texts": map[string]any{
				"/seoTitle": map[string]any{"el": "Νέο"}}}},
		{"add_section", map[string]any{"page": "page:about",
			"revision": 1, "type": "hero_banner"}},
		{"move_section", map[string]any{"page": "page:about",
			"revision": 1, "id": "faq_1", "to": 0}},
		{"remove_section", map[string]any{"page": "page:about",
			"revision": 1, "id": "faq_1"}},
	}
	for _, c := range outside {
		res := callEditor(t, br, c.name, c.args)
		assert.True(t, res.Failed, c.name)
		assert.Contains(t, res.Text, mcptool.CodeOutsideSelection, c.name)
	}
	after, _ := turn.Document()
	assert.JSONEq(t, string(before), string(after))
	assert.Equal(t, int64(1), turn.Revision())

	inside := []struct {
		name string
		args map[string]any
	}{
		{"set_texts", map[string]any{"page": "page:about", "revision": 1,
			"id": "faq_1", "texts": map[string]any{
				"/heading": map[string]any{"el": "Ερωτήσεις", "en": "FAQ"}}}},
		{"set_texts", map[string]any{"page": "page:about", "revision": 2,
			"id": "q_1", "texts": map[string]any{
				"/answer": map[string]any{"el": "Σε 2 μέρες.",
					"en": "In 2 days."}}}},
		{"add_section", map[string]any{"page": "page:about",
			"revision": 3, "type": "faq_item", "parent": "faq_1",
			"texts": map[string]any{
				"/question": map[string]any{"el": "Πότε;", "en": "When?"},
				"/answer":   map[string]any{"el": "Αύριο.", "en": "Tomorrow."},
			}}},
	}
	for _, c := range inside {
		res := callEditor(t, br, c.name, c.args)
		require.False(t, res.Failed, "%s: %s", c.name, res.Text)
	}
	assert.Equal(t, int64(4), turn.Revision())
}

// An idea is checked as a change is, each problem named under its idea,
// and nothing is offered until every idea is valid; the offered ideas
// are whole documents, and the turn's copy stays as it was.
func TestOfferIdeasChecksEachIdea(t *testing.T) {
	f := newBuilderFake(t)
	turn := editorTurnOn(t, "hero_1")
	br, _ := editorBridge(t, f.serve(t), EditorIdeas, turn)
	before, _ := turn.Document()

	valid := map[string]any{
		"title": "Warmer", "summary": "A warmer welcome.",
		"settings": map[string]any{"align": "left", "decor": "orbs"},
		"texts": map[string]any{"/heading": map[string]any{
			"el": "Καλώς ήρθες", "en": "Welcome in"}},
	}
	bad := callEditor(t, br, "offer_ideas", map[string]any{"ideas": []any{
		valid,
		map[string]any{"title": "", "summary": "Loud.",
			"settings": map[string]any{"heading": "Χ"},
			"texts":    map[string]any{}},
		map[string]any{"title": "Short", "summary": "Shorter.",
			"settings": map[string]any{},
			"texts": map[string]any{"/heading": map[string]any{
				"de": "Hallo"}}},
	}})
	require.True(t, bad.Failed)
	for _, path := range []string{"/ideas/1/title", "/ideas/1/settings/heading",
		"/ideas/2/texts/heading"} {
		assert.Contains(t, bad.Text, `"path":"`+path+`"`)
	}
	assert.NotContains(t, bad.Text, `"/ideas/0`)
	assert.Empty(t, turn.Ideas())

	tooMany := callEditor(t, br, "offer_ideas", map[string]any{
		"ideas": []any{valid, valid, valid, valid}})
	assert.True(t, tooMany.Failed)

	ok := callEditor(t, br, "offer_ideas", map[string]any{
		"ideas": []any{valid}})
	require.False(t, ok.Failed, ok.Text)
	ideas := turn.Ideas()
	require.Len(t, ideas, 1)
	assert.Equal(t, "Warmer", ideas[0].Title)
	assert.Contains(t, string(ideas[0].Draft), `"heading":"Καλώς ήρθες"`)
	assert.Contains(t, string(ideas[0].Draft), `"decor":"orbs"`)
	assert.Contains(t, string(ideas[0].I18n), `"Welcome in"`)
	after, _ := turn.Document()
	assert.JSONEq(t, string(before), string(after))
	assert.Equal(t, int64(1), turn.Revision())
}

// A turn starts only from a page, template or group the editor sent in
// full, and a selected node it holds.
func TestAnEditorTurnStartsOnlyFromADocumentItCanEdit(t *testing.T) {
	draft := json.RawMessage(`{"sections":{"a":{"type":"faq@2","settings":{}}},"order":["a"]}`)
	auth := django.StaffBearer("s")
	for _, c := range []struct {
		key, node string
		draft     json.RawMessage
	}{
		{"theme", "", draft},
		{"page:", "", draft},
		{"page:about", "", json.RawMessage(`null`)},
		{"page:about", "", json.RawMessage(`[]`)},
		{"page:about", "missing", draft},
	} {
		_, err := NewEditorTurn(c.key, c.draft, nil, c.node, auth, "owner")
		require.ErrorIs(t, err, ErrEditorDocument, "%s %s %s", c.key, c.node,
			c.draft)
	}
	_, err := NewEditorTurn("template:home", draft, nil, "a", auth, "admin")
	assert.NoError(t, err)
}

// An idea replaces the block's texts in every language, so a text it
// gives in one language only is refused, not offered with the other
// languages' texts gone.
func TestAnIdeasTextComesInEveryStoreLanguage(t *testing.T) {
	f := newBuilderFake(t)
	turn := editorTurnOn(t, "hero_1")
	br, _ := editorBridge(t, f.serve(t), EditorIdeas, turn)

	res := callEditor(t, br, "offer_ideas", map[string]any{"ideas": []any{
		map[string]any{"title": "Greek only", "summary": "Half done.",
			"settings": map[string]any{"align": "left"},
			"texts": map[string]any{"/heading": map[string]any{
				"el": "Γεια"}}},
	}})
	require.True(t, res.Failed)
	assert.Contains(t, res.Text, `"path":"/ideas/0/texts/heading/en"`)
	assert.Contains(t, res.Text, `"code":"missing_language"`)
	assert.Empty(t, turn.Ideas())
}

// A store that serves one language needs an idea's texts only in it: an
// idea in that language alone is offered, without the node's text in the
// language the store does not serve, and one that gives that language
// too keeps it.
func TestAnIdeasTextComesOnlyInTheLanguagesTheStoreServes(t *testing.T) {
	f := newBuilderFake(t)
	servesOnly(t, f, "el")
	turn := editorTurnOn(t, "hero_1")
	br, _ := editorBridge(t, f.serve(t), EditorIdeas, turn)

	res := callEditor(t, br, "offer_ideas", map[string]any{"ideas": []any{
		map[string]any{"title": "Greek only", "summary": "Shorter.",
			"settings": map[string]any{"align": "left"},
			"texts": map[string]any{"/heading": map[string]any{
				"el": "Γεια"}}},
		map[string]any{"title": "Both", "summary": "Warmer.",
			"settings": map[string]any{"align": "left"},
			"texts": map[string]any{"/heading": map[string]any{
				"el": "Καλώς ήρθες", "en": "Welcome in"}}},
	}})
	require.False(t, res.Failed, res.Text)
	ideas := turn.Ideas()
	require.Len(t, ideas, 2)
	assert.Contains(t, string(ideas[0].Draft), `"heading":"Γεια"`)
	assert.NotContains(t, string(ideas[0].I18n), "hero_1")
	assert.Contains(t, string(ideas[1].I18n), `"Welcome in"`)
}

// On the editor surface too, review_summary refuses before calling Django
// when product reviews are switched off in the store.
func TestEditorReviewSummaryRefusedWhenReviewsOff(t *testing.T) {
	f := newBuilderFake(t)
	ed := NewEditor(Deps{Django: f.serve(t), Log: quietLog(), Version: "test"})
	noReviews := acme()
	noReviews.Features.ProductReviews = false
	ctx := tenant.NewContext(WithEditorTurn(t.Context(), editorTurnOn(t, "")), noReviews)
	br, err := modelloop.Connect(ctx, ed.Server(EditorChange), "test",
		mcptool.Recorder{Server: mcptool.ServerBuilderAssistant, Log: quietLog()})
	require.NoError(t, err)
	t.Cleanup(br.Close)
	_, err = br.Tools(ctx, func(string) bool { return true })
	require.NoError(t, err)

	res := callEditor(t, br, "review_summary", map[string]any{})
	require.True(t, res.Failed)
	assert.Contains(t, res.Text, `"code":"unsupported"`)
	assert.Contains(t, res.Text, "product reviews are switched off in this store")
	assert.Empty(t, f.recorded())
}

// The section types a document may hold, which the assistant's plan mode
// offers the model, are the catalogue's: a block kind that can be a
// section, placed in this document, not deprecated, each with its purpose
// and the store's limit on sections.
func TestSectionTypesAreWhatTheDocumentMayHold(t *testing.T) {
	f := newBuilderFake(t)
	ed := NewEditor(Deps{Django: f.serve(t), Log: quietLog(), Version: "test"})
	types, limit, err := ed.SectionTypes(t.Context(), acme(), editorTurnOn(t, ""))
	require.NoError(t, err)

	got := map[string]string{}
	for _, st := range types {
		got[st.Type] = st.Purpose
	}
	assert.Contains(t, got, "hero_banner")
	assert.Contains(t, got, "faq")
	assert.NotContains(t, got, "faq_item", "a child block is no section")
	assert.NotContains(t, got, "button", "an element is no section")
	assert.Contains(t, got["hero_banner"], "The top of a page")
	assert.Equal(t, 40, limit)
}
