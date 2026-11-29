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

// placementAllowed reports whether a top-level section with the block's
// groups and templates lists may sit in documentKey, mirroring the
// storefront's builderPlacementAllowed and Django's _placement_allowed.
// A nil slice means the key was absent/null in the catalogue; a non-nil
// empty slice means it was explicitly [].
func placementAllowed(groups, templates []string, documentKey string) bool {
	kind, name := parseDocumentKey(documentKey)
	if kind == "theme" {
		return slices.Contains(groups, builderThemeGroup)
	}
	if kind == "group" {
		return name != "" && slices.Contains(groups, name)
	}
	tmpl := name
	if kind == "page" {
		tmpl = "page"
	}
	if templates != nil {
		return tmpl != "" && slices.Contains(templates, tmpl)
	}
	return groups == nil
}
