package text

import (
	"strings"

	"golang.org/x/text/language"
	"golang.org/x/text/language/display"
)

// LanguageName is lang's English name ("el" → "Greek"), which a model
// follows more reliably than a bare code; the code itself when the name
// is unknown.
func LanguageName(lang string) string {
	tag, err := language.Parse(lang)
	if err != nil {
		return lang
	}
	if name := display.English.Languages().Name(tag); name != "" {
		return name
	}
	return lang
}

// BaseLanguage is locale's language alone, lowercased: "el-GR" and
// "el_GR" are "el".
func BaseLanguage(locale string) string {
	lang := strings.ToLower(locale)
	if i := strings.IndexAny(lang, "-_"); i >= 0 {
		lang = lang[:i]
	}
	return lang
}
