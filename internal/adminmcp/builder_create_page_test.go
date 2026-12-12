package adminmcp

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/mcptool"
)

var launchTitle = map[string]any{"el": "Έναρξη", "en": "Launch"}

func createPageCall(
	t *testing.T, session *mcp.ClientSession, args map[string]any,
) *mcp.CallToolResult {
	t.Helper()
	res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name: "create_page", Arguments: args})
	require.NoError(t, err)
	return res
}

// putsTo is the draft saves the store was sent, in order.
func putsTo(f *builderFake) []recordedReq {
	var out []recordedReq
	for _, r := range f.recorded() {
		if r.Method == http.MethodPut {
			out = append(out, r)
		}
	}
	return out
}

func TestCreatePageSavesTheFirstDraftAgainstRevisionZero(t *testing.T) {
	f := newBuilderFake(t)
	session := connect(t, stack(f.serve(t), acme()))

	res := createPageCall(t, session, map[string]any{
		"key": "page:launch", "title": launchTitle,
		"sections": []any{
			map[string]any{"type": "hero_banner",
				"texts": map[string]any{"/heading": map[string]any{
					"el": "Καλώς ήρθατε", "en": "Welcome"}}},
			map[string]any{"type": "faq", "blocks": []any{map[string]any{
				"type": "faq_item",
				"texts": map[string]any{
					"/question": map[string]any{"el": "Πότε;", "en": "When?"},
					"/answer":   map[string]any{"el": "Αύριο.", "en": "Tomorrow."},
				}}}},
		},
	})
	require.False(t, res.IsError, "%v", res.Content)

	puts := putsTo(f)
	require.Len(t, puts, 1)
	assert.Equal(t, "/api/v1/builder/documents/page:launch/draft", puts[0].Path)
	assert.Equal(t, `"0"`, puts[0].IfMatch,
		"the first save names the revision of a document that does not exist")
	var sent struct {
		Draft draftDoc  `json:"draft"`
		I18n  draftI18n `json:"i18n"`
	}
	require.NoError(t, json.Unmarshal([]byte(puts[0].Body), &sent))
	assert.Equal(t, "Έναρξη", sent.Draft.Settings["seoTitle"])
	assert.Equal(t, "Launch", sent.I18n["en"]["@document"]["/seoTitle"])
	require.Len(t, sent.Draft.Order, 2)
	assert.True(t, strings.HasPrefix(sent.Draft.Order[0], "hero_banner_"))
	assert.True(t, strings.HasPrefix(sent.Draft.Order[1], "faq_"))
	assert.Equal(t, "Welcome", sent.I18n["en"][sent.Draft.Order[0]]["/heading"])

	raw, err := json.Marshal(res.StructuredContent)
	require.NoError(t, err)
	var out CreatePageOut
	require.NoError(t, json.Unmarshal(raw, &out))
	assert.Equal(t, "page:launch", out.Page)
	assert.EqualValues(t, 8, out.Revision)
	assert.Equal(t, "/launch", out.Path)
	assert.Len(t, out.Sections, 2)
	assert.Contains(t, out.Next, "preview_link")
	assert.Contains(t, out.Next, "a person publishes it in the editor")
	for _, r := range f.recorded() {
		assert.NotEqual(t, "/api/v1/builder/preview-links", r.Path,
			"a preview link is made when asked for, never by a create")
	}
}

// Django's key pattern admits keys no address serves; the storefront
// serves only isCustomPageSlug slugs, so create_page refuses the rest.
func TestCreatePageRefusesAKeyTheStorefrontCannotServe(t *testing.T) {
	for name, key := range map[string]string{
		"an underscore":                  "page:my_page",
		"a route of the storefront":      "page:cart",
		"a route in app/pages":           "page:products",
		"a gateway path":                 "page:mcp",
		"a language code":                "page:en",
		"a template the catalogue lists": "page:home",
		"a template with a hyphen":       "page:blog-post",
		"a template of one design":       "page:what-is-microlearning",
		"an upper case letter":           "page:Launch",
		"a leading hyphen":               "page:-launch",
		"65 characters":                  "page:" + strings.Repeat("a", 65),
	} {
		t.Run(name, func(t *testing.T) {
			f := newBuilderFake(t)
			session := connect(t, stack(f.serve(t), acme()))
			res := createPageCall(t, session, map[string]any{
				"key": key, "title": launchTitle})
			e := toolError(t, res)
			assert.Equal(t, mcptool.CodeInvalid, e.Code)
			require.Len(t, e.Problems, 1)
			assert.Equal(t, "/key", e.Problems[0].Path)
			assert.Contains(t, e.Problems[0].Message, "cannot serve")
			assert.Empty(t, putsTo(f))
		})
	}
}

func TestCreatePageNamesTheAddressItIsServedAt(t *testing.T) {
	f := newBuilderFake(t)
	session := connect(t, stack(f.serve(t), acme()))

	res := createPageCall(t, session, map[string]any{
		"key": "page:summer-offers", "title": launchTitle})
	require.False(t, res.IsError, "%v", res.Content)
	raw, err := json.Marshal(res.StructuredContent)
	require.NoError(t, err)
	var out CreatePageOut
	require.NoError(t, json.Unmarshal(raw, &out))
	assert.Equal(t, "/summer-offers", out.Path)
	assert.Contains(t, out.Next, "served at /summer-offers")
}

func TestCreatePageCreatesOnlyPages(t *testing.T) {
	f := newBuilderFake(t)
	session := connect(t, stack(f.serve(t), acme()))

	for _, key := range []string{"theme", "group:footer", "template:home", "launch"} {
		res := createPageCall(t, session, map[string]any{
			"key": key, "title": launchTitle})
		e := toolError(t, res)
		assert.Equal(t, mcptool.CodeInvalid, e.Code, key)
		require.Len(t, e.Problems, 1, key)
		assert.Equal(t, "/key", e.Problems[0].Path, key)
	}
	assert.Empty(t, putsTo(f))
}

func TestCreatePageOwesTheTitleInEveryLanguageTheStoreServes(t *testing.T) {
	f := newBuilderFake(t)
	session := connect(t, stack(f.serve(t), acme()))

	cases := map[string]struct {
		title map[string]any
		path  string
		code  string
	}{
		"overlay left out": {map[string]any{"el": "Έναρξη"}, "/title/en", "missing_language"},
		"base left out":    {map[string]any{"en": "Launch"}, "/title/el", "missing_language"},
		"blank":            {map[string]any{"el": "Έναρξη", "en": "  "}, "/title/en", "missing_language"},
		"unknown language": {map[string]any{"el": "Έναρξη", "en": "Launch", "xx": "?"}, "/title", "unknown_locale"},
		"too long": {map[string]any{"el": strings.Repeat("α", 71), "en": "Launch"},
			"/title/el", ""},
	}
	for name, c := range cases {
		res := createPageCall(t, session, map[string]any{
			"key": "page:launch", "title": c.title})
		e := toolError(t, res)
		assert.Equal(t, mcptool.CodeInvalid, e.Code, name)
		require.NotEmpty(t, e.Problems, name)
		assert.Equal(t, c.path, e.Problems[0].Path, name)
		if c.code != "" {
			assert.Equal(t, c.code, e.Problems[0].Code, name)
		}
	}
	assert.Empty(t, putsTo(f), "a refused title saves nothing")
}

func TestCreatePageChecksEachSectionAndNamesItByItsPlace(t *testing.T) {
	f := newBuilderFake(t)
	session := connect(t, stack(f.serve(t), acme()))

	res := createPageCall(t, session, map[string]any{
		"key": "page:launch", "title": launchTitle,
		"sections": []any{
			map[string]any{"type": "hero_banner"},
			map[string]any{"type": "no_such_block"},
		},
	})
	e := toolError(t, res)
	require.Len(t, e.Problems, 1)
	assert.Equal(t, "/sections/1/type", e.Problems[0].Path)
	assert.Equal(t, django.CodeUnknownBlockType, e.Problems[0].Code)

	res = createPageCall(t, session, map[string]any{
		"key": "page:launch", "title": launchTitle,
		"sections": []any{map[string]any{"type": "hero_banner",
			"settings": map[string]any{"notARealSetting": 1}}},
	})
	e = toolError(t, res)
	require.NotEmpty(t, e.Problems)
	assert.True(t, strings.HasPrefix(e.Problems[0].Path, "/sections/0"),
		"%s", e.Problems[0].Path)

	res = createPageCall(t, session, map[string]any{
		"key": "page:launch", "title": launchTitle,
		"sections": []any{map[string]any{"type": "hero_banner",
			"settings": map[string]any{"heading": "no, a text"}}},
	})
	e = toolError(t, res)
	require.NotEmpty(t, e.Problems)
	assert.Equal(t, "/sections/0/heading", e.Problems[0].Path)
	assert.Equal(t, "translatable_setting", e.Problems[0].Code)
	assert.Empty(t, putsTo(f), "a section the catalogue refuses saves nothing")
}

func TestCreatePageRefusesMoreSectionsThanAPageHolds(t *testing.T) {
	f := newBuilderFake(t)
	session := connect(t, stack(f.serve(t), acme()))

	sections := make([]any, 41)
	for i := range sections {
		sections[i] = map[string]any{"type": "hero_banner"}
	}
	e := toolError(t, createPageCall(t, session, map[string]any{
		"key": "page:launch", "title": launchTitle, "sections": sections}))
	require.Len(t, e.Problems, 1)
	assert.Equal(t, "/sections", e.Problems[0].Path)
	assert.Equal(t, "too_many_blocks", e.Problems[0].Code)
	// add_section refuses past the same limit: the hint never sends the
	// caller there.
	assert.NotContains(t, e.Hint, "add_section")
	assert.Empty(t, putsTo(f))
}

// Django answers a key in use with the revision conflict it answers a
// stale save with: for a create it means the page exists.
func TestCreatePageSaysWhenTheKeyIsTaken(t *testing.T) {
	f := newBuilderFake(t)
	f.putStatus = http.StatusConflict
	f.putRespBody = loadFixture(t, "builder_revision_conflict.json")
	session := connect(t, stack(f.serve(t), acme()))

	e := toolError(t, createPageCall(t, session, map[string]any{
		"key": "page:delivery", "title": launchTitle}))
	assert.Equal(t, mcptool.CodeConflict, e.Code)
	assert.Contains(t, e.Hint, "already exists")
	assert.Contains(t, e.Hint, "revision 9")
	assert.Contains(t, e.Hint, "choose another key")
	assert.NotContains(t, e.Hint, "Bob Admin")
	assert.Len(t, putsTo(f), 1, "a taken key is reported once, never retried")
}

func TestCreatePageSaysWhenTheStoreIsAtItsPageLimit(t *testing.T) {
	f := newBuilderFake(t)
	f.putStatus = http.StatusBadRequest
	f.putRespBody = loadFixture(t, "builder_too_many_pages.json")
	session := connect(t, stack(f.serve(t), acme()))

	e := toolError(t, createPageCall(t, session, map[string]any{
		"key": "page:launch", "title": launchTitle}))
	assert.Equal(t, django.CodeInvalidDocument, e.Code)
	require.Len(t, e.Problems, 1)
	assert.Equal(t, "too_many_pages", e.Problems[0].Code)
	assert.Contains(t, e.Hint, "deleted in the editor")
	assert.Contains(t, e.Hint, "nothing was saved")
}

// A key Django refuses all the same (its rule drifting from the gateway's)
// comes back as Django's refusal with the key rule as the hint.
func TestCreatePagePassesOnAKeyDjangoRefuses(t *testing.T) {
	f := newBuilderFake(t)
	f.putStatus = http.StatusBadRequest
	f.putRespBody = []byte(`{"detail":"The document has problems that must be fixed first.",` +
		`"code":"invalid_document","errors":[{"document":null,"params":null,` +
		`"path":"","code":"invalid_key","message":"Not a valid document key."}]}`)
	session := connect(t, stack(f.serve(t), acme()))

	e := toolError(t, createPageCall(t, session, map[string]any{
		"key": "page:launch", "title": launchTitle}))
	assert.Equal(t, django.CodeInvalidDocument, e.Code)
	assert.Contains(t, e.Hint, "lowercase letters, digits and hyphens")
}
