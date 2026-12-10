package plugin

import (
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"slices"
	"sort"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
	"golang.org/x/text/unicode/norm"
)

// Stage-1 only baseline: the optional text-metadata stages are off so every
// assertion below reads one mechanism. Stage 3 keeps its defaults.
var fusionV2Base = map[string]any{
	"title_lead_weight":       0,
	"metadata_overlap_weight": 0,
	"date_alignment_weight":   0,
	"dense_view_mode":         "none",
	"lexical_view_mode":       "none",
}

func fusionV2Config(t *testing.T, overrides map[string]any) configuration {
	t.Helper()
	merged := map[string]any{}
	for k, v := range fusionV2Base {
		merged[k] = v
	}
	for k, v := range overrides {
		merged[k] = v
	}
	raw, err := json.Marshal(merged)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := readConfig(raw)
	if err != nil {
		t.Fatalf("readConfig(%s): %v", raw, err)
	}
	return cfg
}

func fusionV2Request() *quivrplugin.SearchRequest {
	req := &quivrplugin.SearchRequest{Profile: "default", Round: 2, Limit: 50}
	req.Query.Text = "coastal lighthouse"
	req.Query.Mode = "hybrid"
	return req
}

func fusionV2Text(id string, score float64) quivrplugin.Candidate {
	return quivrplugin.Candidate{SegmentID: "seg_" + id, RecordID: "rec_" + id, PartKey: "body", Modality: "text", Score: score}
}

func fusionV2Fuse(t *testing.T, overrides map[string]any, dense, lexical []quivrplugin.Candidate) ([]*recordBundle, []quivrplugin.Candidate) {
	t.Helper()
	return fuseAndScore(fusionV2Request(), fusionV2Config(t, overrides), dense, lexical, nil)
}

func fusionV2ByRecord(bundles []*recordBundle) map[string]*recordBundle {
	out := make(map[string]*recordBundle, len(bundles))
	for _, b := range bundles {
		out[b.RecordID] = b
	}
	return out
}

func TestFusionV2ConfigKeysDefaultsAndValidation(t *testing.T) {
	def, err := readConfig(nil)
	if err != nil {
		t.Fatal(err)
	}
	if def.Fusion != "convex" {
		t.Fatalf("default fusion = %q, want convex", def.Fusion)
	}
	if def.AsinhScale != 3.0 || def.AsinhScoreWeight != 0.70 || def.PhotoAsinhScoreWeight != 0.55 || def.PhotoRRFK != 20 {
		t.Fatalf("unexpected asinh_rrf defaults: %+v", def)
	}
	// Literal external keys: the manifest names are the contract.
	got, err := readConfig(json.RawMessage(`{"fusion":"asinh_rrf","asinh_scale":2.5,
		"asinh_score_weight":0.6,"photo_asinh_score_weight":0.4,"photo_rrf_k":10}`))
	if err != nil {
		t.Fatal(err)
	}
	if got.Fusion != "asinh_rrf" || got.AsinhScale != 2.5 || got.AsinhScoreWeight != 0.6 ||
		got.PhotoAsinhScoreWeight != 0.4 || got.PhotoRRFK != 10 {
		t.Fatalf("configuration keys not decoded: %+v", got)
	}
	for _, raw := range []string{`{"asinh_scale":0}`, `{"photo_rrf_k":0}`} {
		if _, err := readConfig(json.RawMessage(raw)); err == nil {
			t.Fatalf("accepted invalid configuration %s", raw)
		}
	}
}

func TestZScoreAndAsinhRRFKeepTop10SeparationWhereDBSFSaturates(t *testing.T) {
	// Ten strong hits sit above +3 sigma of a 200-candidate leg: dbsf clips all
	// of them to the same value, so their order is lost.
	var dense, lexical []quivrplugin.Candidate
	for i := 0; i < 10; i++ {
		dense = append(dense, fusionV2Text(fmt.Sprintf("top%02d", i), 0.89-0.01*float64(i)))
	}
	for i := 0; i < 190; i++ {
		dense = append(dense, fusionV2Text(fmt.Sprintf("bg%03d", i), 0.50+0.0001*float64(i)))
	}
	for _, c := range dense {
		lex := c
		lex.Score = c.Score * 20
		lexical = append(lexical, lex)
	}
	sort.SliceStable(lexical, func(i, j int) bool { return lexical[i].Score > lexical[j].Score })

	topOrder := func(fusion string) ([]*recordBundle, int) {
		bundles, _ := fusionV2Fuse(t, map[string]any{"fusion": fusion, "passage_ratio_weight": 0, "passage_support_weight": 0}, dense, lexical)
		distinct := map[float64]bool{}
		for _, b := range bundles[:10] {
			distinct[b.Stage1Score] = true
		}
		return bundles, len(distinct)
	}

	if _, distinct := topOrder("dbsf"); distinct != 1 {
		t.Fatalf("precondition: dbsf should clip the whole top 10 to one score, got %d distinct", distinct)
	}
	for _, fusion := range []string{"zscore", "asinh_rrf"} {
		t.Run(fusion, func(t *testing.T) {
			bundles, distinct := topOrder(fusion)
			if distinct != 10 {
				t.Fatalf("%s: expected 10 distinct top-10 scores, got %d", fusion, distinct)
			}
			for i := 0; i < 10; i++ {
				if want := fmt.Sprintf("rec_top%02d", i); bundles[i].RecordID != want {
					t.Fatalf("%s: rank %d is %s, want %s", fusion, i+1, bundles[i].RecordID, want)
				}
				if i > 0 && !(bundles[i-1].FinalScore > bundles[i].FinalScore) {
					t.Fatalf("%s: scores not strictly decreasing at rank %d: %v then %v", fusion, i+1, bundles[i-1].FinalScore, bundles[i].FinalScore)
				}
			}
			if fusion == "asinh_rrf" {
				for _, b := range bundles {
					if b.Stage1Score < 0 || b.Stage1Score > 1+1e-12 {
						t.Fatalf("asinh_rrf score out of [0,1] for %s: %v", b.RecordID, b.Stage1Score)
					}
				}
			}
		})
	}
}

func TestAsinhRRFLegEdgeCases(t *testing.T) {
	st := computeLegStats([]quivrplugin.Candidate{{Score: 0.9}, {Score: 0.5}, {Score: 0.4}, {Score: 0.4}})
	spec := configuration{AsinhScale: 3, AsinhScoreWeight: 0.7, PhotoAsinhScoreWeight: 0.55, RRFK: 60, PhotoRRFK: 20, Fusion: fusionAsinhRRF}.fusionSpec("text")
	top := normalizeLegScore(0.9, 1, st, spec)
	low := normalizeLegScore(0.4, 4, st, spec)
	if math.Abs(top-1) > 1e-12 {
		t.Fatalf("best hit at rank 1 should score 1, got %v", top)
	}
	if want := 0.3 * 61.0 / 64.0; math.Abs(low-want) > 1e-12 {
		t.Fatalf("worst hit keeps only the rank term: got %v want %v", low, want)
	}
	flat := computeLegStats([]quivrplugin.Candidate{{Score: 0.5}, {Score: 0.5}})
	if got := normalizeLegScore(0.5, 1, flat, spec); math.Abs(got-(0.7*0.5+0.3)) > 1e-12 {
		t.Fatalf("flat leg must use the neutral score term, got %v", got)
	}
	if got := normalizeLegScore(0.5, 1, flat, fusionSpec{Mode: fusionZScore}); got != 0 {
		t.Fatalf("flat leg zscore must be 0, got %v", got)
	}
	photo := configuration{AsinhScale: 3, AsinhScoreWeight: 0.7, PhotoAsinhScoreWeight: 0.55, RRFK: 60, PhotoRRFK: 20, Fusion: fusionAsinhRRF}.fusionSpec("image")
	if got := normalizeLegScore(0.4, 4, st, photo); math.Abs(got-0.45*21.0/24.0) > 1e-12 {
		t.Fatalf("photo legs must use photo_asinh_score_weight and photo_rrf_k, got %v", got)
	}
}

func TestStage3PassageCountDedup(t *testing.T) {
	// Segments reporting the same ordinal count as one passage.
	ord := func(id string, score float64, ordinal int) quivrplugin.Candidate {
		c := fusionV2Text(id, score)
		c.RecordID = "rec_doc"
		c.PassageOrdinal = intPtr(ordinal)
		c.TotalPassages = 3
		return c
	}
	bundles, _ := fusionV2Fuse(t, nil,
		[]quivrplugin.Candidate{ord("doc_a", 0.80, 0), ord("doc_b", 0.75, 1), ord("doc_c", 0.74, 1), ord("doc_d", 0.70, 2)},
		nil)
	byID := fusionV2ByRecord(bundles)
	if got := byID["rec_doc"].PassageCount; got != 3 {
		t.Fatalf("text PassageCount = %d, want 3 distinct ordinals", got)
	}

}

// lexical_coverage_power: on a French photo query over English captions, the
// one shared word ("basket", a false friend) cannot let the caption leg's
// container photos outrank the visual leg's basketball photos; a query whose
// words the captions all carry fuses exactly as without the knob, and the
// question-view BM25 leg is scaled with the primary one.
func TestLexicalCoverageScalesFalseFriendCaptionLeg(t *testing.T) {
	photo := func(id, caption string, score float64) quivrplugin.Candidate {
		return quivrplugin.Candidate{SegmentID: id, RecordID: "rec_" + id, PartKey: "image", Modality: "image", Text: caption, Score: score,
			Region: &quivrplugin.ImageRegion{CoordinateSystem: "normalized_bbox", Width: 1, Height: 1, Label: "visual_full"}}
	}
	var visual []quivrplugin.Candidate
	for i := range 8 {
		visual = append(visual, photo(fmt.Sprintf("V%d", i), "", 0.40-0.01*float64(i)))
	}
	lexical := []quivrplugin.Candidate{
		photo("B0", "A brown basket full of apples.", 9.1),
		photo("B1", "A cat asleep in a wicker basket.", 8.7),
		photo("B2", "Oranges for sale in a basket.", 8.2),
	}
	type scoredRecord struct {
		id    string
		score float64
	}
	rank := func(query, extra string, extras []extraLeg) []scoredRecord {
		t.Helper()
		cfg, err := readConfig(json.RawMessage(`{"fusion":"asinh_rrf"` + extra + `}`))
		if err != nil {
			t.Fatal(err)
		}
		req := &quivrplugin.SearchRequest{Profile: "default", Limit: 10}
		req.Query.Text = query
		req.Scope.Modalities = []string{"image"}
		bundles, _ := fuseAndScore(req, cfg, visual, lexical, extras)
		ranked := make([]scoredRecord, len(bundles))
		for i, b := range bundles {
			ranked[i] = scoredRecord{id: b.RecordID, score: b.FinalScore}
		}
		return ranked
	}
	const fr = "joueur de basket noir"
	// visualFirst reports whether every visual hit ranks above every caption hit.
	visualFirst := func(ranked []scoredRecord) bool {
		for i, record := range ranked {
			if strings.HasPrefix(record.id, "rec_B") {
				return i == len(visual)
			}
		}
		return true
	}
	off := rank(fr, "", nil)
	if !visualFirst(off) {
		t.Fatalf("per-candidate coverage must keep every visual hit above single-term false-friend captions by default: %v", off)
	}
	on := rank(fr, `,"lexical_coverage_power":1`, nil)
	if !visualFirst(on) {
		t.Fatalf("with coverage 1/3 every visual hit must rank above the false-friend captions: %v", on)
	}
	if !(on[len(visual)].score < off[len(visual)].score) {
		t.Fatalf("lexical_coverage_power=1 must further dampen false-friend captions: on=%v off=%v", on[len(visual)], off[len(visual)])
	}
	const en = "basket apples"
	if off, on := rank(en, "", nil), rank(en, `,"lexical_coverage_power":1`, nil); !slices.Equal(off, on) {
		t.Fatalf("a fully covered query must preserve ranking and scores: %v vs %v", off, on)
	}
	// The question-view BM25 leg is scaled too, so it cannot carry the false
	// friend back to the top.
	view := []extraLeg{{Name: legLexView, Weight: 0.10, Cands: lexical}}
	if on := rank(fr, `,"lexical_coverage_power":1`, view); !visualFirst(on) {
		t.Fatalf("with coverage scaling on both BM25 legs, the visual leg must still lead: %v", on)
	}
	if _, err := readConfig(json.RawMessage(`{"lexical_coverage_power":5}`)); err == nil {
		t.Fatal("lexical_coverage_power above 4 must be rejected")
	}
}

// --- Hot-path parity: legacy reference implementations kept verbatim as
// oracles for the hoisted asinh bounds, zero-copy sliceSourceRanges and
// single-fold stripQueryBoilerplate.

func legacyAsinhRRFScore(score float64, rank int, st legStats, spec fusionSpec) float64 {
	scale := spec.AsinhScale
	if scale <= 0 {
		scale = 3.0
	}
	k := spec.AsinhK
	if k <= 0 {
		k = 60
	}
	alpha := clamp01(spec.AsinhWeight)
	u := 0.5
	if st.n > 1 && st.std >= 1e-9 {
		asinhOf := func(v float64) float64 { return math.Asinh((v - st.mean) / st.std / scale) }
		lo, hi := asinhOf(st.min), asinhOf(st.max)
		if hi-lo > 1e-12 {
			u = clamp01((asinhOf(score) - lo) / (hi - lo))
		}
	}
	if rank < 1 {
		rank = 1
	}
	return alpha*u + (1-alpha)*(k+1)/(k+float64(rank))
}

func legacySliceSourceRanges(c quivrplugin.Candidate) ([]string, bool) {
	if len(c.SourceRanges) <= 1 || c.PassageText == "" {
		return nil, false
	}
	runes := []rune(c.PassageText)
	sepLen := utf8.RuneCountInString(c.SourceSeparator)
	expected := 0
	for i, sr := range c.SourceRanges {
		w := sr.End - sr.Start
		if w < 0 {
			return nil, false
		}
		expected += w
		if i > 0 {
			expected += sepLen
		}
	}
	if expected != len(runes) {
		return nil, false
	}
	parts := make([]string, len(c.SourceRanges))
	pos := 0
	for i, sr := range c.SourceRanges {
		if i > 0 {
			pos += sepLen
		}
		w := sr.End - sr.Start
		parts[i] = string(runes[pos : pos+w])
		pos += w
	}
	return parts, true
}

func legacyFoldWithOffsets(raw string) (string, []int) {
	var b strings.Builder
	b.Grow(len(raw))
	byteEnd := make([]int, 0, len(raw))

	for pos := 0; pos < len(raw); {
		r, sz := utf8.DecodeRuneInString(raw[pos:])
		nextPos := pos + sz
		// Consume any trailing combining marks attached to this base rune (NFD input).
		for nextPos < len(raw) {
			nr, nsz := utf8.DecodeRuneInString(raw[nextPos:])
			if !unicode.Is(unicode.Mn, nr) {
				break
			}
			nextPos += nsz
		}
		if unicode.Is(unicode.Mn, r) {
			pos = nextPos
			continue
		}
		if r == '’' {
			r = '\''
		}
		if r < utf8.RuneSelf {
			if r >= 'A' && r <= 'Z' {
				r += 'a' - 'A'
			}
			b.WriteByte(byte(r))
			byteEnd = append(byteEnd, nextPos)
		} else if unicode.IsLetter(r) || unicode.IsDigit(r) {
			folded := ligatures.Replace(strings.ToLower(string(r)))
			for _, fr := range norm.NFD.String(folded) {
				if unicode.Is(unicode.Mn, fr) {
					continue
				}
				startLen := b.Len()
				b.WriteRune(fr)
				for b.Len() > len(byteEnd) {
					byteEnd = append(byteEnd, nextPos)
				}
				_ = startLen
			}
		} else {
			b.WriteRune(r)
			for b.Len() > len(byteEnd) {
				byteEnd = append(byteEnd, nextPos)
			}
		}
		pos = nextPos
	}
	return b.String(), byteEnd
}

func legacyStripQueryBoilerplate(text string) string {
	s := strings.TrimSpace(text)
	if s == "" {
		return ""
	}
	s = strings.TrimRight(s, " \t\r\n?!.")
	for pass := 0; pass < 2; pass++ {
		folded, byteEnd := legacyFoldWithOffsets(s)
		changed := false
		for _, pref := range genericQueryPrefixes {
			if strings.HasPrefix(folded, pref) && len(pref) > 0 && len(pref) <= len(byteEnd) {
				rest := strings.TrimSpace(s[byteEnd[len(pref)-1]:])
				if len(tokenizeContent(rest)) >= 2 {
					s = rest
					changed = true
					break
				}
			}
		}
		if !changed {
			break
		}
	}
	folded, byteEnd := legacyFoldWithOffsets(s)
	for _, art := range leadingArticles {
		if strings.HasPrefix(folded, art) && len(art) > 0 && len(art) <= len(byteEnd) {
			rest := strings.TrimSpace(s[byteEnd[len(art)-1]:])
			if len(tokenizeContent(rest)) >= 2 {
				s = rest
				break
			}
		}
	}
	s = strings.Trim(s, " \t\r\n?!.:;-–—")
	if s == "" {
		return strings.TrimSpace(text)
	}
	return s
}

func parityLeg(rng *rand.Rand, n int) []quivrplugin.Candidate {
	cands := make([]quivrplugin.Candidate, n)
	for i := range cands {
		switch rng.Intn(4) {
		case 0:
			cands[i].Score = rng.NormFloat64() * 1e3 // heavy outliers
		case 1:
			cands[i].Score = float64(rng.Intn(3)) / 2 // exact ties
		default:
			cands[i].Score = rng.Float64()
		}
	}
	sort.SliceStable(cands, func(i, j int) bool { return cands[i].Score > cands[j].Score })
	return cands
}

func TestAsinhRRFHoistedBoundsBitIdentical(t *testing.T) {
	rng := rand.New(rand.NewSource(34577))
	scales := []float64{0, -1, 0.5, 3, 7.25, math.NaN()}
	for trial := 0; trial < 500; trial++ {
		cands := parityLeg(rng, 1+rng.Intn(40))
		st := computeLegStats(cands)
		bare := st
		bare.asinh = nil // zero-value legStats path (no memo)
		for _, scale := range scales {
			spec := fusionSpec{Mode: fusionAsinhRRF, AsinhScale: scale, AsinhWeight: rng.Float64()*1.4 - 0.2, AsinhK: float64(rng.Intn(80))}
			for i, c := range cands {
				rank := i + 1 - rng.Intn(2) // includes rank 0 -> clamped to 1
				want := legacyAsinhRRFScore(c.Score, rank, st, spec)
				if got := normalizeLegScore(c.Score, rank, st, spec); math.Float64bits(got) != math.Float64bits(want) && !(math.IsNaN(got) && math.IsNaN(want)) {
					t.Fatalf("trial %d scale %v cand %d: got %v want %v", trial, scale, i, got, want)
				}
				if got := asinhRRFScore(c.Score, rank, bare, spec); math.Float64bits(got) != math.Float64bits(want) && !(math.IsNaN(got) && math.IsNaN(want)) {
					t.Fatalf("trial %d scale %v cand %d (no memo): got %v want %v", trial, scale, i, got, want)
				}
			}
		}
	}
}

func TestAsinhRRFFusionRankingParity(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	for trial := 0; trial < 50; trial++ {
		var dense, lexical []quivrplugin.Candidate
		for i := 0; i < 60; i++ {
			c := fusionV2Text(fmt.Sprintf("%03d", rng.Intn(80)), 0)
			if rng.Intn(3) > 0 {
				c.Score = rng.Float64()
				dense = append(dense, c)
			}
			if rng.Intn(3) > 0 {
				c.Score = float64(rng.Intn(20)) // tie-heavy BM25
				lexical = append(lexical, c)
			}
		}
		sort.SliceStable(dense, func(i, j int) bool { return dense[i].Score > dense[j].Score })
		sort.SliceStable(lexical, func(i, j int) bool { return lexical[i].Score > lexical[j].Score })
		cfg := fusionV2Config(t, map[string]any{"fusion": fusionAsinhRRF})
		bundles, _ := fuseAndScore(fusionV2Request(), cfg, dense, lexical, nil)
		dStats, lStats := computeLegStats(dedupByRecord(dense)), computeLegStats(lexical)
		dStats.asinh, lStats.asinh = nil, nil
		spec := cfg.fusionSpec("text")
		want := make([]string, 0, len(bundles))
		ref := make([]*recordBundle, len(bundles))
		for i, b := range bundles {
			if b.Extra != nil {
				t.Skip("extra legs not expected with view modes off")
			}
			fused := 0.0
			if b.HasDense {
				fused += cfg.DenseWeight * legacyAsinhRRFScore(b.DenseScore, b.DenseRank, dStats, spec)
			}
			if b.HasLexical {
				fused += cfg.LexicalWeight * legacyAsinhRRFScore(b.LexicalScore, b.LexicalRank, lStats, spec)
			}
			ref[i] = &recordBundle{RecordID: b.RecordID, BestSeg: b.BestSeg, FinalScore: fused}
		}
		sortBundlesDeterministic(ref)
		for _, b := range ref {
			want = append(want, b.RecordID)
		}
		got := make([]string, 0, len(bundles))
		gotStage1 := slices.Clone(bundles)
		sort.SliceStable(gotStage1, func(i, j int) bool {
			if gotStage1[i].Stage1Score != gotStage1[j].Stage1Score {
				return gotStage1[i].Stage1Score > gotStage1[j].Stage1Score
			}
			return gotStage1[i].BestSeg.SegmentID < gotStage1[j].BestSeg.SegmentID
		})
		for _, b := range gotStage1 {
			got = append(got, b.RecordID)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("trial %d: stage-1 ranking drifted\n got %v\nwant %v", trial, got, want)
		}
	}
}

func sliceParityCases() []quivrplugin.Candidate {
	rr := func(ws ...int) []quivrplugin.SourceRange {
		out := make([]quivrplugin.SourceRange, len(ws))
		pos := 0
		for i, w := range ws {
			key := "body"
			if i == 0 {
				key = "title"
			}
			out[i] = quivrplugin.SourceRange{PartKey: key, Start: pos, End: pos + w}
			pos += w + 2
		}
		return out
	}
	return []quivrplugin.Candidate{
		{PassageText: "Title\n\nBody text", SourceSeparator: "\n\n", SourceRanges: rr(5, 9)},
		{PassageText: "Été à Paris\n\nCafé crème\n\n日本語テキスト", SourceSeparator: "\n\n", SourceRanges: rr(11, 10, 7)},
		{PassageText: "Café NFD\n\nbody 😀 emoji", SourceSeparator: "\n\n", SourceRanges: rr(9, 12)},
		{PassageText: "bad\xffbyte\n\nrest\xc3", SourceSeparator: "\n\n", SourceRanges: rr(8, 5)},
		{PassageText: "a—b", SourceSeparator: "—", SourceRanges: rr(1, 1)},
		{PassageText: "ab", SourceSeparator: "", SourceRanges: rr(1, 1)},
		{PassageText: "x\n\n", SourceSeparator: "\n\n", SourceRanges: rr(1, 0)},
		{PassageText: "Title\n\nBody", SourceSeparator: "\n\n", SourceRanges: rr(5, 9)},  // length mismatch
		{PassageText: "Title\n\nBody", SourceSeparator: "\n\n", SourceRanges: rr(5, -1)}, // negative width
		{PassageText: "solo", SourceRanges: rr(4)},
		{PassageText: "", SourceRanges: rr(0, 0)},
		{PassageText: "Body\n\ntext\n\nwith\n\nbreaks", SourceSeparator: "\n\n", SourceRanges: rr(4, 16)},
	}
}

func TestSliceSourceRangesZeroCopyParity(t *testing.T) {
	for i, c := range sliceParityCases() {
		gotParts, gotOK := sliceSourceRanges(c)
		wantParts, wantOK := legacySliceSourceRanges(c)
		if gotOK != wantOK || !slices.Equal(gotParts, wantParts) {
			t.Fatalf("case %d %q: got (%q,%v) want (%q,%v)", i, c.PassageText, gotParts, gotOK, wantParts, wantOK)
		}
	}
	// Randomized: mixed ASCII / multi-byte / combining / invalid bytes.
	rng := rand.New(rand.NewSource(1))
	alphabet := []string{"a", "Z", " ", "\n", "é", "é", "œ", "日", "😀", "\xff", "\xe2\x82", "—"}
	for trial := 0; trial < 2000; trial++ {
		sep := []string{"\n\n", "", "—", " | "}[rng.Intn(4)]
		var sb strings.Builder
		var ranges []quivrplugin.SourceRange
		nParts := 2 + rng.Intn(4)
		for p := 0; p < nParts; p++ {
			if p > 0 {
				sb.WriteString(sep)
			}
			var part strings.Builder
			for k := rng.Intn(12); k > 0; k-- {
				part.WriteString(alphabet[rng.Intn(len(alphabet))])
			}
			w := len([]rune(part.String()))
			if rng.Intn(10) == 0 {
				w += rng.Intn(3) - 1 // occasional mismatch
			}
			ranges = append(ranges, quivrplugin.SourceRange{PartKey: "body", Start: 100 * p, End: 100*p + w})
			sb.WriteString(part.String())
		}
		c := quivrplugin.Candidate{PassageText: sb.String(), SourceSeparator: sep, SourceRanges: ranges}
		gotParts, gotOK := sliceSourceRanges(c)
		wantParts, wantOK := legacySliceSourceRanges(c)
		if gotOK != wantOK || !slices.Equal(gotParts, wantParts) {
			t.Fatalf("trial %d %q: got (%q,%v) want (%q,%v)", trial, c.PassageText, gotParts, gotOK, wantParts, wantOK)
		}
	}
}

func TestFoldWithOffsetsTableParity(t *testing.T) {
	check := func(in string) {
		t.Helper()
		gotF, gotOff := foldWithOffsets(in)
		wantF, wantOff := legacyFoldWithOffsets(in)
		if gotF != wantF || !slices.Equal(gotOff, wantOff) {
			t.Fatalf("foldWithOffsets(%q) = (%q,%v), want (%q,%v)", in, gotF, gotOff, wantF, wantOff)
		}
	}
	for r := rune(0); r < 0x3400; r++ {
		check(string(r))
		check("A" + string(r) + "\u0301b")
	}
	for _, q := range stripParityQueries {
		check(q)
	}
}

var stripParityQueries = []string{
	"", "   ", "?!", "quels articles parlent de la réforme des retraites ?",
	"Quels articles parlent du Conseil Constitutionnel et de la loi immigration?",
	"QU’EST-CE QUE la taxe carbone européenne ?",
	"Qúels articles parlent des grèves SNCF en décembre",
	"what are the effects of inflation on housing?",
	"Which articles discuss the    lighthouse restoration project...",
	"how does the central bank respond to rising rates",
	"comment se déroule la grève",
	"le climat",
	"trouver les articles concernant les ́ incendies de forêt en Grèce",
	"what  ́accent detached mark story here",
	"what \xff broken bytes text query",
	"Œuvres d'art volées au musée",
	"quel est le bilan des inondations ?",
	"the the the",
	"pourquoi quand comment",
	"est-ce qu'il pleut à Paris demain",
	"y a-t-il des élections anticipées en Allemagne",
	"quelles depeches parlent des   manifestations agricoles ",
	"des — ",
}

func TestStripQueryBoilerplateSingleFoldParity(t *testing.T) {
	for _, q := range stripParityQueries {
		if got, want := stripQueryBoilerplate(q), legacyStripQueryBoilerplate(q); got != want {
			t.Fatalf("stripQueryBoilerplate(%q) = %q, want %q", q, got, want)
		}
	}
	rng := rand.New(rand.NewSource(2))
	pieces := []string{"quels articles parlent de ", "what are the ", "how ", "les ", "the ", "l'", "d'",
		"réforme ", "Grèves ", "SNCF ", "été ", " ", " ", " ", "́", "̀ ", "?", ".",
		"QU’EST-CE QUE ", "Œuvre ", "\xff", "日本 ", "inflation ", "x ", "—", "\n", "comment se ", "y a-t-il "}
	for trial := 0; trial < 20000; trial++ {
		var sb strings.Builder
		for k := rng.Intn(9); k > 0; k-- {
			sb.WriteString(pieces[rng.Intn(len(pieces))])
		}
		q := sb.String()
		if got, want := stripQueryBoilerplate(q), legacyStripQueryBoilerplate(q); got != want {
			t.Fatalf("trial %d stripQueryBoilerplate(%q) = %q, want %q", trial, q, got, want)
		}
	}
}

var (
	benchSinkF     float64
	benchSinkParts []string
	benchSinkS     string
)

func BenchmarkAsinhRRFLeg(b *testing.B) {
	cands := parityLeg(rand.New(rand.NewSource(3)), 200)
	st := computeLegStats(cands)
	spec := fusionSpec{Mode: fusionAsinhRRF, AsinhScale: 3, AsinhWeight: 0.7, AsinhK: 60}
	b.Run("legacy", func(b *testing.B) {
		for b.Loop() {
			for i, c := range cands {
				benchSinkF += legacyAsinhRRFScore(c.Score, i+1, st, spec)
			}
		}
	})
	b.Run("hoisted", func(b *testing.B) {
		for b.Loop() {
			for i, c := range cands {
				benchSinkF += normalizeLegScore(c.Score, i+1, st, spec)
			}
		}
	})
}

func BenchmarkSliceSourceRanges(b *testing.B) {
	ascii := quivrplugin.Candidate{
		PassageText:     "Coastal lighthouse restored\n\n" + strings.Repeat("The keeper logged every storm along the coast. ", 30),
		SourceSeparator: "\n\n",
	}
	ascii.SourceRanges = []quivrplugin.SourceRange{{PartKey: "title", Start: 0, End: 27}, {PartKey: "body", Start: 0, End: len(ascii.PassageText) - 29}}
	utf := quivrplugin.Candidate{
		PassageText:     "Réforme des retraites adoptée\n\n" + strings.Repeat("Les députés ont débattu jusqu'à l'aube à l'Assemblée. ", 30),
		SourceSeparator: "\n\n",
	}
	n := utf8.RuneCountInString(utf.PassageText)
	utf.SourceRanges = []quivrplugin.SourceRange{{PartKey: "title", Start: 0, End: 29}, {PartKey: "body", Start: 0, End: n - 31}}
	for _, tc := range []struct {
		name string
		c    quivrplugin.Candidate
	}{{"ascii", ascii}, {"utf8", utf}} {
		b.Run(tc.name+"/legacy", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				benchSinkParts, _ = legacySliceSourceRanges(tc.c)
			}
		})
		b.Run(tc.name+"/zerocopy", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				benchSinkParts, _ = sliceSourceRanges(tc.c)
			}
		})
	}
}

func BenchmarkStripQueryBoilerplate(b *testing.B) {
	queries := []string{
		"Quels articles parlent de la réforme des retraites adoptée par l'Assemblée nationale ?",
		"what are the effects of inflation on coastal housing markets?",
		"Qu’est-ce que la taxe carbone aux frontières de l'Union européenne",
	}
	b.Run("legacy", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			for _, q := range queries {
				benchSinkS = legacyStripQueryBoilerplate(q)
			}
		}
	})
	b.Run("singlefold", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			for _, q := range queries {
				benchSinkS = stripQueryBoilerplate(q)
			}
		}
	})
}
