package builderassistant

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	_ "image/png" // registers the PNG decoder, the other format a reference may be
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/html"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/config"
)

// What the plan mode reads from a person: screenshots and one HTML file,
// both untrusted. Nothing here logs, stores or renders a reference: images
// are measured before they are decoded and then re-encoded, which drops
// whatever else a file carried (metadata, appended data), and the HTML is
// parsed into a text outline, never rendered
// (.claude/rules/builder-assistant-sse.md).

// The image formats a reference may be: what image.DecodeConfig names them.
const (
	formatPNG  = "png"
	formatJPEG = "jpeg"
)

// mediaTypes maps a format to the media type a request declares for it.
var mediaTypes = map[string]string{
	formatPNG:  "image/png",
	formatJPEG: "image/jpeg",
}

// The reasons a reference is refused (referenceError.reason). Each has a
// message in the editor's language (messages) that names the cap.
const (
	refNothing       = "reference_nothing"
	refTooManyImgs   = "reference_too_many_images"
	refImageEncoded  = "reference_image_encoded"
	refImageFormat   = "reference_image_format"
	refImageBytes    = "reference_image_bytes"
	refImageEdge     = "reference_image_edge"
	refImageBroken   = "reference_image_broken"
	refImageJPEGKind = "reference_image_jpeg_kind"
	refHTMLBytes     = "reference_html_bytes"
	refHTMLBroken    = "reference_html_unreadable"
)

// referenceError is a reference this endpoint refuses (400
// reference_rejected). It names the reason and the cap, never the
// reference's content.
type referenceError struct {
	reason string
	// limit is the cap that was passed, for the reason that has one.
	limit int
}

func (e *referenceError) Error() string {
	return fmt.Sprintf("builderassistant: reference refused: %s (limit %d)",
		e.reason, e.limit)
}

// referenceCaps are what a reference may be, from config.
type referenceCaps struct {
	maxImages, maxImageBytes, maxEdge, jpegQuality int
	maxHTMLBytes, maxOutlineChars                  int
}

func referenceCapsOf(cfg config.Config) referenceCaps {
	return referenceCaps{
		maxImages:       cfg.BuilderReferenceMaxImages,
		maxImageBytes:   cfg.BuilderReferenceMaxImageBytes,
		maxEdge:         cfg.BuilderReferenceMaxImageEdge,
		jpegQuality:     cfg.BuilderReferenceJPEGQuality,
		maxHTMLBytes:    cfg.BuilderReferenceMaxHTMLBytes,
		maxOutlineChars: cfg.BuilderReferenceMaxOutlineChars,
	}
}

// reference is a person's reference as the model reads it: images
// re-encoded as JPEG (data URLs) and the HTML's outline.
type reference struct {
	images []string
	// outline is the HTML's lines, "" without an HTML file.
	outline string
}

// prepare checks a request's reference against caps and makes what the
// model reads of it. The caps hold before the work they bound: an image's
// size before its bytes are decoded from base64, its dimensions before its
// pixels are decoded, the HTML's size before it is parsed.
func (c referenceCaps) prepare(refs *references) (reference, error) {
	var out reference
	if refs == nil || (len(refs.Images) == 0 && refs.HTML == "") {
		return out, &referenceError{reason: refNothing}
	}
	if len(refs.Images) > c.maxImages {
		return out, &referenceError{reason: refTooManyImgs, limit: c.maxImages}
	}
	for _, img := range refs.Images {
		data, err := c.image(img)
		if err != nil {
			return reference{}, err
		}
		out.images = append(out.images, data)
	}
	if refs.HTML != "" {
		outline, err := c.htmlOutline(refs.HTML)
		if err != nil {
			return reference{}, err
		}
		out.outline = outline
	}
	return out, nil
}

// image checks one image and answers it re-encoded as a JPEG data URL.
// Only PNG and JPEG are read: the format is the one the file's own bytes
// declare (image.DecodeConfig), which must be the media type the request
// named.
func (c referenceCaps) image(img referenceImage) (string, error) {
	// The encoded length is bounded before anything is allocated for the
	// bytes (the padded length of a file at the cap), and their own length
	// after: a padded text decodes to up to two bytes under what its length
	// says, so the first bound alone would refuse a file at the cap.
	if len(img.Data) > base64.StdEncoding.EncodedLen(c.maxImageBytes) {
		return "", &referenceError{reason: refImageBytes, limit: c.maxImageBytes}
	}
	raw, err := base64.StdEncoding.DecodeString(img.Data)
	if err != nil {
		return "", &referenceError{reason: refImageEncoded}
	}
	if len(raw) > c.maxImageBytes {
		return "", &referenceError{reason: refImageBytes, limit: c.maxImageBytes}
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil || mediaTypes[format] == "" || mediaTypes[format] != img.MediaType {
		return "", &referenceError{reason: refImageFormat}
	}
	if cfg.Width <= 0 || cfg.Height <= 0 ||
		cfg.Width > c.maxEdge || cfg.Height > c.maxEdge {
		return "", &referenceError{reason: refImageEdge, limit: c.maxEdge}
	}
	if format == formatJPEG {
		if reason := jpegShape(raw); reason != "" {
			return "", &referenceError{reason: reason}
		}
	}
	decoded, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return "", &referenceError{reason: refImageBroken}
	}
	// Flattened on white: JPEG has no transparency, and a screenshot's
	// transparent pixels are the page's background.
	bounds := decoded.Bounds()
	flat := image.NewRGBA(bounds)
	draw.Draw(flat, bounds, image.NewUniform(color.White), image.Point{}, draw.Src)
	draw.Draw(flat, bounds, decoded, bounds.Min, draw.Over)
	var encoded bytes.Buffer
	if err := jpeg.Encode(&encoded, flat, &jpeg.Options{Quality: c.jpegQuality}); err != nil {
		return "", &referenceError{reason: refImageBroken}
	}
	return "data:" + mediaTypes[formatJPEG] + ";base64," +
		base64.StdEncoding.EncodeToString(encoded.Bytes()), nil
}

// skippedElements are dropped with everything inside them: code and
// embedded content a page's text does not come from, content a browser
// does not show (what noscript, noembed and noframes hold is for clients
// that run none of the page), and forms (a reference's own sign-up or
// search is not a section's copy).
var skippedElements = map[string]bool{
	"script": true, "style": true, "iframe": true, "svg": true,
	"form": true, "noscript": true, "noembed": true, "noframes": true,
	"template": true, "object": true, "canvas": true, "math": true, "select": true, "textarea": true,
	"audio": true, "video": true,
}

// hidden is whether a browser shows nothing of n: the hidden attribute,
// aria-hidden, an inline display or visibility that hides it, or a dialog
// that is not open.
func hidden(n *html.Node) bool {
	for _, a := range n.Attr {
		switch a.Key {
		case "hidden":
			return true
		case "aria-hidden":
			if strings.EqualFold(strings.TrimSpace(a.Val), "true") {
				return true
			}
		case "style":
			if styleHides(a.Val) {
				return true
			}
		}
	}
	return n.Data == "dialog" && !slices.ContainsFunc(n.Attr,
		func(a html.Attribute) bool { return a.Key == "open" })
}

// styleHides is whether an inline style hides its element: display: none, or
// visibility: hidden (or collapse), as the cascade resolves it. Declarations
// are read by name, so a custom property such as --display is none of them;
// of one property's declarations an !important one wins, else the last.
func styleHides(style string) bool {
	type declared struct {
		value     string
		important bool
	}
	winners := map[string]declared{}
	for declaration := range strings.SplitSeq(style, ";") {
		name, value, found := strings.Cut(declaration, ":")
		if !found {
			continue
		}
		name = strings.ToLower(strings.TrimSpace(name))
		if name != "display" && name != "visibility" {
			continue
		}
		value, priority, important := strings.Cut(strings.ToLower(value), "!")
		important = important && strings.TrimSpace(priority) == "important"
		if prev, seen := winners[name]; seen && prev.important && !important {
			continue
		}
		winners[name] = declared{strings.TrimSpace(value), important}
	}
	visibility := winners["visibility"].value
	return winners["display"].value == "none" ||
		visibility == "hidden" || visibility == "collapse"
}

// inlineElements are the elements whose text runs on with the text around
// them; the text of any other element is set apart from its neighbours.
var inlineElements = map[string]bool{
	"a": true, "abbr": true, "b": true, "bdi": true, "bdo": true,
	"button": true, "cite": true, "code": true, "data": true, "dfn": true,
	"em": true, "font": true, "i": true, "ins": true, "del": true,
	"kbd": true, "label": true, "mark": true, "q": true, "s": true,
	"samp": true, "small": true, "span": true, "strike": true,
	"strong": true, "sub": true, "sup": true, "time": true, "tt": true,
	"u": true, "var": true, "wbr": true,
}

// lineKinds are the elements whose text is a line of the outline, by the
// word the line starts with. Every other element's text joins the nearest
// open line (inline text); text outside any of these is dropped.
var lineKinds = map[string]string{
	"h1": "h1", "h2": "h2", "h3": "h3", "h4": "h4", "h5": "h5", "h6": "h6",
	"p": "paragraph", "blockquote": "paragraph", "figcaption": "paragraph",
	"dt": "paragraph", "dd": "paragraph", "td": "paragraph", "th": "paragraph",
	"li": "item", "button": "button", "a": "link",
	"div": kindText, "section": kindText, "article": kindText,
	"header": kindText, "footer": kindText, "main": kindText,
	"nav": kindText, "aside": kindText, "body": kindText,
	"address": kindText, "summary": kindText, "label": kindText,
}

// The kinds of a line besides the elements': an image's alt, and the text
// a container holds directly.
const (
	kindImage = "image"
	kindText  = "text"
)

// inlineInto are the elements that read as part of a sentence: a link or a
// button inside one of the lines below is part of its text, not a line of
// its own. Inside a container (a nav, a section) it is a line.
var inlineInto = map[string]bool{
	"h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true,
	"paragraph": true, "item": true,
}

type outlineLine struct {
	kind string
	// node is the element that opened the line: the line ends with it.
	node *html.Node
	text strings.Builder
}

// htmlOutline parses an HTML file into a text outline: its headings,
// paragraphs, list items, link and button texts and image alt texts, one
// line each (kind and quoted text), in document order (a line stands where
// its element opens), cut at maxOutlineChars characters. The file is
// parsed, never rendered, and nothing in it runs: a script, style, iframe,
// svg or form is dropped with all it holds, as is anything a browser would
// not show, and so are a link's address and every attribute but an
// image's alt.
func (c referenceCaps) htmlOutline(src string) (string, error) {
	if len(src) > c.maxHTMLBytes {
		return "", &referenceError{reason: refHTMLBytes, limit: c.maxHTMLBytes}
	}
	doc, err := html.Parse(strings.NewReader(src))
	if err != nil {
		return "", &referenceError{reason: refHTMLBroken}
	}
	var (
		lines []*outlineLine
		open  []*outlineLine
	)
	// Document order without recursion: a file nests as deep as its bytes
	// allow.
	for n := doc; n != nil; {
		descend := true
		switch n.Type {
		case html.TextNode:
			if len(open) > 0 {
				// As written: "Wel<b>come</b>" is one word, and the white
				// space a file has is collapsed when the line is rendered.
				open[len(open)-1].text.WriteString(n.Data)
			}
		case html.ElementNode:
			switch {
			case skippedElements[n.Data] || hidden(n):
				descend = false
			case n.Data == "img":
				for _, a := range n.Attr {
					if a.Key == "alt" {
						line := &outlineLine{kind: kindImage}
						line.text.WriteString(a.Val)
						lines = append(lines, line)
					}
				}
				descend = false
			default:
				kind, ok := lineKinds[n.Data]
				if !ok {
					break
				}
				if (n.Data == "a" || n.Data == "button") && len(open) > 0 &&
					inlineInto[open[len(open)-1].kind] {
					break // part of the sentence it stands in
				}
				line := &outlineLine{kind: kind, node: n}
				lines = append(lines, line)
				if len(open) > 0 { // the text around it is not run together
					open[len(open)-1].text.WriteByte(' ')
				}
				open = append(open, line)
			}
		}
		if descend && n.FirstChild != nil {
			n = n.FirstChild
			continue
		}
		for n != nil {
			// A block element, a rule or a break sets what follows it apart.
			if n.Type == html.ElementNode && !inlineElements[n.Data] &&
				len(open) > 0 && open[len(open)-1].node != n {
				open[len(open)-1].text.WriteByte(' ')
			}
			if len(open) > 0 && open[len(open)-1].node == n {
				open = open[:len(open)-1]
				if len(open) > 0 {
					open[len(open)-1].text.WriteByte(' ')
				}
			}
			if n.NextSibling != nil {
				n = n.NextSibling
				break
			}
			n = n.Parent
		}
	}
	return c.render(lines), nil
}

// render writes the lines that hold text, in order, up to the cap.
func (c referenceCaps) render(lines []*outlineLine) string {
	var (
		out   strings.Builder
		runes int
	)
	for _, line := range lines {
		content := cleanedText(line.text.String())
		if content == "" {
			continue
		}
		rendered := fmt.Sprintf("%s %q\n", line.kind, content)
		n := utf8.RuneCountInString(rendered)
		if runes+n > c.maxOutlineChars {
			fmt.Fprintf(&out, "(the outline was cut at %d characters)\n",
				c.maxOutlineChars)
			break
		}
		runes += n
		out.WriteString(rendered)
	}
	return out.String()
}

// cleanedText is s as a person reads it: invisible characters dropped
// (cleaned) and white space collapsed.
func cleanedText(s string) string {
	return strings.Join(strings.Fields(cleaned(s)), " ")
}

// cleaned drops what a person cannot see or read as text: control
// characters (other than spaces), format characters (zero-width text,
// bidirectional controls, the Unicode tag block), variation selectors
// (which carry a byte each without showing), the other default-ignorable
// code points (Hangul fillers, the Braille blank), and private-use
// characters.
func cleaned(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return ' '
		case unicode.IsControl(r), unicode.Is(unicode.Cf, r),
			unicode.Is(unicode.Co, r), unicode.Is(unicode.Variation_Selector, r),
			unicode.Is(unicode.Other_Default_Ignorable_Code_Point, r),
			r == brailleBlank:
			return -1
		}
		return r
	}, s)
}

// brailleBlank is U+2800, which is blank and not default-ignorable.
const brailleBlank = '\u2800'
