// Package planeval is the quality set of the page editor's plan mode
// (.claude/rules/builder-assistant-sse.md): reference cases, the runs that
// send each through the plan mode with a provider's model, the scores and
// the report. cmd/plan-eval drives it by hand; nothing runs it in CI
// against a provider.
package planeval

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/adminmcp"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/builderassistant"
)

// caseFile is a case's description, in its folder beside its files.
const caseFile = "case.json"

// Case is one reference and, when it is known, the page it shows.
type Case struct {
	// Name is the case's folder.
	Name string `json:"-"`
	dir  string

	Description string `json:"description"`
	// Store names the store in the prompt; Domain its address.
	Store  string `json:"store"`
	Domain string `json:"domain"`
	// DocumentKey is the page planned for; Catalogue names the block
	// catalogue file (without .json) that says what it can hold.
	DocumentKey string `json:"documentKey"`
	Catalogue   string `json:"catalogue"`
	Locale      string `json:"locale"`
	Message     string `json:"message"`
	// Images and HTML are files in the case's folder.
	Images       []string `json:"images"`
	HTML         string   `json:"html"`
	TextsAreMine bool     `json:"textsAreMine"`
	// Expected is the right answer; nil for a reference only a person can
	// judge.
	Expected *Expected `json:"expected"`
}

// Expected is the page a reference shows.
type Expected struct {
	Sections []ExpectedSection `json:"sections"`
}

// ExpectedSection is one of its sections, in page order.
type ExpectedSection struct {
	Type  string   `json:"type"`
	Texts []string `json:"texts"`
}

// LoadCases reads every case under dir: each folder that holds a
// case.json, in name order.
func LoadCases(dir string) ([]Case, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("planeval: %w", err)
	}
	var cases []Case
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		at := filepath.Join(dir, e.Name())
		var c Case
		switch err := readJSON(filepath.Join(at, caseFile), &c); {
		case errors.Is(err, os.ErrNotExist):
			continue
		case err != nil:
			return nil, err
		}
		c.Name, c.dir = e.Name(), at
		if c.DocumentKey == "" || c.Catalogue == "" || c.Locale == "" ||
			(len(c.Images) == 0 && c.HTML == "") {
			return nil, fmt.Errorf("planeval: case %s needs documentKey, "+
				"catalogue, locale, and images or html", c.Name)
		}
		cases = append(cases, c)
	}
	if len(cases) == 0 {
		return nil, fmt.Errorf("planeval: no case under %s", dir)
	}
	return cases, nil
}

// readJSON decodes the one JSON value of a file, refusing unknown fields.
func readJSON(path string, into any) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		return fmt.Errorf("planeval: %s: %w", path, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return fmt.Errorf("planeval: %s holds more than one value", path)
	}
	return nil
}

var mediaTypes = map[string]string{
	".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg",
}

// planCase reads c's files and the section types its page can hold from
// the catalogue files in catalogues.
func (c Case) planCase(catalogues string) (builderassistant.PlanCase, error) {
	out := builderassistant.PlanCase{StoreName: c.Store, Domain: c.Domain,
		DocumentKey: c.DocumentKey, Locale: c.Locale, Message: c.Message,
		TextsAreMine: c.TextsAreMine}
	catalogue, err := os.ReadFile(
		filepath.Join(catalogues, c.Catalogue+".json"))
	if err != nil {
		return out, fmt.Errorf("planeval: case %s: %w", c.Name, err)
	}
	out.Types, err = adminmcp.SectionTypesIn(catalogue, c.DocumentKey)
	if err != nil {
		return out, err
	}
	// An answer the page cannot hold would score every plan wrong.
	if c.Expected != nil {
		for _, want := range c.Expected.Sections {
			if !slices.ContainsFunc(out.Types,
				func(t adminmcp.SectionType) bool {
					return t.Type == want.Type
				}) {
				return out, fmt.Errorf("planeval: case %s expects a %q "+
					"section, which %s cannot hold", c.Name, want.Type,
					c.DocumentKey)
			}
		}
	}
	for _, name := range c.Images {
		mediaType, ok := mediaTypes[strings.ToLower(filepath.Ext(name))]
		if !ok {
			return out, fmt.Errorf("planeval: case %s: %s is no PNG or JPEG",
				c.Name, name)
		}
		data, err := os.ReadFile(filepath.Join(c.dir, name))
		if err != nil {
			return out, fmt.Errorf("planeval: case %s: %w", c.Name, err)
		}
		out.Images = append(out.Images, builderassistant.PlanImage{
			MediaType: mediaType, Data: data})
	}
	if c.HTML != "" {
		data, err := os.ReadFile(filepath.Join(c.dir, c.HTML))
		if err != nil {
			return out, fmt.Errorf("planeval: case %s: %w", c.Name, err)
		}
		out.HTML = string(data)
	}
	return out, nil
}
