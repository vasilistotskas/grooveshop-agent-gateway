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
		"anchor_ problem is about the page's working part, the section its "+
		"detail names, which the page holds exactly once and shown: do not "+
		"remove, hide or add it again, move it with move_section or change "+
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
