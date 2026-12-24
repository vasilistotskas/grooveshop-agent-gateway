package planeval

import (
	"regexp"
	"slices"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/builderassistant"
)

// Score is how close a plan is to the page its reference shows.
type Score struct {
	// Sections is 1 for the same section types in the same order, less one
	// share per insertion, removal or change that separates them.
	Sections float64 `json:"sections"`
	// TextsPlaced of the page's TextsExpected are recorded in a planned
	// section of their section's type.
	TextsPlaced   int `json:"textsPlaced"`
	TextsExpected int `json:"textsExpected"`
}

func score(want Expected, plan builderassistant.Plan) Score {
	wantTypes := make([]string, len(want.Sections))
	for i, s := range want.Sections {
		wantTypes[i] = s.Type
	}
	gotTypes := make([]string, len(plan.Sections))
	seen := map[string][]string{}
	for i, s := range plan.Sections {
		gotTypes[i] = s.Type
		for _, t := range s.TextsSeen {
			seen[s.Type] = append(seen[s.Type], comparable(t))
		}
	}
	out := Score{Sections: similarity(wantTypes, gotTypes)}
	for _, s := range want.Sections {
		for _, t := range s.Texts {
			t = comparable(t)
			if t == "" {
				continue
			}
			out.TextsExpected++
			if slices.ContainsFunc(seen[s.Type], holder(t).MatchString) {
				out.TextsPlaced++
			}
		}
	}
	return out
}

// holder matches a text that holds want. A page shows a number where a
// setting says {count}.
func holder(want string) *regexp.Regexp {
	parts := strings.Split(want, "{count}")
	for i, p := range parts {
		parts[i] = regexp.QuoteMeta(p)
	}
	return regexp.MustCompile(strings.Join(parts, "[0-9]+(?:[.,][0-9]+)*"))
}

// similarity is 1 less the edit distance of a and b over the longer one's
// length; two empty sequences are the same.
func similarity(a, b []string) float64 {
	longest := max(len(a), len(b))
	if longest == 0 {
		return 1
	}
	prev := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur := make([]int, len(b)+1)
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			change := prev[j-1]
			if a[i-1] != b[j-1] {
				change++
			}
			cur[j] = min(change, prev[j]+1, cur[j-1]+1)
		}
		prev = cur
	}
	return 1 - float64(prev[len(b)])/float64(longest)
}

// comparable is a text as a reader of a screenshot would copy it: without
// case, accents (Greek drops them in capitals) and extra space.
func comparable(s string) string {
	var b strings.Builder
	for _, r := range norm.NFD.String(s) {
		switch {
		case unicode.Is(unicode.Mn, r):
		case r == 'ς':
			b.WriteRune('σ')
		default:
			b.WriteRune(unicode.ToLower(r))
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}
