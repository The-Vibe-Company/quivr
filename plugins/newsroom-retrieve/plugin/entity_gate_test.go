package plugin

import (
	"fmt"
	"math"
	"math/rand"
	"slices"
	"sort"
	"strings"
	"testing"
	"unicode"
)

// The legacy* functions below freeze the pre-optimization multi entity gate
// (full per-document token index, quadratic proximity check) as the parity
// oracle and the "before" side of the paired benchmarks.

func legacyContentTokenForms(text string) []tokenForm {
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

type legacyGateDoc struct {
	byFolded, byStem map[string][]int
}

func legacyNewGateDoc(text string) legacyGateDoc {
	d := legacyGateDoc{byFolded: map[string][]int{}, byStem: map[string][]int{}}
	for i, t := range legacyContentTokenForms(text) {
		d.byFolded[t.folded] = append(d.byFolded[t.folded], i)
		d.byStem[t.stem] = append(d.byStem[t.stem], i)
	}
	return d
}

func (d legacyGateDoc) empty() bool { return len(d.byFolded) == 0 }

func (d legacyGateDoc) positions(t gateTerm) []int {
	if t.entity {
		return d.byFolded[t.folded]
	}
	if p := d.byStem[t.stem]; len(p) > 0 {
		return p
	}
	return d.byFolded[t.folded]
}

func legacyNear(a, b []int, window int) bool {
	for _, x := range a {
		for _, y := range b {
			d := x - y
			if d < 0 {
				d = -d
			}
			if x != y && d <= window {
				return true
			}
		}
	}
	return false
}

func legacyMultiEntityGatePenalties(query string, head []*recordBundle, strength, proximity float64) []float64 {
	if strength <= 0 || len(head) < 2 {
		return nil
	}
	terms := queryGateTerms(query)
	if len(terms) < 2 {
		return nil
	}
	docs := make([]legacyGateDoc, len(head))
	for i, b := range head {
		docs[i] = legacyNewGateDoc(bundleEvidenceText(b))
	}
	has := func(d legacyGateDoc, t gateTerm) bool { return len(d.positions(t)) > 0 }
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
			if legacyNear(d.positions(p.a), d.positions(p.b), proximityWindow) {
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

func bitIdentical(a, b []float64) bool {
	if (a == nil) != (b == nil) || len(a) != len(b) {
		return false
	}
	for i := range a {
		if math.Float64bits(a[i]) != math.Float64bits(b[i]) {
			return false
		}
	}
	return true
}

func TestContentTokenFormsMatchesLegacy(t *testing.T) {
	for _, text := range []string{
		"",
		"   ",
		"a b c 1 2 é",
		"Marie Dupont remporte l'élection municipale.",
		"Banque centrale européenne: taux 2024, œuvre Œdipe straße ﬁnance",
		"invalid \xff\xfe bytes\xc3 mixed—dash…ellipsis 日本語 テキスト",
		"trailing-token",
	} {
		got, want := contentTokenForms(text), legacyContentTokenForms(text)
		if len(got) == 0 && len(want) == 0 {
			continue
		}
		if !slices.Equal(got, want) {
			t.Fatalf("contentTokenForms(%q) = %v, want %v", text, got, want)
		}
	}
}

func TestNearMatchesQuadraticScan(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	sortedSample := func(n, span int) []int {
		seen := map[int]bool{}
		var out []int
		for len(out) < n {
			v := rng.Intn(span)
			if !seen[v] {
				seen[v] = true
				out = append(out, v)
			}
		}
		sort.Ints(out)
		return out
	}
	for iter := 0; iter < 20000; iter++ {
		span := 1 + rng.Intn(60)
		a := sortedSample(rng.Intn(min(span, 8)+1), span)
		b := sortedSample(rng.Intn(min(span, 8)+1), span)
		if rng.Intn(5) == 0 {
			b = a // same-stem terms share one position list
		}
		window := rng.Intn(6) - 1
		if got, want := near(a, b, window), legacyNear(a, b, window); got != want {
			t.Fatalf("near(%v, %v, %d) = %v, want %v", a, b, window, got, want)
		}
	}
}

var gateCorpusWords = []string{
	"Obama", "Merkel", "Macron", "Marie", "mars", "élection", "elections", "municipale",
	"banque", "banques", "centrale", "centrales", "européenne", "europeenne", "taux", "summit",
	"président", "president", "le", "la", "de", "the", "and", "a", "x", "2024", "7",
	"Commission", "rapport", "croissance", "l'Élysée", "d'Obama", "œuvre", "nationaux",
}

func randomGateText(rng *rand.Rand, n int) string {
	var b strings.Builder
	seps := []string{" ", " ", " ", ", ", ". ", " — ", "\n", "'"}
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteString(seps[rng.Intn(len(seps))])
		}
		b.WriteString(gateCorpusWords[rng.Intn(len(gateCorpusWords))])
	}
	return b.String()
}

func TestMultiEntityGateMatchesLegacyBitIdentical(t *testing.T) {
	rng := rand.New(rand.NewSource(34202))
	queries := []string{
		"Obama Merkel summit",
		"banque centrale européenne taux",
		"Marie élection",
		"président Macron élection municipale",
		"banques centrales européennes",
		"Commission rapport croissance 2024",
		"d'Obama l'Élysée",
	}
	for iter := 0; iter < 3000; iter++ {
		q := queries[rng.Intn(len(queries))]
		if rng.Intn(3) == 0 {
			q = randomGateText(rng, 2+rng.Intn(4))
		}
		head := make([]*recordBundle, 2+rng.Intn(8))
		for i := range head {
			n := rng.Intn(40)
			if rng.Intn(6) == 0 {
				n = 0
			}
			head[i] = textDoc(fmt.Sprint(i), randomGateText(rng, n))
		}
		for _, prox := range []float64{0, 0.5, 1} {
			got := multiEntityGatePenalties(q, head, 1, prox)
			want := legacyMultiEntityGatePenalties(q, head, 1, prox)
			if !bitIdentical(got, want) {
				t.Fatalf("query %q proximity %v: penalties %v, want %v", q, prox, got, want)
			}
		}
	}
}

func TestGateDocEmptyTracksNonQueryContent(t *testing.T) {
	wanted := newGateTermSet(queryGateTerms("Obama Merkel"))
	if d := newGateDoc("The summit opened.", wanted); d.empty() {
		t.Fatal("a document with content tokens but no query term must not be empty")
	}
	if d := newGateDoc("the and a , .", wanted); !d.empty() {
		t.Fatal("a stopword-only document must be empty")
	}
}

func benchGateHead(docs, words int) []*recordBundle {
	rng := rand.New(rand.NewSource(1))
	head := make([]*recordBundle, docs)
	for i := range head {
		head[i] = textDoc(fmt.Sprint(i), randomGateText(rng, words))
	}
	return head
}

func BenchmarkMultiEntityGate(b *testing.B) {
	const query = "banque centrale européenne taux Obama"
	for _, size := range []struct{ docs, words int }{{20, 60}, {50, 400}} {
		head := benchGateHead(size.docs, size.words)
		name := fmt.Sprintf("docs=%d/words=%d", size.docs, size.words)
		b.Run(name+"/legacy", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				legacyMultiEntityGatePenalties(query, head, 1, 0.5)
			}
		})
		b.Run(name+"/optimized", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				multiEntityGatePenalties(query, head, 1, 0.5)
			}
		})
	}
}

func BenchmarkNear(b *testing.B) {
	a := make([]int, 0, 400)
	c := make([]int, 0, 400)
	for i := 0; i < 2000; i += 5 {
		a = append(a, i)
		c = append(c, i+100000) // never near: worst case for the quadratic scan
	}
	b.Run("legacy", func(b *testing.B) {
		for b.Loop() {
			legacyNear(a, c, proximityWindow)
		}
	})
	b.Run("optimized", func(b *testing.B) {
		for b.Loop() {
			near(a, c, proximityWindow)
		}
	})
}
