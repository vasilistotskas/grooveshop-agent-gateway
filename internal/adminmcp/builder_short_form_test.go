package adminmcp

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/mcptool"
)

// builder_catalogue_short.json is what Django's GET /builder/catalogue
// answers for a store of the default design: the storefront's own catalogue
// of v3.427.0 (its test/fixtures/builder/catalogue/default.json) with the
// limits and languages. builder_catalogue_long.json is the same one with every
// shape and group written out, the long form. The infrastructure's deploy gate
// takes the short one in a release as the proof that the release reads that
// form (scripts/check-api-contract.py, GATEWAY_READS_SHORT): moving it changes
// the gate first.
const (
	shortFixture = "builder_catalogue_short.json"
	longFixture  = "builder_catalogue_long.json"
)

func catalogueFixture(t *testing.T, name string) *django.BuilderCatalogue {
	t.Helper()
	var raw django.BuilderCatalogue
	require.NoError(t, json.Unmarshal(loadFixture(t, name), &raw))
	return &raw
}

func noDesign([32]byte) *designCatalogue { return nil }

func TestTheShortFormWrittenOutIsTheLongOne(t *testing.T) {
	short, err := parseCatalogue(catalogueFixture(t, shortFixture), noDesign)
	require.NoError(t, err)
	long, err := parseCatalogue(catalogueFixture(t, longFixture), noDesign)
	require.NoError(t, err)

	require.Len(t, short.blocks, 107)
	require.Len(t, long.blocks, 107)
	for i, b := range short.blocks {
		want := long.blocks[i]
		assert.JSONEq(t, string(want.Schema), string(b.Schema), b.Type)
		assert.NotContains(t, string(b.Schema), "$ref", b.Type)
		assert.ElementsMatch(t, want.Children.Allowed, b.Children.Allowed, b.Type)
		b.Schema, want.Schema = nil, nil
		b.Children, want.Children = catalogueChildren{}, catalogueChildren{}
		assert.Equal(t, want, b)
	}
	assert.Equal(t, []string{"@element"}, short.byType["card"].Children.Written)
	assert.Len(t, short.byType["card"].Children.Allowed, 29)
	assert.Empty(t, long.groups)
}

// smallCatalogue is a sound catalogue in the short form, less or more what
// a test changes in it.
func smallCatalogue(
	setting, defs, groups string, kinds string,
) *django.BuilderCataloguePayload {
	var out django.BuilderCataloguePayload
	raw := fmt.Sprintf(`{"hash":"h","blocks":[{"type":"box","version":1,
		"schema":{"type":"object","properties":{"gap":%s}},
		"children":{"allowed":["@element"]},"kinds":["block"]}],
		"documentKinds":%s,"$defs":%s,"childGroups":%s}`,
		setting, kinds, defs, groups)
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		panic(err)
	}
	return &out
}

const (
	ref       = `{"$ref":"#/$defs/s1"}`
	oneShape  = `{"s1":{"type":"string"}}`
	oneGroup  = `{"element":["box"]}`
	noKinds   = `{}`
	fullShape = `{"type":"string"}`
)

func TestAShapeIsWrittenOutWhereverASchemaStands(t *testing.T) {
	for _, at := range []string{
		`%s`, `{"items":%s}`, `{"additionalProperties":%s}`,
		`{"propertyNames":%s}`, `{"properties":{"a":%s}}`,
		`{"anyOf":[%s,{}]}`, `{"oneOf":[%s]}`, `{"allOf":[{"items":%s}]}`,
	} {
		d, err := parseDesign(smallCatalogue(
			fmt.Sprintf(at, ref), oneShape, oneGroup, noKinds))
		require.NoError(t, err, at)
		assert.JSONEq(t, `{"type":"object","properties":{"gap":`+
			fmt.Sprintf(at, fullShape)+`}}`, string(d.blocks[0].Schema))
	}
}

func TestANameThatStandsForNothingBreaksTheCatalogue(t *testing.T) {
	for name, tc := range map[string]struct {
		setting, defs, groups, kinds, reason string
	}{
		"no such shape":    {ref, `{}`, oneGroup, noKinds, "no shape is called #/$defs/s1"},
		"another place":    {`{"$ref":"#/definitions/s1"}`, oneShape, oneGroup, noKinds, "no shape is called #/definitions/s1"},
		"a bare name":      {`{"$ref":"s1"}`, oneShape, oneGroup, noKinds, "no shape is called s1"},
		"not alone":        {`{"$ref":"#/$defs/s1","type":"string"}`, oneShape, oneGroup, noKinds, "$ref stands alone"},
		"no string":        {`{"$ref":1}`, oneShape, oneGroup, noKinds, "$ref stands alone"},
		"under not":        {`{"not":` + ref + `}`, oneShape, oneGroup, noKinds, "$ref under not"},
		"shape in a shape": {ref, `{"s1":{"items":` + ref + `}}`, oneGroup, noKinds, "names another shape"},
		"no such group":    {ref, oneShape, `{}`, noKinds, "no group is called @element"},
		"group in a group": {ref, oneShape, `{"element":["@box"]}`, noKinds, "names the group @box"},
		"no groups key":    {ref, oneShape, `null`, noKinds, "go together"},
		"no shapes key":    {ref, `null`, oneGroup, noKinds, "go together"},
		"in the long form": {ref, `null`, `null`, noKinds, "no shape is called #/$defs/s1"},
		"a document's settings": {ref, oneShape, oneGroup,
			`{"page":{"schema":` + ref + `}}`, "documentKind page: no shape"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := parseDesign(smallCatalogue(
				tc.setting, tc.defs, tc.groups, tc.kinds))
			assert.ErrorContains(t, err, tc.reason)
		})
	}
	_, err := parseDesign(smallCatalogue(ref, oneShape, oneGroup, noKinds))
	assert.NoError(t, err, "sound without the change")
}

// A catalogue whose shapes cannot be written out is refused by the tools,
// never read as a block without its rules.
func TestABrokenShortFormIsRefusedByTheTools(t *testing.T) {
	f := newBuilderFake(t)
	f.catBody = []byte(strings.Replace(
		string(loadFixture(t, shortFixture)), `"$defs":{`, `"$defs":{},"x":{`, 1))
	session := connect(t, stack(f.serve(t), acme()))

	callRefused(t, session, "get_block", map[string]any{"type": "tabs_item"})
	callRefused(t, session, "list_blocks", map[string]any{"page": "page:x"})
}

func TestGetBlockShowsNoShapeByName(t *testing.T) {
	f := newBuilderFake(t)
	f.catBody = loadFixture(t, shortFixture)
	session := connect(t, stack(f.serve(t), acme()))

	block := callOK(t, session, "get_block", map[string]any{"type": "tabs_item"})

	raw, err := json.Marshal(block)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "$ref")
	icon := block["schema"].(map[string]any)["properties"].(map[string]any)["icon"]
	assert.Equal(t, iconFormat, icon.(map[string]any)["format"])
}

func listed(out map[string]any) map[string]map[string]any {
	blocks := map[string]map[string]any{}
	for _, b := range out["blocks"].([]any) {
		block := b.(map[string]any)
		blocks[block["type"].(string)] = block
	}
	return blocks
}

func allowedIn(block map[string]any) any {
	return block["children"].(map[string]any)["allowed"]
}

func TestListBlocksGivesSectionsFirstAndAGroupWhenAsked(t *testing.T) {
	f := newBuilderFake(t)
	f.catBody = loadFixture(t, shortFixture)
	session := connect(t, stack(f.serve(t), acme()))

	first := callOK(t, session, "list_blocks", map[string]any{"page": "page:x"})
	sections := listed(first)
	assert.Equal(t, []any{"@element"}, allowedIn(sections["free_section"]))
	assert.Contains(t, sections, "button", "a hero's fixed part is reached by itself")
	assert.NotContains(t, sections, "card", "reached only through the group")
	assert.NotContains(t, sections, "tabs_item")
	groups := first["groups"].([]any)
	require.Len(t, groups, 1)
	group := groups[0].(map[string]any)
	assert.Equal(t, "element", group["name"])
	assert.EqualValues(t, 29, group["count"])
	assert.Contains(t, group["purpose"], "@element")

	second := callOK(t, session, "list_blocks",
		map[string]any{"page": "page:x", "group": "element"})
	elements := listed(second)
	assert.Equal(t, []any{"@element"}, allowedIn(elements["card"]))
	assert.Equal(t, []any{"tabs_item"}, allowedIn(elements["tabs"]))
	assert.Contains(t, elements, "tabs_item", "only tabs holds it")
	assert.Equal(t, []any{"@element"}, allowedIn(elements["element_slot"]),
		"what a card's footer takes is told")
	assert.NotContains(t, elements, "free_section")
	assert.NotContains(t, elements, "hero_banner")

	assert.Equal(t, second, callOK(t, session, "list_blocks",
		map[string]any{"page": "page:x", "group": "@element"}),
		"the name as children.allowed shows it")

	size := func(out map[string]any) int {
		raw, err := json.Marshal(out)
		require.NoError(t, err)
		return len(raw)
	}
	t.Logf("sections %d bytes, elements %d bytes", size(first), size(second))
	assert.Less(t, size(first), 30_000,
		"a page's sections stay short however many elements there are")
}

func TestAnUnknownGroupNamesTheOnesThereAre(t *testing.T) {
	f := newBuilderFake(t)
	args := map[string]any{"page": "page:x", "group": "elements"}

	e := callRefused(t, connect(t, stack(f.serve(t), acme())), "list_blocks", args)
	assert.Equal(t, mcptool.CodeInvalid, e.Code)
	assert.Contains(t, e.Hint, "have no groups")

	f.catBody = loadFixture(t, shortFixture)
	e = callRefused(t, connect(t, stack(f.serve(t), acme())), "list_blocks", args)
	assert.Equal(t, []mcptool.Problem{{Path: "/group", Code: "unknown_group",
		Message: `no group is called "elements"`}}, e.Problems)
	assert.Equal(t, "the groups are: element", e.Hint)
}

func TestACatalogueWithoutGroupsListsNone(t *testing.T) {
	session := connect(t, stack(newBuilderFake(t).serve(t), acme()))
	assert.NotContains(t, callOK(t, session, "list_blocks",
		map[string]any{"page": "page:about"}), "groups")
}

// without is the short fixture less the block typ, as Django answers a store
// whose feature for it is off: its group still names it.
func without(t *testing.T, typ string) []byte {
	t.Helper()
	var answer map[string]any
	require.NoError(t, json.Unmarshal(loadFixture(t, shortFixture), &answer))
	cat := answer["catalogue"].(map[string]any)
	before := cat["blocks"].([]any)
	cat["blocks"] = slices.DeleteFunc(slices.Clone(before), func(b any) bool {
		return b.(map[string]any)["type"] == typ
	})
	require.Len(t, cat["blocks"], len(before)-1)
	raw, err := json.Marshal(answer)
	require.NoError(t, err)
	return raw
}

// pageOf is page:about's draft holding one free section, sec, with nested
// containers c2, c3, ... below it, levels in all.
func pageOf(t *testing.T, levels int) []byte {
	t.Helper()
	var node map[string]any
	for level := levels; level >= 1; level-- {
		typ := "container@1"
		if level == 1 {
			typ = "free_section@1"
		}
		up := map[string]any{"type": typ, "settings": map[string]any{}}
		if node != nil {
			child := fmt.Sprintf("c%d", level+1)
			up["blocks"] = map[string]any{child: node}
			up["blockOrder"] = []string{child}
		}
		node = up
	}
	var doc map[string]any
	require.NoError(t, json.Unmarshal(loadFixture(t, "builder_document.json"), &doc))
	doc["draft"] = map[string]any{
		"sections": map[string]any{"sec": node}, "order": []string{"sec"}}
	doc["i18n"] = map[string]any{}
	raw, err := json.Marshal(doc)
	require.NoError(t, err)
	return raw
}

func addTo(parent, typ string) map[string]any {
	return map[string]any{"page": "page:about", "revision": 7,
		"parent": parent, "type": typ}
}

func TestAGroupsBlocksGoWhereItIsNamed(t *testing.T) {
	f := newBuilderFake(t)
	f.catBody = loadFixture(t, shortFixture)
	f.docBody = pageOf(t, 2)
	session := connect(t, stack(f.serve(t), acme()))

	callOK(t, session, "add_section", addTo("c2", "card"))
	assert.Equal(t, int32(1), f.putCalls.Load())

	e := callRefused(t, session, "add_section", addTo("c2", "faq_item"))
	require.Len(t, e.Problems, 1)
	assert.Equal(t, "child_not_allowed", e.Problems[0].Code)

	// The blocks a new block starts with are held to the same list.
	start := addTo("c2", "container")
	start["blocks"] = []map[string]any{{"type": "separator"}}
	callOK(t, session, "add_section", start)
	start["blocks"] = []map[string]any{{"type": "faq_item"}}
	e = callRefused(t, session, "add_section", start)
	require.Len(t, e.Problems, 1)
	assert.Equal(t, "child_not_allowed", e.Problems[0].Code)
	assert.Equal(t, int32(2), f.putCalls.Load())
}

func TestAGroupsMemberTheStoreLacksIsNeitherListedNorPlaced(t *testing.T) {
	f := newBuilderFake(t)
	f.catBody = without(t, "card")
	f.docBody = pageOf(t, 2)
	session := connect(t, stack(f.serve(t), acme()))

	out := callOK(t, session, "list_blocks",
		map[string]any{"page": "page:about", "group": "element"})
	assert.NotContains(t, listed(out), "card")
	groups := out["groups"].([]any)
	assert.EqualValues(t, 28, groups[0].(map[string]any)["count"])

	callRefused(t, session, "add_section", addTo("c2", "card"))
	assert.Zero(t, f.putCalls.Load())
}

// The editor's assistant saves into a copy Django never sees, so the depth
// is held here too, as Django counts it.
func TestABlockIsNotNestedDeeperThanTheStoreAllows(t *testing.T) {
	f := newBuilderFake(t)
	f.catBody = loadFixture(t, shortFixture) // maxDepth 8
	f.docBody = pageOf(t, 8)
	session := connect(t, stack(f.serve(t), acme()))

	callOK(t, session, "add_section", addTo("c7", "separator"))
	assert.Equal(t, int32(1), f.putCalls.Load())

	for parent, typ := range map[string]string{
		"c8": "separator", // level 9
		"c7": "card",      // level 8, its fixed parts 9
	} {
		e := callRefused(t, session, "add_section", addTo(parent, typ))
		require.Len(t, e.Problems, 1, typ)
		assert.Equal(t, "/parent", e.Problems[0].Path)
		assert.Equal(t, "max_depth_exceeded", e.Problems[0].Code)
	}
	assert.Equal(t, int32(1), f.putCalls.Load(), "nothing else was saved")
}

// A section is held to it with the blocks it starts with.
func TestASectionDeeperThanTheStoreAllowsIsRefused(t *testing.T) {
	f := newBuilderFake(t)
	f.catBody = []byte(strings.Replace(string(loadFixture(t, shortFixture)),
		`"maxDepth":8,"maxDocumentBytes"`, `"maxDepth":2,"maxDocumentBytes"`, 1))
	f.docBody = pageOf(t, 1)
	session := connect(t, stack(f.serve(t), acme()))
	section := map[string]any{"page": "page:about", "revision": 7,
		"type": "free_section", "blocks": []map[string]any{{"type": "separator"}}}

	callOK(t, session, "add_section", section)
	assert.Equal(t, int32(1), f.putCalls.Load())

	// A card brings its fixed parts, the third level.
	section["blocks"] = []map[string]any{{"type": "card"}}
	e := callRefused(t, session, "add_section", section)
	require.Len(t, e.Problems, 1)
	assert.Equal(t, "/type", e.Problems[0].Path)
	assert.Equal(t, "max_depth_exceeded", e.Problems[0].Code)
	assert.Equal(t, int32(1), f.putCalls.Load())
}

func TestABlocksOwnDepthTightensTheStores(t *testing.T) {
	cat, err := parseCatalogue(catalogueFixture(t, shortFixture), noDesign)
	require.NoError(t, err)
	draft := &draftDoc{Sections: map[string]*draftNode{
		"free": {Type: "free_section@1", Blocks: map[string]*draftNode{
			"box": {Type: "container@1"}}},
		"tight": {Type: "tight@1", Blocks: map[string]*draftNode{
			"in": {Type: "container@1"}}},
	}}
	two := 2
	cat.byType["tight"] = &catalogueBlock{
		Children: catalogueChildren{MaxDepth: &two}}

	assert.Equal(t, 7, levelsBelow(cat, draft, "free"))
	assert.Equal(t, 6, levelsBelow(cat, draft, "box"))
	assert.Equal(t, 2, levelsBelow(cat, draft, "tight"))
	assert.Equal(t, 1, levelsBelow(cat, draft, "in"))
}

// answers is a store's catalogue source, asked by schema.
type answers struct {
	raw   *django.BuilderCatalogue
	after func()
}

func (a answers) BuilderCatalogue(
	context.Context,
) (*django.BuilderCatalogue, error) {
	if a.after != nil {
		a.after()
	}
	return a.raw, nil
}

func TestStoresOfOneDesignShareOneCatalogue(t *testing.T) {
	cache := newCatalogueCache()
	get := func(schema string, raw *django.BuilderCatalogue) *parsedCatalogue {
		cat, err := cache.get(t.Context(), answers{raw: raw}, schema)
		require.NoError(t, err)
		return cat
	}
	acmes := get("acme", catalogueFixture(t, shortFixture))
	other := catalogueFixture(t, shortFixture)
	other.Limits.MaxDepth = 5
	other.Languages.Served = []string{"el"}
	alphas := get("alpha", other)

	assert.Same(t, acmes.designCatalogue, alphas.designCatalogue)
	assert.Equal(t, 8, acmes.limits.MaxDepth, "limits stay the store's")
	assert.Equal(t, 5, alphas.limits.MaxDepth)
	assert.Equal(t, []string{"el", "en"}, acmes.languages.Served)
	assert.Equal(t, []string{"el"}, alphas.languages.Served)

	// The storefront's hash is the same for a store Django left a block out
	// for: sharing by it would offer the block to that store.
	var lacking django.BuilderCatalogue
	require.NoError(t, json.Unmarshal(without(t, "card"), &lacking))
	demos := get("demostore", &lacking)
	assert.Equal(t, acmes.hash, demos.hash)
	assert.NotSame(t, acmes.designCatalogue, demos.designCatalogue)
	assert.Nil(t, demos.byType["card"])
	assert.NotNil(t, acmes.byType["card"])

	// So is the long form's: a store read after the storefront changed form
	// is not handed the list written out.
	long := get("late", catalogueFixture(t, longFixture))
	assert.Equal(t, acmes.hash, long.hash)
	assert.NotSame(t, acmes.designCatalogue, long.designCatalogue)

	// Read again, the store keeps the catalogue and its compiled schemas.
	cache.drop("acme")
	assert.Same(t, alphas.designCatalogue,
		get("acme", catalogueFixture(t, shortFixture)).designCatalogue)
}

func TestStoresReadAtOnceShareOneCatalogue(t *testing.T) {
	const stores = 8
	cache := newCatalogueCache()
	var asked, done sync.WaitGroup
	asked.Add(stores)
	cats := make([]*parsedCatalogue, stores)
	for i := range stores {
		raw := catalogueFixture(t, shortFixture)
		done.Go(func() {
			cat, err := cache.get(t.Context(), answers{raw: raw, after: func() {
				asked.Done()
				asked.Wait() // every store has asked before any is answered
			}}, fmt.Sprintf("store%d", i))
			assert.NoError(t, err)
			cats[i] = cat
		})
	}
	done.Wait()
	for _, cat := range cats[1:] {
		assert.Same(t, cats[0].designCatalogue, cat.designCatalogue)
	}
}

// callRefused is the refusal a tool answers name with args.
func callRefused(
	t *testing.T, s *mcp.ClientSession, name string, args map[string]any,
) mcptool.ToolError {
	t.Helper()
	res, err := s.CallTool(t.Context(), &mcp.CallToolParams{
		Name: name, Arguments: args})
	require.NoError(t, err)
	return toolError(t, res)
}
