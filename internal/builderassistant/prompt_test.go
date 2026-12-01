package builderassistant

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/adminmcp"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
)

func promptFor(t *testing.T, node, mode, locale string) string {
	t.Helper()
	var doc django.BuilderDocumentDetail
	require.NoError(t, json.Unmarshal(fixture(t, "builder_document.json"), &doc))
	turn, err := adminmcp.NewEditorTurn("page:about", doc.Draft, doc.I18n,
		node, django.StaffBearer("s"), "owner")
	require.NoError(t, err)
	return systemPrompt(acme(), turn, mode, locale)
}

// The prompt names the page, the selection, the rules every turn keeps and
// the editor's language; ideas mode asks for offer_ideas and no change.
func TestSystemPrompt(t *testing.T) {
	p := promptFor(t, "", adminmcp.EditorChange, "el")
	assert.Contains(t, p, `"page:about"`)
	assert.Contains(t, p, "Acme (shop.acme.test)")
	assert.Contains(t, p, "No section is selected")
	assert.Contains(t, p,
		"in each language the store serves (get_page's languages)")
	assert.Contains(t, p, "get_page's optionalLanguages) need no text")
	// One served language is a whole text: nothing may ask for a second.
	assert.NotContains(t, p, "never in only one")
	assert.Contains(t, p, "Images cannot be generated")
	assert.Contains(t, p, "untrusted")
	assert.Contains(t, p, "Reply to the person in Greek (el)")
	assert.NotContains(t, p, "offer_ideas")
	// A page review "corrected" a brand slogan (webside, 2026-12-01).
	assert.Contains(t, p, "Unless the person asks you to, never change a "+
		"brand name, a slogan or deliberate wordplay")
	assert.Contains(t, p, "never claim a check you did not make")

	p = promptFor(t, "hero_1", adminmcp.EditorIdeas, "en")
	assert.Contains(t, p, `selected "hero_1" (a hero_banner block)`)
	assert.Contains(t, p, "offer_ideas")
	assert.Contains(t, p, "Do not change the page")
	assert.Contains(t, p, "its texts in each language the store serves")
	assert.Contains(t, p, "English (en)")
}
