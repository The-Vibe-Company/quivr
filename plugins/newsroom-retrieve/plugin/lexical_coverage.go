package plugin

import (
	"math"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

// lexicalCoverageScale returns the factor (lexical_coverage_power, opt-in)
// applied to the BM25 legs' fused contribution: c^power, where c is the share
// of the query's content aspects found in at least one lexical candidate.
//
// Per-leg normalization gives the best BM25 hit a full lexical score whether
// it matches every query term or a single one. When most of the query's
// words are unknown to the corpus (a query in another language than the
// captions, an out-of-vocabulary word), the few terms that do match are often
// false friends: the French "basket" (basketball) only matches English
// captions about containers. The share of query aspects the lexical pool
// covers measures that without a language list: a same-language query has
// c = 1 and is unchanged, a query whose words the corpus does not know keeps
// its lexical signal only in proportion to what it actually covers. Queries
// with fewer than two aspects and a disabled knob get 1.
func (c configuration) lexicalCoverageScale(query string, lexical []quivrplugin.Candidate) float64 {
	if !(c.LexicalCoveragePower > 0) || len(lexical) == 0 {
		return 1
	}
	aspects := queryAspects(query)
	if len(aspects) < 2 {
		return 1
	}
	return math.Pow(lexicalPoolCoverage(aspects, lexical), c.LexicalCoveragePower)
}

// aspectCoverage streams content tokens against the query aspects and records
// which aspects matched. It walks the candidate text in place, so it never
// builds an evidence string or a full token set for a candidate.
type aspectCoverage struct {
	aspects  map[string]struct{}
	covered  map[string]struct{}
	sawToken bool
}

func newAspectCoverage(aspects []string) aspectCoverage {
	distinct := make(map[string]struct{}, len(aspects))
	for _, aspect := range aspects {
		distinct[aspect] = struct{}{}
	}
	return aspectCoverage{
		aspects: distinct,
		covered: make(map[string]struct{}, len(distinct)),
	}
}

// addText scans one evidence field and reports whether more aspects remain
// uncovered, letting callers stop as soon as the coverage is complete.
func (c *aspectCoverage) addText(text string) bool {
	if len(c.covered) == len(c.aspects) {
		return false
	}
	forEachCoverageToken(text, func(token string) bool {
		c.sawToken = true
		if _, ok := c.aspects[token]; ok {
			c.covered[token] = struct{}{}
		}
		return len(c.covered) < len(c.aspects)
	})
	return len(c.covered) < len(c.aspects)
}

func (c *aspectCoverage) addMetadata(m *quivrplugin.CommonMetadata) bool {
	if m == nil {
		return true
	}
	if !c.addText(m.Source) {
		return false
	}
	lists := [...][]string{m.Author, m.Subjects, m.Tags, m.Country, m.Place, m.Persons}
	for _, values := range lists {
		for _, value := range values {
			if !c.addText(value) {
				return false
			}
		}
	}
	return true
}

// forEachCoverageToken walks the folded, lightly-stemmed content tokens of
// text without building an intermediate token slice. It stops when visit
// returns false.
func forEachCoverageToken(text string, visit func(string) bool) bool {
	start := -1
	for i, r := range text {
		if !contentSeparator(r) {
			if start < 0 {
				start = i
			}
			continue
		}
		if start >= 0 {
			if token := contentToken(text[start:i]); token != "" && !visit(token) {
				return false
			}
			start = -1
		}
	}
	if start >= 0 {
		if token := contentToken(text[start:]); token != "" && !visit(token) {
			return false
		}
	}
	return true
}

// lexicalPoolCoverage is the share of aspects that occur in the text or
// metadata of at least one candidate, with the tokenization of the aspects.
func lexicalPoolCoverage(aspects []string, lexical []quivrplugin.Candidate) float64 {
	coverage := newAspectCoverage(aspects)
	for i := range lexical {
		cand := &lexical[i]
		if !coverage.addText(cand.Title) ||
			!coverage.addText(cand.Text) ||
			!coverage.addText(cand.PassageText) ||
			!coverage.addText(cand.LeadPassage) ||
			!coverage.addMetadata(cand.CommonMetadata) {
			break
		}
	}
	covered := 0
	for _, aspect := range aspects {
		if _, ok := coverage.covered[aspect]; ok {
			covered++
		}
	}
	return float64(covered) / float64(len(aspects))
}

// candidateLexicalCoverageScale returns a per-candidate dampening factor in
// [0, 1] for multi-aspect photo queries. When a candidate has observable
// lexical evidence (caption, title, lead, or common metadata) and matches only
// a fraction of the query's content aspects (for example, matching only "rouge"
// in "Baton Rouge" for the query "moto rouge"), its lexical weight is scaled by
// coverage^2 so single-term false friends cannot outrank visual matches while
// full-query caption/proper-noun matches stay at 1.0. Candidates without any
// hydrated lexical evidence return 1.0 so unhydrated fixtures are not penalized.
func candidateLexicalCoverageScale(aspects []string, b *recordBundle) float64 {
	if len(aspects) < 2 || b == nil {
		return 1
	}
	coverage := newAspectCoverage(aspects)
	open := coverage.addText(b.Title)
	if open {
		open = coverage.addText(b.LeadPassage)
	}
	if open {
		open = coverage.addText(b.BestSeg.Title)
	}
	if open {
		open = coverage.addText(b.BestSeg.Text)
	}
	if open {
		open = coverage.addText(b.BestSeg.PassageText)
	}
	if open {
		open = coverage.addText(b.BestSeg.LeadPassage)
	}
	if open && b.LexSeg != nil {
		open = coverage.addText(b.LexSeg.Title)
		if open {
			open = coverage.addText(b.LexSeg.Text)
		}
		if open {
			open = coverage.addText(b.LexSeg.PassageText)
		}
		if open {
			open = coverage.addText(b.LexSeg.LeadPassage)
		}
	}
	if open && b.LeadSeg != nil {
		open = coverage.addText(b.LeadSeg.Title)
		if open {
			open = coverage.addText(b.LeadSeg.Text)
		}
		if open {
			open = coverage.addText(b.LeadSeg.PassageText)
		}
		if open {
			open = coverage.addText(b.LeadSeg.LeadPassage)
		}
	}
	if open {
		coverage.addMetadata(b.CommonMetadata)
	}
	if !coverage.sawToken {
		return 1
	}
	covered := 0
	for _, aspect := range aspects {
		if _, ok := coverage.covered[aspect]; ok {
			covered++
		}
	}
	if covered >= len(aspects) {
		return 1
	}
	cov := float64(covered) / float64(len(aspects))
	return cov * cov
}
