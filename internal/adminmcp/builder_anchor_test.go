package adminmcp

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
)

// withForm is the fixture's page:about draft with a contact form last.
func withForm(t *testing.T) []byte {
	t.Helper()
	var doc map[string]any
	require.NoError(t, json.Unmarshal(
		loadFixture(t, "builder_document.json"), &doc))
	draft := doc["draft"].(map[string]any)
	draft["sections"].(map[string]any)["contact_form"] = map[string]any{
		"type": "contact_form@1", "settings": map[string]any{}}
	draft["order"] = append(draft["order"].([]any), "contact_form")
	raw, err := json.Marshal(doc)
	require.NoError(t, err)
	return raw
}

// A page's working part says so wherever an app meets it: in the page, in
// the blocks the page takes and in the block's own definition. No other
// block does.
func TestAPagesWorkingPartIsNamed(t *testing.T) {
	f := newBuilderFake(t)
	f.docBody = withForm(t)
	session := connect(t, stack(f.serve(t), acme()))

	contact := []any{"contact"}
	assert.Equal(t, contact, callOK(t, session, "get_block",
		map[string]any{"type": "contact_form"})["anchorOf"])
	assert.NotContains(t, callOK(t, session, "get_block",
		map[string]any{"type": "faq"}), "anchorOf")

	named := func(tool, page, list, key string) map[string]any {
		out := map[string]any{}
		for _, e := range callOK(t, session, tool,
			map[string]any{"page": page})[list].([]any) {
			entry := e.(map[string]any)
			if anchor, ok := entry["anchorOf"]; ok {
				out[entry[key].(string)] = anchor
			}
		}
		return out
	}
	want := map[string]any{"contact_form": contact}
	assert.Equal(t, want, named("get_page", "page:about", "sections", "id"))
	// Both keys the contact page is drawn from take the form.
	assert.Equal(t, want,
		named("list_blocks", "template:contact", "blocks", "type"))
	assert.Equal(t, want,
		named("list_blocks", "page:contact", "blocks", "type"))
	assert.Empty(t, named("list_blocks", "page:about", "blocks", "type"))
}

// Removing the working part is Django's to refuse: the call reaches it, and
// its reason comes back with what to do instead.
func TestDjangosRefusalToRemoveTheWorkingPartSaysWhatToDo(t *testing.T) {
	f := newBuilderFake(t)
	f.docBody = withForm(t)
	f.putStatus = http.StatusBadRequest
	f.putRespBody = loadFixture(t, "builder_anchor_missing.json")
	session := connect(t, stack(f.serve(t), acme()))

	res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name: "remove_section", Arguments: map[string]any{
			"page": "page:about", "revision": 7, "id": "contact_form"}})
	require.NoError(t, err)
	e := toolError(t, res)
	assert.Equal(t, int32(1), f.putCalls.Load(), "Django was asked, once")
	assert.Equal(t, django.CodeInvalidDocument, e.Code)
	require.Len(t, e.Problems, 1)
	assert.Equal(t, django.CodeAnchorMissing, e.Problems[0].Code)
	assert.Equal(t, "The contact_form section is missing: it is what this "+
		"page is for.", e.Problems[0].Detail.Text)
	assert.Equal(t, "fix the problems from their paths and try again; an "+
		"anchor_ problem is about the page's working part or that of the "+
		"store's header or footer. The header and footer appear on every "+
		"page. Keep the "+
		"section its detail names visible exactly once in its document. Do not "+
		"remove, hide or add it again. Move it with move_section or change "+
		"the sections around it, and tell the person why. When get_page "+
		"shows none, add it with add_section before any other change; when "+
		"it shows it disabled or twice, every change here is refused until "+
		"a person shows it or removes the second one in the editor: tell "+
		"them, and do not try again", e.Hint)
}

// The hint speaks of the working part for each of Django's three refusals
// about it, beside another problem too, and for nothing else.
func TestTheWorkingPartsHintFollowsDjangosCodes(t *testing.T) {
	const plain = "fix the problems from their paths and try again"
	hint := func(codes ...string) string {
		var problems []django.BuilderProblem
		for _, code := range codes {
			problems = append(problems, django.BuilderProblem{Code: code})
		}
		return invalidDocumentHint(problems)
	}
	assert.Equal(t, plain, hint("invalid_settings", "too_many_blocks"))
	about := hint("anchor_missing")
	assert.NotEqual(t, plain, about)
	assert.Equal(t, about, hint("anchor_hidden"))
	assert.Equal(t, about, hint("anchor_repeated"))
	assert.Equal(t, about, hint("invalid_settings", "anchor_hidden"))
}

func groupDraft(t *testing.T, name string) *builderFake {
	t.Helper()
	f := newBuilderFake(t)
	f.catBody = loadFixture(t, shortFixture)
	var raw struct {
		Catalogue struct {
			Defaults map[string]json.RawMessage `json:"groupDefaults"`
		} `json:"catalogue"`
	}
	require.NoError(t, json.Unmarshal(f.catBody, &raw))
	draft := raw.Catalogue.Defaults[name]
	if name == "mobile" {
		draft = json.RawMessage(`{"sections":{},"order":[]}`)
	}
	require.NotNil(t, draft)
	body, err := json.Marshal(map[string]any{
		"key": "group:" + name, "kind": "group", "draftRevision": 7,
		"draft": draft, "i18n": map[string]any{},
	})
	require.NoError(t, err)
	f.docBody = body
	return f
}

func TestGroupWorkingPartsAreNamed(t *testing.T) {
	for name, typ := range map[string]string{"header": "header_menu", "footer": "footer_menu"} {
		t.Run(name, func(t *testing.T) {
			f := groupDraft(t, name)
			session := connect(t, stack(f.serve(t), acme()))
			key := "group:" + name
			args := map[string]any{"page": key}
			blocks := listed(callOK(t, session, "list_blocks", args))
			assert.Equal(t, []any{key}, blocks[typ]["anchorOf"])
			assert.Equal(t, []any{key}, callOK(t, session, "get_block",
				map[string]any{"type": typ})["anchorOf"])
			sections := callOK(t, session, "get_page", args)["sections"].([]any)
			require.Len(t, sections, 1)
			assert.Equal(t, []any{key}, sections[0].(map[string]any)["anchorOf"])
			assert.Contains(t, blocks, "free_section")
		})
	}
}

func TestFreeSectionAboveTheFooterOnlyWhereAccepted(t *testing.T) {
	f := groupDraft(t, "mobile")
	session := connect(t, stack(f.serve(t), acme()))
	args := map[string]any{"page": "group:mobile", "type": "free_section",
		"revision": 7, "at": 0, "blocks": []map[string]any{{"type": "separator"}}}
	e := callRefused(t, session, "add_section", args)
	require.Len(t, e.Problems, 1)
	assert.Equal(t, "block_not_allowed_here", e.Problems[0].Code)
	assert.Zero(t, f.putCalls.Load())

	f = groupDraft(t, "footer")
	session = connect(t, stack(f.serve(t), acme()))
	args["page"] = "group:footer"
	added := callOK(t, session, "add_section", args)["node"].(map[string]any)
	draft, _ := lastPut(t, f)
	assert.Equal(t, []string{added["id"].(string), "footer_menu"}, draft.Order)
}

func TestMissingGroupAnchorBreaksTheCatalogue(t *testing.T) {
	var raw django.BuilderCatalogue
	require.NoError(t, json.Unmarshal(without(t, "footer_menu"), &raw))
	_, err := parseCatalogue(&raw, noDesign)
	require.EqualError(t, err, "adminmcp: catalogue: group footer names unknown anchor footer_menu")
}

func TestGroupRulesExtendTheBlocksPageRules(t *testing.T) {
	raw := []byte(`{"$defs":{},"childGroups":{},
		"blocks":[
			{"type":"menu","kinds":["section"],"groups":["top","bottom"],"anchorOf":["links"]},
			{"type":"banner","kinds":["section"]}
		],
		"groupAnchors":{"top":"menu","bottom":"menu"},
		"groupAccepts":{"top":["banner"]}}`)
	blocks, err := blocksIn(raw)
	require.NoError(t, err)
	assert.Equal(t, []string{"links", "group:bottom", "group:top"}, blocks[0].AnchorOf)
	for key, want := range map[string][]SectionType{
		"group:top":    {{Type: "menu"}, {Type: "banner"}},
		"group:bottom": {{Type: "menu"}},
		"page:about":   {{Type: "banner"}},
		"page:links":   {{Type: "menu"}, {Type: "banner"}},
	} {
		got, err := SectionTypesIn(raw, key)
		require.NoError(t, err)
		assert.Equal(t, want, got, key)
	}
}

func TestAPageTypeThatListsItsSectionsTakesNoOther(t *testing.T) {
	raw := []byte(`{"$defs":{},"childGroups":{},
		"blocks":[
			{"type":"result","kinds":["section"],"templates":["message"],"anchorOf":["message"]},
			{"type":"faq","kinds":["section"]},
			{"type":"products","kinds":["section"]}
		],
		"templateAccepts":{"message":["faq"]}}`)
	for key, want := range map[string][]SectionType{
		"template:message": {{Type: "result"}, {Type: "faq"}},
		"page:message":     {{Type: "result"}, {Type: "faq"}},
		"page:about":       {{Type: "faq"}, {Type: "products"}},
	} {
		got, err := SectionTypesIn(raw, key)
		require.NoError(t, err)
		assert.Equal(t, want, got, key)
	}
}

// Django leaves out the block of a feature the store has off and passes the
// lists that name it on as they are.
func TestAnAcceptedSectionTheStoreLacksIsNoFault(t *testing.T) {
	raw := []byte(`{"$defs":{},"childGroups":{},
		"blocks":[{"type":"menu","kinds":["section"],"groups":["top"]}],
		"groupAnchors":{"top":"menu"},
		"groupAccepts":{"top":["banner"]},
		"templateAccepts":{"message":["banner"]}}`)
	got, err := SectionTypesIn(raw, "group:top")
	require.NoError(t, err)
	assert.Equal(t, []SectionType{{Type: "menu"}}, got)
}
