package plugin

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

func TestPureTextRegressionParityOnTextOnlyAndTextScopedSpaces(t *testing.T) {
	r := New()
	query := "Harbour strike\nWhat measures did port authorities announce?"

	textOnlyReq := &quivrplugin.SearchRequest{
		Profile: "default",
		Round:   1,
		Limit:   10,
		Spaces: []quivrplugin.SearchSpace{{
			ID:              "sp_text",
			Role:            "served",
			Indexes:         []string{"text"},
			QueryModalities: []string{"text"},
		}},
	}
	textOnlyReq.Query.Text = query
	textOnlyReq.Query.Mode = "hybrid"

	ansTextOnly, err := r.Search(context.Background(), textOnlyReq)
	if err != nil {
		t.Fatal(err)
	}
	if len(ansTextOnly.Requests) != 4 {
		t.Fatalf("expected exact 4 pure-text legs (dense, dense_view, bm25, lex_view), got %d: %+v", len(ansTextOnly.Requests), ansTextOnly.Requests)
	}
	for i, cr := range ansTextOnly.Requests {
		if cr.Filter != nil {
			t.Fatalf("expected no modality filter on pure-text leg %d: %+v", i, cr)
		}
		if cr.QueryBlobID != "" {
			t.Fatalf("expected no query_blob_id on pure-text leg %d: %+v", i, cr)
		}
	}

	// Mixed multimodal space with scope.modalities=["text"] must stay byte-for-byte
	// identical to the pure-text request plan (no visual leg, no prefix applied).
	textScopedReq := &quivrplugin.SearchRequest{
		Profile:       "default",
		Round:         1,
		Limit:         10,
		Configuration: json.RawMessage(`{"visual_query_prefix":"photo of ","visual_dense_k":50}`),
		Spaces: []quivrplugin.SearchSpace{{
			ID:              "sp_text",
			Role:            "served",
			Indexes:         []string{"text", "image"},
			QueryModalities: []string{"text", "image"},
		}},
	}
	textScopedReq.Query.Text = query
	textScopedReq.Query.Mode = "hybrid"
	textScopedReq.Scope.Modalities = []string{"text"}

	ansScoped, err := r.Search(context.Background(), textScopedReq)
	if err != nil {
		t.Fatal(err)
	}
	rawA, _ := json.Marshal(ansTextOnly.Requests)
	rawB, _ := json.Marshal(ansScoped.Requests)
	if !bytes.Equal(rawA, rawB) {
		t.Fatalf("expected scope.modalities=[text] to match pure-text Round-1 legs byte-for-byte:\ntext-only: %s\ntext-scoped: %s", rawA, rawB)
	}

	// Round-2 scoring parity: pure-text pool produces identical scores and legacy explanation.
	served := []quivrplugin.ServedRequest{
		{
			Round:        1,
			RequestIndex: 0,
			Request:      ansTextOnly.Requests[0],
			Candidates: []quivrplugin.Candidate{
				{SegmentID: "s1", RecordID: "r1", PartKey: "body", Start: 0, Text: "Harbour strike closes port.", Title: "Harbour strike", Modality: "text", Score: 0.90},
				{SegmentID: "s2", RecordID: "r2", PartKey: "body", Start: 0, Text: "Regional bus schedule.", Title: "Transit", Modality: "text", Score: 0.60},
			},
		},
		{
			Round:        1,
			RequestIndex: 2,
			Request:      ansTextOnly.Requests[2],
			Candidates: []quivrplugin.Candidate{
				{SegmentID: "s1", RecordID: "r1", PartKey: "body", Start: 0, Text: "Harbour strike closes port.", Title: "Harbour strike", Modality: "text", Score: 14.0},
				{SegmentID: "s2", RecordID: "r2", PartKey: "body", Start: 0, Text: "Regional bus schedule.", Title: "Transit", Modality: "text", Score: 2.0},
			},
		},
	}
	r2Default := &quivrplugin.SearchRequest{Profile: "default", Round: 2, Limit: 5, Spaces: textOnlyReq.Spaces, Served: served}
	r2Default.Query.Text = query
	r2Default.Query.Mode = "hybrid"
	r2None := &quivrplugin.SearchRequest{
		Profile:       "default",
		Round:         2,
		Limit:         5,
		Configuration: json.RawMessage(`{"modality_calibration":"none"}`),
		Spaces:        textOnlyReq.Spaces,
		Served:        served,
	}
	r2None.Query.Text = query
	r2None.Query.Mode = "hybrid"

	rankDef, err := r.Search(context.Background(), r2Default)
	if err != nil {
		t.Fatal(err)
	}
	rankNone, err := r.Search(context.Background(), r2None)
	if err != nil {
		t.Fatal(err)
	}
	if len(rankDef.Ranking) != len(rankNone.Ranking) {
		t.Fatalf("ranking length mismatch: %d vs %d", len(rankDef.Ranking), len(rankNone.Ranking))
	}
	for i := range rankDef.Ranking {
		if rankDef.Ranking[i] != rankNone.Ranking[i] {
			t.Fatalf("pure-text ranking hit %d differed under default vs none calibration: %+v vs %+v", i, rankDef.Ranking[i], rankNone.Ranking[i])
		}
		if strings.Contains(rankDef.Ranking[i].Explanation, "cal=") {
			t.Fatalf("pure-text explanation must remain unchanged, got %q", rankDef.Ranking[i].Explanation)
		}
	}
}

func TestImageToImagePathUsesQueryBlobIDSkipsBM25AndRerank(t *testing.T) {
	var rerankCalls atomic.Int32
	rerankSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rerankCalls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer rerankSrv.Close()

	ret := retriever{client: rerankSrv.Client()}
	spaces := []quivrplugin.SearchSpace{
		{ID: "sp_text_only", Role: "served", Indexes: []string{"text"}, QueryModalities: []string{"text"}},
		{ID: "sp_eval_img", Role: "evaluation", Indexes: []string{"image"}, QueryModalities: []string{"text", "image"}},
		{ID: "sp_served_mm", Role: "served", Indexes: []string{"text", "image"}, QueryModalities: []string{"text", "image"}},
	}

	// Round 1: prefers role==served space declaring "image" in query_modalities.
	r1 := &quivrplugin.SearchRequest{
		Profile:       "deep",
		Round:         1,
		Limit:         10,
		Configuration: json.RawMessage(fmt.Sprintf(`{"rerank_endpoint":%q,"visual_query_prefix":"photo of "}`, rerankSrv.URL)),
		Spaces:        spaces,
	}
	r1.Query.Modality = "image"
	r1.Query.BlobID = "blob_img_42"
	r1.Query.Mode = "hybrid"

	ans1, err := ret.Search(context.Background(), r1)
	if err != nil {
		t.Fatal(err)
	}
	if len(ans1.Requests) != 1 {
		t.Fatalf("expected exactly 1 near_vector leg (zero BM25, zero expansion), got %d: %+v", len(ans1.Requests), ans1.Requests)
	}
	cr := ans1.Requests[0]
	if cr.Primitive != quivrplugin.PrimitiveNearVector || cr.Space != "sp_served_mm" || cr.QueryBlobID != "blob_img_42" || cr.QueryText != "" {
		t.Fatalf("unexpected image->image request: %+v", cr)
	}
	if cr.Filter == nil || !slices.Equal(cr.Filter.Modalities, []string{"image"}) || cr.Filter.ExcludeRegionLabels != nil {
		t.Fatalf("expected filter.modalities=[image] keeping crops for image->image, got %+v", cr.Filter)
	}

	// Scope restricting away from image (e.g. image->text) must not emit invalid filter.modalities=[image].
	r1TextScope := *r1
	r1TextScope.Scope.Modalities = []string{"text"}
	ans1TextScope, err := ret.Search(context.Background(), &r1TextScope)
	if err != nil {
		t.Fatal(err)
	}
	if ans1TextScope.Requests[0].Filter != nil {
		t.Fatalf("expected no image filter when scope.modalities=[text], got %+v", ans1TextScope.Requests[0].Filter)
	}

	// Missing image-query space returns terminal error.
	r1NoSpace := *r1
	r1NoSpace.Spaces = []quivrplugin.SearchSpace{{ID: "sp_text_only", Role: "served", Indexes: []string{"text"}, QueryModalities: []string{"text"}}}
	if _, err := ret.Search(context.Background(), &r1NoSpace); err == nil {
		t.Fatal("expected terminal error when no space supports image queries")
	} else {
		var se *quivrplugin.SearchError
		if !errors.As(err, &se) || se.Code != "missing_image_space" {
			t.Fatalf("expected missing_image_space SearchError, got %v", err)
		}
	}

	// Round 2: deduplicates by record keeping best visual score and skips reranker.
	r2 := &quivrplugin.SearchRequest{
		Profile:       "deep",
		Round:         2,
		Limit:         5,
		Configuration: json.RawMessage(fmt.Sprintf(`{"rerank_endpoint":%q}`, rerankSrv.URL)),
		Spaces:        spaces,
		Served: []quivrplugin.ServedRequest{{
			Round:        1,
			RequestIndex: 0,
			Request:      cr,
			Candidates: []quivrplugin.Candidate{
				{SegmentID: "img_rec1_cropA", RecordID: "rec_img_1", PartKey: "image", Modality: "image", Score: 0.72},
				{SegmentID: "img_rec2_full", RecordID: "rec_img_2", PartKey: "image", Modality: "image", Score: 0.91},
				{SegmentID: "img_rec1_cropB", RecordID: "rec_img_1", PartKey: "image", Modality: "image", Score: 0.86},
			},
		}},
	}
	r2.Query.Modality = "image"
	r2.Query.BlobID = "blob_img_42"
	r2.Query.Mode = "hybrid"

	ans2, err := ret.Search(context.Background(), r2)
	if err != nil {
		t.Fatal(err)
	}
	if rerankCalls.Load() != 0 {
		t.Fatalf("expected 0 reranker calls on image->image query, got %d", rerankCalls.Load())
	}
	if len(ans2.Ranking) != 2 {
		t.Fatalf("expected 2 deduplicated visual hits, got %d: %+v", len(ans2.Ranking), ans2.Ranking)
	}
	if ans2.Ranking[0].SegmentID != "img_rec2_full" || ans2.Ranking[1].SegmentID != "img_rec1_cropB" {
		t.Fatalf("unexpected image->image ranking order: %+v", ans2.Ranking)
	}
	if ans2.Ranking[0].Score != 0.91 || ans2.Ranking[1].Score != 0.86 {
		t.Fatalf("unexpected visual scores: %+v", ans2.Ranking)
	}

	r1.Profile, r2.Profile = "fast", "fast"
	fastPlan, err := ret.Search(t.Context(), r1)
	if err != nil || !reflect.DeepEqual(fastPlan.Requests, ans1.Requests) {
		t.Fatalf("fast image query plan = %+v (%v), want %+v", fastPlan, err, ans1.Requests)
	}
	fastRank, err := ret.Search(t.Context(), r2)
	if err != nil || !slices.Equal(fastRank.Ranking, ans2.Ranking) {
		t.Fatalf("fast image ranking = %+v (%v), want %+v", fastRank, err, ans2.Ranking)
	}
}

func TestTextToImagePathAppliesPrefixWithoutDoublePrefixingAndSupportsSkipRerank(t *testing.T) {
	// Unit-check prefix edge cases directly.
	if got := applyVisualQueryPrefix("red lighthouse", "photo of "); got != "photo of red lighthouse" {
		t.Fatalf("expected prefix applied, got %q", got)
	}
	if got := applyVisualQueryPrefix("red lighthouse", "photo of"); got != "photo of red lighthouse" {
		t.Fatalf("expected space inserted when prefix lacks trailing space, got %q", got)
	}
	if got := applyVisualQueryPrefix("Photo of red lighthouse", "photo of "); got != "Photo of red lighthouse" {
		t.Fatalf("expected case-insensitive prefix skip, got %q", got)
	}
	if got := applyVisualQueryPrefix("PHOTO OF red lighthouse", "photo of"); got != "PHOTO OF red lighthouse" {
		t.Fatalf("expected case-insensitive prefix skip without trailing space, got %q", got)
	}
	if got := applyVisualQueryPrefix("photographer at work", "photo"); got != "photo photographer at work" {
		t.Fatalf("expected word-boundary guard on prefix without trailing space, got %q", got)
	}

	var rerankCalls atomic.Int32
	rerankSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rerankCalls.Add(1)
		var body struct {
			Texts []string `json:"texts"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		out := make([]map[string]any, len(body.Texts))
		for i := range body.Texts {
			out[i] = map[string]any{"index": i, "score": 0.5, "raw_score": float64(i)}
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	defer rerankSrv.Close()

	ret := retriever{client: rerankSrv.Client()}
	spaces := []quivrplugin.SearchSpace{{
		ID:              "sp_mm",
		Role:            "served",
		Indexes:         []string{"text", "image"},
		QueryModalities: []string{"text", "image"},
	}}

	// Round 1 with scope.modalities=["image"] and visual_query_prefix="photo of ".
	r1 := &quivrplugin.SearchRequest{
		Profile:       "deep",
		Round:         1,
		Limit:         10,
		Configuration: json.RawMessage(`{"visual_query_prefix":"photo of ","rerank_visual_mode":"skip_rerank"}`),
		Spaces:        spaces,
	}
	r1.Query.Text = "golden bridge at sunset"
	r1.Query.Mode = "hybrid"
	r1.Scope.Modalities = []string{"image"}

	ans1, err := ret.Search(context.Background(), r1)
	if err != nil {
		t.Fatal(err)
	}
	if len(ans1.Requests) != 2 {
		t.Fatalf("expected 2 legs (visual near_vector + bm25), got %d: %+v", len(ans1.Requests), ans1.Requests)
	}
	if ans1.Requests[0].Primitive != quivrplugin.PrimitiveNearVector ||
		ans1.Requests[0].QueryText != "photo of golden bridge at sunset" ||
		ans1.Requests[0].Filter == nil || !slices.Equal(ans1.Requests[0].Filter.Modalities, []string{"image"}) ||
		!slices.Equal(ans1.Requests[0].Filter.ExcludeRegionLabels, []string{"visual_crop_tl", "visual_crop_tr", "visual_crop_bl", "visual_crop_br"}) {
		t.Fatalf("unexpected visual near_vector leg (want image filter excluding crop regions): %+v", ans1.Requests[0])
	}
	if ans1.Requests[1].Primitive != quivrplugin.PrimitiveBM25 || strings.HasPrefix(ans1.Requests[1].QueryText, "photo of") {
		t.Fatalf("expected unprefixed BM25 leg for captions/EXIF, got %+v", ans1.Requests[1])
	}

	// Already-prefixed query must not double-prefix.
	r1Prefixed := *r1
	r1Prefixed.Query.Text = "Photo of golden bridge at sunset"
	ans1Prefixed, err := ret.Search(context.Background(), &r1Prefixed)
	if err != nil {
		t.Fatal(err)
	}
	if ans1Prefixed.Requests[0].QueryText != "Photo of golden bridge at sunset" {
		t.Fatalf("double-prefixed visual query: %q", ans1Prefixed.Requests[0].QueryText)
	}

	// Round 2 with empty BM25 + rerank_visual_mode="skip_rerank": ranks cleanly with 0 reranker calls.
	r2 := &quivrplugin.SearchRequest{
		Profile:       "deep",
		Round:         2,
		Limit:         5,
		Configuration: json.RawMessage(fmt.Sprintf(`{"rerank_endpoint":%q,"visual_query_prefix":"photo of ","rerank_visual_mode":"skip_rerank"}`, rerankSrv.URL)),
		Spaces:        spaces,
		Served: []quivrplugin.ServedRequest{
			{
				Round:        1,
				RequestIndex: 0,
				Request:      ans1.Requests[0],
				Candidates: []quivrplugin.Candidate{
					{SegmentID: "img_1", RecordID: "rec_img_1", PartKey: "image", Modality: "image", Text: "Long photo caption describing the golden bridge over the estuary at sunset.", Score: 0.71},
					{SegmentID: "img_2", RecordID: "rec_img_2", PartKey: "image", Modality: "image", Text: "Harbour skyline in morning fog with container cranes along the pier.", Score: 0.58},
				},
			},
			{
				Round:        1,
				RequestIndex: 1,
				Request:      ans1.Requests[1],
				Candidates:   nil,
			},
		},
	}
	r2.Query.Text = "golden bridge at sunset"
	r2.Query.Mode = "hybrid"
	r2.Scope.Modalities = []string{"image"}

	ans2, err := ret.Search(context.Background(), r2)
	if err != nil {
		t.Fatal(err)
	}
	if rerankCalls.Load() != 0 {
		t.Fatalf("expected 0 reranker calls when rerank_visual_mode=skip_rerank on image-only scope, got %d", rerankCalls.Load())
	}
	if len(ans2.Ranking) != 2 || ans2.Ranking[0].SegmentID != "img_1" || ans2.Ranking[1].SegmentID != "img_2" {
		t.Fatalf("unexpected Text->Image ranking: %+v", ans2.Ranking)
	}
}

func TestTextToMixedEmitsVisualLegAndMinMaxCalibrationLiftsTopImageAboveWeakText(t *testing.T) {
	r := New()
	mmSpaces := []quivrplugin.SearchSpace{{
		ID:              "sp_gemma2",
		Role:            "served",
		Indexes:         []string{"text", "image"},
		QueryModalities: []string{"text", "image"},
	}}

	// Round 1: unconstrained scope + served space indexing "image" emits dedicated visual_dense leg.
	r1 := &quivrplugin.SearchRequest{
		Profile:       "default",
		Round:         1,
		Limit:         10,
		Configuration: json.RawMessage(`{"visual_dense_k":45,"visual_query_prefix":"photo of "}`),
		Spaces:        mmSpaces,
	}
	r1.Query.Text = "coastal lighthouse"
	r1.Query.Mode = "hybrid"

	ans1, err := r.Search(context.Background(), r1)
	if err != nil {
		t.Fatal(err)
	}
	if len(ans1.Requests) != 3 {
		t.Fatalf("expected 3 legs (text dense, bm25, visual dense), got %d: %+v", len(ans1.Requests), ans1.Requests)
	}
	if ans1.Requests[0].QueryText != "coastal lighthouse" || ans1.Requests[0].Filter != nil {
		t.Fatalf("text dense leg must remain unprefixed and unfiltered: %+v", ans1.Requests[0])
	}
	if ans1.Requests[1].Primitive != quivrplugin.PrimitiveBM25 || ans1.Requests[1].QueryText != "coastal lighthouse" {
		t.Fatalf("bm25 leg must remain unprefixed: %+v", ans1.Requests[1])
	}
	visLeg := ans1.Requests[2]
	if visLeg.Primitive != quivrplugin.PrimitiveNearVector ||
		visLeg.Space != "sp_gemma2" ||
		visLeg.K != 45 ||
		visLeg.QueryText != "photo of coastal lighthouse" ||
		visLeg.Filter == nil || !slices.Equal(visLeg.Filter.Modalities, []string{"image"}) {
		t.Fatalf("unexpected dedicated visual_dense leg: %+v", visLeg)
	}

	// Setting visual_dense_k=0 disables the extra visual leg.
	r1Disabled := *r1
	r1Disabled.Configuration = json.RawMessage(`{"visual_dense_k":0}`)
	ans1Disabled, err := r.Search(context.Background(), &r1Disabled)
	if err != nil {
		t.Fatal(err)
	}
	if len(ans1Disabled.Requests) != 2 {
		t.Fatalf("expected visual_dense_k=0 to omit extra visual leg, got %d: %+v", len(ans1Disabled.Requests), ans1Disabled.Requests)
	}

	// Round 2: per-modality min-max calibration lifts 0.70-cosine top-of-image
	// above 0.78-cosine weak text hit when 0.90 is top-of-text!
	served := []quivrplugin.ServedRequest{
		{
			Round:        1,
			RequestIndex: 0,
			Request:      ans1.Requests[0],
			Candidates: []quivrplugin.Candidate{
				{SegmentID: "txt_strong", RecordID: "rec_txt_strong", PartKey: "body", Start: 0, Title: "Coastal lighthouse restored", Text: "Engineers restored the historic coastal lighthouse.", Modality: "text", Score: 0.90},
				{SegmentID: "txt_weak", RecordID: "rec_txt_weak", PartKey: "body", Start: 0, Title: "Shipping tariff bulletin", Text: "Port fees adjusted for winter freight traffic.", Modality: "text", Score: 0.78},
				{SegmentID: "txt_floor", RecordID: "rec_txt_floor", PartKey: "body", Start: 0, Title: "Inland rail update", Text: "Regional train timetable published.", Modality: "text", Score: 0.72},
			},
		},
		{
			Round:        1,
			RequestIndex: 1,
			Request:      ans1.Requests[1],
			Candidates: []quivrplugin.Candidate{
				{SegmentID: "txt_strong", RecordID: "rec_txt_strong", PartKey: "body", Start: 0, Title: "Coastal lighthouse restored", Text: "Engineers restored the historic coastal lighthouse.", Modality: "text", Score: 12.0},
				{SegmentID: "txt_weak", RecordID: "rec_txt_weak", PartKey: "body", Start: 0, Title: "Shipping tariff bulletin", Text: "Port fees adjusted for winter freight traffic.", Modality: "text", Score: 1.0},
			},
		},
		{
			Round:        1,
			RequestIndex: 2,
			Request:      visLeg,
			Candidates: []quivrplugin.Candidate{
				{SegmentID: "img_top", RecordID: "rec_img_top", PartKey: "image", Modality: "image", Score: 0.70},
				{SegmentID: "img_mid", RecordID: "rec_img_mid", PartKey: "image", Modality: "image", Score: 0.60},
				{SegmentID: "img_low", RecordID: "rec_img_low", PartKey: "image", Modality: "image", Score: 0.50},
			},
		},
	}

	r2MinMax := &quivrplugin.SearchRequest{
		Profile:       "default",
		Round:         2,
		Limit:         6,
		Configuration: json.RawMessage(`{"visual_dense_k":45,"visual_query_prefix":"photo of ","modality_calibration":"minmax"}`),
		Spaces:        mmSpaces,
		Served:        served,
	}
	r2MinMax.Query.Text = "coastal lighthouse"
	r2MinMax.Query.Mode = "hybrid"

	ansMinMax, err := r.Search(context.Background(), r2MinMax)
	if err != nil {
		t.Fatal(err)
	}
	posOf := func(hits []quivrplugin.RankedHit, id string) int {
		for i, h := range hits {
			if h.SegmentID == id {
				return i
			}
		}
		return -1
	}
	imgPos := posOf(ansMinMax.Ranking, "img_top")
	weakTextPos := posOf(ansMinMax.Ranking, "txt_weak")
	strongTextPos := posOf(ansMinMax.Ranking, "txt_strong")
	if strongTextPos != 0 || imgPos <= 0 || weakTextPos < 0 || imgPos >= weakTextPos {
		t.Fatalf("expected minmax calibration order txt_strong < img_top < txt_weak, got %+v", ansMinMax.Ranking)
	}
	if !strings.Contains(ansMinMax.Ranking[imgPos].Explanation, "cal=minmax") {
		t.Fatalf("expected cal=minmax explanation tag, got %q", ansMinMax.Ranking[imgPos].Explanation)
	}

	// Contrast with modality_calibration="none": 0.78 weak text beats 0.70 image due to cosine gap.
	r2None := *r2MinMax
	r2None.Configuration = json.RawMessage(`{"visual_dense_k":45,"visual_query_prefix":"photo of ","modality_calibration":"none"}`)
	ansNone, err := r.Search(context.Background(), &r2None)
	if err != nil {
		t.Fatal(err)
	}
	if posOf(ansNone.Ranking, "txt_weak") >= posOf(ansNone.Ranking, "img_top") {
		t.Fatalf("expected modality_calibration=none to rank raw 0.78 text above 0.70 image, got %+v", ansNone.Ranking)
	}

	// Edge cases: single-image bucket (n==1) and flat equal-score image bucket guard against div-by-zero.
	for _, tc := range []struct {
		name   string
		images []quivrplugin.Candidate
	}{
		{"single_image_bucket", []quivrplugin.Candidate{{SegmentID: "img_only", RecordID: "rec_img_only", PartKey: "image", Modality: "image", Score: 0.70}}},
		{"equal_score_image_bucket", []quivrplugin.Candidate{
			{SegmentID: "img_eq1", RecordID: "rec_img_eq1", PartKey: "image", Modality: "image", Score: 0.65},
			{SegmentID: "img_eq2", RecordID: "rec_img_eq2", PartKey: "image", Modality: "image", Score: 0.65},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			servedEdge := []quivrplugin.ServedRequest{
				served[0],
				{Round: 1, RequestIndex: 2, Request: visLeg, Candidates: tc.images},
			}
			reqEdge := *r2MinMax
			reqEdge.Served = servedEdge
			ansEdge, err := r.Search(context.Background(), &reqEdge)
			if err != nil {
				t.Fatal(err)
			}
			for _, h := range ansEdge.Ranking {
				if h.Score != h.Score { // NaN guard
					t.Fatalf("NaN score in %s: %+v", tc.name, ansEdge.Ranking)
				}
			}
			if posOf(ansEdge.Ranking, tc.images[0].SegmentID) >= posOf(ansEdge.Ranking, "txt_weak") {
				t.Fatalf("%s: expected top image to lift above weak text hit, got %+v", tc.name, ansEdge.Ranking)
			}
		})
	}
}

func TestRerankVisualModePreserveRankKeepsVisualSlotsAndMonotonicity(t *testing.T) {
	var sentDocs []string
	var calls atomic.Int32
	rerankSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var body struct {
			Texts []string `json:"texts"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		sentDocs = append([]string(nil), body.Texts...)
		// Reverse the text ranking: later docs get higher raw logits.
		out := make([]map[string]any, len(body.Texts))
		for i := range body.Texts {
			raw := float64(i+1) * 2.0
			out[i] = map[string]any{"index": i, "score": 0.5, "raw_score": raw}
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	defer rerankSrv.Close()

	ret := retriever{client: rerankSrv.Client()}
	mmSpaces := []quivrplugin.SearchSpace{{
		ID:              "sp_gemma2",
		Role:            "served",
		Indexes:         []string{"text", "image"},
		QueryModalities: []string{"text", "image"},
	}}

	// Build a mixed pool whose Stage-1 order places pure-visual images at slots 1 and 4:
	//   txt_A (dense=1.00 + title_lead=0.12 -> 1.12) -> slot 0
	//   img_1 (dense=1.00                   -> 1.00) -> slot 1 (pure visual!)
	//   txt_B (dense=0.80                   -> 0.80) -> slot 2
	//   txt_C (dense=0.60                   -> 0.60) -> slot 3
	//   img_2 (dense=0.526                  -> 0.526)-> slot 4 (pure visual!)
	//   txt_D (dense=0.10                   -> 0.10) -> slot 5
	//   txt_E (dense=0.00                   -> 0.00) -> slot 6
	//   img_floor (dense=0.00               -> 0.00) -> slot 7
	served := []quivrplugin.ServedRequest{
		{
			Round:        1,
			RequestIndex: 0,
			Request:      quivrplugin.CandidateRequest{Primitive: quivrplugin.PrimitiveNearVector, QueryText: "harbour cranes", Space: "sp_gemma2", K: 100},
			Candidates: []quivrplugin.Candidate{
				{SegmentID: "txt_A", RecordID: "rec_txt_A", PartKey: "body", Start: 0, Title: "Harbour cranes installed", Text: "Full newsroom dispatch A about container terminals.", Modality: "text", Score: 0.90},
				{SegmentID: "txt_B", RecordID: "rec_txt_B", PartKey: "body", Start: 0, Title: "Article B", Text: "Full newsroom dispatch B about maritime freight.", Modality: "text", Score: 0.86},
				{SegmentID: "txt_C", RecordID: "rec_txt_C", PartKey: "body", Start: 0, Title: "Article C", Text: "Full newsroom dispatch C about port logistics.", Modality: "text", Score: 0.82},
				{SegmentID: "txt_D", RecordID: "rec_txt_D", PartKey: "body", Start: 0, Title: "Article D", Text: "Full newsroom dispatch D about port operations.", Modality: "text", Score: 0.72},
				{SegmentID: "txt_E", RecordID: "rec_txt_E", PartKey: "body", Start: 0, Title: "Article E", Text: "Full newsroom dispatch E filler floor.", Modality: "text", Score: 0.70},
			},
		},
		{
			Round:        1,
			RequestIndex: 1,
			Request: quivrplugin.CandidateRequest{
				Primitive: quivrplugin.PrimitiveNearVector,
				QueryText: "harbour cranes",
				Space:     "sp_gemma2",
				K:         50,
				Filter:    &quivrplugin.CandidateFilter{Modalities: []string{"image"}},
			},
			Candidates: []quivrplugin.Candidate{
				{SegmentID: "img_1", RecordID: "rec_img_1", PartKey: "image", Title: "IMG_001.jpg", Text: "", Modality: "image", Score: 0.69},
				{SegmentID: "img_2", RecordID: "rec_img_2", PartKey: "image", Title: "", Text: "", Modality: "image", Score: 0.60},
				{SegmentID: "img_floor", RecordID: "rec_img_floor", PartKey: "image", Title: "", Text: "", Modality: "image", Score: 0.50},
			},
		},
	}

	req := &quivrplugin.SearchRequest{
		Profile: "deep",
		Round:   2,
		Limit:   6,
		Configuration: json.RawMessage(fmt.Sprintf(`{
			"rerank_endpoint": %q,
			"rerank_parallel_requests": 1,
			"rerank_visual_mode": "preserve_rank",
			"title_lead_weight": 0.12,
			"dense_view_mode": "none",
			"lexical_view_mode": "none"
		}`, rerankSrv.URL)),
		Spaces: mmSpaces,
		Served: served,
	}
	req.Query.Text = "harbour cranes"
	req.Query.Mode = "semantic"

	ans, err := ret.Search(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 reranker call for text candidates only, got %d", calls.Load())
	}
	if len(sentDocs) != 5 {
		t.Fatalf("expected only the 5 text docs sent to reranker (0 pure-visual images), got %d: %v", len(sentDocs), sentDocs)
	}
	for _, doc := range sentDocs {
		if strings.Contains(doc, "IMG_001.jpg") || doc == "" {
			t.Fatalf("pure-visual image leaked into text reranker batch: %q", doc)
		}
	}

	// Verify exact slot preservation: img_1 remains at slot 1, img_2 remains at slot 4,
	// while text candidates are reranked into reversed order around them!
	wantOrder := []string{"txt_E", "img_1", "txt_D", "txt_C", "img_2", "txt_B"}
	if len(ans.Ranking) != len(wantOrder) {
		t.Fatalf("expected %d hits, got %d: %+v", len(wantOrder), len(ans.Ranking), ans.Ranking)
	}
	for i, wantID := range wantOrder {
		if ans.Ranking[i].SegmentID != wantID {
			t.Fatalf("slot %d: got %q, want %q (full ranking: %+v)", i, ans.Ranking[i].SegmentID, wantID, ans.Ranking)
		}
		if i > 0 && ans.Ranking[i].Score > ans.Ranking[i-1].Score {
			t.Fatalf("ranking score not monotonic at slot %d: %f > %f (%+v)", i, ans.Ranking[i].Score, ans.Ranking[i-1].Score, ans.Ranking)
		}
	}
	if !strings.Contains(ans.Ranking[1].Explanation, "visual=preserved") || !strings.Contains(ans.Ranking[4].Explanation, "visual=preserved") {
		t.Fatalf("expected visual=preserved explanation on pinned slots, got %q and %q", ans.Ranking[1].Explanation, ans.Ranking[4].Explanation)
	}

	// Contrast with rerank_visual_mode="rerank_all": all 8 candidates (including pure-visual images) go to reranker.
	calls.Store(0)
	sentDocs = nil
	reqAll := *req
	reqAll.Configuration = json.RawMessage(fmt.Sprintf(`{
		"rerank_endpoint": %q,
		"rerank_parallel_requests": 1,
		"rerank_visual_mode": "rerank_all",
		"title_lead_weight": 0,
		"dense_view_mode": "none",
		"lexical_view_mode": "none"
	}`, rerankSrv.URL))
	if _, err := ret.Search(context.Background(), &reqAll); err != nil {
		t.Fatal(err)
	}
	if len(sentDocs) != 8 {
		t.Fatalf("expected rerank_all to send all 8 docs to reranker, got %d", len(sentDocs))
	}

	// All-visual pool under preserve_rank makes 0 HTTP calls to the text reranker.
	calls.Store(0)
	reqOnlyImg := *req
	reqOnlyImg.Served = []quivrplugin.ServedRequest{served[1]}
	ansOnlyImg, err := ret.Search(context.Background(), &reqOnlyImg)
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 0 {
		t.Fatalf("expected 0 reranker calls for all-visual pool under preserve_rank, got %d", calls.Load())
	}
	if len(ansOnlyImg.Ranking) != 3 || ansOnlyImg.Ranking[0].SegmentID != "img_1" {
		t.Fatalf("unexpected all-visual ranking: %+v", ansOnlyImg.Ranking)
	}
}

func TestMultimodalManifestSchemaAndProtocolRoundTrip(t *testing.T) {
	secretBytes := []byte("0123456789abcdef0123456789abcdef")
	secretB64 := base64.RawURLEncoding.EncodeToString(secretBytes)
	t.Setenv(quivrplugin.EnvSigningKeys, fmt.Sprintf(`{"active":"k1","keys":[{"id":"k1","secret":%q,"not_before":0,"not_after":0}]}`, secretB64))
	sign := func(method, target string, body []byte) string {
		now := time.Now().Unix()
		sum := sha256.Sum256(body)
		hdrJSON, _ := json.Marshal(map[string]string{"alg": "HS256", "typ": "quivr-engine+jwt", "kid": "k1"})
		claimsJSON, _ := json.Marshal(map[string]any{
			"aud":          "newsroom.retrieve",
			"plugin_id":    "newsroom.retrieve",
			"contribution": "retrieval",
			"method":       method,
			"target":       target,
			"iat":          now,
			"exp":          now + 30,
			"body_sha256":  hex.EncodeToString(sum[:]),
		})
		unsigned := base64.RawURLEncoding.EncodeToString(hdrJSON) + "." + base64.RawURLEncoding.EncodeToString(claimsJSON)
		mac := hmac.New(sha256.New, secretBytes)
		_, _ = mac.Write([]byte(unsigned))
		return "Bearer " + unsigned + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	}

	p, err := quivrplugin.New("../quivr-plugin.yaml")
	if err != nil {
		t.Fatalf("load v0.3.0 manifest: %v", err)
	}
	if err := p.Retrieval(New()); err != nil {
		t.Fatal(err)
	}
	h, err := p.Handler()
	if err != nil {
		t.Fatal(err)
	}

	post := func(payload map[string]any) *httptest.ResponseRecorder {
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		const target = "/v0/contributions/retrieval/search"
		req := httptest.NewRequest(http.MethodPost, target, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", sign(http.MethodPost, target, raw))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	mmSpace := map[string]any{
		"id":               "sp_gemma2",
		"owner":            map[string]any{"kind": "engine"},
		"model":            "google/embeddinggemma-2",
		"dimensions":       768,
		"metric":           "cosine",
		"indexes":          []string{"text", "image"},
		"query_modalities": []string{"text", "image"},
		"role":             "served",
		"coverage":         map[string]any{"segments": 100, "total": 100},
	}

	// 1. Valid Image->Image Round 1 passes SDK 0.23 multimodal request + response schema validation.
	recImg := post(map[string]any{
		"invocation_id":   "inv_img_r1",
		"contribution":    "retrieval",
		"organization_id": "org_1",
		"configuration": map[string]any{
			"visual_dense_k":       50,
			"visual_query_prefix":  "photo of ",
			"modality_calibration": "minmax",
			"rerank_visual_mode":   "preserve_rank",
		},
		"profile": "default",
		"round":   1,
		"query":   map[string]any{"modality": "image", "blob_id": "blob_abc123", "mode": "hybrid"},
		"limit":   10,
		"scope":   map[string]any{"corpus_ids": []string{"c1"}},
		"spaces":  []map[string]any{mmSpace},
		"served":  []any{},
	})
	if recImg.Code != http.StatusOK {
		t.Fatalf("expected HTTP 200 for valid 0.23 image->image Round 1, got %d: %s", recImg.Code, recImg.Body.String())
	}

	// 2. Valid Text->Mixed Round 1 with omitted new keys (defaults) passes SDK 0.23 validation.
	recMixed := post(map[string]any{
		"invocation_id":   "inv_mixed_r1",
		"contribution":    "retrieval",
		"organization_id": "org_1",
		"configuration":   map[string]any{},
		"profile":         "default",
		"round":           1,
		"query":           map[string]any{"text": "red lighthouse", "mode": "hybrid"},
		"limit":           10,
		"scope":           map[string]any{"corpus_ids": []string{"c1"}},
		"spaces":          []map[string]any{mmSpace},
		"served":          []any{},
	})
	if recMixed.Code != http.StatusOK {
		t.Fatalf("expected HTTP 200 for valid 0.23 text->mixed Round 1, got %d: %s", recMixed.Code, recMixed.Body.String())
	}

	// 2b. The Stage-1 fusion and CARZ calibration keys are accepted by the manifest schema.
	recV2 := post(map[string]any{
		"invocation_id":   "inv_v2_r1",
		"contribution":    "retrieval",
		"organization_id": "org_1",
		"configuration": map[string]any{
			"fusion": "asinh_rrf", "asinh_scale": 3.0, "asinh_score_weight": 0.7, "photo_asinh_score_weight": 0.55, "photo_rrf_k": 20,
			"modality_calibration": "carz_moor", "carz_text_mu": 0.52, "carz_text_sigma": 0.045, "carz_image_mu": 0.53, "carz_image_sigma": 0.032,
			"moor_peakness_tau": 4.2, "moor_peakness_gamma": 0.7, "moor_gate_floor": 0.7,
			"rerank_photo_weight": 0.75, "rerank_photo_rich_runes": 160, "rerank_visual_protect_tau": 1.5, "rerank_visual_protect": 0.5,
			"entity_gate_strength": 0.5, "relevance_floor": -4.0, "relevance_cutoff_conf": 2.0, "relevance_cutoff_min_keep": 3,
		},
		"profile": "default",
		"round":   1,
		"query":   map[string]any{"text": "red lighthouse", "mode": "hybrid"},
		"limit":   10,
		"scope":   map[string]any{"corpus_ids": []string{"c1"}},
		"spaces":  []map[string]any{mmSpace},
		"served":  []any{},
	})
	if recV2.Code != http.StatusOK {
		t.Fatalf("expected HTTP 200 for fusion/CARZ configuration, got %d: %s", recV2.Code, recV2.Body.String())
	}
	for _, policy := range []string{"joint_15_20", "probe_cv"} {
		rec := post(map[string]any{
			"invocation_id":   "inv_gap_" + policy,
			"contribution":    "retrieval",
			"organization_id": "org_1",
			"configuration": map[string]any{
				"modality_calibration": "carz_moor_gap", "moor_delta_gap": 1.5, "rerank_depth_policy": policy,
				"rerank_bimodal_div_lambda": 0.5, "rerank_bimodal_gap_logits": 6.5, "rerank_bimodal_floor_logits": -5.5,
			},
			"profile": "default",
			"round":   1,
			"query":   map[string]any{"text": "red lighthouse", "mode": "hybrid"},
			"limit":   10,
			"scope":   map[string]any{"corpus_ids": []string{"c1"}},
			"spaces":  []map[string]any{mmSpace},
			"served":  []any{},
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("expected HTTP 200 for carz_moor_gap / %s configuration, got %d: %s", policy, rec.Code, rec.Body.String())
		}
	}

	// 3. Invalid multimodal config values rejected by manifest schema.
	for name, badCfg := range map[string]map[string]any{
		"bad_calibration": {"modality_calibration": "zscore"},
		"bad_fusion":      {"fusion": "bogus"},
		"zero_carz_sigma": {"carz_text_sigma": 0},
		"zero_asinh":      {"asinh_scale": 0},
		"bad_visual_mode": {"rerank_visual_mode": "unknown"},
		"bad_visual_k":    {"visual_dense_k": 401},
		"long_prefix":     {"visual_query_prefix": strings.Repeat("a", 65)},
		"bad_depth":       {"rerank_depth_policy": "map_turbo"},
		"delta_gap_high":  {"moor_delta_gap": 21},
		"lambda_high":     {"rerank_bimodal_div_lambda": 6},
		"gap_negative":    {"rerank_bimodal_gap_logits": -1},
		"floor_high":      {"rerank_bimodal_floor_logits": 21},
		"photo_chars_low": {"rerank_photo_max_chars": 199},
	} {
		recBad := post(map[string]any{
			"invocation_id":   "inv_bad_" + name,
			"contribution":    "retrieval",
			"organization_id": "org_1",
			"configuration":   badCfg,
			"profile":         "default",
			"round":           1,
			"query":           map[string]any{"text": "red lighthouse", "mode": "hybrid"},
			"limit":           10,
			"scope":           map[string]any{"corpus_ids": []string{"c1"}},
			"spaces":          []map[string]any{mmSpace},
			"served":          []any{},
		})
		if recBad.Code != http.StatusBadRequest {
			t.Fatalf("%s: expected HTTP 400 for invalid config %v, got %d: %s", name, badCfg, recBad.Code, recBad.Body.String())
		}
	}
}

func TestMultimodalReviewRegressions(t *testing.T) {
	// 1. Semantic Text->Image refuses an explicitly text-only served space
	//    instead of issuing a doomed image-filtered vector request, while
	//    still accepting a served space with unspecified (unknown) indexes.
	r := New()
	textOnlySpace := []quivrplugin.SearchSpace{{
		ID:              "sp_text_only",
		Role:            "served",
		Indexes:         []string{"text"},
		QueryModalities: []string{"text"},
	}}
	reqTextOnly := &quivrplugin.SearchRequest{Profile: "default", Round: 1, Limit: 5, Spaces: textOnlySpace}
	reqTextOnly.Query.Text = "coastal lighthouse"
	reqTextOnly.Query.Mode = "semantic"
	reqTextOnly.Scope.Modalities = []string{"image"}
	if _, err := r.Search(context.Background(), reqTextOnly); err == nil {
		t.Fatal("expected missing_served_space error for semantic image search on explicitly text-only space")
	} else {
		var se *quivrplugin.SearchError
		if !errors.As(err, &se) || se.Code != "missing_served_space" {
			t.Fatalf("expected missing_served_space SearchError, got %v", err)
		}
	}

	unknownIdxSpace := []quivrplugin.SearchSpace{{ID: "sp_unknown", Role: "served"}}
	reqUnknown := *reqTextOnly
	reqUnknown.Spaces = unknownIdxSpace
	ansUnknown, err := r.Search(context.Background(), &reqUnknown)
	if err != nil {
		t.Fatalf("expected served space with unknown indexes to be accepted, got %v", err)
	}
	if len(ansUnknown.Requests) != 1 || ansUnknown.Requests[0].Space != "sp_unknown" {
		t.Fatalf("unexpected requests for unknown-index space: %+v", ansUnknown.Requests)
	}

	// 2. Dense-view extra leg preserves per-(record, modality) hits before
	//    bucketing so a record's top-of-image hit (0.70) is not discarded by
	//    a higher raw-score weak text hit (0.78) on the same record.
	cfg, err := readConfig(json.RawMessage(`{"dense_weight":0,"lexical_weight":0,"dense_view_weight":1.0,"title_lead_weight":0,"passage_ratio_weight":0,"passage_support_weight":0,"metadata_overlap_weight":0,"date_alignment_weight":0}`))
	if err != nil {
		t.Fatal(err)
	}
	reqView := &quivrplugin.SearchRequest{Profile: "default", Round: 2, Limit: 5}
	reqView.Query.Text = "coastal lighthouse"
	reqView.Query.Mode = "semantic"
	denseViewExtra := []extraLeg{{
		Name:   legDenseView,
		Weight: 1.0,
		Cands: []quivrplugin.Candidate{
			{SegmentID: "dv_txt_top", RecordID: "rec_txt_top", PartKey: "body", Modality: "text", Score: 0.90},
			// rec_dual has BOTH a weak text hit (0.78 -> cal 0.33) and a top image hit (0.70 -> cal 1.00).
			{SegmentID: "dv_dual_txt", RecordID: "rec_dual", PartKey: "body", Modality: "text", Score: 0.78},
			{SegmentID: "dv_txt_low", RecordID: "rec_txt_low", PartKey: "body", Modality: "text", Score: 0.72},
			{SegmentID: "dv_dual_img", RecordID: "rec_dual", PartKey: "image", Modality: "image", Score: 0.70},
			{SegmentID: "dv_img_low", RecordID: "rec_img_low", PartKey: "image", Modality: "image", Score: 0.50},
		},
	}}
	viewBundles, _ := fuseAndScoreWithVisual(reqView, cfg, nil, nil, nil, denseViewExtra)
	var dualScore float64
	for _, b := range viewBundles {
		if b.RecordID == "rec_dual" {
			dualScore = b.Stage1Score
		}
	}
	if dualScore < 0.99 {
		t.Fatalf("expected rec_dual to retain calibrated 1.0 image hit in dense_view, got Stage1Score=%f", dualScore)
	}

	// 3. Adaptive cascade QPP receives calibrated [0,1] scores on mixed pools
	//    rather than raw text+image scores concatenated on disparate scales.
	cfgQPP, err := readConfig(json.RawMessage(`{"modality_calibration":"minmax"}`))
	if err != nil {
		t.Fatal(err)
	}
	textDense := []quivrplugin.Candidate{
		{SegmentID: "t1", RecordID: "rt1", PartKey: "body", Modality: "text", Score: 0.90},
		{SegmentID: "t2", RecordID: "rt2", PartKey: "body", Modality: "text", Score: 0.80},
		{SegmentID: "t3", RecordID: "rt3", PartKey: "body", Modality: "text", Score: 0.72},
	}
	imgDense := []quivrplugin.Candidate{
		{SegmentID: "i1", RecordID: "ri1", PartKey: "image", Modality: "image", Score: 0.70},
		{SegmentID: "i2", RecordID: "ri2", PartKey: "image", Modality: "image", Score: 0.60},
		{SegmentID: "i3", RecordID: "ri3", PartKey: "image", Modality: "image", Score: 0.50},
	}
	_, qppDense := fuseAndScoreWithVisual(reqView, cfgQPP, textDense, imgDense, nil, nil)
	if len(qppDense) != 6 {
		t.Fatalf("expected 6 calibrated QPP candidates, got %d", len(qppDense))
	}
	// Top two QPP scores must be both top-of-text (1.0) and top-of-image (1.0),
	// not raw 0.90/0.80/0.72 followed by 0.70!
	if qppDense[0].Score != 1.0 || qppDense[1].Score != 1.0 {
		t.Fatalf("expected calibrated [0,1] scores in QPP input (top two == 1.0), got %+v", qppDense)
	}
	if qppDense[5].Score != 0.0 {
		t.Fatalf("expected calibrated floor 0.0 in QPP input, got %f", qppDense[5].Score)
	}
}

func TestImageToImageSkipsJointSegmentsWithFallback(t *testing.T) {
	cands := []quivrplugin.Candidate{
		{
			SegmentID: "rec1_joint",
			RecordID:  "rec_1",
			PartKey:   "photo",
			Modality:  "image",
			Region:    &quivrplugin.ImageRegion{CoordinateSystem: "normalized_bbox", X: 0, Y: 0, Width: 1, Height: 1, Label: "joint"},
			Score:     0.99,
		},
		{
			SegmentID: "rec1_crop_tl",
			RecordID:  "rec_1",
			PartKey:   "photo",
			Modality:  "image",
			Region:    &quivrplugin.ImageRegion{CoordinateSystem: "normalized_bbox", X: 0, Y: 0, Width: 0.7, Height: 0.7, Label: "visual_crop_tl"},
			Score:     0.88,
		},
		{
			SegmentID: "rec2_full",
			RecordID:  "rec_2",
			PartKey:   "photo",
			Modality:  "image",
			Region:    &quivrplugin.ImageRegion{CoordinateSystem: "normalized_bbox", X: 0, Y: 0, Width: 1, Height: 1, Label: ""},
			Score:     0.81,
		},
		{
			SegmentID: "rec3_joint_only",
			RecordID:  "rec_3",
			PartKey:   "photo",
			Modality:  "image",
			Region:    &quivrplugin.ImageRegion{CoordinateSystem: "normalized_bbox", X: 0, Y: 0, Width: 1, Height: 1, Label: "joint_v2"},
			Score:     0.97,
		},
	}

	bundles := fuseImageToImage(cands)
	if len(bundles) != 2 {
		t.Fatalf("expected only 2 pure-visual bundles (skipping joint segments), got %d: %+v", len(bundles), bundles)
	}
	if bundles[0].BestSeg.SegmentID != "rec1_crop_tl" || bundles[1].BestSeg.SegmentID != "rec2_full" {
		t.Fatalf("expected rec1_crop_tl then rec2_full, got %s then %s", bundles[0].BestSeg.SegmentID, bundles[1].BestSeg.SegmentID)
	}

	// Fallback: if ALL candidates are joint, keep them so results are never empty.
	allJoint := []quivrplugin.Candidate{cands[0], cands[3]}
	fallback := fuseImageToImage(allJoint)
	if len(fallback) != 2 || fallback[0].BestSeg.SegmentID != "rec1_joint" || fallback[1].BestSeg.SegmentID != "rec3_joint_only" {
		t.Fatalf("expected safe fallback when all I2I candidates are joint, got %+v", fallback)
	}
}

func TestTextToImageIgnoresCornerCropsWithFallback(t *testing.T) {
	ret := New()
	spaces := []quivrplugin.SearchSpace{{
		ID:              "sp_mm",
		Role:            "served",
		Indexes:         []string{"text", "image"},
		QueryModalities: []string{"text", "image"},
	}}
	visReq := quivrplugin.CandidateRequest{
		Primitive: quivrplugin.PrimitiveNearVector,
		QueryText: "harbour lighthouse at dawn",
		Space:     "sp_mm",
		K:         100,
		Filter:    &quivrplugin.CandidateFilter{Modalities: []string{"image"}},
	}

	// Mix of a high-scoring corner crop, a joint segment, and a full-frame segment:
	// corner crop must be ignored in Path B T2I scoring.
	r2 := &quivrplugin.SearchRequest{
		Profile: "default",
		Round:   2,
		Limit:   10,
		Spaces:  spaces,
		Served: []quivrplugin.ServedRequest{{
			Round:        1,
			RequestIndex: 0,
			Request:      visReq,
			Candidates: []quivrplugin.Candidate{
				{
					SegmentID: "crop_noise",
					RecordID:  "rec_crop_only",
					PartKey:   "photo",
					Modality:  "image",
					Region:    &quivrplugin.ImageRegion{CoordinateSystem: "normalized_bbox", X: 0.3, Y: 0, Width: 0.7, Height: 0.7, Label: "visual_crop_tr"},
					Score:     0.95,
				},
				{
					SegmentID: "photo_joint",
					RecordID:  "rec_good",
					PartKey:   "photo",
					Modality:  "image",
					Region:    &quivrplugin.ImageRegion{CoordinateSystem: "normalized_bbox", X: 0, Y: 0, Width: 1, Height: 1, Label: "joint"},
					Score:     0.82,
				},
				{
					SegmentID: "photo_full",
					RecordID:  "rec_full",
					PartKey:   "photo",
					Modality:  "image",
					Region:    &quivrplugin.ImageRegion{CoordinateSystem: "normalized_bbox", X: 0, Y: 0, Width: 1, Height: 1, Label: ""},
					Score:     0.74,
				},
			},
		}},
	}
	r2.Query.Text = "harbour lighthouse at dawn"
	r2.Query.Mode = "semantic"
	r2.Scope.Modalities = []string{"image"}

	ans, err := ret.Search(context.Background(), r2)
	if err != nil {
		t.Fatal(err)
	}
	if len(ans.Ranking) != 2 {
		t.Fatalf("expected corner crop to be filtered out leaving 2 hits, got %d: %+v", len(ans.Ranking), ans.Ranking)
	}
	if ans.Ranking[0].SegmentID != "photo_joint" || ans.Ranking[1].SegmentID != "photo_full" {
		t.Fatalf("unexpected Path B T2I ranking: %+v", ans.Ranking)
	}

	// Fallback: if ONLY corner-crop hits exist, keep them rather than returning empty.
	r2OnlyCrops := *r2
	r2OnlyCrops.Served = []quivrplugin.ServedRequest{{
		Round:        1,
		RequestIndex: 0,
		Request:      visReq,
		Candidates:   []quivrplugin.Candidate{r2.Served[0].Candidates[0]},
	}}
	ansFallback, err := ret.Search(context.Background(), &r2OnlyCrops)
	if err != nil {
		t.Fatal(err)
	}
	if len(ansFallback.Ranking) != 1 || ansFallback.Ranking[0].SegmentID != "crop_noise" {
		t.Fatalf("expected safe fallback when all T2I visual hits are corner crops, got %+v", ansFallback.Ranking)
	}
}

func TestIsPureVisualBundleChecksRecordLevelEvidenceAndPhotoSurrogate(t *testing.T) {
	// 1. Captioned photo whose BestSeg is an image segment (empty Text) with
	//    caption in LeadPassage / LeadSeg or rich CommonMetadata is NOT pure visual.
	photoWithLeadSeg := &recordBundle{
		RecordID:   "rec_lead_cap",
		Title:      "Summit",
		BestSeg:    quivrplugin.Candidate{SegmentID: "img_1", RecordID: "rec_lead_cap", Modality: "image", Text: ""},
		HasBestSeg: true,
		LeadSeg:    &quivrplugin.Candidate{SegmentID: "cap_1", RecordID: "rec_lead_cap", PartKey: "caption", Modality: "text", Text: "Delegates gather outside the convention hall ahead of climate negotiations."},
		Modality:   "image",
	}
	if isPureVisualBundle(photoWithLeadSeg) {
		t.Fatal("photo with LeadSeg caption should not be classified as pure visual")
	}

	photoWithLeadPassage := &recordBundle{
		RecordID:    "rec_lead_p",
		BestSeg:     quivrplugin.Candidate{SegmentID: "img_2", RecordID: "rec_lead_p", Modality: "image", Text: ""},
		HasBestSeg:  true,
		LeadPassage: "Aerial view of container ships waiting outside the breakwater during a storm.",
		Modality:    "image",
	}
	if isPureVisualBundle(photoWithLeadPassage) {
		t.Fatal("photo with LeadPassage text should not be classified as pure visual")
	}

	photoWithMeta := &recordBundle{
		RecordID:   "rec_meta",
		BestSeg:    quivrplugin.Candidate{SegmentID: "img_3", RecordID: "rec_meta", Modality: "image", Text: ""},
		HasBestSeg: true,
		Modality:   "image",
		CommonMetadata: &quivrplugin.CommonMetadata{
			Place:       []string{"Geneva"},
			Country:     []string{"Switzerland"},
			Subjects:    []string{"climate diplomacy", "energy transition"},
			PublishedAt: "2026-03-14T10:00:00Z",
		},
	}
	if isPureVisualBundle(photoWithMeta) {
		t.Fatal("photo with structured CommonMetadata should not be classified as pure visual")
	}

	// Truly uncaptioned image stays pure visual.
	uncaptioned := &recordBundle{
		RecordID:   "rec_raw",
		Title:      "DSC_0042.jpg",
		BestSeg:    quivrplugin.Candidate{SegmentID: "img_raw", RecordID: "rec_raw", Modality: "image", Text: ""},
		HasBestSeg: true,
		Modality:   "image",
	}
	if !isPureVisualBundle(uncaptioned) {
		t.Fatal("uncaptioned image without metadata should remain pure visual")
	}

	// 2. Photo surrogate formatting: compact sections, omitting empty sections,
	//    preserving trailing metadata even with long captions, while leaving
	//    pure-text articles untouched.
	richPhoto := &recordBundle{
		RecordID:   "rec_rich",
		Title:      "Harbour cranes at dusk",
		BestSeg:    quivrplugin.Candidate{SegmentID: "img_rich", RecordID: "rec_rich", Modality: "image", Text: ""},
		HasBestSeg: true,
		LeadSeg:    &quivrplugin.Candidate{SegmentID: "cap_rich", RecordID: "rec_rich", PartKey: "caption", Modality: "text", Text: "Fishing trawlers moored beside gantry cranes in calm evening water."},
		Modality:   "image",
		CommonMetadata: &quivrplugin.CommonMetadata{
			Place:       []string{"Marseille"},
			Country:     []string{"France"},
			PublishedAt: "2026-03-14T18:30:00Z",
			Subjects:    []string{"maritime", "trade"},
			Tags:        []string{"harbour", "trade"},
		},
	}
	gotPhoto := buildSurrogate(richPhoto, 2000)
	wantPhoto := strings.Join([]string{
		"[TITLE] Harbour cranes at dusk",
		"[CAPTION] Fishing trawlers moored beside gantry cranes in calm evening water.",
		"[LOCATION] Marseille, France",
		"[DATE] 2026-03-14",
		"[TOPICS] maritime, trade, harbour",
	}, "\n")
	if gotPhoto != wantPhoto {
		t.Fatalf("photo surrogate mismatch:\ngot:\n%s\nwant:\n%s", gotPhoto, wantPhoto)
	}

	// Empty sections are omitted (no location/date -> neither tag appears).
	partialPhoto := &recordBundle{
		RecordID:       "rec_partial",
		Title:          "Bridge silhouette",
		BestSeg:        quivrplugin.Candidate{SegmentID: "img_p", RecordID: "rec_partial", Modality: "image", Text: "Fog rolling under the suspension bridge cables."},
		HasBestSeg:     true,
		Modality:       "image",
		CommonMetadata: &quivrplugin.CommonMetadata{Subjects: []string{"infrastructure"}},
	}
	gotPartial := buildSurrogate(partialPhoto, 2000)
	if strings.Contains(gotPartial, "[LOCATION]") || strings.Contains(gotPartial, "[DATE]") {
		t.Fatalf("empty metadata sections must be omitted, got:\n%s", gotPartial)
	}
	if !strings.Contains(gotPartial, "[TITLE] Bridge silhouette") || !strings.Contains(gotPartial, "[CAPTION] Fog rolling") || !strings.Contains(gotPartial, "[TOPICS] infrastructure") {
		t.Fatalf("missing expected photo surrogate sections:\n%s", gotPartial)
	}

	// A long caption stays within maxChars and is truncated to fit the reserved
	// metadata lines (see TestPhotoSurrogateReservesMetadataBudget).
	longCapPhoto := *richPhoto
	longCapPhoto.LeadSeg = &quivrplugin.Candidate{
		SegmentID: "cap_long",
		RecordID:  "rec_rich",
		PartKey:   "caption",
		Modality:  "text",
		Text:      strings.Repeat("Detailed photographic description of harbour activity. ", 40),
	}
	gotBudgeted := buildSurrogate(&longCapPhoto, 240)
	if len([]rune(gotBudgeted)) > 240 {
		t.Fatalf("photo surrogate exceeded maxChars=240: %d runes", len([]rune(gotBudgeted)))
	}
	if !strings.HasPrefix(gotBudgeted, "[TITLE] Harbour cranes at dusk\n[CAPTION] Detailed photographic") || !strings.Contains(gotBudgeted, "[LOCATION]") {
		t.Fatalf("long caption must keep title, caption and the reserved metadata lines:\n%s", gotBudgeted)
	}

	// Pure-text article stays 100% untouched (uses [TITLE]: and [LEAD]:, never [CAPTION]).
	textArticle := &recordBundle{
		RecordID:   "rec_txt",
		Title:      "Port tariff update",
		BestSeg:    quivrplugin.Candidate{SegmentID: "txt_1", RecordID: "rec_txt", PartKey: "body", Start: 0, Modality: "text", Text: "Port authorities revised freight tariffs for winter crossings."},
		HasBestSeg: true,
		Modality:   "text",
		CommonMetadata: &quivrplugin.CommonMetadata{
			Place:       []string{"Marseille"},
			PublishedAt: "2026-03-14T18:30:00Z",
		},
	}
	gotText := buildSurrogate(textArticle, 2000)
	if !strings.Contains(gotText, "[TITLE]: Port tariff update") || !strings.Contains(gotText, "[LEAD]: Port authorities") || strings.Contains(gotText, "[CAPTION]") {
		t.Fatalf("pure-text article surrogate was altered:\n%s", gotText)
	}

	// 3. End-to-end Path B deep rerank: captioned photo (BestSeg=image, caption from BM25)
	//    is sent to the reranker with structured photo surrogate while uncaptioned photo stays pinned.
	var sentDocs []string
	rerankSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Texts []string `json:"texts"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		sentDocs = append([]string(nil), body.Texts...)
		out := make([]map[string]any, len(body.Texts))
		for i := range body.Texts {
			out[i] = map[string]any{"index": i, "score": 0.9, "raw_score": 4.0}
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	defer rerankSrv.Close()

	ret := retriever{client: rerankSrv.Client()}
	spaces := []quivrplugin.SearchSpace{{
		ID:              "sp_mm",
		Role:            "served",
		Indexes:         []string{"text", "image"},
		QueryModalities: []string{"text", "image"},
	}}
	r2 := &quivrplugin.SearchRequest{
		Profile:       "deep",
		Round:         2,
		Limit:         5,
		Configuration: json.RawMessage(fmt.Sprintf(`{"rerank_endpoint":%q,"rerank_parallel_requests":1,"rerank_visual_mode":"preserve_rank"}`, rerankSrv.URL)),
		Spaces:        spaces,
		Served: []quivrplugin.ServedRequest{
			{
				Round:        1,
				RequestIndex: 0,
				Request: quivrplugin.CandidateRequest{
					Primitive: quivrplugin.PrimitiveNearVector,
					QueryText: "harbour cranes Marseille",
					Space:     "sp_mm",
					K:         100,
					Filter:    &quivrplugin.CandidateFilter{Modalities: []string{"image"}},
				},
				Candidates: []quivrplugin.Candidate{
					{SegmentID: "img_captioned", RecordID: "rec_cap", PartKey: "photo", Modality: "image", Title: "Harbour cranes", Score: 0.78, CommonMetadata: richPhoto.CommonMetadata},
					{SegmentID: "img_raw", RecordID: "rec_raw", PartKey: "photo", Modality: "image", Title: "IMG_99.jpg", Score: 0.70},
				},
			},
			{
				Round:        1,
				RequestIndex: 1,
				Request: quivrplugin.CandidateRequest{
					Primitive: quivrplugin.PrimitiveBM25,
					QueryText: "harbour cranes Marseille",
					Field:     quivrplugin.FieldSource,
					K:         60,
					GroupBy:   "record",
				},
				Candidates: []quivrplugin.Candidate{
					{SegmentID: "cap_seg", RecordID: "rec_cap", PartKey: "caption", Start: 0, Modality: "text", Title: "Harbour cranes", Text: "Fishing trawlers moored beside gantry cranes in calm evening water.", Score: 12.5, CommonMetadata: richPhoto.CommonMetadata},
				},
			},
		},
	}
	r2.Query.Text = "harbour cranes Marseille"
	r2.Query.Mode = "hybrid"
	r2.Scope.Modalities = []string{"image"}

	ans, err := ret.Search(context.Background(), r2)
	if err != nil {
		t.Fatal(err)
	}
	if len(sentDocs) != 1 {
		t.Fatalf("expected exactly 1 reranked doc (captioned photo reranked, uncaptioned photo pinned), got %d: %v", len(sentDocs), sentDocs)
	}
	if !strings.Contains(sentDocs[0], "[CAPTION] Fishing trawlers moored") || !strings.Contains(sentDocs[0], "[LOCATION] Marseille, France") {
		t.Fatalf("expected structured photo surrogate sent to reranker, got:\n%s", sentDocs[0])
	}
	if len(ans.Ranking) != 2 || ans.Ranking[0].SegmentID != "img_captioned" || ans.Ranking[1].SegmentID != "img_raw" {
		t.Fatalf("unexpected ranking after rerank: %+v", ans.Ranking)
	}
	if !strings.Contains(ans.Ranking[1].Explanation, "visual=preserved") {
		t.Fatalf("expected uncaptioned photo to stay pinned with visual=preserved, got %q", ans.Ranking[1].Explanation)
	}
}
