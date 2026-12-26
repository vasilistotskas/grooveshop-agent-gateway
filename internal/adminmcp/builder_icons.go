package adminmcp

// The icons of the page builder. An icon setting's schema says
// `format: "builder-icon"`, and the names that exist are listed once, in the
// catalogue's iconSets: too many to hand a model, so it searches them
// (find_icons) and a write is held to them, as Django holds a save
// (builder/icons.py).

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"golang.org/x/text/message"
	"golang.org/x/text/unicode/norm"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/mcptool"
)

const (
	iconFormat = "builder-icon"
	// iconPrefix starts every icon name, of any set.
	iconPrefix      = "i-"
	codeUnknownIcon = "unknown_icon"
	findIconsTool   = "find_icons"
	maxFoundIcons   = 20
	// maxNearIcons is how many names a refusal suggests.
	maxNearIcons = 5
)

// iconNote is what get_block adds to an icon setting's description.
const iconNote = "An icon: find its name with " + findIconsTool + "."

type icon struct {
	name  string
	terms []string
	// usual is one of those a shop usually takes, offered first.
	usual bool
}

// iconIndex is a catalogue's icons. A catalogue without iconSets has none
// (nil), and checks nothing.
type iconIndex struct {
	// names are every name a setting may hold, whole.
	names map[string]bool
	// byWord are the names holding a word, after "i-<set>".
	byWord map[string][]string
	// offered are the names in the order a search breaks its ties in: the
	// usual ones as the catalogue lists them, then the rest.
	offered []icon
	// nameStart is what a whole name begins with, as a setting writes it
	// ("i-<set>-") or as Iconify does ("<set>:"): no word of the icon.
	nameStart *regexp.Regexp
}

func newIconIndex(
	sets map[string][]string, usual []django.BuilderCatalogueIcon,
) (*iconIndex, error) {
	if sets == nil {
		return nil, nil
	}
	ix := &iconIndex{names: map[string]bool{}, byWord: map[string][]string{},
		nameStart: nameStart(slices.Collect(maps.Keys(sets)))}
	// members are the names without "i-<set>-".
	members := map[string]string{}
	for _, set := range slices.Sorted(maps.Keys(sets)) {
		for _, member := range sets[set] {
			if member == "" {
				return nil, fmt.Errorf("catalogue iconSets %s: an empty name", set)
			}
			name := iconPrefix + set + "-" + member
			ix.names[name] = true
			members[name] = member
			for _, word := range iconWords(name) {
				ix.byWord[word] = append(ix.byWord[word], name)
			}
		}
	}
	taken := map[string]bool{}
	offer := func(name string, labels map[string]string, usual bool) {
		if taken[name] || !ix.names[name] {
			return
		}
		taken[name] = true
		// The words of the name after "i-<set>-", then what it is called.
		terms := iconTerms(members[name])
		for _, lang := range slices.Sorted(maps.Keys(labels)) {
			terms = append(terms, iconTerms(labels[lang])...)
		}
		ix.offered = append(ix.offered,
			icon{name: name, terms: terms, usual: usual})
	}
	for _, u := range usual {
		offer(u.Name, u.Labels, true)
	}
	for _, name := range slices.Sorted(maps.Keys(ix.names)) {
		offer(name, nil, false)
	}
	return ix, nil
}

// nameStart matches the start of a whole name of one of sets, and of any
// one-word set written "i-<set>-", so that a made-up name still finds the
// icon its words name.
func nameStart(sets []string) *regexp.Regexp {
	for i, set := range sets {
		sets[i] = regexp.QuoteMeta(set)
	}
	// The longest first, so that "fa6-solid-" is not read as "fa6-".
	slices.SortFunc(sets, func(a, b string) int {
		return cmp.Or(cmp.Compare(len(b), len(a)), cmp.Compare(a, b))
	})
	known := strings.Join(sets, "|")
	return regexp.MustCompile(
		`(?i)\b(?:i-(?:` + known + `|[a-z0-9]+)-|(?:` + known + `):)`)
}

// iconWords are the distinct words a name is near another by: its parts after
// "i-<set>", as Django splits them (builder/icons.py), less the numbers, as
// names that end in -2 have nothing else in common.
func iconWords(name string) []string {
	parts := strings.Split(name, "-")
	words := slices.DeleteFunc(parts[min(2, len(parts)):], func(word string) bool {
		_, err := strconv.Atoi(word)
		return err == nil
	})
	slices.Sort(words)
	return slices.Compact(words)
}

// near are the names sharing the most words with name, the plainest first:
// what a model that made the name up most likely meant. The same rule as
// Django's (builder/icons.py).
func (ix *iconIndex) near(name string) []string {
	shared := map[string]int{}
	for _, word := range iconWords(strings.TrimSpace(name)) {
		for _, candidate := range ix.byWord[word] {
			shared[candidate]++
		}
	}
	names := slices.SortedFunc(maps.Keys(shared), func(a, b string) int {
		return cmp.Or(
			cmp.Compare(shared[b], shared[a]),
			cmp.Compare(strings.Count(a, "-"), strings.Count(b, "-")),
			cmp.Compare(a, b),
		)
	})
	return names[:min(maxNearIcons, len(names))]
}

// find are the names every word of query finds, at the start of one of their
// terms: a whole term before a part, then the usual ones, then the plainest
// name. An empty query finds the usual ones first. The search rule of the
// editor's icon picker (the storefront's app/utils/builderIcons.ts), but a
// query may also be a whole name, and any punctuation parts its words.
func (ix *iconIndex) find(query string) []string {
	wanted := iconTerms(ix.nameStart.ReplaceAllString(query, " "))
	type hit struct {
		name                   string
		partly, unusual, parts int
	}
	var hits []hit
next:
	for _, ic := range ix.offered {
		h := hit{name: ic.name, parts: strings.Count(ic.name, "-")}
		for _, word := range wanted {
			if !slices.ContainsFunc(ic.terms, func(term string) bool {
				return strings.HasPrefix(term, word)
			}) {
				continue next
			}
			if !slices.Contains(ic.terms, word) {
				h.partly++
			}
		}
		if !ic.usual {
			h.unusual = 1
		}
		hits = append(hits, h)
	}
	if len(wanted) > 0 {
		slices.SortStableFunc(hits, func(a, b hit) int {
			return cmp.Or(
				cmp.Compare(a.partly, b.partly),
				cmp.Compare(a.unusual, b.unusual),
				cmp.Compare(a.parts, b.parts),
			)
		})
	}
	hits = hits[:min(maxFoundIcons, len(hits))]
	out := make([]string, 0, len(hits))
	for _, h := range hits {
		out = append(out, h.name)
	}
	return out
}

var (
	// The endings of a Greek word, so «δώρα» finds «δώρο» and «μηνύματα»
	// «μήνυμα»; here and below only where at least three letters stay.
	greekMaEnding = regexp.MustCompile(`^(.{2,}μ)ατ(?:α|εσ|οσ|ων)$`)
	greekEnding   = regexp.MustCompile(
		`^(.{3,}?)(?:(?:α|ε|ου)δ(?:εσ|ων)|[αεηιουω]+[σν]?)$`)
	// The endings of an English plural: boxes, then carts.
	englishEsEnding = regexp.MustCompile(`^(.*(?:x|z|ch|sh|ss))es$`)
	englishSEnding  = regexp.MustCompile(`^(.{2,}[^s])s$`)
	// What cherry and cherries, cookie and cookies differ in once the plural
	// is off.
	englishIeEnding = regexp.MustCompile(`^(.{3,})ie$`)
	englishYEnding  = regexp.MustCompile(`^(.{2,}[^aeiou])y$`)
)

// iconTerm is a word as the search compares it: without case, accents or the
// ending its number and case give it.
func iconTerm(word string) string {
	term := strings.Map(func(r rune) rune {
		if unicode.Is(unicode.M, r) {
			return -1
		}
		return unicode.ToLower(r)
	}, norm.NFD.String(word))
	term = strings.ReplaceAll(term, "ς", "σ")
	if greekMaEnding.MatchString(term) {
		term = greekMaEnding.ReplaceAllString(term, "$1")
	} else {
		term = greekEnding.ReplaceAllString(term, "$1")
	}
	if m := englishEsEnding.FindStringSubmatch(term); m != nil &&
		utf8.RuneCountInString(m[1]) >= 3 {
		term = m[1]
	} else {
		term = englishSEnding.ReplaceAllString(term, "$1")
	}
	if englishIeEnding.MatchString(term) {
		return englishIeEnding.ReplaceAllString(term, "${1}i")
	}
	return englishYEnding.ReplaceAllString(term, "${1}i")
}

// iconTerms are the words of text, each as the search compares it.
func iconTerms(text string) []string {
	words := strings.FieldsFunc(text, func(r rune) bool {
		// A mark is part of its letter in a decomposed text.
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.IsMark(r)
	})
	for i, word := range words {
		words[i] = iconTerm(word)
	}
	return words
}

// vocabulary checks format "builder-icon" against the names. A vocabulary of
// its own, so that no other format of a schema starts to be asserted.
func (ix *iconIndex) vocabulary() *jsonschema.Vocabulary {
	return &jsonschema.Vocabulary{
		URL: "https://builder.grooveshop.internal/vocabulary/" + iconFormat,
		Compile: func(
			_ *jsonschema.CompilerContext, obj map[string]any,
		) (jsonschema.SchemaExt, error) {
			if obj["format"] != iconFormat {
				return nil, nil
			}
			return iconCheck{ix}, nil
		},
	}
}

type iconCheck struct{ ix *iconIndex }

func (c iconCheck) Validate(ctx *jsonschema.ValidatorContext, v any) {
	if name, ok := v.(string); ok && !c.ix.names[name] {
		ctx.AddError(&unknownIcon{name: name})
	}
}

// unknownIcon is the schema error of an icon setting naming no icon.
type unknownIcon struct{ name string }

func (*unknownIcon) KeywordPath() []string { return []string{"format"} }

func (e *unknownIcon) LocalizedString(p *message.Printer) string {
	return p.Sprintf("there is no icon called %q", e.name)
}

// problem is the refusal of the setting at path.
func (ix *iconIndex) problem(path string, e *unknownIcon) mcptool.Problem {
	msg := fmt.Sprintf("there is no icon called %q", e.name)
	if near := ix.near(e.name); len(near) > 0 {
		msg += "; close names: " + strings.Join(near, ", ")
	}
	return mcptool.Problem{
		Path:    path,
		Code:    codeUnknownIcon,
		Message: msg + "; find one with " + findIconsTool,
	}
}

// heldIcons are the icon names a draft held before a write, in any setting:
// each may stay, move or be used again on that document, whether the catalogue
// lists it or not, as Django keeps it (builder/stored.py). A new document
// holds none.
type heldIcons map[string]bool

func (d *draftDoc) iconsHeld() heldIcons {
	held := heldIcons{}
	held.collect(d.Settings)
	for _, n := range d.Sections {
		held.collectNode(n)
	}
	return held
}

func (h heldIcons) collectNode(n *draftNode) {
	if n == nil {
		return
	}
	h.collect(n.Settings)
	for _, child := range n.Blocks {
		h.collectNode(child)
	}
}

func (h heldIcons) collect(v any) {
	switch v := v.(type) {
	case map[string]any:
		for _, child := range v {
			h.collect(child)
		}
	case []any:
		for _, child := range v {
			h.collect(child)
		}
	case string:
		if strings.HasPrefix(v, iconPrefix) {
			h[v] = true
		}
	}
}

// noteIcons says, on every icon setting of schema, where its names are found.
func noteIcons(schema any) {
	switch v := schema.(type) {
	case map[string]any:
		if v["format"] == iconFormat {
			note := iconNote
			if d, ok := v["description"].(string); ok && d != "" {
				note = d + " " + note
			}
			v["description"] = note
		}
		for _, child := range v {
			noteIcons(child)
		}
	case []any:
		for _, child := range v {
			noteIcons(child)
		}
	}
}

type FindIconsIn struct {
	Query string `json:"query" jsonschema:"the object the icon draws, in English, for example truck; empty for the usual ones"`
}

type FindIconsOut struct {
	Icons []string `json:"icons" jsonschema:"whole icon names to write into an icon setting, the best first"`
}

func (h *handlers) findIcons(
	ctx context.Context, _ *mcp.CallToolRequest, in FindIconsIn,
) (*mcp.CallToolResult, FindIconsOut, error) {
	t, _, p, err := h.pagesCall(ctx, ScopeBuilderRead)
	if err != nil {
		return nil, FindIconsOut{}, err
	}
	cat, err := h.catalogue(ctx, t, p)
	if err != nil {
		return nil, FindIconsOut{}, h.upstreamErr(ctx, err, "catalogue not found")
	}
	if cat.icons == nil {
		return nil, FindIconsOut{}, &mcptool.ToolError{
			Code: mcptool.CodeNotFound,
			Hint: "this store's page builder lists no icons to search; " +
				"write an icon's name as get_block describes it",
		}
	}
	return nil, FindIconsOut{Icons: cat.icons.find(in.Query)}, nil
}
