package weaviate

import (
	"math"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/The-Vibe-Company/quivr/internal/keywords"
)

const (
	// Minimum lexical information density for a substantive passage. Shorter
	// boilerplate fragments (headers, footers, page markers) rank below
	// substantive passages when both match (or neither matches) the query.
	minSubstantiveTerms = 8
	minSubstantiveRunes = 40

	// Within-item passage BM25 parameters. Flooring substantive passage length
	// keeps short notices from exploiting BM25 length normalization against
	// richer paragraphs.
	passageBM25K1       = 1.2
	passageBM25B        = 0.4
	passageBM25MinTerms = 24.0
)

// passageTerms compiles the distinct query terms once per analyzer. Passage
// selection scores each passage with minimum information density and within-item
// BM25 tie-breaking, taking the best score under any single analyzer.
type passageTerms struct {
	analyzer keywords.Analyzer
	terms    map[string]int
}

func itemPassageTerms(query string, analyzers []keywords.Analyzer) []passageTerms {
	compile := func(list []keywords.Analyzer) []passageTerms {
		var out []passageTerms
		for _, a := range list {
			terms := map[string]int{}
			for word := range strings.FieldsSeq(a.Analyze(query)) {
				terms[word] = 0
			}
			if len(terms) == 0 {
				continue
			}
			// Accumulate in lexical order so floating-point ties stay stable.
			if len(terms) > 1 {
				words := make([]string, 0, len(terms))
				for w := range terms {
					words = append(words, w)
				}
				slices.Sort(words)
				for i, w := range words {
					terms[w] = i
				}
			}
			out = append(out, passageTerms{analyzer: a, terms: terms})
		}
		return out
	}
	if len(analyzers) == 0 {
		return compile([]keywords.Analyzer{keywords.Folded})
	}
	if out := compile(analyzers); len(out) > 0 {
		return out
	}
	// If configured analyzers drop every query token (for example, a query of
	// stopwords under a stemming analyzer), fall back to language-neutral folding
	// so passage selection still scores matches and information density.
	return compile([]keywords.Analyzer{keywords.Folded})
}

type passageScore struct {
	hasMatch    bool
	substantive bool
	coverage    int
	bm25        float64
	uniqueTerms int
	uniqueRunes int
}

func (s *passageScore) countUnique(word string, seen map[string]struct{}) {
	if _, ok := seen[word]; !ok {
		seen[word] = struct{}{}
		s.uniqueTerms++
		s.uniqueRunes += utf8.RuneCountInString(word)
	}
}

func (s *passageScore) finishDensity() {
	s.substantive = s.uniqueTerms >= minSubstantiveTerms && s.uniqueRunes >= minSubstantiveRunes
}

func betterPassage(a, b passageScore, segA, segB string) bool {
	if a.hasMatch != b.hasMatch {
		return a.hasMatch
	}
	if a.substantive != b.substantive {
		return a.substantive
	}
	if a.hasMatch {
		if a.coverage != b.coverage {
			return a.coverage > b.coverage
		}
		if a.bm25 != b.bm25 {
			return a.bm25 > b.bm25
		}
	} else {
		if a.uniqueTerms != b.uniqueTerms {
			return a.uniqueTerms > b.uniqueTerms
		}
		if a.uniqueRunes != b.uniqueRunes {
			return a.uniqueRunes > b.uniqueRunes
		}
	}
	return segA < segB
}

// Each query term has a posting list with one frequency per matching
// passage. The lists are in query-term order and are reused across items.
type passageFrequency struct {
	row   int
	count int
}

type passageStats struct {
	best     passageScore
	length   float64
	coverage int
	bm25     float64
}

// A scorer belongs to one selection. Its buffers hold statistics and row
// positions, never references to the candidate rows.
type passageScorer struct {
	query     []passageTerms
	folded    int
	seen      map[string]struct{}
	largeSeen map[string]struct{}
	stats     []passageStats
	postings  [][]passageFrequency
}

func newPassageScorer(query []passageTerms) passageScorer {
	folded := slices.IndexFunc(query, func(q passageTerms) bool { return q.analyzer.Name == keywords.Folded.Name })
	return passageScorer{query: query, folded: folded, seen: make(map[string]struct{})}
}

func (s *passageScorer) pick(group []*itemRow) itemRow {
	if len(group) == 1 {
		return *group[0]
	}
	if cap(s.stats) < len(group) {
		s.stats = make([]passageStats, len(group))
	} else {
		s.stats = s.stats[:len(group)]
		clear(s.stats)
	}
	// Density is always measured with the folded analyzer, even when
	// matches use only a stemmed field.
	density := passageTerms{analyzer: keywords.Folded}
	if s.folded >= 0 {
		density = s.query[s.folded]
	}
	s.analyze(group, density, true)
	for i, q := range s.query {
		if i != s.folded {
			s.analyze(group, q, false)
		}
	}
	winner := 0
	for i := 1; i < len(group); i++ {
		if betterPassage(s.stats[i].best, s.stats[winner].best, group[i].SegmentID, group[winner].SegmentID) {
			winner = i
		}
	}
	return *group[winner]
}

func (s *passageScorer) match(term, row int) {
	counts := s.postings[term]
	if n := len(counts); n > 0 && counts[n-1].row == row {
		counts[n-1].count++
		return
	}
	s.postings[term] = append(counts, passageFrequency{row: row, count: 1})
}

// Clearing a very large map for every short passage costs more than
// scoring it. Keep long passages on their own scratch map.
func (s *passageScorer) resetVocabulary(text string) map[string]struct{} {
	const longPassageBytes = 4 << 10
	if len(text) > longPassageBytes {
		if s.largeSeen == nil {
			s.largeSeen = make(map[string]struct{})
		}
		clear(s.largeSeen)
		return s.largeSeen
	}
	clear(s.seen)
	return s.seen
}

func (s *passageScorer) analyze(group []*itemRow, q passageTerms, measureDensity bool) {
	if cap(s.postings) < len(q.terms) {
		s.postings = make([][]passageFrequency, len(q.terms))
	} else {
		s.postings = s.postings[:len(q.terms)]
		for i, counts := range s.postings {
			s.postings[i] = counts[:0]
		}
	}
	total, substantive := 0.0, 0.0
	n := 0
	for i, row := range group {
		p := &s.stats[i]
		p.coverage, p.bm25 = 0, 0
		var seen map[string]struct{}
		if measureDensity {
			seen = s.resetVocabulary(row.Text)
		}
		words := 0
		for word := range strings.FieldsSeq(q.analyzer.Analyze(row.Text)) {
			words++
			if measureDensity {
				p.best.countUnique(word, seen)
			}
			if id, ok := q.terms[word]; ok {
				s.match(id, i)
			}
		}
		if measureDensity {
			p.best.finishDensity()
		}
		p.length = float64(words)
		if p.best.substantive {
			p.length = max(p.length, passageBM25MinTerms)
			substantive += p.length
			n++
		}
		total += p.length
	}
	if len(s.postings) == 0 {
		return
	}
	average := max(total/float64(len(group)), 1)
	if n > 0 {
		average = max(substantive/float64(n), passageBM25MinTerms)
	}
	s.score(average)
}

// A passage keeps the best score under one analyzer. Never add scores
// across analyzers, which can tokenize the same query differently.
func (s *passageScorer) score(average float64) {
	for _, counts := range s.postings {
		if len(counts) == 0 {
			continue
		}
		docs := float64(len(counts))
		idf := math.Log(1 + (float64(len(s.stats))-docs+0.5)/(docs+0.5))
		for _, hit := range counts {
			p := &s.stats[hit.row]
			norm := 1 - passageBM25B + passageBM25B*(p.length/average)
			freq := float64(hit.count)
			tfNorm := (freq * (passageBM25K1 + 1)) / (freq + passageBM25K1*norm)
			p.bm25 += idf * tfNorm
			p.coverage++
		}
	}
	for i := range s.stats {
		p := &s.stats[i]
		if p.coverage > p.best.coverage || p.coverage == p.best.coverage && p.bm25 > p.best.bm25 {
			p.best.hasMatch = true
			p.best.coverage = p.coverage
			p.best.bm25 = p.bm25
		}
	}
}
