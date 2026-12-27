package text

import "strings"

// Sentence is s ended as a sentence, so another can follow it: the store
// ends some of its messages with a full stop and some with none. An empty s
// stays empty.
func Sentence(s string) string {
	s = strings.TrimSpace(s)
	if s == "" || strings.ContainsAny(s[len(s)-1:], ".!?;:") ||
		strings.HasSuffix(s, Ellipsis) {
		return s
	}
	return s + "."
}
