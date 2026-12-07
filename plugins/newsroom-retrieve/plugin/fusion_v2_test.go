package plugin

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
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
