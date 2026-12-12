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
	refNothing      = "reference_nothing"
	refTooManyImgs  = "reference_too_many_images"
	refImageEncoded = "reference_image_encoded"
	refImageFormat  = "reference_image_format"
	refImageBytes   = "reference_image_bytes"
	refImageEdge    = "reference_image_edge"
	refImageBroken  = "reference_image_broken"
	refHTMLBytes    = "reference_html_bytes"
	refHTMLBroken   = "reference_html_unreadable"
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
	if base64.StdEncoding.DecodedLen(len(img.Data)) > c.maxImageBytes {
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
// embedded content a page's text does not come from, and forms (a
// reference's own sign-up or search is not a section's copy).
var skippedElements = map[string]bool{
	"script": true, "style": true, "iframe": true, "svg": true,
	"form": true, "noscript": true, "template": true, "head": true,
	"object": true, "embed": true, "canvas": true, "math": true,
	"select": true, "textarea": true, "audio": true, "video": true,
}

// lineKinds are the elements whose text is a line of the outline, by the
// word the line starts with. Every other element's text joins the nearest
// open line (inline text); text outside any of these is dropped.
var lineKinds = map[string]string{
	"h1": "h1", "h2": "h2", "h3": "h3", "h4": "h4", "h5": "h5", "h6": "h6",
	"p": "paragraph", "blockquote": "paragraph", "figcaption": "paragraph",
	"dt": "paragraph", "dd": "paragraph", "td": "paragraph", "th": "paragraph",
	"li": "item", "button": "button", "a": "link",
	"div": "text", "section": "text", "article": "text", "header": "text",
	"footer": "text", "main": "text", "nav": "text", "aside": "text",
	"body": "text", "address": "text", "summary": "text", "label": "text",
}

const kindImage = "image"

type outlineLine struct {
	kind string
	text strings.Builder
}

// htmlOutline parses an HTML file into a text outline: its headings,
// paragraphs, list items, link and button texts and image alt texts, one
// line each (kind and quoted text), in document order, cut at
// maxOutlineChars characters. The file is parsed, never rendered, and
// nothing in it runs: a script, style, iframe, svg or form is dropped with
// all it holds, and so are a link's address and every attribute but an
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
		out      strings.Builder
		runes    int
		open     []*outlineLine
		overflow bool
	)
	emit := func(kind, content string) {
		content = strings.Join(strings.Fields(cleaned(content)), " ")
		if content == "" || overflow {
			return
		}
		line := fmt.Sprintf("%s %q\n", kind, content)
		n := utf8.RuneCountInString(line)
		if runes+n > c.maxOutlineChars {
			overflow = true
			return
		}
		runes += n
		out.WriteString(line)
	}
	closeLine := func() {
		top := open[len(open)-1]
		open = open[:len(open)-1]
		emit(top.kind, top.text.String())
	}
	// Document order without recursion: a file nests as deep as its bytes
	// allow.
	for n := doc; n != nil; {
		descend := true
		switch n.Type {
		case html.TextNode:
			if len(open) > 0 {
				top := open[len(open)-1]
				top.text.WriteString(n.Data)
				top.text.WriteByte(' ')
			}
		case html.ElementNode:
			switch {
			case skippedElements[n.Data]:
				descend = false
			case n.Data == "img":
				for _, a := range n.Attr {
					if a.Key == "alt" {
						emit(kindImage, a.Val)
					}
				}
				descend = false
			default:
				if kind, ok := lineKinds[n.Data]; ok {
					open = append(open, &outlineLine{kind: kind})
				}
			}
		}
		if descend && n.FirstChild != nil {
			n = n.FirstChild
			continue
		}
		for n != nil {
			if n.Type == html.ElementNode && !skippedElements[n.Data] &&
				n.Data != "img" {
				if _, ok := lineKinds[n.Data]; ok {
					closeLine()
				}
			}
			if n.NextSibling != nil {
				n = n.NextSibling
				break
			}
			n = n.Parent
		}
	}
	if overflow {
		fmt.Fprintf(&out, "(the outline was cut at %d characters)\n", c.maxOutlineChars)
	}
	return out.String(), nil
}

// cleaned drops what a person cannot see or read as text: control
// characters (other than spaces), format characters (zero-width text,
// bidirectional controls, the Unicode tag block that hides instructions)
// and private-use characters.
func cleaned(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return ' '
		case unicode.IsControl(r), unicode.Is(unicode.Cf, r),
			unicode.Is(unicode.Co, r):
			return -1
		}
		return r
	}, s)
}
