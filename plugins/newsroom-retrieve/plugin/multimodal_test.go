package plugin

import (
	"bytes"
	"context"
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
	// identical to the pure-text request plan (visual prefix applies only to images).
	textScopedReq := &quivrplugin.SearchRequest{
		Profile:       "default",
		Round:         1,
		Limit:         10,
		Configuration: json.RawMessage(`{"visual_query_prefix":"photo of "}`),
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
	r2Scoped := &quivrplugin.SearchRequest{
		Profile: "default",
		Round:   2,
		Limit:   5,
		Spaces:  textOnlyReq.Spaces,
		Served:  served,
	}
	r2Scoped.Scope.Modalities = []string{"text"}
	r2Scoped.Query.Text = query
	r2Scoped.Query.Mode = "hybrid"

	rankDef, err := r.Search(context.Background(), r2Default)
	if err != nil {
		t.Fatal(err)
	}
	rankScoped, err := r.Search(context.Background(), r2Scoped)
	if err != nil {
		t.Fatal(err)
	}
	if len(rankDef.Ranking) != len(rankScoped.Ranking) {
		t.Fatalf("ranking length mismatch: %d vs %d", len(rankDef.Ranking), len(rankScoped.Ranking))
	}
	for i := range rankDef.Ranking {
		if rankDef.Ranking[i] != rankScoped.Ranking[i] {
			t.Fatalf("pure-text ranking hit %d differed between unconstrained and text scopes: %+v vs %+v", i, rankDef.Ranking[i], rankScoped.Ranking[i])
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

func TestTextToImagePathAppliesPrefixWithoutDoublePrefixingAndSkipsRerank(t *testing.T) {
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
		Configuration: json.RawMessage(`{"visual_query_prefix":"photo of "}`),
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

	// Round 2 with empty BM25 ranks the available visual hits.
	r2 := &quivrplugin.SearchRequest{
		Profile:       "deep",
		Round:         2,
		Limit:         5,
		Configuration: json.RawMessage(fmt.Sprintf(`{"rerank_endpoint":%q,"visual_query_prefix":"photo of "}`, rerankSrv.URL)),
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
		t.Fatalf("expected 0 reranker calls for image-only deep retrieval, got %d", rerankCalls.Load())
	}
	if len(ans2.Ranking) != 2 || ans2.Ranking[0].SegmentID != "img_1" || ans2.Ranking[1].SegmentID != "img_2" ||
		ans2.Ranking[0].Explanation != "newsroom(convex,legs=1)" {
		t.Fatalf("unexpected Text->Image ranking: %+v", ans2.Ranking)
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

func TestUnconstrainedDeepSearchUsesStandardRetrieval(t *testing.T) {
	f := newTEI(t, confidentScore)
	ret := retriever{client: f.srv.Client()}
	req := &quivrplugin.SearchRequest{
		Round: 1, Profile: "deep", Limit: 5,
		Configuration: json.RawMessage(fmt.Sprintf(`{"rerank_endpoint":%q,"visual_query_prefix":"photo of "}`, f.srv.URL)),
		Spaces: []quivrplugin.SearchSpace{
			{ID: "archive", Role: "served", Indexes: []string{"text", "image"}},
			{ID: "photos", Role: "served", Indexes: []string{"image"}},
		},
	}
	req.Query.Text, req.Query.Mode = "coastal lighthouse", "hybrid"
	plan, err := ret.Search(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Requests) != 2 || plan.Requests[0].Space != "archive" ||
		plan.Requests[0].QueryText != req.Query.Text || plan.Requests[1].Primitive != quivrplugin.PrimitiveBM25 {
		t.Fatalf("expected a standard dense leg and BM25, got %+v", plan.Requests)
	}
	req.Round = 2
	req.Served = []quivrplugin.ServedRequest{
		{Round: 1, RequestIndex: 0, Request: plan.Requests[0], Candidates: []quivrplugin.Candidate{
			{SegmentID: "article", RecordID: "a", Modality: "text", Score: 0.8},
			{SegmentID: "photo", RecordID: "b", Modality: "image", Score: 0.7},
		}},
	}
	answer, err := ret.Search(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if f.count() != 0 || !slices.Equal(rankIDs(answer), []string{"article", "photo"}) {
		t.Fatalf("got rank %v and %d rerank calls, want both Stage-1 hits and no calls", rankIDs(answer), f.count())
	}

	req.Round, req.Served = 1, nil
	req.Spaces = []quivrplugin.SearchSpace{
		{ID: "image-only", Role: "served", Indexes: []string{"image"}, QueryModalities: []string{"image"}},
		{ID: "eval-text", Role: "evaluation", Indexes: []string{"text"}, QueryModalities: []string{"text"}},
	}
	req.Query.Mode = "semantic"
	_, err = ret.Search(t.Context(), req)
	var searchErr *quivrplugin.SearchError
	if !errors.As(err, &searchErr) || searchErr.Code != "missing_served_space" || searchErr.Retryable {
		t.Fatalf("semantic request without a served text-query space: got %v, want terminal missing_served_space", err)
	}
	req.Query.Mode = "hybrid"
	plan, err = ret.Search(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Requests) != 1 || plan.Requests[0].Primitive != quivrplugin.PrimitiveBM25 {
		t.Fatalf("hybrid without a served text-query space: got %+v, want a single BM25 leg", plan.Requests)
	}
}
