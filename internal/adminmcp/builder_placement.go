package adminmcp

import (
	"slices"
	"strings"
)

const builderThemeGroup = "theme"

// parseDocumentKey splits a builder document key into its kind and optional
// name ("page:about" → "page", "about"; "theme" → "theme", "").
func parseDocumentKey(key string) (kind, name string) {
	k, n, ok := strings.Cut(key, ":")
	if !ok {
		return k, ""
	}
	return k, n
}

// placementAllowed reports whether block b may sit in documentKey as a
// top-level section, mirroring the storefront's builderPlacementAllowed and
// Django's _placement_allowed. A nil Groups or Templates means the key was
// absent/null in the catalogue; a non-nil empty one means it was explicitly
// []. A page's anchor goes on that page under either of its keys,
// template:contact and page:contact. A page type in templateAccepts takes
// only its anchor and the sections listed (Django's accepts_section).
func placementAllowed(b *catalogueBlock, documentKey string) bool {
	kind, name := parseDocumentKey(documentKey)
	if kind == "theme" {
		return slices.Contains(b.Groups, builderThemeGroup)
	}
	if kind == "group" {
		return name != "" && (slices.Contains(b.Groups, name) ||
			slices.Contains(b.acceptedBy, name))
	}
	if slices.Contains(b.AnchorOf, name) {
		return true
	}
	if slices.Contains(b.refusedBy, name) {
		return false
	}
	tmpl := name
	if kind == "page" {
		tmpl = "page"
	}
	if b.Templates != nil {
		return tmpl != "" && slices.Contains(b.Templates, tmpl)
	}
	return b.Groups == nil
}
