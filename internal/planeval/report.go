package planeval

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// Report is m as Markdown: a row per provider, a row per case, and what
// each model left unmatched, for a person to judge. Figures only and the
// models' own notes: it quotes no text of a reference's sections.
func Report(m Measurement) string {
	var b strings.Builder
	b.WriteString("# Plan mode quality set\n\n| Provider | Model | Cases | " +
		"Passed first | Repaired | Refused | Errors | Sections | Texts " +
		"placed | Input tokens | Output tokens | Cost (USD) |\n" +
		"|---|---|---|---|---|---|---|---|---|---|---|---|\n")
	byProvider := map[string][]Result{}
	for _, r := range m.Results {
		key := r.Provider + "\x00" + r.Model
		byProvider[key] = append(byProvider[key], r)
	}
	for _, key := range slices.Sorted(maps.Keys(byProvider)) {
		results := byProvider[key]
		count := map[string]int{}
		var sections float64
		var scored, placed, expected int
		var in, out int64
		var cost float64
		priced := true
		for _, r := range results {
			count[r.Status]++
			in, out = in+r.InputTokens, out+r.OutputTokens
			if r.CostUSD == nil {
				priced = false
			} else {
				cost += *r.CostUSD
			}
			if r.Score != nil {
				scored++
				sections += r.Score.Sections
				placed += r.Score.TextsPlaced
				expected += r.Score.TextsExpected
			}
		}
		sectionScore := "-"
		if scored > 0 {
			sectionScore = percent(sections / float64(scored))
		}
		texts := "-"
		if expected > 0 {
			texts = percent(float64(placed) / float64(expected))
		}
		total := "unknown"
		if priced {
			total = fmt.Sprintf("%.4f", cost)
		}
		fmt.Fprintf(&b, "| %s | %s | %d | %d | %d | %d | %d | %s | %s | %d "+
			"| %d | %s |\n", results[0].Provider, results[0].Model,
			len(results), count[StatusPassed], count[StatusRepaired],
			count[StatusRefused], count[StatusError], sectionScore, texts,
			in, out, total)
	}
	for _, u := range m.NotMeasured {
		fmt.Fprintf(&b, "\n%s: not measured (%s).\n",
			strings.TrimSpace(u.Provider+" "+u.Model), u.Why)
	}

	b.WriteString("\n## Cases\n\nAn error's reason is in results.json." +
		"\n\n| Case | Provider | Model | Result | Sections | Texts placed " +
		"|\n|---|---|---|---|---|---|\n")
	results := slices.Clone(m.Results)
	slices.SortStableFunc(results, func(a, c Result) int {
		return cmp.Compare(a.Case, c.Case)
	})
	for _, r := range results {
		sections, texts := "judged by a person", "-"
		if r.Score != nil {
			sections = percent(r.Score.Sections)
			texts = fmt.Sprintf("%d of %d", r.Score.TextsPlaced,
				r.Score.TextsExpected)
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %s |\n", r.Case,
			r.Provider, r.Model, r.Status, sections, texts)
	}

	b.WriteString("\n## Left unmatched\n\nJudge whether each is honest: " +
		"a part no block can show, and really in the reference.\n")
	for _, r := range results {
		if r.Plan == nil || len(r.Plan.Unmatched) == 0 {
			continue
		}
		fmt.Fprintf(&b, "\n%s, %s %s:\n", r.Case, r.Provider, r.Model)
		for _, u := range r.Plan.Unmatched {
			fmt.Fprintf(&b, "- %s: %s\n", u.What, u.Why)
		}
	}
	return b.String()
}

func percent(share float64) string {
	return fmt.Sprintf("%.0f%%", share*100)
}
