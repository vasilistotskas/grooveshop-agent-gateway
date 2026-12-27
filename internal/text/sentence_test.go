package text

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSentenceEndsOnce(t *testing.T) {
	for in, want := range map[string]string{
		"":                    "",
		"  ":                  "",
		"Ζητήθηκε: 4":         "Ζητήθηκε: 4.",
		"Δεν είναι διαθέσιμο": "Δεν είναι διαθέσιμο.",
		"Not available. ":     "Not available.",
		"Why?":                "Why?",
		"cut…":                "cut…",
	} {
		assert.Equal(t, want, Sentence(in), in)
	}
}
