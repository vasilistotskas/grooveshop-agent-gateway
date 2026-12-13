//go:build realstack

package realstack

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const heroPage = "page:realstack-hero"

// partOf is the block of section in a get_page outline that is its part
// in slot, or nil.
func partOf(section map[string]any, slot string) map[string]any {
	for _, b := range section["blocks"].([]any) {
		if block := b.(map[string]any); block["slot"] == slot {
			return block
		}
	}
	return nil
}

// An ADMIN's app adds a hero, which Django refuses without its fixed
// parts (its picture, search and two buttons, and the open slot the store
// adds elements into), finds "the second button"
// by its slot, writes its label and
// style by its id, and cannot remove it alone, only hide it: the real
// Django and catalogue agree with the gateway on every part id.
func TestAnAppEditsAHerosSecondButtonByName(t *testing.T) {
	personPublishesPage(t, "parts-owner@realstack.test", heroPage)
	s, _ := builderSession(t, "parts-admin@realstack.test", builderScopes)

	block := structured(t, call(t, s, "get_block",
		map[string]any{"type": "hero_showcase"}))
	assert.Equal(t, map[string]any{
		"extras": "element_group", "image": "image", "primaryButton": "button",
		"search": "search", "secondaryButton": "button",
	}, block["parts"])

	added := structured(t, call(t, s, "add_section", map[string]any{
		"page": heroPage, "revision": revisionOf(t, getPage(t, s, heroPage)),
		"type":  "hero_showcase",
		"texts": map[string]any{"/heading": byLanguage("Καλώς ήρθατε", "Welcome")},
	}))
	hero := added["node"].(map[string]any)["id"].(string)

	second := partOf(sectionOf(getPage(t, s, heroPage), hero), "secondaryButton")
	require.NotNil(t, second, "Django saved the hero with its second button")
	part := second["id"].(string)
	assert.Equal(t, hero+"-secondaryButton", part)
	require.NotNil(t, partOf(sectionOf(getPage(t, s, heroPage), hero), "primaryButton"))

	texted := revisionOf(t, structured(t, call(t, s, "set_texts", map[string]any{
		"page": heroPage, "revision": revisionOf(t, added), "id": part,
		"texts": map[string]any{"/label": byLanguage("Δες τις προσφορές", "See the offers")},
	})))
	styled := revisionOf(t, structured(t, call(t, s, "update_section", map[string]any{
		"page": heroPage, "revision": texted, "id": part,
		"settings": map[string]any{"variant": "outline"},
	})))

	refused := errorText(t, call(t, s, "remove_section", map[string]any{
		"page": heroPage, "revision": styled, "id": part}))
	assert.Contains(t, refused, `"code":"static_part"`)

	page := getPage(t, s, heroPage)
	assert.Equal(t, styled, revisionOf(t, page), "the refused removal saved nothing")
	second = partOf(sectionOf(page, hero), "secondaryButton")
	require.NotNil(t, second)
	assert.Equal(t, "outline", second["settings"].(map[string]any)["variant"])
	label := second["texts"].(map[string]any)["/label"].(map[string]any)
	assert.Equal(t, "Δες τις προσφορές", untrustedText(t, label["el"]))
	assert.Equal(t, "See the offers", untrustedText(t, label["en"]))

	hidden := structured(t, call(t, s, "update_section", map[string]any{
		"page": heroPage, "revision": styled, "id": part, "disabled": true,
	}))
	assert.Greater(t, revisionOf(t, hidden), styled, "Django saved the hidden part")
	page = getPage(t, s, heroPage)
	assert.Equal(t, revisionOf(t, hidden), revisionOf(t, page))
	second = partOf(sectionOf(page, hero), "secondaryButton")
	require.NotNil(t, second, "a hidden part stays in the draft")
	assert.Equal(t, true, second["disabled"], "Django holds the part hidden")
}
