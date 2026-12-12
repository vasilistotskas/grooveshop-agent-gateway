package adminmcp

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const heroBannerPurpose = "The top of a page: a large picture with an eyebrow, a heading, a subheading, up to two buttons and an optional proof row of figures, left or centre aligned on a light or dark theme (in ekfyseosfyteias the dark theme lays the text on a card over the picture's lower edge, and the proof row shows only in its standard layout). Use it as the first section of a home or landing page."

// list_blocks and get_block, and with them the page editor's assistant,
// which runs the same tools, show each block's purpose from the catalogue
// as the storefront wrote it.
func TestBlocksShowTheirPurpose(t *testing.T) {
	f := newBuilderFake(t)
	session := connect(t, stack(f.serve(t), acme()))

	block := callOK(t, session, "get_block", map[string]any{"type": "hero_banner"})
	assert.Equal(t, heroBannerPurpose, block["purpose"])

	list := callOK(t, session, "list_blocks", map[string]any{"page": "page:about"})
	purposes := map[string]any{}
	for _, b := range list["blocks"].([]any) {
		entry := b.(map[string]any)
		purposes[entry["type"].(string)] = entry["purpose"]
	}
	assert.Equal(t, heroBannerPurpose, purposes["hero_banner"])
	assert.Equal(t, "One question and its answer inside an FAQ section. "+
		"Add one per question.", purposes["faq_item"])
}

// A catalogue from before the storefront release that adds the purpose
// carries none: the tools show none, and refuse nothing.
func TestABlockWithoutAPurposeShowsNone(t *testing.T) {
	var cat map[string]any
	require.NoError(t, json.Unmarshal(loadFixture(t, "builder_catalogue.json"), &cat))
	for _, b := range cat["catalogue"].(map[string]any)["blocks"].([]any) {
		delete(b.(map[string]any), "purpose")
	}
	raw, err := json.Marshal(cat)
	require.NoError(t, err)

	f := newBuilderFake(t)
	f.catHandler = func(*http.Request) []byte { return raw }
	session := connect(t, stack(f.serve(t), acme()))

	assert.NotContains(t, callOK(t, session, "get_block",
		map[string]any{"type": "hero_banner"}), "purpose")
	list := callOK(t, session, "list_blocks", map[string]any{"page": "page:about"})
	require.NotEmpty(t, list["blocks"])
	for _, b := range list["blocks"].([]any) {
		assert.NotContains(t, b, "purpose")
	}
}
