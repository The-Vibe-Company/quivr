package signals

import (
	"cmp"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// Reference implementations of the pre-optimization score, bestMatch,
// summarizeEvent, Evaluate, arabicStem, and arabicKey algorithms for
// bit-exact parity verification and paired benchmarks.

func refCrossLanguage(a, b string) bool {
	a, b = primaryLanguage(a), primaryLanguage(b)
	return a != "" && b != "" && a != b
}

func refScore(rec *Record, sorted []*Neighbor, cfg *Config) []candidate {
	cands := make([]candidate, len(sorted))
	recNorm := vecNorm(rec.Vector)
	for i, n := range sorted {
		c := cosine(rec.Vector, recNorm, n.Vector)
		cands[i] = candidate{n: n, cos: c, score: c}
	}
	if !cfg.AnchorEnabled || len(cands) == 0 {
		return cands
	}
	recAnchors := anchors(rec.Title, rec.LeadText)
	if len(recAnchors.base) == 0 && len(recAnchors.arabic) == 0 {
		return cands
	}
	order := make([]int, len(cands))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int { return cmp.Compare(cands[b].cos, cands[a].cos) })
	for _, i := range order[:min(cfg.AnchorTopK, len(order))] {
		overlap, ok := anchorOverlap(recAnchors, anchors(cands[i].n.Title, cands[i].n.LeadText))
		if !ok {
			continue
		}
		cands[i].score += cfg.AnchorWeight * (overlap - cfg.AnchorCenter)
	}
	return cands
}

func refBestMatch(rec *Record, cands []candidate, cfg *Config) int {
	best := -1
	for i := range cands {
		theta := cfg.ThetaSameLang
		if refCrossLanguage(rec.Language, cands[i].n.Language) {
			theta = cfg.ThetaCrossLang
		}
		if cands[i].score >= theta && (best < 0 || cands[i].score > cands[best].score) {
			best = i
		}
	}
	return best
}

func refSummarizeEvent(res *Result, rec *Record, sorted []*Neighbor, cfg *Config) {
	members := make([]member, 0, len(sorted)+1)
	members = append(members, member{rec.ID, rec.PublishedAt, normEmitter(rec.Emitter)})
	for _, n := range sorted {
		if n.event() == res.EventID {
			members = append(members, member{n.ID, n.PublishedAt, normEmitter(n.Emitter)})
		}
	}
	slices.SortFunc(members, func(a, b member) int {
		return cmp.Or(a.at.Compare(b.at), strings.Compare(a.id, b.id))
	})
	res.EarliestRecordID = members[0].id

	all := make(map[string]struct{}, len(members))
	inWindow := make(map[string]int, len(members))
	span := time.Duration(cfg.BurstWindowMinutes) * time.Minute
	left, widest := 0, 0
	for _, m := range members {
		if m.emitter != "" {
			all[m.emitter] = struct{}{}
			inWindow[m.emitter]++
		}
		for ; m.at.Sub(members[left].at) > span; left++ {
			if e := members[left].emitter; e != "" {
				if inWindow[e]--; inWindow[e] == 0 {
					delete(inWindow, e)
				}
			}
		}
		widest = max(widest, len(inWindow))
	}
	res.IndependentEmitters = len(all)
	res.DistinctEmittersWindow = widest
	res.Burst = widest >= cfg.BurstMinEmitters
}

func refEvaluate(rec Record, neighbors []Neighbor, cfg Config) (Result, error) {
	if err := cfg.Validate(); err != nil {
		return Result{}, err
	}
	if _, err := rec.validate(); err != nil {
		return Result{}, err
	}
	noise, noiseScore, err := classifyNoise(&rec, cfg.Noise)
	if err != nil {
		return Result{}, err
	}

	sorted := windowed(&rec, neighbors, time.Duration(cfg.WindowHours)*time.Hour)
	cands := refScore(&rec, sorted, &cfg)
	best := refBestMatch(&rec, cands, &cfg)

	res := Result{Relation: RelationBreakingNew, EventID: rec.ID, Noise: noise, NoiseScore: noiseScore}
	if best >= 0 {
		m := &cands[best]
		res.EventID = m.n.event()
		res.MatchID = m.n.ID
		res.Cosine = m.cos
		res.Score = m.score
		res.CrossLanguage = refCrossLanguage(rec.Language, m.n.Language)
		res.SameEmitter = normEmitter(rec.Emitter) == normEmitter(m.n.Emitter)
		res.Containment = containment(
			relayShingles(rec.Title, rec.LeadText, cfg.StripQuotesForRelay),
			relayShingles(m.n.Title, m.n.LeadText, cfg.StripQuotesForRelay))
		res.Ratio = relayRatio(res.Containment, m.cos, cfg.RelayCosineWeight)
		res.Relation = classifyRelation(&res, &rec, m.n, &cfg)
	}
	refSummarizeEvent(&res, &rec, sorted, &cfg)
	return res, nil
}

func refArabicStem(w string) string {
	for {
		if _, keep := arabicRadicalStems[w]; keep {
			return w
		}
		switch {
		case strings.HasPrefix(w, "ال") && utf8.RuneCountInString(w) >= minArabicStem+2:
			w = w[len("ال"):]
		case utf8.RuneCountInString(w) >= minArabicStem+1 && strings.ContainsRune("وفبلك", refFirstRune(w)):
			_, size := utf8.DecodeRuneInString(w)
			w = w[size:]
		default:
			return w
		}
	}
}

func refFirstRune(s string) rune {
	r, _ := utf8.DecodeRuneInString(s)
	return r
}

func refArabicKey(tok string) string {
	stem := refArabicStem(normalizeArabic(tok))
	if utf8.RuneCountInString(stem) < 3 {
		return ""
	}
	if _, stop := arabicStopwords[stem]; stop {
		return ""
	}
	return stem
}

func assertBitExactResult(t *testing.T, label string, got, want Result) {
	t.Helper()
	if got != want ||
		math.Float64bits(got.Cosine) != math.Float64bits(want.Cosine) ||
		math.Float64bits(got.Score) != math.Float64bits(want.Score) ||
		math.Float64bits(got.Containment) != math.Float64bits(want.Containment) ||
		math.Float64bits(got.Ratio) != math.Float64bits(want.Ratio) ||
		math.Float64bits(got.SentenceCoverage) != math.Float64bits(want.SentenceCoverage) ||
		math.Float64bits(got.NoiseScore) != math.Float64bits(want.NoiseScore) {
		t.Fatalf("%s mismatch:\n got %+v\nwant %+v", label, got, want)
	}
}

func assertBitExactCandidates(t *testing.T, label string, got, want []candidate) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s len = %d, want %d", label, len(got), len(want))
	}
	for i := range got {
		if got[i].n != want[i].n ||
			math.Float64bits(got[i].cos) != math.Float64bits(want[i].cos) ||
			math.Float64bits(got[i].score) != math.Float64bits(want[i].score) {
			t.Fatalf("%s[%d] mismatch:\n got (id=%s cos=%x score=%x)\nwant (id=%s cos=%x score=%x)",
				label, i,
				got[i].n.ID, math.Float64bits(got[i].cos), math.Float64bits(got[i].score),
				want[i].n.ID, math.Float64bits(want[i].cos), math.Float64bits(want[i].score))
		}
	}
}

func TestScoreTopKParity(t *testing.T) {
	rec := doc{
		id: "rec", emitter: "Daily Ledger", lang: "en",
		title: floodTitle, lead: floodLead, at: t0.Add(time.Hour), vec: ref(),
	}.record()

	t.Run("exact tie boundary across AnchorTopK values", func(t *testing.T) {
		// Build 24 neighbors with tied cosines at 0.80 and 0.90 and distinct
		// anchor overlaps so selecting the wrong tied neighbor changes scores.
		var nbs []Neighbor
		for i := range 24 {
			cos := 0.80
			if i%3 == 0 {
				cos = 0.90
			} else if i%5 == 0 {
				cos = 0.85
			}
			title, lead := fireTitle, fireLead
			if i%2 == 0 {
				title, lead = floodAltT, floodAltL
			}
			// Share timestamps in pairs so ID tie-breaking is exercised too.
			at := t0.Add(time.Duration(i/2) * time.Minute)
			nbs = append(nbs, doc{
				id: fmt.Sprintf("nb-%02d", i), emitter: fmt.Sprintf("Em %d", i),
				lang: "en", title: title, lead: lead, at: at, vec: vec(0, cos),
			}.in(""))
		}
		sorted := windowed(&rec, nbs, 72*time.Hour)
		for _, k := range []int{1, 2, 3, 4, 7, 8, 15, 16, 17, 23, 24, 32} {
			cfg := DefaultConfig()
			cfg.AnchorTopK = k
			got := score(&rec, sorted, &cfg)
			want := refScore(&rec, sorted, &cfg)
			assertBitExactCandidates(t, fmt.Sprintf("k=%d", k), got, want)
		}
	})

	t.Run("all equal cosines preserve earliest (PublishedAt, ID) order", func(t *testing.T) {
		nbs := make([]Neighbor, 30)
		for i := range nbs {
			nbs[i] = doc{
				id: fmt.Sprintf("tie-%02d", i), emitter: "Agency A", lang: "en",
				title: floodAltT, lead: floodAltL, at: t0, vec: vec(0, 0.83),
			}.in("")
		}
		sorted := windowed(&rec, nbs, 72*time.Hour)
		for _, k := range []int{1, 2, 5, 16, 20, 30} {
			cfg := DefaultConfig()
			cfg.AnchorTopK = k
			got := score(&rec, sorted, &cfg)
			want := refScore(&rec, sorted, &cfg)
			assertBitExactCandidates(t, fmt.Sprintf("all-ties k=%d", k), got, want)
			// First k should be adjusted, remaining should remain at raw cosine.
			for i := range got {
				adjusted := got[i].score != got[i].cos
				if adjusted != (i < k) {
					t.Fatalf("k=%d idx=%d: adjusted=%v, want %v", k, i, adjusted, i < k)
				}
			}
		}
	})

	t.Run("NaN neighbor vectors match reference top-K tie-breaking", func(t *testing.T) {
		nanVec := []float32{float32(math.NaN()), 0, 0, 0, 0, 0, 0, 0}
		nbs := []Neighbor{
			doc{id: "n0", emitter: "A", lang: "en", title: floodAltT, lead: floodAltL, at: t0, vec: nanVec}.in(""),
			doc{id: "n1", emitter: "A", lang: "en", title: floodAltT, lead: floodAltL, at: t0.Add(time.Minute), vec: nanVec}.in(""),
			doc{id: "n2", emitter: "A", lang: "en", title: floodAltT, lead: floodAltL, at: t0.Add(2 * time.Minute), vec: vec(0, 0.70)}.in(""),
			doc{id: "n3", emitter: "A", lang: "en", title: floodAltT, lead: floodAltL, at: t0.Add(3 * time.Minute), vec: nanVec}.in(""),
			doc{id: "n4", emitter: "A", lang: "en", title: floodAltT, lead: floodAltL, at: t0.Add(4 * time.Minute), vec: vec(0, 0.90)}.in(""),
		}
		sorted := windowed(&rec, nbs, 72*time.Hour)
		for _, k := range []int{1, 2, 3, 4, 5} {
			cfg := DefaultConfig()
			cfg.AnchorTopK = k
			got := score(&rec, sorted, &cfg)
			want := refScore(&rec, sorted, &cfg)
			assertBitExactCandidates(t, fmt.Sprintf("nan k=%d", k), got, want)
		}
	})

	t.Run("disabled anchors and empty record anchors", func(t *testing.T) {
		nbs := []Neighbor{
			doc{id: "n0", emitter: "A", lang: "en", title: floodAltT, lead: floodAltL, at: t0, vec: vec(0, 0.90)}.in(""),
			doc{id: "n1", emitter: "A", lang: "en", title: fireTitle, lead: fireLead, at: t0.Add(time.Minute), vec: vec(0, 0.85)}.in(""),
		}
		sorted := windowed(&rec, nbs, 72*time.Hour)
		cfg := DefaultConfig()
		cfg.AnchorEnabled = false
		assertBitExactCandidates(t, "disabled", score(&rec, sorted, &cfg), refScore(&rec, sorted, &cfg))

		noAnchors := rec
		noAnchors.Title, noAnchors.LeadText = "lowercase words only", "still no names or digits here"
		cfg = DefaultConfig()
		assertBitExactCandidates(t, "empty-rec-anchors", score(&noAnchors, sorted, &cfg), refScore(&noAnchors, sorted, &cfg))
		assertBitExactCandidates(t, "empty-cands", score(&rec, nil, &cfg), refScore(&rec, nil, &cfg))
	})

	t.Run("randomized quantized cosines with frequent ties", func(t *testing.T) {
		rng := rand.New(rand.NewPCG(101, 202))
		cosPool := []float64{0.2, 0.5, 0.75, 0.80, 0.85, 0.90, 0.95}
		titles := []string{floodAltT, fireTitle, wireTitle, "lowercase only"}
		leads := []string{floodAltL, fireLead, wireLead, "plain text without anchors"}

		for trial := range 200 {
			n := rng.IntN(48)
			k := 1 + rng.IntN(24)
			nbs := make([]Neighbor, n)
			for i := range nbs {
				ti := rng.IntN(len(titles))
				nbs[i] = doc{
					id: fmt.Sprintf("r-%03d", i), emitter: fmt.Sprintf("Em-%d", i%7),
					lang: "en", title: titles[ti], lead: leads[ti],
					at: t0.Add(time.Duration(rng.IntN(10)) * time.Minute), vec: vec(0, cosPool[rng.IntN(len(cosPool))]),
				}.in("")
			}
			sorted := windowed(&rec, nbs, 72*time.Hour)
			cfg := DefaultConfig()
			cfg.AnchorTopK = k
			got := score(&rec, sorted, &cfg)
			want := refScore(&rec, sorted, &cfg)
			assertBitExactCandidates(t, fmt.Sprintf("trial=%d n=%d k=%d", trial, n, k), got, want)
		}
	})
}

func TestBestMatchCrossLanguageParity(t *testing.T) {
	langs := []string{"", "   ", "en", "EN", "en-US", "en_GB", "  FR-fr ", "fr", "es-MX", "ar", "ar-EG", "de_DE"}
	scores := []float64{-0.5, 0, 0.74, 0.75, 0.79, 0.80, 0.84, 0.85, 0.86, 0.95, math.NaN()}
	configs := []struct {
		name        string
		same, cross float64
	}{
		{"default", 0.85, 0.75},
		{"equal thresholds", 0.80, 0.80},
		{"inverted thresholds", 0.75, 0.85},
	}

	rng := rand.New(rand.NewPCG(303, 404))
	for _, cc := range configs {
		cfg := DefaultConfig()
		cfg.ThetaSameLang, cfg.ThetaCrossLang = cc.same, cc.cross

		for _, recLang := range langs {
			rec := doc{id: "rec", emitter: "Em", lang: recLang, at: t0}.record()
			for trial := range 30 {
				n := rng.IntN(40)
				cands := make([]candidate, n)
				for i := range n {
					s := scores[rng.IntN(len(scores))]
					nb := Neighbor{Record: Record{
						ID:       fmt.Sprintf("n%02d", i),
						Language: langs[rng.IntN(len(langs))],
					}}
					cands[i] = candidate{n: &nb, cos: s, score: s}
				}
				got := bestMatch(primaryLanguage(rec.Language), cands, &cfg)
				want := refBestMatch(&rec, cands, &cfg)
				if got != want {
					t.Fatalf("%s recLang=%q trial=%d: bestMatch=%d, want %d", cc.name, recLang, trial, got, want)
				}
				if got >= 0 {
					gotCross := crossLanguagePrimary(primaryLanguage(rec.Language), cands[got].n.Language)
					wantCross := refCrossLanguage(rec.Language, cands[got].n.Language)
					if gotCross != wantCross {
						t.Fatalf("%s recLang=%q nbLang=%q: cross=%v, want %v",
							cc.name, recLang, cands[got].n.Language, gotCross, wantCross)
					}
				}
			}
		}
	}
}

func TestSummarizeEventParity(t *testing.T) {
	t.Run("1-member event cases", func(t *testing.T) {
		other := make([]Neighbor, 32)
		for i := range other {
			other[i] = doc{
				id: fmt.Sprintf("other-%02d", i), emitter: fmt.Sprintf("Em %d", i),
				at: t0.Add(time.Duration(i) * time.Minute),
			}.in("other-evt")
		}
		rec := doc{id: "solo", emitter: " Agency A ", at: t0.Add(10 * time.Minute)}.record()
		sorted := windowed(&rec, other, 72*time.Hour)

		for _, minEm := range []int{1, 2, 5} {
			cfg := DefaultConfig()
			cfg.BurstMinEmitters = minEm
			got := Result{EventID: rec.ID}
			want := Result{EventID: rec.ID}
			summarizeEvent(&got, &rec, normEmitter(rec.Emitter), sorted, &cfg)
			refSummarizeEvent(&want, &rec, sorted, &cfg)
			assertBitExactResult(t, fmt.Sprintf("1-member minEm=%d", minEm), got, want)
		}

		// Empty emitter direct call parity.
		emptyRec := doc{id: "solo-empty", emitter: "   ", at: t0}.record()
		cfg := DefaultConfig()
		cfg.BurstMinEmitters = 1
		got := Result{EventID: emptyRec.ID}
		want := Result{EventID: emptyRec.ID}
		summarizeEvent(&got, &emptyRec, normEmitter(emptyRec.Emitter), nil, &cfg)
		refSummarizeEvent(&want, &emptyRec, nil, &cfg)
		assertBitExactResult(t, "1-member empty emitter", got, want)
	})

	t.Run("1-member event avoids slice and map allocations", func(t *testing.T) {
		other := make([]Neighbor, 64)
		for i := range other {
			other[i] = doc{
				id: fmt.Sprintf("other-%02d", i), emitter: fmt.Sprintf("Em %d", i),
				at: t0.Add(time.Duration(i) * time.Minute),
			}.in("other-evt")
		}
		rec := doc{id: "solo", emitter: "Agency A", at: t0.Add(10 * time.Minute)}.record()
		sorted := windowed(&rec, other, 72*time.Hour)
		recEmitter := normEmitter(rec.Emitter)
		cfg := DefaultConfig()
		if allocs := testing.AllocsPerRun(100, func() {
			var res Result
			res.EventID = rec.ID
			summarizeEvent(&res, &rec, recEmitter, sorted, &cfg)
		}); allocs != 0 {
			t.Errorf("1-member summarizeEvent allocs = %v, want 0", allocs)
		}
	})

	t.Run("emitter eviction and re-entry plus timestamp and timezone ties", func(t *testing.T) {
		cet := time.FixedZone("CET", 3600)
		nbs := []Neighbor{
			doc{id: "a", emitter: "Em 1", at: t0}.in("evt"),
			doc{id: "b", emitter: "  EM 2 ", at: t0.Add(20 * time.Minute)}.in("evt"),
			doc{id: "c", emitter: "", at: t0.Add(30 * time.Minute)}.in("evt"),
			doc{id: "d", emitter: "Em 3", at: t0.Add(70 * time.Minute)}.in("evt"),
			// Em 1 re-enters after leaving the first 60-minute window.
			doc{id: "e", emitter: "em 1", at: t0.Add(80 * time.Minute)}.in("evt"),
			doc{id: "f", emitter: "Em 4", at: t0.Add(90 * time.Minute)}.in("evt"),
			doc{id: "g", emitter: "Em 5", at: t0.Add(100 * time.Minute)}.in("evt"),
		}
		// Test rec placed at start, tied with earliest in another timezone, middle, and end.
		recCases := []struct {
			name string
			id   string
			at   time.Time
		}{
			{"earliest", "0-first", t0.Add(-time.Minute)},
			{"tie earliest smaller id diff tz", "0-tie", t0.In(cet)},
			{"tie earliest larger id diff tz", "z-tie", t0.In(cet)},
			{"middle", "m-mid", t0.Add(80 * time.Minute)},
			{"latest", "z-last", t0.Add(200 * time.Minute)},
		}
		cfg := DefaultConfig()
		cfg.BurstWindowMinutes = 60
		cfg.BurstMinEmitters = 4
		for _, tc := range recCases {
			rec := doc{id: tc.id, emitter: "Em 6", at: tc.at}.record()
			sorted := windowed(&rec, nbs, 72*time.Hour)
			got := Result{EventID: "evt"}
			want := Result{EventID: "evt"}
			summarizeEvent(&got, &rec, normEmitter(rec.Emitter), sorted, &cfg)
			refSummarizeEvent(&want, &rec, sorted, &cfg)
			assertBitExactResult(t, tc.name, got, want)
		}
	})

	t.Run("heap spill above 64 members and randomized parity", func(t *testing.T) {
		rng := rand.New(rand.NewPCG(505, 606))
		emitters := []string{"", "  ", "Em A", "em a", "EM B", "Em C", "Em D", "Em E", "Em F", "Em G", "Em H"}
		for trial := range 150 {
			total := rng.IntN(120)
			nbs := make([]Neighbor, total)
			for i := range nbs {
				ev := "evt"
				if rng.IntN(3) == 0 {
					ev = "other"
				}
				nbs[i] = doc{
					id:      fmt.Sprintf("n-%03d", rng.IntN(500)),
					emitter: emitters[rng.IntN(len(emitters))],
					at:      t0.Add(time.Duration(rng.IntN(240)) * time.Minute),
				}.in(ev)
			}
			rec := doc{
				id:      fmt.Sprintf("n-%03d", rng.IntN(500)),
				emitter: emitters[rng.IntN(len(emitters))],
				at:      t0.Add(time.Duration(rng.IntN(240)) * time.Minute),
			}.record()
			sorted := windowed(&rec, nbs, 72*time.Hour)
			cfg := DefaultConfig()
			cfg.BurstWindowMinutes = 1 + rng.IntN(120)
			cfg.BurstMinEmitters = 1 + rng.IntN(6)

			got := Result{EventID: "evt"}
			want := Result{EventID: "evt"}
			summarizeEvent(&got, &rec, normEmitter(rec.Emitter), sorted, &cfg)
			refSummarizeEvent(&want, &rec, sorted, &cfg)
			assertBitExactResult(t, fmt.Sprintf("trial=%d total=%d", trial, total), got, want)
		}
	})
}

func TestArabicStemParity(t *testing.T) {
	words := []string{
		"", "ا", "ال", "في", "من", "قال", "فوز", "بحر", "مجلس",
		"المجلس", "والمجلس", "بالمجلس", "للمجلس", "فالمجلس", "كالمجلس",
		"وبالمجلس", "وفبلكالالمجلس", "الالالال",
		"وزارة", "الوزارة", "والوزارة", "بوزارة", "وبالوزارة",
		"بيروت", "ببيروت", "وبيروت", "لبيروت", "البيروت", "والبيروت",
		"الحكومة", "حكومة", "للحكومة", "الحُكُومَةُ", "الحكـــومة",
		"مستشفى", "المستشفى", "بالمستشفى", "والمستشفى",
		"ٱلمدينة", "المدينة", "مدينة", "بالمدينة",
		"واشنطن", "والواشنطن", "بواشنطن", "لواشنطن",
		"البلدية", "والبلدية", "برلمان", "والبرلمان",
		"وقال", "وقالت", "بحسب", "اليوم", "الثلاثاء", "الأربعاء",
		"abc", "word123", "الabc", "وabcde",
		"\xff\xfe\xfd\xfc\xfb\xfa", "ال\xff\xfe\xfd\xfc", "و\xff\xfe\xfd\xfc",
	}
	for w := range arabicRadicalStems {
		words = append(words, w, "ال"+w, "و"+w, "وال"+w, "ب"+w, "بال"+w)
	}
	for w := range arabicStopwords {
		words = append(words, w, "ال"+w, "و"+w, "وال"+w)
	}

	for _, w := range words {
		norm := normalizeArabic(w)
		if got, want := arabicStem(norm), refArabicStem(norm); got != want {
			t.Errorf("arabicStem(%q) = %q, want %q", norm, got, want)
		}
		if got, want := arabicKey(w), refArabicKey(w); got != want {
			t.Errorf("arabicKey(%q) = %q, want %q", w, got, want)
		}
	}

	// Randomized Arabic tokens combining proclitics, radicals, and diacritics.
	rng := rand.New(rand.NewPCG(707, 808))
	prefixes := []string{"", "و", "ف", "ب", "ل", "ك", "ال", "وال", "بال", "لل", "فال", "كال"}
	letters := []string{"م", "ج", "ل", "س", "و", "ف", "ب", "ك", "ا", "أ", "إ", "ٱ", "ة", "ى", "ي", "ر", "ن", "ـ", "\u064e", "\u0651"}
	for range 300 {
		var sb strings.Builder
		for range rng.IntN(3) {
			sb.WriteString(prefixes[rng.IntN(len(prefixes))])
		}
		for range rng.IntN(8) {
			sb.WriteString(letters[rng.IntN(len(letters))])
		}
		tok := sb.String()
		norm := normalizeArabic(tok)
		if got, want := arabicStem(norm), refArabicStem(norm); got != want {
			t.Fatalf("arabicStem(%q) = %q, want %q", norm, got, want)
		}
		if got, want := arabicKey(tok), refArabicKey(tok); got != want {
			t.Fatalf("arabicKey(%q) = %q, want %q", tok, got, want)
		}
	}
}

func TestEvaluateFullParity(t *testing.T) {
	t.Run("benchFixture bit-exact parity", func(t *testing.T) {
		rec, neighbors := benchFixture()
		cfg := DefaultConfig()
		got, err := Evaluate(rec, neighbors, cfg)
		if err != nil {
			t.Fatalf("Evaluate error: %v", err)
		}
		want, err := refEvaluate(rec, neighbors, cfg)
		if err != nil {
			t.Fatalf("refEvaluate error: %v", err)
		}
		assertBitExactResult(t, "benchFixture", got, want)
	})

	t.Run("diverse end-to-end scenarios", func(t *testing.T) {
		_, benchNbs := benchFixture()
		breakingRec := doc{
			id: "breaking-solo", emitter: "  Breaking News ", lang: "EN-US",
			title: floodTitle, lead: floodLead, at: t0.Add(4 * time.Hour),
			vec: make([]float32, 768),
		}.record()

		arFirst := doc{
			id: "ar-a", emitter: "Outlet A", lang: "ar-LB", at: t0, vec: ref(),
			title: "وصول وزير الخارجية إلى بيروت",
			lead:  "التقى الوزير برئيس الحكومة اللبنانية في العاصمة بيروت لبحث المساعدات.",
		}
		arSame := doc{
			id: "ar-b", emitter: "Outlet B", lang: "AR", at: t0.Add(time.Hour), vec: vec(0, 0.82),
			title: "وَزِيرُ الخارجيّة يصل الى ببيروت",
			lead:  "وأكدت وزارة الخارجية أن الوزير سيلتقي رئيسَ الحكومةِ اللبنانيه في بيروت لبحث المساعدات.",
		}

		// Tied cosines at AnchorTopK boundary with mixed languages and emitters.
		var tieNbs []Neighbor
		for i := range 24 {
			lang := "en-US"
			if i%4 == 0 {
				lang = "fr-FR"
			} else if i%7 == 0 {
				lang = ""
			}
			tieNbs = append(tieNbs, doc{
				id: fmt.Sprintf("t-%02d", i), emitter: fmt.Sprintf("Agency %d", i%6),
				lang: lang, title: floodAltT, lead: floodAltL,
				at: t0.Add(time.Duration(i/3) * time.Minute), vec: vec(0, 0.84),
			}.in("evt-tie"))
		}
		tieRec := doc{
			id: "rec-tie", emitter: " AGENCY 0 ", lang: "en-GB",
			title: floodTitle, lead: floodLead, at: t0.Add(30 * time.Minute), vec: ref(),
		}.record()

		cases := []struct {
			name string
			rec  Record
			nbs  []Neighbor
			cfg  func(*Config)
		}{
			{"breaking_new against 256 neighbors", breakingRec, benchNbs, nil},
			{"arabic anchor join", arSame.record(), []Neighbor{arFirst.in("")}, nil},
			{"tied top-K cross-language and same emitter", tieRec, tieNbs, func(c *Config) { c.AnchorTopK = 5 }},
			{"tied top-K k=1", tieRec, tieNbs, func(c *Config) { c.AnchorTopK = 1 }},
			{"french record against tied neighbors", func() Record { r := tieRec; r.Language = "FR-CA"; return r }(), tieNbs, nil},
			{"unknown language record against tied neighbors", func() Record { r := tieRec; r.Language = ""; return r }(), tieNbs, nil},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				cfg := DefaultConfig()
				if tc.cfg != nil {
					tc.cfg(&cfg)
				}
				got, err := Evaluate(tc.rec, tc.nbs, cfg)
				if err != nil {
					t.Fatalf("Evaluate error: %v", err)
				}
				want, err := refEvaluate(tc.rec, tc.nbs, cfg)
				if err != nil {
					t.Fatalf("refEvaluate error: %v", err)
				}
				assertBitExactResult(t, tc.name, got, want)
			})
		}
	})
}

// Paired benchmarks comparing pre-optimization reference implementations
// against the optimized implementations in signals.go.

var (
	benchSignalsResult Result
	benchSignalsCands  []candidate
	benchSignalsBest   int
	benchSignalsStem   string
)

func benchLargeScoreFixture(n int) (Record, []*Neighbor) {
	rng := rand.New(rand.NewPCG(11, 22))
	nbs := make([]Neighbor, n)
	for i := range n {
		c := 0.2 + 0.75*rng.Float64()
		title, lead := wireTitle, wireLead
		if i%2 == 0 {
			title, lead = floodAltT, floodAltL
		}
		nbs[i] = doc{
			id: fmt.Sprintf("n%04d", i), emitter: fmt.Sprintf("Emitter %d", i%31),
			lang: "en-US", title: title, lead: lead,
			at: t0.Add(time.Duration(i) * time.Minute), vec: vec(0, c),
		}.in(fmt.Sprintf("evt-%d", i%8))
	}
	rec := doc{
		id: "rec", emitter: "Emitter 99", lang: "en-US",
		title: floodTitle, lead: floodLead,
		at: t0.Add(time.Duration(n+1) * time.Minute), vec: ref(),
	}.record()
	return rec, windowed(&rec, nbs, 72*time.Hour)
}

func BenchmarkScore_TopK_N256_Ref(b *testing.B) {
	rec, sorted := benchLargeScoreFixture(256)
	cfg := DefaultConfig()
	b.ReportAllocs()
	for b.Loop() {
		benchSignalsCands = refScore(&rec, sorted, &cfg)
	}
}

func BenchmarkScore_TopK_N256_Opt(b *testing.B) {
	rec, sorted := benchLargeScoreFixture(256)
	cfg := DefaultConfig()
	b.ReportAllocs()
	for b.Loop() {
		benchSignalsCands = score(&rec, sorted, &cfg)
	}
}

func BenchmarkScore_TopK_N1024_Ref(b *testing.B) {
	rec, sorted := benchLargeScoreFixture(1024)
	cfg := DefaultConfig()
	b.ReportAllocs()
	for b.Loop() {
		benchSignalsCands = refScore(&rec, sorted, &cfg)
	}
}

func BenchmarkScore_TopK_N1024_Opt(b *testing.B) {
	rec, sorted := benchLargeScoreFixture(1024)
	cfg := DefaultConfig()
	b.ReportAllocs()
	for b.Loop() {
		benchSignalsCands = score(&rec, sorted, &cfg)
	}
}

func benchBestMatchFixture(n int) (Record, []candidate) {
	rng := rand.New(rand.NewPCG(33, 44))
	langs := []string{"EN-US", "FR-FR", "ES-ES", "AR-EG", "DE-DE"}
	cands := make([]candidate, n)
	for i := range n {
		s := 0.3 + 0.65*rng.Float64()
		nb := Neighbor{Record: Record{
			ID:       fmt.Sprintf("n%04d", i),
			Language: langs[i%len(langs)],
		}}
		cands[i] = candidate{n: &nb, cos: s, score: s}
	}
	rec := Record{ID: "rec", Language: "EN-US"}
	return rec, cands
}

func BenchmarkBestMatch_N256_Ref(b *testing.B) {
	rec, cands := benchBestMatchFixture(256)
	cfg := DefaultConfig()
	b.ReportAllocs()
	for b.Loop() {
		benchSignalsBest = refBestMatch(&rec, cands, &cfg)
	}
}

func BenchmarkBestMatch_N256_Opt(b *testing.B) {
	rec, cands := benchBestMatchFixture(256)
	cfg := DefaultConfig()
	b.ReportAllocs()
	for b.Loop() {
		benchSignalsBest = bestMatch(primaryLanguage(rec.Language), cands, &cfg)
	}
}

func benchSummarizeFixture(total, inEvent int) (Record, []*Neighbor) {
	nbs := make([]Neighbor, total)
	for i := range total {
		ev := fmt.Sprintf("other-%d", i%7)
		if i < inEvent {
			ev = "target-evt"
		}
		nbs[i] = doc{
			id: fmt.Sprintf("n%04d", i), emitter: fmt.Sprintf("Emitter %d", i%19),
			at: t0.Add(time.Duration(i*3) * time.Minute),
		}.in(ev)
	}
	rec := doc{
		id: "rec", emitter: "Emitter 99",
		at: t0.Add(time.Duration(total) * time.Minute),
	}.record()
	return rec, windowed(&rec, nbs, 72*time.Hour)
}

func BenchmarkSummarizeEvent_1Member_Ref(b *testing.B) {
	rec, sorted := benchSummarizeFixture(256, 0)
	cfg := DefaultConfig()
	b.ReportAllocs()
	for b.Loop() {
		res := Result{EventID: rec.ID}
		refSummarizeEvent(&res, &rec, sorted, &cfg)
		benchSignalsResult = res
	}
}

func BenchmarkSummarizeEvent_1Member_Opt(b *testing.B) {
	rec, sorted := benchSummarizeFixture(256, 0)
	recEmitter := normEmitter(rec.Emitter)
	cfg := DefaultConfig()
	b.ReportAllocs()
	for b.Loop() {
		res := Result{EventID: rec.ID}
		summarizeEvent(&res, &rec, recEmitter, sorted, &cfg)
		benchSignalsResult = res
	}
}

func BenchmarkSummarizeEvent_M32_Ref(b *testing.B) {
	rec, sorted := benchSummarizeFixture(256, 32)
	cfg := DefaultConfig()
	b.ReportAllocs()
	for b.Loop() {
		res := Result{EventID: "target-evt"}
		refSummarizeEvent(&res, &rec, sorted, &cfg)
		benchSignalsResult = res
	}
}

func BenchmarkSummarizeEvent_M32_Opt(b *testing.B) {
	rec, sorted := benchSummarizeFixture(256, 32)
	recEmitter := normEmitter(rec.Emitter)
	cfg := DefaultConfig()
	b.ReportAllocs()
	for b.Loop() {
		res := Result{EventID: "target-evt"}
		summarizeEvent(&res, &rec, recEmitter, sorted, &cfg)
		benchSignalsResult = res
	}
}

var benchArabicWords = []string{
	normalizeArabic("والمجلس"),
	normalizeArabic("بالمستشفى"),
	normalizeArabic("والوزارة"),
	normalizeArabic("بالمدينة"),
	normalizeArabic("للحكومة"),
	normalizeArabic("وببيروت"),
	normalizeArabic("وبالبرلمان"),
	normalizeArabic("الاقتصادية"),
	normalizeArabic("قال"),
	normalizeArabic("فوز"),
}

func BenchmarkArabicStem_Ref(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		var s string
		for _, w := range benchArabicWords {
			s = refArabicStem(w)
		}
		benchSignalsStem = s
	}
}

func BenchmarkArabicStem_Opt(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		var s string
		for _, w := range benchArabicWords {
			s = arabicStem(w)
		}
		benchSignalsStem = s
	}
}

func BenchmarkEvaluate_N256_Ref(b *testing.B) {
	rec, neighbors := benchFixture()
	cfg := DefaultConfig()
	b.ReportAllocs()
	for b.Loop() {
		res, err := refEvaluate(rec, neighbors, cfg)
		if err != nil {
			b.Fatal(err)
		}
		benchSignalsResult = res
	}
}

func BenchmarkEvaluate_N256_Opt(b *testing.B) {
	rec, neighbors := benchFixture()
	cfg := DefaultConfig()
	b.ReportAllocs()
	for b.Loop() {
		res, err := Evaluate(rec, neighbors, cfg)
		if err != nil {
			b.Fatal(err)
		}
		benchSignalsResult = res
	}
}

func BenchmarkEvaluate_BreakingNew_N256_Ref(b *testing.B) {
	rec, neighbors := benchFixture()
	rec.Vector = make([]float32, len(rec.Vector))
	cfg := DefaultConfig()
	b.ReportAllocs()
	for b.Loop() {
		res, err := refEvaluate(rec, neighbors, cfg)
		if err != nil {
			b.Fatal(err)
		}
		benchSignalsResult = res
	}
}

func BenchmarkEvaluate_BreakingNew_N256_Opt(b *testing.B) {
	rec, neighbors := benchFixture()
	rec.Vector = make([]float32, len(rec.Vector))
	cfg := DefaultConfig()
	b.ReportAllocs()
	for b.Loop() {
		res, err := Evaluate(rec, neighbors, cfg)
		if err != nil {
			b.Fatal(err)
		}
		benchSignalsResult = res
	}
}
