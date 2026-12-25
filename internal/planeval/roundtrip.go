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
	"unicode/utf8"

	"golang.org/x/net/html"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/adminmcp"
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

// visitorSeesNothing are the blocks a fresh visitor is shown nothing of, so
// no screenshot holds them: they are left out of the answer.
var visitorSeesNothing = []string{"recently_viewed"}

// unshown are the translatable settings a screenshot does not show: a
// picture's description, and an answer folded away until it is asked for.
var unshown = []string{"/alt", "/imageAlt", "/answer"}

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

// PlanCaps are the plan mode's caps that a case must fit: on a reference's
// images, and on the length of a text in a plan.
type PlanCaps struct {
	MaxImages, MaxImageBytes, MaxEdge, JPEGQuality, MaxTextChars int
}

// shotFile is a case's screenshot, which its images are cut from.
const shotFile = "page.png"

// LoadTargets reads the targets file: a JSON array.
func LoadTargets(path string) ([]Target, error) {
	var targets []Target
	if err := readJSON(path, &targets); err != nil {
		return nil, err
	}
	if len(targets) == 0 {
		return nil, fmt.Errorf("planeval: %s names no target", path)
	}
	names := map[string]bool{}
	for _, t := range targets {
		// The second of one name would overwrite the first's cases.
		if names[t.Name] {
			return nil, fmt.Errorf("planeval: two targets are named %q", t.Name)
		}
		names[t.Name] = true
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
	targets []Target, catalogues, out string, caps PlanCaps,
) error {
	// Refused before the first write: a link under out can lead one into a
	// repository.
	for _, t := range targets {
		for screen := range Screens {
			for _, path := range caseFiles(caseDir(out, t, screen), caps) {
				if err := OutsideRepository(path); err != nil {
					return err
				}
			}
		}
	}
	for _, t := range targets {
		key, expected, err := published(ctx, client, t, catalogues,
			caps.MaxTextChars)
		if err != nil {
			return fmt.Errorf("planeval: %s: %w", t.Name, err)
		}
		page, err := url.Parse(t.URL)
		if err != nil {
			return fmt.Errorf("planeval: %s: %w", t.Name, err)
		}
		for screen, viewport := range Screens {
			dir := caseDir(out, t, screen)
			if err := os.MkdirAll(dir, 0o750); err != nil {
				return fmt.Errorf("planeval: %w", err)
			}
			shot := filepath.Join(dir, shotFile)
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

// caseDir is the folder of t's case for screen.
func caseDir(out string, t Target, screen string) string {
	return filepath.Join(out, t.Name+"-"+screen)
}

// caseFiles are a case's folder and every file Fetch may write in it.
func caseFiles(dir string, caps PlanCaps) []string {
	files := []string{dir, filepath.Join(dir, shotFile),
		filepath.Join(dir, caseFile)}
	for i := range caps.MaxImages {
		files = append(files, filepath.Join(dir, tileName(i)))
	}
	return files
}

// node is a section or a block of a published page.
type node struct {
	Type       string           `json:"type"`
	Settings   map[string]any   `json:"settings"`
	Blocks     map[string]*node `json:"blocks"`
	BlockOrder []string         `json:"blockOrder"`
}

// published reads t's page as the store serves it: its document's key and
// the sections and texts it shows. A text longer than maxChars is left out:
// no plan that passes the checks can hold it.
func published(
	ctx context.Context, client *http.Client, t Target, catalogues string,
	maxChars int,
) (string, *Expected, error) {
	blocks, err := catalogueTexts(filepath.Join(catalogues, t.Catalogue+".json"))
	if err != nil {
		return "", nil, err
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
		if slices.Contains(visitorSeesNothing, kind) {
			continue
		}
		shown, err := texts(n, blocks)
		if err != nil {
			return "", nil, err
		}
		shown = slices.DeleteFunc(shown, func(s string) bool {
			// A plan's texts are counted with their spaces collapsed.
			return utf8.RuneCountInString(
				strings.Join(strings.Fields(s), " ")) > maxChars
		})
		expected.Sections = append(expected.Sections, ExpectedSection{
			Type: kind, Texts: shown})
	}
	if body.Page.Key == "" || len(expected.Sections) == 0 {
		return "", nil, errors.New("the published page has no section")
	}
	return body.Page.Key, expected, nil
}

// blockTexts are a block type's settings that hold text: rich marks those
// that hold markup.
type blockTexts struct {
	pointers []string
	rich     map[string]bool
}

// catalogueTexts reads each block type's text settings from the catalogue
// file at path.
func catalogueTexts(path string) (map[string]blockTexts, error) {
	var catalogue struct {
		Blocks []struct {
			Type         string   `json:"type"`
			Translatable []string `json:"translatable"`
		} `json:"blocks"`
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &catalogue); err != nil {
		return nil, fmt.Errorf("catalogue %s: %w", path, err)
	}
	schemas, err := adminmcp.BlockSchemasIn(raw)
	if err != nil {
		return nil, fmt.Errorf("catalogue %s: %w", path, err)
	}
	blocks := map[string]blockTexts{}
	for _, b := range catalogue.Blocks {
		var schema struct {
			Properties map[string]struct {
				ContentMediaType string `json:"contentMediaType"`
			} `json:"properties"`
		}
		if err := json.Unmarshal(schemas[b.Type], &schema); err != nil {
			return nil, fmt.Errorf("catalogue %s: block %s: %w", path, b.Type, err)
		}
		rich := map[string]bool{}
		for name, property := range schema.Properties {
			rich["/"+name] = property.ContentMediaType == "text/html"
		}
		blocks[b.Type] = blockTexts{pointers: b.Translatable, rich: rich}
	}
	return blocks, nil
}

// texts are what n and its blocks show: each text setting a screenshot
// holds, a rich one paragraph by paragraph. A block the catalogue does not
// name is refused: its texts would silently leave the answer.
func texts(n *node, blocks map[string]blockTexts) ([]string, error) {
	out := []string{}
	kind, _, _ := strings.Cut(n.Type, "@")
	block, ok := blocks[kind]
	if !ok {
		return nil, fmt.Errorf("the catalogue has no block %q", kind)
	}
	for _, pointer := range block.pointers {
		s, ok := at(n.Settings, pointer)
		switch {
		case !ok || slices.Contains(unshown, pointer):
		case block.rich[pointer]:
			out = append(out, plain(s)...)
		case strings.TrimSpace(s) != "":
			out = append(out, strings.TrimSpace(s))
		}
	}
	for _, id := range n.BlockOrder {
		if child := n.Blocks[id]; child != nil {
			shown, err := texts(child, blocks)
			if err != nil {
				return nil, err
			}
			out = append(out, shown...)
		}
	}
	return out, nil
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
				"blockquote", "div", "td", "th", "summary":
				flush()
			}
		}
	}
}
