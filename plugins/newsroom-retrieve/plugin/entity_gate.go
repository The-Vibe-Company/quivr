package plugin

import (
	"sort"
	"strings"
	"unicode"
)

// entityAspects returns the query aspects that come from capitalized query
// words (named entities such as "Obama" in "Obama president"), after the same
// folding, elision stripping and stopword filtering as queryAspects.
func entityAspects(query string) map[string]bool {
	out := map[string]bool{}
	for _, word := range strings.FieldsFunc(query, func(r rune) bool {
		return unicode.IsSpace(r) || (unicode.IsPunct(r) && r != '\'' && r != '’' && r != '-')
	}) {
		// Look past a French elision (l'Élysée, d'Obama) for the capital.
		w := word
		if i := strings.IndexAny(w, "'’"); i >= 0 && i <= 3 {
			w = w[i+len(string([]rune(w[i:])[0])):]
		}
		r := []rune(w)
		if len(r) == 0 || !unicode.IsUpper(r[0]) {
			continue
		}
		for _, a := range queryAspects(word) {
			out[a] = true
		}
	}
	return out
}

// entityGatePenalties implements the opt-in entity-binding gate: for a
// multi-aspect query it picks the rarest aspect over the reranked head
// (highest pool IDF among aspects present in some but not all documents),
// preferring capitalized entity aspects when the query has any, and returns a
// penalty of strength for every document with text evidence that lacks it. A
// generic-word-only match ("president") therefore cannot outrank the true
// entity match ("Obama"). Documents without text or metadata evidence are
// never penalized. Returns nil when the gate does not apply.
func entityGatePenalties(query string, head []*recordBundle, strength float64) []float64 {
	if strength <= 0 || len(head) < 2 {
		return nil
	}
	aspects := queryAspects(query)
	if len(aspects) < 2 {
		return nil
	}
	docSets := make([]map[string]bool, len(head))
	for i, b := range head {
		docSets[i] = bundleTokenSet(b)
	}
	idfs := computePoolIDF(aspects, docSets)
	entities := entityAspects(query)
	pick := func(entityOnly bool) int {
		best := -1
		for i, a := range aspects {
			if entityOnly && !entities[a] {
				continue
			}
			df := 0
			for _, set := range docSets {
				if set[a] {
					df++
				}
			}
			if df == 0 || df == len(docSets) {
				continue
			}
			if best < 0 || idfs[i] > idfs[best] {
				best = i
			}
		}
		return best
	}
	rarest := pick(true)
	if rarest < 0 {
		if len(entities) > 0 {
			// Entities exist but none discriminates within the head.
			return nil
		}
		rarest = pick(false)
	}
	if rarest < 0 {
		return nil
	}
	pen := make([]float64, len(head))
	for i, set := range docSets {
		if len(set) > 0 && !set[aspects[rarest]] {
			pen[i] = strength
		}
	}
	return pen
}

// bundleTokenSet returns the content tokens of the document evidence.
func bundleTokenSet(b *recordBundle) map[string]bool {
	return tokenSetOf(bundleEvidenceText(b))
}

func bundleEvidenceText(b *recordBundle) string {
	parts := []string{b.Title, b.LeadPassage}
	if b.HasBestSeg {
		parts = append(parts, b.BestSeg.Title, candidateBodyText(b.BestSeg))
	}
	if b.LeadSeg != nil {
		parts = append(parts, candidateBodyText(*b.LeadSeg))
	}
	return strings.Join(appendEvidenceMetadata(parts, b.CommonMetadata), " ")
}

// entityGate returns the configured entity gate penalties of the reranked
// head (nil when the gate does not apply).
func (c configuration) entityGate(query string, head []*recordBundle) []float64 {
	if c.EntityGateMode == entityGateMulti {
		return multiEntityGatePenalties(query, head, c.EntityGateStrength, c.EntityGateProximity)
	}
	return entityGatePenalties(query, head, c.EntityGateStrength)
}

const (
	// multiEntityMaxAspects is how many of the rarest discriminating query
	// terms the multi entity gate requires.
	multiEntityMaxAspects = 2
	// proximityWindow is the largest distance, in content tokens, at which two
	// adjacent query terms still count as the query's phrase.
	proximityWindow = 3
)

// gateTerm is a query content term of the multi entity gate.
type gateTerm struct {
	folded, stem string
	entity       bool
}

// tokenForm is a content token in text order: its folded surface form and
// its light stem.
type tokenForm struct{ folded, stem string }

// contentTokenForms tokenizes like tokenizeContent but keeps each token's
// folded surface form beside its stem, in text order.
func contentTokenForms(text string) []tokenForm {
	raw := strings.FieldsFunc(text, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	out := make([]tokenForm, 0, len(raw))
	for _, tok := range raw {
		folded := foldWord(tok)
		if folded == "" || stopwords[folded] {
			continue
		}
		if len([]rune(folded)) < 2 && !isAllDigits(folded) {
			continue
		}
		out = append(out, tokenForm{folded: folded, stem: frenchLightStem(folded)})
	}
	return out
}

// gateDoc indexes the content tokens of one document's evidence.
type gateDoc struct {
	byFolded, byStem map[string][]int
}

func newGateDoc(text string) gateDoc {
	d := gateDoc{byFolded: map[string][]int{}, byStem: map[string][]int{}}
	for i, t := range contentTokenForms(text) {
		d.byFolded[t.folded] = append(d.byFolded[t.folded], i)
		d.byStem[t.stem] = append(d.byStem[t.stem], i)
	}
	return d
}

func (d gateDoc) empty() bool { return len(d.byFolded) == 0 }

// positions returns where t occurs. Named entities match on their exact
// folded surface form only, so the French light stemmer never conflates a
// name with an unrelated word (an English name losing its final letters, or
// "Marie" stemming like "mars"); other terms also match on their stem.
func (d gateDoc) positions(t gateTerm) []int {
	if t.entity {
		return d.byFolded[t.folded]
	}
	if p := d.byStem[t.stem]; len(p) > 0 {
		return p
	}
	return d.byFolded[t.folded]
}

func near(a, b []int, window int) bool {
	for _, x := range a {
		for _, y := range b {
			if x != y && abs(x-y) <= window {
				return true
			}
		}
	}
	return false
}

func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

// queryGateTerms returns the distinct content terms of query in order,
// marking the capitalized ones (named entities) like entityAspects.
func queryGateTerms(query string) []gateTerm {
	entities := map[string]bool{}
	for _, word := range strings.FieldsFunc(query, func(r rune) bool {
		return unicode.IsSpace(r) || (unicode.IsPunct(r) && r != '\'' && r != '’' && r != '-')
	}) {
		w := word
		if i := strings.IndexAny(w, "'’"); i >= 0 && i <= 3 {
			w = w[i+len(string([]rune(w[i:])[0])):]
		}
		if r := []rune(w); len(r) > 0 && unicode.IsUpper(r[0]) {
			for _, t := range contentTokenForms(w) {
				entities[t.folded] = true
			}
		}
	}
	seen := map[string]bool{}
	var out []gateTerm
	for _, t := range contentTokenForms(query) {
		if seen[t.folded] {
			continue
		}
		seen[t.folded] = true
		out = append(out, gateTerm{folded: t.folded, stem: t.stem, entity: entities[t.folded]})
	}
	return out
}

// multiEntityGatePenalties is the "multi" entity gate. It requires the (up
// to) two rarest discriminating query terms over the reranked head, named
// entities first (when the query names entities, only entities are
// required), and penalizes a document with text evidence by strength times
// the share of them it lacks. With proximity > 0 it also checks each pair of
// adjacent query terms that some but not all documents hold within
// proximityWindow tokens (the query's phrase, such as "banque centrale"), and
// adds strength * proximity times the share of discriminating pairs a document
// breaks. Documents without text or metadata evidence are never penalized.
// Returns nil when no document is penalized.
func multiEntityGatePenalties(query string, head []*recordBundle, strength, proximity float64) []float64 {
	if strength <= 0 || len(head) < 2 {
		return nil
	}
	terms := queryGateTerms(query)
	if len(terms) < 2 {
		return nil
	}
	docs := make([]gateDoc, len(head))
	for i, b := range head {
		docs[i] = newGateDoc(bundleEvidenceText(b))
	}
	has := func(d gateDoc, t gateTerm) bool { return len(d.positions(t)) > 0 }
	df := make([]int, len(terms))
	hasEntity := false
	for ti, t := range terms {
		hasEntity = hasEntity || t.entity
		for _, d := range docs {
			if has(d, t) {
				df[ti]++
			}
		}
	}
	var picked []int
	for ti, t := range terms {
		if t.entity == hasEntity && df[ti] > 0 && df[ti] < len(docs) {
			picked = append(picked, ti)
		}
	}
	// Rarest first; ties keep query order.
	sort.SliceStable(picked, func(a, b int) bool { return df[picked[a]] < df[picked[b]] })
	if len(picked) > multiEntityMaxAspects {
		picked = picked[:multiEntityMaxAspects]
	}

	type pair struct{ a, b gateTerm }
	var pairs []pair
	if proximity > 0 {
		for i := 0; i+1 < len(terms); i++ {
			pairs = append(pairs, pair{terms[i], terms[i+1]})
		}
	}
	nonEmptyDocs := 0
	for _, d := range docs {
		if !d.empty() {
			nonEmptyDocs++
		}
	}
	pairOK := make([][]bool, len(pairs))
	discriminating := make([]bool, len(pairs))
	discriminatingPairs := 0
	for pi, p := range pairs {
		pairOK[pi] = make([]bool, len(docs))
		ok := 0
		for di, d := range docs {
			if d.empty() {
				continue
			}
			if near(d.positions(p.a), d.positions(p.b), proximityWindow) {
				pairOK[pi][di] = true
				ok++
			}
		}
		if ok > 0 && ok < nonEmptyDocs {
			discriminating[pi] = true
			discriminatingPairs++
		}
	}

	pen := make([]float64, len(head))
	any := false
	for di, d := range docs {
		if d.empty() {
			continue
		}
		if len(picked) > 0 {
			missing := 0
			for _, ti := range picked {
				if !has(d, terms[ti]) {
					missing++
				}
			}
			pen[di] += strength * float64(missing) / float64(len(picked))
		}
		if discriminatingPairs > 0 {
			broken := 0
			for pi := range pairs {
				if discriminating[pi] && !pairOK[pi][di] {
					broken++
				}
			}
			pen[di] += strength * proximity * float64(broken) / float64(discriminatingPairs)
		}
		any = any || pen[di] > 0
	}
	if !any {
		return nil
	}
	return pen
}
