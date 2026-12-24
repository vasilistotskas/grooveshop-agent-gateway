package planeval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/html"
)

// A round-trip case is a published builder page: its screenshots are the
// reference and its own published document the right answer. It is fetched
// when the command runs and never committed: the repository is public and
// the pages are real stores'.

// Target is one published page to make cases of.
type Target struct {
	Name string `json:"name"`
	// URL is the page as a visitor opens it; API the store's Django API
	// root (https://api.<domain>/api/v1), whose published read is public.
	URL     string `json:"url"`
	API     string `json:"api"`
	PageKey string `json:"pageKey"`
	Locale  string `json:"locale"`
	// Catalogue names the block catalogue the store's design uses.
	Catalogue string `json:"catalogue"`
}

// Screens are the viewports each target is captured in, by case suffix.
var Screens = map[string]string{"desktop": "1280,800", "mobile": "390,844"}

// Capture writes a full-page PNG of url at viewport to file.
type Capture func(ctx context.Context, url, viewport, file string) error

// Playwright captures with the Playwright CLI command (its words, such as
// "pnpm exec playwright"), with a saved browser state when one is named
// (a consent already answered, so no banner covers the page).
func Playwright(command, storageState string, wait time.Duration) Capture {
	return func(ctx context.Context, url, viewport, file string) error {
		words := strings.Fields(command)
		if len(words) == 0 {
			return errors.New("planeval: no playwright command")
		}
		args := []string{"screenshot", "--full-page",
			"--viewport-size", viewport, "--wait-for-timeout",
			strconv.FormatInt(wait.Milliseconds(), 10)}
		if storageState != "" {
			args = append(args, "--load-storage", storageState)
		}
		out, err := exec.CommandContext(ctx, words[0],
			slices.Concat(words[1:], args, []string{url, file})...,
		).CombinedOutput()
		if err != nil {
			return fmt.Errorf("planeval: screenshot: %w: %s", err, out)
		}
		return nil
	}
}

// ImageCaps are the plan mode's caps on a reference's images.
type ImageCaps struct{ MaxImages, MaxEdge, JPEGQuality int }

// LoadTargets reads the targets file: a JSON array.
func LoadTargets(path string) ([]Target, error) {
	var targets []Target
	if err := readJSON(path, &targets); err != nil {
		return nil, err
	}
	for _, t := range targets {
		if t.Name == "" || t.Name != filepath.Base(t.Name) || t.URL == "" ||
			t.API == "" || t.PageKey == "" || t.Locale == "" ||
			t.Catalogue == "" {
			return nil, fmt.Errorf("planeval: target %q needs name (a "+
				"folder name), url, api, pageKey, locale and catalogue", t.Name)
		}
	}
	return targets, nil
}

// Fetch writes a case per target and screen under out, from the page's
// published document and its screenshots.
func Fetch(
	ctx context.Context, client *http.Client, capture Capture,
	targets []Target, catalogues, out string, caps ImageCaps,
) error {
	for _, t := range targets {
		key, expected, err := published(ctx, client, t, catalogues)
		if err != nil {
			return fmt.Errorf("planeval: %s: %w", t.Name, err)
		}
		page, err := url.Parse(t.URL)
		if err != nil {
			return fmt.Errorf("planeval: %s: %w", t.Name, err)
		}
		for screen, viewport := range Screens {
			dir := filepath.Join(out, t.Name+"-"+screen)
			if err := os.MkdirAll(dir, 0o750); err != nil {
				return fmt.Errorf("planeval: %w", err)
			}
			shot := filepath.Join(dir, "page.png")
			if err := capture(ctx, t.URL, viewport, shot); err != nil {
				return err
			}
			images, err := tile(shot, dir, caps)
			if err != nil {
				return fmt.Errorf("planeval: %s: %w", t.Name, err)
			}
			c := Case{Description: t.URL + " (" + screen + ")",
				Store: page.Hostname(), Domain: page.Hostname(),
				DocumentKey: key, Catalogue: t.Catalogue, Locale: t.Locale,
				Message: "Build this page.", Images: images,
				TextsAreMine: true, Expected: expected}
			raw, err := json.MarshalIndent(c, "", "  ")
			if err != nil {
				return fmt.Errorf("planeval: %w", err)
			}
			if err := os.WriteFile(
				filepath.Join(dir, caseFile), raw, 0o600); err != nil {
				return fmt.Errorf("planeval: %w", err)
			}
		}
	}
	return nil
}

// node is a section or a block of a published page.
type node struct {
	Type       string           `json:"type"`
	Settings   map[string]any   `json:"settings"`
	Blocks     map[string]*node `json:"blocks"`
	BlockOrder []string         `json:"blockOrder"`
}

// published reads t's page as the store serves it: its document's key and
// the sections and texts it shows.
func published(
	ctx context.Context, client *http.Client, t Target, catalogues string,
) (string, *Expected, error) {
	var catalogue struct {
		Blocks []struct {
			Type         string   `json:"type"`
			Translatable []string `json:"translatable"`
		} `json:"blocks"`
	}
	raw, err := os.ReadFile(filepath.Join(catalogues, t.Catalogue+".json"))
	if err != nil {
		return "", nil, err
	}
	if err := json.Unmarshal(raw, &catalogue); err != nil {
		return "", nil, fmt.Errorf("catalogue %s: %w", t.Catalogue, err)
	}
	translatable := map[string][]string{}
	for _, b := range catalogue.Blocks {
		translatable[b.Type] = b.Translatable
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		strings.TrimRight(t.API, "/")+"/builder/published/"+
			url.PathEscape(t.PageKey)+"?locale="+url.QueryEscape(t.Locale), nil)
	if err != nil {
		return "", nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", nil, fmt.Errorf("the published page answered %s",
			resp.Status)
	}
	var body struct {
		Page struct {
			Key      string           `json:"key"`
			Sections map[string]*node `json:"sections"`
			Order    []string         `json:"order"`
		} `json:"page"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return "", nil, fmt.Errorf("the published page: %w", err)
	}
	expected := &Expected{}
	for _, id := range body.Page.Order {
		n := body.Page.Sections[id]
		if n == nil {
			return "", nil, fmt.Errorf("the published page orders %q, "+
				"which it does not hold", id)
		}
		kind, _, _ := strings.Cut(n.Type, "@")
		expected.Sections = append(expected.Sections, ExpectedSection{
			Type: kind, Texts: texts(n, translatable)})
	}
	if body.Page.Key == "" || len(expected.Sections) == 0 {
		return "", nil, errors.New("the published page has no section")
	}
	return body.Page.Key, expected, nil
}

// texts are what n and its blocks show: each translatable setting, a rich
// text one paragraph by paragraph.
func texts(n *node, translatable map[string][]string) []string {
	out := []string{}
	kind, _, _ := strings.Cut(n.Type, "@")
	for _, pointer := range translatable[kind] {
		if s, ok := at(n.Settings, pointer); ok {
			out = append(out, plain(s)...)
		}
	}
	for _, id := range n.BlockOrder {
		if child := n.Blocks[id]; child != nil {
			out = append(out, texts(child, translatable)...)
		}
	}
	return out
}

// at reads the string at a JSON pointer of object members, the form a
// catalogue's translatable pointers have.
func at(settings map[string]any, pointer string) (string, bool) {
	var value any = settings
	for part := range strings.SplitSeq(strings.TrimPrefix(pointer, "/"), "/") {
		object, ok := value.(map[string]any)
		if !ok {
			return "", false
		}
		value = object[part]
	}
	s, ok := value.(string)
	return s, ok
}

// plain is s without markup: one entry per block of text.
func plain(s string) []string {
	var out []string
	var b strings.Builder
	flush := func() {
		if t := strings.TrimSpace(b.String()); t != "" {
			out = append(out, t)
		}
		b.Reset()
	}
	z := html.NewTokenizer(strings.NewReader(s))
	for {
		switch z.Next() {
		case html.ErrorToken:
			flush()
			return out
		case html.TextToken:
			b.Write(z.Text())
		case html.EndTagToken, html.SelfClosingTagToken, html.StartTagToken:
			switch name, _ := z.TagName(); string(name) {
			case "p", "li", "h1", "h2", "h3", "h4", "h5", "h6", "br",
				"blockquote":
				flush()
			}
		}
	}
}
