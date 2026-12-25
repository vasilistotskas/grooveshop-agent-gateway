package adminmcp

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
)

const (
	refKeyword  = "$ref"
	shapePrefix = "#/$defs/"
	groupPrefix = "@"
)

// shortForm writes out what a catalogue in the short form names: a shape
// many settings share, once under $defs ({"$ref": "#/$defs/<name>"} in a
// block's schema), and a list of block types, once under childGroups
// ("@<name>" in children.allowed). A name that stands for nothing breaks
// the catalogue, as it does in Django (builder/short_form.py): a setting
// whose shape is unknown would be written unchecked.
type shortForm struct {
	shapes map[string]any
	// groups holds the members the store offers: Django leaves out a block
	// whose feature is off, while its group still names it.
	groups map[string][]string
}

// newShortForm reads the two keys of c, whose blocks are of the types
// offered. A catalogue with neither is in the long form, which the
// storefront serves until its release with the short one; once that is
// live, both keys are required and a catalogue without them is refused.
func newShortForm(
	c *django.BuilderCataloguePayload, offered map[string]bool,
) (*shortForm, error) {
	if (c.Defs == nil) != (c.ChildGroups == nil) {
		return nil, errors.New("$defs and childGroups go together")
	}
	s := &shortForm{
		shapes: make(map[string]any, len(c.Defs)),
		groups: make(map[string][]string, len(c.ChildGroups)),
	}
	for name, raw := range c.Defs {
		shape, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
		if err != nil {
			return nil, fmt.Errorf("shape %s: %w", name, err)
		}
		if namesAShape(shape) {
			return nil, fmt.Errorf("shape %s names another shape", name)
		}
		s.shapes[name] = shape
	}
	for name, members := range c.ChildGroups {
		s.groups[name] = make([]string, 0, len(members))
		for _, member := range members {
			if strings.HasPrefix(member, groupPrefix) {
				return nil, fmt.Errorf("group %s names the group %s", name, member)
			}
			if offered[member] {
				s.groups[name] = append(s.groups[name], member)
			}
		}
	}
	return s, nil
}

// fullSchema is raw with each shape it names written out. A schema that is
// missing stays missing: what needs it refuses it.
func (s *shortForm) fullSchema(raw json.RawMessage) (json.RawMessage, error) {
	if trimmed := bytes.TrimSpace(raw); len(trimmed) == 0 ||
		string(trimmed) == "null" {
		return raw, nil
	}
	schema, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	full, err := s.full(schema)
	if err != nil {
		return nil, err
	}
	return json.Marshal(full)
}

func (s *shortForm) full(schema any) (any, error) {
	node, ok := schema.(map[string]any)
	if !ok {
		return schema, nil
	}
	if _, named := node[refKeyword]; named {
		return s.shape(node)
	}
	out := make(map[string]any, len(node))
	for keyword, value := range node {
		var full any
		var err error
		switch keyword {
		case "properties":
			full, err = s.fullProperties(value)
		case "items", "additionalProperties", "propertyNames":
			full, err = s.full(value)
		case "anyOf", "oneOf", "allOf":
			full, err = s.fullList(value)
		default:
			full = value
			if namesAShape(value) {
				err = fmt.Errorf("$ref under %s", keyword)
			}
		}
		if err != nil {
			return nil, err
		}
		out[keyword] = full
	}
	return out, nil
}

func (s *shortForm) fullProperties(value any) (any, error) {
	properties, ok := value.(map[string]any)
	if !ok {
		return nil, errors.New("properties is no object")
	}
	out := make(map[string]any, len(properties))
	for name, sub := range properties {
		full, err := s.full(sub)
		if err != nil {
			return nil, err
		}
		out[name] = full
	}
	return out, nil
}

func (s *shortForm) fullList(value any) (any, error) {
	list, ok := value.([]any)
	if !ok {
		return nil, errors.New("a list of schemas is no list")
	}
	out := make([]any, len(list))
	for i, sub := range list {
		full, err := s.full(sub)
		if err != nil {
			return nil, err
		}
		out[i] = full
	}
	return out, nil
}

func (s *shortForm) shape(node map[string]any) (any, error) {
	ref, ok := node[refKeyword].(string)
	if !ok || len(node) != 1 {
		return nil, errors.New("$ref stands alone, as a string")
	}
	name, ok := strings.CutPrefix(ref, shapePrefix)
	shape, known := s.shapes[name]
	if !ok || !known {
		return nil, fmt.Errorf("no shape is called %s", ref)
	}
	return shape, nil
}

// namesAShape reports whether value holds a $ref anywhere.
func namesAShape(value any) bool {
	switch v := value.(type) {
	case map[string]any:
		if _, ok := v[refKeyword]; ok {
			return true
		}
		for _, sub := range v {
			if namesAShape(sub) {
				return true
			}
		}
	case []any:
		return slices.ContainsFunc(v, namesAShape)
	}
	return false
}

// fullTypes is allowed with each group replaced by the types it lists.
func (s *shortForm) fullTypes(allowed []string) ([]string, error) {
	full := make([]string, 0, len(allowed))
	for _, entry := range allowed {
		name, isGroup := strings.CutPrefix(entry, groupPrefix)
		if !isGroup {
			full = append(full, entry)
			continue
		}
		members, ok := s.groups[name]
		if !ok {
			return nil, fmt.Errorf("no group is called %s", entry)
		}
		full = append(full, members...)
	}
	return full, nil
}

// readBlocks decodes the blocks of c, each with its shapes and its groups
// written out, and the groups themselves.
func readBlocks(
	c *django.BuilderCataloguePayload,
) ([]catalogueBlock, map[string][]string, error) {
	blocks := make([]catalogueBlock, len(c.Blocks))
	offered := make(map[string]bool, len(c.Blocks))
	for i, raw := range c.Blocks {
		if err := json.Unmarshal(raw, &blocks[i]); err != nil {
			return nil, nil, fmt.Errorf("decode catalogue block: %w", err)
		}
		offered[blocks[i].Type] = true
	}
	short, err := newShortForm(c, offered)
	if err != nil {
		return nil, nil, fmt.Errorf("catalogue: %w", err)
	}
	for i := range blocks {
		b := &blocks[i]
		if b.Schema, err = short.fullSchema(b.Schema); err != nil {
			return nil, nil, fmt.Errorf("catalogue block %s: %w", b.Type, err)
		}
		b.Children.Written = b.Children.Allowed
		if b.Children.Allowed, err = short.fullTypes(b.Children.Written); err != nil {
			return nil, nil, fmt.Errorf("catalogue block %s: %w", b.Type, err)
		}
	}
	return blocks, short.groups, nil
}

// BlockSchemasIn are the settings' JSON Schemas of a block catalogue as the
// storefront publishes it, by block type, for a tool that reads one outside
// a store (cmd/plan-eval).
func BlockSchemasIn(catalogue []byte) (map[string]json.RawMessage, error) {
	blocks, err := blocksIn(catalogue)
	if err != nil {
		return nil, err
	}
	schemas := make(map[string]json.RawMessage, len(blocks))
	for _, b := range blocks {
		schemas[b.Type] = b.Schema
	}
	return schemas, nil
}

func blocksIn(catalogue []byte) ([]catalogueBlock, error) {
	var file django.BuilderCataloguePayload
	if err := json.Unmarshal(catalogue, &file); err != nil {
		return nil, fmt.Errorf("adminmcp: catalogue: %w", err)
	}
	blocks, _, err := readBlocks(&file)
	if err != nil {
		return nil, fmt.Errorf("adminmcp: %w", err)
	}
	return blocks, nil
}
