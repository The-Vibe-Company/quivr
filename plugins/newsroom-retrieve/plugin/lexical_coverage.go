package plugin

import (
	"math"
	"strings"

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

// lexicalPoolCoverage is the share of aspects that occur in the text or
// metadata of at least one candidate, with the tokenization of the aspects.
func lexicalPoolCoverage(aspects []string, lexical []quivrplugin.Candidate) float64 {
	pool := make(map[string]bool, 256)
	for _, cand := range lexical {
		for t := range tokenSetOf(lexicalEvidence(cand)) {
			pool[t] = true
		}
	}
	covered := 0
	for _, a := range aspects {
		if pool[a] {
			covered++
		}
	}
	return float64(covered) / float64(len(aspects))
}

// lexicalEvidence is the text a BM25 hit can have matched on: title, body,
// lead and the CommonMetadata fields the source text carries.
func lexicalEvidence(c quivrplugin.Candidate) string {
	parts := []string{c.Title, c.Text, c.PassageText, c.LeadPassage}
	return strings.Join(appendEvidenceMetadata(parts, c.CommonMetadata), " ")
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
	parts := []string{b.Title, b.LeadPassage, b.BestSeg.Title, b.BestSeg.Text, b.BestSeg.PassageText, b.BestSeg.LeadPassage}
	if b.LexSeg != nil {
		parts = append(parts, b.LexSeg.Title, b.LexSeg.Text, b.LexSeg.PassageText, b.LexSeg.LeadPassage)
	}
	if b.LeadSeg != nil {
		parts = append(parts, b.LeadSeg.Title, b.LeadSeg.Text, b.LeadSeg.PassageText, b.LeadSeg.LeadPassage)
	}
	evidence := strings.Join(appendEvidenceMetadata(parts, b.CommonMetadata), " ")
	tokens := tokenSetOf(evidence)
	if len(tokens) == 0 {
		return 1
	}
	covered := 0
	for _, a := range aspects {
		if tokens[a] {
			covered++
		}
	}
	if covered >= len(aspects) {
		return 1
	}
	cov := float64(covered) / float64(len(aspects))
	return cov * cov
}
