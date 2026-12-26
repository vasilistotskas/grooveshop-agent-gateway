package adminmcp

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"maps"
	"math/big"
	"slices"
	"strings"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/mcptool"
)

const documentNodeID = "@document"

// maxNodeIDLength is the longest a node id may be: Django's
// validation.NODE_ID and the storefront's BUILDER_NODE_ID_MAX_LENGTH.
const maxNodeIDLength = 64

// staticPartID is the id of the static part in slot of the node parentID.
// Derived, never chosen, as the storefront's staticChildId and Django's
// storefront.static_child_id derive it: "<parentID>-<slot>" while that
// fits a node id, else the parent id's 64-bit FNV-1a hash as 16 hex
// digits, then "_<slot>". A node id is ASCII, so hashing its bytes is
// hashing its characters, as both of them do.
func staticPartID(parentID, slot string) string {
	plain := parentID + "-" + slot
	if len(plain) <= maxNodeIDLength {
		return plain
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(parentID))
	return fmt.Sprintf("%016x_%s", h.Sum64(), slot)
}

// draftDoc is the in-memory working copy of a builder document's draft JSON.
type draftDoc struct {
	Settings map[string]any        `json:"settings,omitempty"`
	Sections map[string]*draftNode `json:"sections"`
	Order    []string              `json:"order"`
	// held are the icon names a write may keep (pages.readDraft).
	held heldIcons
}

type draftNode struct {
	Type       string                `json:"type"`
	Disabled   bool                  `json:"disabled,omitempty"`
	Settings   map[string]any        `json:"settings"`
	Blocks     map[string]*draftNode `json:"blocks,omitempty"`
	BlockOrder []string              `json:"blockOrder,omitempty"`
}

// draftI18n is i18n[lang][nodeID][pointer] = value.
type draftI18n map[string]map[string]map[string]any

func decodeDraft(raw json.RawMessage) (*draftDoc, error) {
	doc := &draftDoc{
		Sections: map[string]*draftNode{},
		Order:    []string{},
	}
	if len(raw) == 0 || string(raw) == "null" {
		return doc, nil
	}
	if err := json.Unmarshal(raw, doc); err != nil {
		return nil, err
	}
	if doc.Sections == nil {
		doc.Sections = map[string]*draftNode{}
	}
	if doc.Order == nil {
		doc.Order = []string{}
	}
	for _, n := range doc.Sections {
		ensureNodeMaps(n)
	}
	doc.held = doc.iconsHeld()
	return doc, nil
}

func ensureNodeMaps(n *draftNode) {
	if n == nil {
		return
	}
	if n.Settings == nil {
		n.Settings = map[string]any{}
	}
	for _, child := range n.Blocks {
		ensureNodeMaps(child)
	}
}

func decodeI18n(raw json.RawMessage) (draftI18n, error) {
	out := draftI18n{}
	if len(raw) == 0 || string(raw) == "null" {
		return out, nil
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func bareBlockType(versioned string) string {
	t, _, _ := strings.Cut(versioned, "@")
	return t
}

// collectNodeIDs returns the set of every node id in the document.
func collectNodeIDs(doc *draftDoc) map[string]struct{} {
	ids := map[string]struct{}{}
	var walk func(nodes map[string]*draftNode)
	walk = func(nodes map[string]*draftNode) {
		for id, n := range nodes {
			ids[id] = struct{}{}
			if n != nil {
				walk(n.Blocks)
			}
		}
	}
	walk(doc.Sections)
	return ids
}

// collectSubtreeIDs returns id and every descendant id below n.
func collectSubtreeIDs(id string, n *draftNode) []string {
	out := []string{id}
	if n == nil {
		return out
	}
	for cid, child := range n.Blocks {
		out = append(out, collectSubtreeIDs(cid, child)...)
	}
	return out
}

// nodeLoc is where a node lives inside the draft tree so callers can edit,
// move or remove it in place.
type nodeLoc struct {
	node     *draftNode
	parent   *draftNode // nil for top-level sections
	parentID string     // "" for top-level sections
	order    *[]string
	siblings map[string]*draftNode
}

func findNode(doc *draftDoc, target string) (*nodeLoc, bool) {
	if n, ok := doc.Sections[target]; ok {
		return &nodeLoc{
			node:     n,
			parent:   nil,
			order:    &doc.Order,
			siblings: doc.Sections,
		}, true
	}
	var walk func(parentID string, parent *draftNode) (*nodeLoc, bool)
	walk = func(parentID string, parent *draftNode) (*nodeLoc, bool) {
		if parent == nil {
			return nil, false
		}
		if n, ok := parent.Blocks[target]; ok {
			return &nodeLoc{
				node:     n,
				parent:   parent,
				parentID: parentID,
				order:    &parent.BlockOrder,
				siblings: parent.Blocks,
			}, true
		}
		for id, child := range parent.Blocks {
			if loc, ok := walk(id, child); ok {
				return loc, true
			}
		}
		return nil, false
	}
	for id, sec := range doc.Sections {
		if loc, ok := walk(id, sec); ok {
			return loc, true
		}
	}
	return nil, false
}

const base36Chars = "0123456789abcdefghijklmnopqrstuvwxyz"

// uniqueNodeID generates `<blockType>_<6 base36>` not present in used, and
// adds it to used.
func uniqueNodeID(blockType string, used map[string]struct{}) string {
	maxN := big.NewInt(int64(len(base36Chars)))
	for {
		var b strings.Builder
		b.WriteString(blockType)
		b.WriteByte('_')
		for range 6 {
			n, err := rand.Int(rand.Reader, maxN)
			if err != nil {
				b.WriteByte('0')
				continue
			}
			b.WriteByte(base36Chars[n.Int64()])
		}
		id := b.String()
		if _, exists := used[id]; !exists {
			used[id] = struct{}{}
			return id
		}
	}
}

func cloneMap(src map[string]any) map[string]any {
	if src == nil {
		return map[string]any{}
	}
	raw, err := json.Marshal(src)
	if err != nil {
		return maps.Clone(src)
	}
	var dst map[string]any
	if err := json.Unmarshal(raw, &dst); err != nil {
		return maps.Clone(src)
	}
	if dst == nil {
		return map[string]any{}
	}
	return dst
}

// mergePatch applies an RFC 7386 JSON Merge Patch to target (returning a new
// map). Null values delete keys; nested objects merge recursively; anything
// else replaces.
func mergePatch(target, patch map[string]any) map[string]any {
	out := cloneMap(target)
	for k, v := range patch {
		if v == nil {
			delete(out, k)
			continue
		}
		patchObj, patchIsObj := v.(map[string]any)
		if patchIsObj {
			existingObj, _ := out[k].(map[string]any)
			out[k] = mergePatch(existingObj, patchObj)
		} else {
			out[k] = v
		}
	}
	return out
}

// patchTouchesTranslatable reports the first translatable pointer modified
// by patch (using RFC 6901 pointers like "/heading" or "/cta/label"),
// including a null or non-object replacement of an ancestor.
func patchTouchesTranslatable(
	prefix string, patch map[string]any, translatable []string,
) (string, bool) {
	if len(translatable) == 0 {
		return "", false
	}
	for k, v := range patch {
		ptr := prefix + "/" + escapePointerToken(k)
		if slices.Contains(translatable, ptr) {
			return ptr, true
		}
		if sub, ok := v.(map[string]any); ok {
			if hit, found := patchTouchesTranslatable(ptr, sub, translatable); found {
				return hit, true
			}
		} else {
			childPrefix := ptr + "/"
			for _, t := range translatable {
				if strings.HasPrefix(t, childPrefix) {
					return t, true
				}
			}
		}
	}
	return "", false
}

func escapePointerToken(t string) string {
	t = strings.ReplaceAll(t, "~", "~0")
	return strings.ReplaceAll(t, "/", "~1")
}

func unescapePointerToken(t string) string {
	t = strings.ReplaceAll(t, "~1", "/")
	return strings.ReplaceAll(t, "~0", "~")
}

func pointerTokens(ptr string) []string {
	if !strings.HasPrefix(ptr, "/") {
		return nil
	}
	parts := strings.Split(ptr[1:], "/")
	for i, p := range parts {
		parts[i] = unescapePointerToken(p)
	}
	return parts
}

func getAtPointer(obj map[string]any, ptr string) (any, bool) {
	tokens := pointerTokens(ptr)
	if len(tokens) == 0 || obj == nil {
		return nil, false
	}
	var cur any = obj
	for _, tok := range tokens {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		cur, ok = m[tok]
		if !ok {
			return nil, false
		}
	}
	return cur, true
}

func setAtPointer(obj map[string]any, ptr string, val any) {
	tokens := pointerTokens(ptr)
	if len(tokens) == 0 {
		return
	}
	cur := obj
	for _, tok := range tokens[:len(tokens)-1] {
		next, ok := cur[tok].(map[string]any)
		if !ok {
			next = map[string]any{}
			cur[tok] = next
		}
		cur = next
	}
	cur[tokens[len(tokens)-1]] = val
}

func deleteAtPointer(obj map[string]any, ptr string) {
	tokens := pointerTokens(ptr)
	if len(tokens) == 0 || obj == nil {
		return
	}
	cur := obj
	for _, tok := range tokens[:len(tokens)-1] {
		next, ok := cur[tok].(map[string]any)
		if !ok {
			return
		}
		cur = next
	}
	delete(cur, tokens[len(tokens)-1])
}

func textString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	if v == nil {
		return ""
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(raw)
}

// splitSettingsAndTexts returns a copy of settings with translatable fields
// removed, and a map pointer → lang → Untrusted built from settings (default
// language) and i18n[lang][nodeID] (other languages).
func splitSettingsAndTexts(
	nodeID string, settings map[string]any, i18n draftI18n,
	translatable []string, defaultLang string,
) (map[string]any, map[string]map[string]*mcptool.Untrusted) {
	cleaned := cloneMap(settings)
	texts := map[string]map[string]*mcptool.Untrusted{}

	addText := func(ptr, lang string, v any) {
		u := mcptool.MarkUntrusted("page", textString(v))
		if u == nil {
			return
		}
		if texts[ptr] == nil {
			texts[ptr] = map[string]*mcptool.Untrusted{}
		}
		texts[ptr][lang] = u
	}

	for _, ptr := range translatable {
		if v, ok := getAtPointer(cleaned, ptr); ok {
			addText(ptr, defaultLang, v)
			deleteAtPointer(cleaned, ptr)
		}
	}
	for lang, byNode := range i18n {
		for ptr, v := range byNode[nodeID] {
			addText(ptr, lang, v)
		}
	}
	return cleaned, texts
}

// buildOutlineNode renders n and its children for a tool's answer. A block
// the catalogue does not define comes back opaque (its id, type and
// disabled flag, marked unavailable, none of its copy), and its type is
// named in the second result so a caller can refresh the catalogue or
// refuse a write.
func buildOutlineNode(
	id string, n *draftNode, i18n draftI18n,
	cat *parsedCatalogue, defaultLang string,
) (OutlineNode, []string) {
	bare := bareBlockType(n.Type)
	b, ok := cat.byType[bare]
	if !ok {
		return OutlineNode{
			ID:          id,
			Type:        bare,
			Disabled:    n.Disabled,
			Unavailable: true,
			Settings:    map[string]any{},
			Texts:       map[string]map[string]*mcptool.Untrusted{},
			Blocks:      []any{},
		}, []string{bare}
	}
	settings, texts := splitSettingsAndTexts(
		id, n.Settings, i18n, b.Translatable, defaultLang)

	var unknown []string
	children := make([]any, 0, len(n.BlockOrder))
	for _, cid := range n.BlockOrder {
		if child, ok := n.Blocks[cid]; ok {
			built, missing := buildOutlineNode(cid, child, i18n, cat, defaultLang)
			built.Slot = b.staticSlot(id, cid)
			unknown = append(unknown, missing...)
			children = append(children, built)
		}
	}
	return OutlineNode{
		ID:       id,
		Type:     bare,
		AnchorOf: b.AnchorOf,
		Disabled: n.Disabled,
		Settings: settings,
		Texts:    texts,
		Blocks:   children,
	}, unknown
}

// instantiateBlock creates the draftNode id of blockType starting from its
// default preset (including child blocks, under unique ids across used),
// with each of its static parts from its own block's default preset under
// its derived id (staticPartID), as the storefront's editor builds one.
func instantiateBlock(
	cat *parsedCatalogue, blockType, id string,
	overrideSettings map[string]any, overrideBlocks []cataloguePresetBlock,
	used map[string]struct{},
) (*draftNode, error) {
	b, ok := cat.byType[blockType]
	if !ok {
		return nil, fmt.Errorf("unknown block type %q", blockType)
	}
	settings := map[string]any{}
	var presetBlocks []cataloguePresetBlock
	if def := b.defaultPreset(); def != nil {
		settings = cloneMap(def.Settings)
		presetBlocks = def.Blocks
	}
	if overrideSettings != nil {
		settings = mergePatch(settings, overrideSettings)
	}
	blocksToBuild := presetBlocks
	if len(overrideBlocks) > 0 {
		blocksToBuild = overrideBlocks
	}

	node := &draftNode{
		Type:     fmt.Sprintf("%s@%d", b.Type, b.Version),
		Settings: settings,
	}
	add := func(cid string, child *draftNode) {
		if node.Blocks == nil {
			node.Blocks = map[string]*draftNode{}
		}
		node.Blocks[cid] = child
		node.BlockOrder = append(node.BlockOrder, cid)
	}
	for _, pb := range blocksToBuild {
		cid := uniqueNodeID(pb.Type, used)
		child, err := instantiateBlock(cat, pb.Type, cid, pb.Settings, pb.Blocks, used)
		if err != nil {
			return nil, err
		}
		add(cid, child)
	}
	for _, slot := range slices.Sorted(maps.Keys(b.Static)) {
		pid := staticPartID(id, slot)
		used[pid] = struct{}{}
		part, err := instantiateBlock(cat, b.Static[slot], pid, nil, nil, used)
		if err != nil {
			return nil, err
		}
		add(pid, part)
	}
	return node, nil
}
