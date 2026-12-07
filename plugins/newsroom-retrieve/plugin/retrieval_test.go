package plugin

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

func TestCleanLexicalQueryStripsHyphenatedAndFrenchStopwords(t *testing.T) {
	q := "Crise budgétaire en France\nQuelles mesures fiscales le ministre Eric Lombard a-t-il annoncées pour le budget 2025 selon l'UE ?"
	cleaned := cleanLexicalQuery(q)
	lower := strings.ToLower(cleaned)
	for _, forbidden := range []string{"quelles", " pour ", "a-t-il", "selon"} {
		if strings.Contains(lower, forbidden) {
			t.Errorf("expected stopword %q stripped from cleaned query %q", forbidden, cleaned)
		}
	}
	for _, want := range []string{"Lombard", "2025", "UE"} {
		if !strings.Contains(cleaned, want) {
			t.Errorf("expected content term %q preserved in %q", want, cleaned)
		}
	}
}

func intPtr(v int) *int { return &v }

func TestHighPerfDefaultsEnabledOutOfTheBox(t *testing.T) {
	cfg, err := readConfig(nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DenseK != 100 || cfg.LexicalK != 60 || !cfg.includeLead() || !cfg.CleanLexicalQuery || cfg.Fusion != "convex" {
		t.Fatalf("unexpected Stage-1 retrieval defaults: %+v", cfg)
	}
	if cfg.DenseWeight != 0.65 || cfg.LexicalWeight != 0.35 || cfg.TitleLeadWeight != 0.12 || cfg.LeadChars != 250 || cfg.PassageRatioWeight != 0.10 || cfg.PassageSupportWeight != 0.12 {
		t.Fatalf("unexpected Stage-1 fusion/aboutness defaults: %+v", cfg)
	}
	if cfg.MetadataOverlapWeight != 0.08 || cfg.DateAlignmentWeight != 0.06 || cfg.RecencyWeight != 0 || cfg.RecencyHalfLifeDays != 30 {
		t.Fatalf("unexpected CommonMetadata defaults: %+v", cfg)
	}
	if cfg.DenseViewMode != "question" || cfg.LexicalViewMode != "question" {
		t.Fatalf("expected multi-view question defaults ON, got dense=%q lex=%q", cfg.DenseViewMode, cfg.LexicalViewMode)
	}
	if cfg.RerankTopK != 50 || cfg.RerankScoreSpace != "logit" || cfg.RerankRanking != "zscore" {
		t.Fatalf("expected Grand Champion deep defaults ON, got topK=%d space=%q ranking=%q", cfg.RerankTopK, cfg.RerankScoreSpace, cfg.RerankRanking)
	}
	if cfg.RerankBandStart != 30 || cfg.RerankBandEnd != 80 || cfg.RerankParallelRequests != 2 {
		t.Fatalf("expected Recall Band 30..80 and 2-shard defaults ON, got band=%d..%d shards=%d", cfg.RerankBandStart, cfg.RerankBandEnd, cfg.RerankParallelRequests)
	}
	if cfg.AdaptiveCascade || cfg.CascadeMediumTopK != 20 || cfg.CascadeMediumMaxDocChars != 1000 ||
		cfg.CascadeMediumJaccardThreshold != 0.30 || cfg.CascadeMediumMarginThreshold != 0.08 || cfg.CascadeMediumDGapThreshold != 1.50 {
		t.Fatalf("unexpected 3-tier adaptive cascade defaults: %+v", cfg)
	}
	if cfg.VisualQueryPrefix != "" {
		t.Fatalf("unexpected visual query prefix: %+v", cfg)
	}
	if got := clampK(250, 10); got != 250 {
		t.Fatalf("expected Plugin API 0.21 deep pool k=250 preserved, got %d", got)
	}
	if got := clampK(500, 10); got != 400 {
		t.Fatalf("expected k clamped at max_candidates=400, got %d", got)
	}
}

func TestRound1AsksMultiViewForStructuredQuestionsAndTwoLegsForShortQueries(t *testing.T) {
	r := New()
	// Short keyword query has no boilerplate -> stays at 2 clean legs with include_lead=true.
	shortReq := &quivrplugin.SearchRequest{
		Profile: "default",
		Round:   1,
		Limit:   10,
		Spaces:  []quivrplugin.SearchSpace{{ID: "sp1", Role: "served"}},
	}
	shortReq.Query.Text = "grève portuaire"
	shortReq.Query.Mode = "hybrid"
	ans, err := r.Search(context.Background(), shortReq)
	if err != nil {
		t.Fatal(err)
	}
	if len(ans.Requests) != 2 {
		t.Fatalf("expected 2 legs for short keyword query, got %d: %+v", len(ans.Requests), ans.Requests)
	}
	for i, req := range ans.Requests {
		if !req.IncludeLead {
			t.Fatalf("expected include_lead=true by default on leg %d: %+v", i, req)
		}
	}

	// Structured natural-language question automatically triggers question views + deep pool config + opt-out include_lead.
	richReq := &quivrplugin.SearchRequest{
		Profile:       "default",
		Round:         1,
		Limit:         10,
		Configuration: json.RawMessage(`{"dense_k":250,"lexical_k":180,"include_lead":false}`),
		Spaces:        []quivrplugin.SearchSpace{{ID: "sp1", Role: "served"}},
	}
	richReq.Query.Text = "Grève portuaire\nQuelles conséquences de la grève des dockers sur le trafic maritime ?"
	richReq.Query.Mode = "hybrid"
	ans2, err := r.Search(context.Background(), richReq)
	if err != nil {
		t.Fatal(err)
	}
	if len(ans2.Requests) != 4 {
		t.Fatalf("expected 4 legs (dense + dense_view + bm25 + lex_view) by default, got %d: %+v", len(ans2.Requests), ans2.Requests)
	}
	if ans2.Requests[0].K != 250 || ans2.Requests[2].K != 180 {
		t.Fatalf("expected deep candidate pool k=(250,180), got (%d,%d)", ans2.Requests[0].K, ans2.Requests[2].K)
	}
	if ans2.Requests[1].GroupBy != "record" {
		t.Fatalf("expected dense_view grouped by record, got %q", ans2.Requests[1].GroupBy)
	}
	for i, req := range ans2.Requests {
		if req.IncludeLead {
			t.Fatalf("expected include_lead=false when opted out on leg %d: %+v", i, req)
		}
	}
}

func TestFastProfileBoundsTextQueryLegs(t *testing.T) {
	r := New()
	for _, tc := range []struct {
		name       string
		modalities []string
		limit      int
		want       []int
	}{
		{name: "text", modalities: []string{"text"}, limit: 10, want: []int{40, 30}},
		{name: "photos", modalities: []string{"image"}, limit: 10, want: []int{30, 35}},
		{name: "photos large page", modalities: []string{"image"}, limit: 50, want: []int{50, 60}},
		{name: "unconstrained", limit: 25, want: []int{50, 50}},
		{name: "video", modalities: []string{"video"}, limit: 10, want: []int{40, 30}},
		{name: "bounded lookahead", modalities: []string{"text"}, limit: 50, want: []int{80, 60}},
		{name: "large page", modalities: []string{"text"}, limit: 80, want: []int{80, 80}},
		{name: "above lookahead cap", modalities: []string{"text"}, limit: 100, want: []int{80, 80}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := &quivrplugin.SearchRequest{
				Profile: "fast", Round: 1, Limit: tc.limit,
				Spaces: []quivrplugin.SearchSpace{
					{ID: "text", Role: "served", Indexes: []string{"text"}},
					{ID: "image", Role: "served", Indexes: []string{"image"}},
					{ID: "video", Role: "served", Indexes: []string{"video"}},
				},
			}
			req.Query.Text = "Harbour strike\nWhich ferries were affected by the strike?"
			req.Query.Mode = "hybrid"
			req.Scope.Modalities = tc.modalities
			answer, err := r.Search(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			if len(answer.Requests) != len(tc.want) {
				t.Fatalf("requests = %+v, want depths %v", answer.Requests, tc.want)
			}
			for i, leg := range answer.Requests {
				if leg.K != tc.want[i] || leg.IncludeLead {
					t.Errorf("request %d = %+v, want K=%d and no lead hydration", i, leg, tc.want[i])
				}
			}
			wantSpace := "text"
			if len(tc.modalities) == 1 {
				wantSpace = tc.modalities[0]
			}
			if leg := answer.Requests[0]; leg.Primitive != quivrplugin.PrimitiveNearVector || leg.Space != wantSpace {
				t.Fatalf("dense leg = %+v, want near_vector in space %q", leg, wantSpace)
			}
			if leg := answer.Requests[1]; leg.Primitive != quivrplugin.PrimitiveBM25 {
				t.Fatalf("lexical leg = %+v, want BM25", leg)
			}
		})
	}
}

func TestFastTextProfileSkipsConfiguredReranker(t *testing.T) {
	f := newTEI(t, confidentScore)
	req := poolRequest(f.srv.URL, "", "TT", []string{"text"}, 2)
	req.Profile = "fast"
	cfg, err := readConfig(nil)
	if err != nil {
		t.Fatal(err)
	}
	fast := cfg.forFastTextQuery(req)
	if fast.DenseViewMode != "none" || fast.LexicalViewMode != "none" {
		t.Errorf("fast view modes = (%q, %q), want (none, none)", fast.DenseViewMode, fast.LexicalViewMode)
	}
	answer, err := (retriever{client: f.srv.Client()}).Search(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if got := f.count(); got != 0 {
		t.Errorf("fast called the rerank endpoint %d times, want zero", got)
	}
	if got := rankIDs(answer); len(got) != 2 || got[0] != "T000" || got[1] != "T001" {
		t.Errorf("fast ranking = %v, want the initial ranking [T000 T001]", got)
	}
}

func TestTextScopeExcludesPhotoCaptionCandidatesBeforeFusionAndRerank(t *testing.T) {
	var rerankedTexts []string
	f := newTEI(t, func(text string, _ int) float64 {
		rerankedTexts = append(rerankedTexts, text)
		return 4.0
	})
	for _, profile := range []string{"fast", "deep"} {
		t.Run(profile, func(t *testing.T) {
			rerankedTexts = nil
			req := poolRequest(f.srv.URL, "", "TTT", []string{"text"}, 10)
			req.Profile = profile
			// Mark T000 and T001 as captioned photo records (caption text segment
			// with modality "text", common metadata source_type "photo"/"image").
			for i := range req.Served {
				req.Served[i].Candidates[0].CommonMetadata = &quivrplugin.CommonMetadata{SourceType: "photo"}
				req.Served[i].Candidates[1].CommonMetadata = &quivrplugin.CommonMetadata{SourceType: "image"}
				req.Served[i].Candidates[2].CommonMetadata = &quivrplugin.CommonMetadata{SourceType: "news_item"}
			}
			answer, err := (retriever{client: f.srv.Client()}).Search(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			got := rankIDs(answer)
			if len(got) != 1 || got[0] != "T002" {
				t.Fatalf("%s text scope ranked = %v, want only text article [T002]", profile, got)
			}
			if profile == "deep" && len(rerankedTexts) != 1 {
				t.Fatalf("deep reranked %d candidates (%v), want only the 1 text article", len(rerankedTexts), rerankedTexts)
			}
		})
	}
}

func TestPhotoScopeGroupedVisualSoftAndAndPerCandidateLexicalCoverage(t *testing.T) {
	r := New()
	cfgJSON := []byte(`{"fusion":"asinh_rrf","bm25_soft_and_ratio":0.66,"bm25_soft_and_min_aspects":2,"photo_asinh_score_weight":0.65}`)

	// Round 1: photo scope groups legVisualDense by record and attaches both
	// non-crop image filter and soft-AND KeywordMatch to legLexical.
	r1 := &quivrplugin.SearchRequest{
		Round:         1,
		Limit:         50,
		Configuration: cfgJSON,
		Spaces:        []quivrplugin.SearchSpace{{ID: "img", Role: "served", Indexes: []string{"image"}}},
	}
	r1.Query.Text = "moto rouge"
	r1.Query.Mode = "hybrid"
	r1.Scope.Modalities = []string{"image"}
	ans1, err := r.Search(t.Context(), r1)
	if err != nil {
		t.Fatal(err)
	}
	if len(ans1.Requests) != 2 {
		t.Fatalf("round 1 requests = %d, want 2", len(ans1.Requests))
	}
	if ans1.Requests[0].GroupBy != "record" {
		t.Errorf("legVisualDense GroupBy = %q, want record", ans1.Requests[0].GroupBy)
	}
	lexReq := ans1.Requests[1]
	if lexReq.Filter == nil || len(lexReq.Filter.ExcludeRegionLabels) == 0 {
		t.Errorf("legLexical Filter = %+v, want non-crop image filter", lexReq.Filter)
	}
	if lexReq.KeywordMatch == nil || lexReq.KeywordMatch.MinimumOrTokensMatch != 2 {
		t.Errorf("legLexical KeywordMatch = %+v, want MinimumOrTokensMatch=2", lexReq.KeywordMatch)
	}

	// Round 2: a single-term lexical false friend ("Baton Rouge" matching only
	// "rouge") must not outrank visually matched motorcycles, while a full-query
	// caption match ("moto rouge") retains full lexical weight.
	ord1 := 1
	r2 := &quivrplugin.SearchRequest{
		Round:         2,
		Limit:         5,
		Configuration: cfgJSON,
		Spaces:        []quivrplugin.SearchSpace{{ID: "img", Role: "served", Indexes: []string{"image"}}},
		Served: []quivrplugin.ServedRequest{
			{
				Round:        1,
				RequestIndex: 0,
				Request:      ans1.Requests[0],
				Candidates: []quivrplugin.Candidate{
					{RecordID: "vis_top", VersionID: "v1", SegmentID: "s_vt", Modality: "image", Score: 0.72, PassageOrdinal: &ord1, TotalPassages: 3},
					{RecordID: "vis_mid", VersionID: "v1", SegmentID: "s_vm", Modality: "image", Score: 0.65, PassageOrdinal: &ord1, TotalPassages: 3},
					{RecordID: "vis_tail", VersionID: "v1", SegmentID: "s_vl", Modality: "image", Score: 0.58, PassageOrdinal: &ord1, TotalPassages: 3},
				},
			},
			{
				Round:        1,
				RequestIndex: 1,
				Request:      ans1.Requests[1],
				Candidates: []quivrplugin.Candidate{
					{
						RecordID:       "lex_false_friend",
						VersionID:      "v1",
						SegmentID:      "s_ff",
						Modality:       "image",
						Score:          18.0,
						Title:          "Press conference in Baton Rouge",
						Text:           "Speakers address reporters in Baton Rouge, Louisiana.",
						CommonMetadata: &quivrplugin.CommonMetadata{Place: []string{"Baton Rouge", "Louisiana"}},
						TotalPassages:  1,
					},
					{
						RecordID:      "lex_full_match",
						VersionID:     "v1",
						SegmentID:     "s_fm",
						Modality:      "image",
						Score:         12.0,
						Title:         "Une moto rouge sur circuit",
						Text:          "Un pilote passe devant les tribunes sur une moto rouge.",
						TotalPassages: 1,
					},
				},
			},
		},
	}
	r2.Query.Text = "moto rouge"
	r2.Query.Mode = "hybrid"
	r2.Scope.Modalities = []string{"image"}
	ans2, err := r.Search(t.Context(), r2)
	if err != nil {
		t.Fatal(err)
	}
	got := rankIDs(ans2)
	if len(got) != 5 {
		t.Fatalf("ranked = %v, want 5 hits", got)
	}
	if got[len(got)-1] != "s_ff" {
		t.Fatalf("ranked = %v, want single-term lexical false friend (s_ff) last (below all visual hits and full-query lexical match)", got)
	}
	// Full-query lexical match must outrank the partial false friend cleanly.
	var fullIdx, falseIdx int
	for i, id := range got {
		if id == "s_fm" {
			fullIdx = i
		}
		if id == "s_ff" {
			falseIdx = i
		}
	}
	if fullIdx >= falseIdx {
		t.Fatalf("ranked = %v, want s_fm before s_ff", got)
	}
}

func TestExtractZoneTextsHandlesMultiParagraphPackedTitleLead(t *testing.T) {
	title := "Accord commercial européen"
	body := "Premier paragraphe du chapeau.\n\nDeuxième paragraphe dans le même segment."
	passage := title + "\n\n" + body
	cand := quivrplugin.Candidate{
		SegmentID:       "seg_packed",
		RecordID:        "rec_1",
		PartKey:         "title",
		Start:           0,
		End:             len([]rune(title)),
		PassageText:     passage,
		SourceSeparator: "\n\n",
		SourceRanges: []quivrplugin.SourceRange{
			{PartKey: "title", Start: 0, End: len([]rune(title))},
			{PartKey: "body", Start: 0, End: len([]rune(body))},
		},
	}
	b := &recordBundle{RecordID: "rec_1", BestSeg: cand, HasBestSeg: true, LeadSeg: &cand}
	gotTitle, gotLead := extractTitleAndLead(b, 250)
	if gotTitle != title {
		t.Fatalf("expected title %q, got %q", title, gotTitle)
	}
	if !strings.HasPrefix(gotLead, "Premier paragraphe") {
		t.Fatalf("expected body lead separated from title, got %q", gotLead)
	}
	sur := buildSurrogate(b, 400)
	if !strings.Contains(sur, "[TITLE]: "+title) || !strings.Contains(sur, "[LEAD]: Premier paragraphe") {
		t.Fatalf("surrogate failed to separate packed title and lead: %q", sur)
	}
}

func TestModalitySafeLeadSegPreventsBM25OverwritingDense(t *testing.T) {
	req := &quivrplugin.SearchRequest{Profile: "default", Round: 2, Limit: 5}
	req.Query.Text = "grève portuaire"
	req.Query.Mode = "hybrid"
	cfg, _ := readConfig(nil)

	dense := []quivrplugin.Candidate{
		{SegmentID: "seg_dense_lead", RecordID: "rec_1", PartKey: "body", Start: 0, End: 100, Text: "Dense lead text", Score: 0.92},
	}
	lex := []quivrplugin.Candidate{
		{SegmentID: "seg_bm25_lead", RecordID: "rec_1", PartKey: "body", Start: 0, End: 100, Text: "BM25 text", Score: 18.5},
	}
	bundles, _ := fuseAndScore(req, cfg, dense, lex, nil)
	if len(bundles) != 1 || bundles[0].LeadSeg == nil {
		t.Fatalf("expected 1 bundle with LeadSeg")
	}
	if bundles[0].LeadSeg.SegmentID != "seg_dense_lead" {
		t.Fatalf("BM25 score (18.5) must not overwrite dense LeadSeg (0.92); got %s", bundles[0].LeadSeg.SegmentID)
	}
}

func TestFirstPMaxPRatioDoesNotPenalizeSinglePassage(t *testing.T) {
	req := &quivrplugin.SearchRequest{Profile: "default", Round: 2, Limit: 5}
	req.Query.Text = "grève portuaire"
	req.Query.Mode = "hybrid"
	cfg, _ := readConfig(json.RawMessage(`{"dense_weight":0.7,"lexical_weight":0.3,"passage_ratio_weight":0.3,"title_lead_weight":0}`))

	dense := []quivrplugin.Candidate{
		{SegmentID: "deep_seg", RecordID: "rec_deep", PartKey: "body", Start: 2500, End: 4000, Text: "Mention rapide d'une grève portuaire en fin d'article.", Score: 0.82},
		{SegmentID: "lead_seg", RecordID: "rec_lead", PartKey: "body", Start: 0, End: 800, Text: "Une grève portuaire paralyse le trafic maritime dès l'aube.", Score: 0.80},
		{SegmentID: "floor_seg", RecordID: "rec_other", PartKey: "body", Start: 0, End: 500, Text: "Autre dépêche.", Score: 0.40},
	}
	bundles, _ := fuseAndScore(req, cfg, dense, nil, nil)
	if len(bundles) < 2 {
		t.Fatalf("expected >= 2 bundles, got %d", len(bundles))
	}
	if bundles[0].RecordID != "rec_lead" {
		t.Fatalf("expected single-passage lead doc to outrank deep passing mention; got %+v", bundles[0].RecordID)
	}
}

func TestLogitSpacePreservesRawMarginsAndComputesLogOdds(t *testing.T) {
	sRaw := rerankScores{Prob: []float64{0.9999, 0.9999}, Raw: []float64{9.5, 4.1}}
	got := sRaw.logitSpace()
	if got[0] != 9.5 || got[1] != 4.1 {
		t.Fatalf("expected raw margins preserved, got %v", got)
	}

	// Probability log-odds fallback when endpoint does not expose raw_score.
	sProb := rerankScores{Prob: []float64{0.99, 0.5}}
	gotProb := sProb.logitSpace()
	if !(gotProb[0] > 4.0 && math.Abs(gotProb[1]) < 1e-9) {
		t.Fatalf("unexpected log-odds: %v", gotProb)
	}
}

func TestShardedRerankMergesInOrderAndReportsRootError(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var body struct {
			Texts []string `json:"texts"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		out := make([]map[string]any, len(body.Texts))
		for i, txt := range body.Texts {
			var v float64
			_, _ = fmt.Sscanf(txt, "doc%f", &v)
			out[i] = map[string]any{"index": i, "score": v / 100, "raw_score": v}
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	defer srv.Close()
	ret := retriever{client: srv.Client()}
	cfg, _ := readConfig(json.RawMessage(`{"rerank_endpoint":"` + srv.URL + `"}`))
	docs := make([]string, 9)
	for i := range docs {
		docs[i] = fmt.Sprintf("doc%d", i)
	}
	s, err := ret.callRerankerSharded(context.Background(), cfg, "q", docs, 3)
	if err != nil {
		t.Fatal(err)
	}
	if got := calls.Load(); got != 3 {
		t.Fatalf("expected 3 sharded calls, got %d", got)
	}
	for i := range docs {
		if s.Raw[i] != float64(i) {
			t.Fatalf("shard merge out of order: %v", s.Raw)
		}
	}

	// Verify HTTP 500 on one shard is never masked by context.Canceled on a slow sibling shard.
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Texts []string `json:"texts"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if len(body.Texts) > 0 && body.Texts[0] == "doc1" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	defer failSrv.Close()
	cfgFail, _ := readConfig(json.RawMessage(`{"rerank_endpoint":"` + failSrv.URL + `"}`))
	_, err = ret.callRerankerSharded(context.Background(), cfgFail, "q", []string{"doc0", "doc1", "doc2", "doc3"}, 2)
	if err == nil || !strings.Contains(err.Error(), "HTTP 500") {
		t.Fatalf("expected root HTTP 500 error, got %v", err)
	}
}

func TestRecallBandStraddlesCutAndPreservesHeadAndMonotonicity(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Texts []string `json:"texts"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		out := make([]map[string]any, len(body.Texts))
		for i, txt := range body.Texts {
			raw := 0.0
			switch {
			case strings.Contains(txt, "DOC_HEAD_TOP"):
				raw = 5.0
			case strings.Contains(txt, "DOC_HEAD_WEAK"):
				raw = -4.0
			case strings.Contains(txt, "DOC_BAND_GEM"):
				raw = 8.0
			}
			out[i] = map[string]any{"index": i, "score": 0.5, "raw_score": raw}
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	defer srv.Close()

	ret := retriever{client: srv.Client()}
	cfg, _ := readConfig(json.RawMessage(`{
		"rerank_endpoint": "` + srv.URL + `",
		"rerank_top_k": 3,
		"rerank_score_space": "logit",
		"rerank_ranking": "zscore",
		"rerank_weight": 0.9,
		"rerank_band_start": 1,
		"rerank_band_end": 5,
		"rerank_band_weight": 0.95,
		"rerank_parallel_requests": 1
	}`))
	mk := func(id, txt string, s float64) *recordBundle {
		c := quivrplugin.Candidate{SegmentID: id, RecordID: id, PartKey: "body", Start: 0, Text: txt, Score: s}
		return &recordBundle{RecordID: id, BestSeg: c, HasBestSeg: true, LeadSeg: &c, FinalScore: s, Explanation: "newsroom(convex,legs=2)"}
	}
	bundles := []*recordBundle{
		mk("H0", "DOC_HEAD_TOP", 0.95),
		mk("H1", "DOC_HEAD_WEAK", 0.85),
		mk("H2", "DOC_HEAD_WEAK", 0.80),
		mk("B0", "DOC_BAND_GEM", 0.70),
		mk("B1", "other", 0.65),
		mk("T0", "untouched tail", 0.50),
	}
	req := &quivrplugin.SearchRequest{Profile: "deep", Round: 2, Limit: 6}
	req.Query.Text = "q"
	out, meta, err := ret.applyTextRerank(context.Background(), req, cfg, time.Now(), bundles, cascadeTierFull)
	if err != nil {
		t.Fatal(err)
	}
	if meta.BandDocs != 2 || meta.BandGatedByLimit {
		t.Fatalf("expected band executed with 2 docs, got %+v", meta)
	}
	if out[0].RecordID != "H0" || out[1].RecordID != "B0" || out[5].RecordID != "T0" {
		t.Fatalf("unexpected Recall Band order: %s %s %s %s %s %s",
			out[0].RecordID, out[1].RecordID, out[2].RecordID, out[3].RecordID, out[4].RecordID, out[5].RecordID)
	}
	if out[1].Explanation != "newsroom+deep(band,tier=full)" {
		t.Fatalf("expected promoted band explanation updated with tier, got %q", out[1].Explanation)
	}
	for i, b := range out {
		if !strings.Contains(b.Explanation, "tier=full") {
			t.Fatalf("expected tier=full diagnostic on hit %d (%s), got %q", i, b.RecordID, b.Explanation)
		}
	}
	for i := 1; i < len(out); i++ {
		if out[i].FinalScore > out[i-1].FinalScore {
			t.Fatalf("non-monotonic scores at %d: %f > %f", i, out[i].FinalScore, out[i-1].FinalScore)
		}
	}
}

func TestDeepFallbackAndStrictErrorModes(t *testing.T) {
	mkReq := func(cfgJSON string) *quivrplugin.SearchRequest {
		req := &quivrplugin.SearchRequest{
			Profile:       "deep",
			Round:         2,
			Limit:         2,
			Configuration: json.RawMessage(cfgJSON),
			Spaces:        []quivrplugin.SearchSpace{{ID: "sp1", Role: "served"}},
			Served: []quivrplugin.ServedRequest{
				{
					Round:        1,
					RequestIndex: 0,
					Request:      quivrplugin.CandidateRequest{Primitive: quivrplugin.PrimitiveNearVector, QueryText: "harbour strike", Space: "sp1", K: 100},
					Candidates: []quivrplugin.Candidate{
						{SegmentID: "s1", RecordID: "r1", PartKey: "body", Start: 0, Text: "Harbour strike blocks ships", Score: 0.9},
						{SegmentID: "s2", RecordID: "r2", PartKey: "body", Start: 0, Text: "Other news", Score: 0.5},
					},
				},
			},
		}
		req.Query.Text = "harbour strike"
		req.Query.Mode = "semantic"
		return req
	}

	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer errSrv.Close()
	r := retriever{client: errSrv.Client()}

	// HTTP 503 with fallback_on_error: true returns Stage-1 ranking.
	ans, err := r.Search(context.Background(), mkReq(`{"rerank_endpoint":"`+errSrv.URL+`","rerank_parallel_requests":1,"fallback_on_error":true}`))
	if err != nil {
		t.Fatalf("expected graceful fallback on HTTP 503, got error: %v", err)
	}
	if len(ans.Ranking) != 2 || ans.Ranking[0].SegmentID != "s1" {
		t.Fatalf("unexpected fallback ranking: %+v", ans.Ranking)
	}

	// HTTP 503 with fallback_on_error: false returns retryable reranker_unavailable.
	if _, err := r.Search(context.Background(), mkReq(`{"rerank_endpoint":"`+errSrv.URL+`","rerank_parallel_requests":1,"fallback_on_error":false}`)); err == nil || !strings.Contains(err.Error(), "HTTP 503") {
		t.Fatalf("expected strict HTTP 503 error, got %v", err)
	}

	// Timeout with fallback_on_error: true vs false.
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	defer slowSrv.Close()
	rSlow := retriever{client: slowSrv.Client()}

	ansSlow, err := rSlow.Search(context.Background(), mkReq(`{"rerank_endpoint":"`+slowSrv.URL+`","rerank_timeout_ms":100,"rerank_parallel_requests":1,"fallback_on_error":true}`))
	if err != nil || len(ansSlow.Ranking) != 2 || ansSlow.Ranking[0].SegmentID != "s1" {
		t.Fatalf("expected graceful timeout fallback, got ans=%+v err=%v", ansSlow, err)
	}
	if _, err := rSlow.Search(context.Background(), mkReq(`{"rerank_endpoint":"`+slowSrv.URL+`","rerank_timeout_ms":100,"rerank_parallel_requests":1,"fallback_on_error":false}`)); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("expected strict timeout error, got %v", err)
	}
}

func TestRerankEndpointRejectsUserinfoAndFragment(t *testing.T) {
	for _, bad := range []string{"https://user:pass@example.org/rerank", "https://example.org/rerank#frag", "ftp://example.org/rerank", "https:///rerank", "http://:8080/rerank"} {
		if _, err := readConfig(json.RawMessage(`{"rerank_endpoint":"` + bad + `"}`)); err == nil {
			t.Fatalf("expected invalid rerank_endpoint %q to be rejected", bad)
		}
	}
}

func TestExplicitTitleAndHydratedLeadEnrichAboutnessAndSurrogates(t *testing.T) {
	deepCand := quivrplugin.Candidate{
		SegmentID:      "seg_deep_2",
		RecordID:       "rec_deep",
		PartKey:        "body",
		Start:          1800,
		End:            2400,
		Title:          "Accord commercial européen",
		Text:           "Les ministres ont détaillé le calendrier d'application au paragraphe trois.",
		PassageOrdinal: intPtr(2),
		TotalPassages:  5,
		LeadPassage:    "Accord commercial européen\n\nBruxelles et ses partenaires ont signé un accord douanier majeur.",
		Score:          0.84,
	}
	b := &recordBundle{
		RecordID:      "rec_deep",
		Title:         deepCand.Title,
		TotalPassages: deepCand.TotalPassages,
		LeadPassage:   deepCand.LeadPassage,
		BestSeg:       deepCand,
		HasBestSeg:    true,
	}

	gotTitle, gotLead := extractTitleAndLead(b, 250)
	if gotTitle != "Accord commercial européen" {
		t.Fatalf("expected explicit Candidate.Title, got %q", gotTitle)
	}
	if gotLead != "Bruxelles et ses partenaires ont signé un accord douanier majeur." {
		t.Fatalf("expected hydrated LeadPassage with duplicated title line stripped, got %q", gotLead)
	}

	sur := buildSurrogate(b, 1000)
	for _, want := range []string{"[TITLE]: Accord commercial européen", "[LEAD]: Bruxelles et ses partenaires", "[MATCHED DEEP PASSAGE]: Les ministres ont détaillé"} {
		if !strings.Contains(sur, want) {
			t.Fatalf("expected deep surrogate to contain %q, got %q", want, sur)
		}
	}
	if strings.Contains(sur, "NOT IN ARTICLE LEAD") {
		t.Fatalf("expected hydrated LeadPassage to replace missing-lead banner, got %q", sur)
	}

	const deepAtLimit = "[TITLE]: Accord commercial europée\n\n[LEAD]: Bruxelles et ses partenaires ont signé un accord d\n\n[MAT"
	if got := buildSurrogate(b, 100); got != deepAtLimit {
		t.Fatalf("100-rune surrogate = %q, want %q", got, deepAtLimit)
	}
	const leadAtLimit = "[TITLE]: Accord commercial européen\n\n[LEAD]: Bruxelles et ses partenaires ont signé"
	if got := buildLeadView(b, 83); got != leadAtLimit {
		t.Fatalf("83-rune lead view = %q, want %q", got, leadAtLimit)
	}

	lv := buildLeadView(b, 600)
	if !strings.Contains(lv, "[TITLE]: Accord commercial européen") || !strings.Contains(lv, "[LEAD]: Bruxelles et ses partenaires") || strings.Contains(lv, "[MATCHED DEEP PASSAGE]") {
		t.Fatalf("expected Recall Band lead view built from explicit Title + LeadPassage, got %q", lv)
	}
}

func TestExactPassageOrdinalAndTotalPassagesReplaceOffsetHeuristics(t *testing.T) {
	// PassageOrdinal==0 with Start>0 (e.g. after dateline trim) is still the exact lead.
	leadAfterDateline := quivrplugin.Candidate{
		SegmentID:      "s_lead_offset",
		RecordID:       "r_lead",
		PartKey:        "body",
		Start:          120,
		End:            600,
		PassageOrdinal: intPtr(0),
		TotalPassages:  1,
		Text:           "Grève portuaire à Marseille.",
		Score:          0.80,
	}
	if !isLeadSegment(leadAfterDateline) {
		t.Fatal("expected PassageOrdinal==0 to be recognized as lead regardless of Start offset")
	}

	// PassageOrdinal>0 with Start==0 (e.g. a later part starting at offset 0) is NOT the lead.
	deepPartZero := quivrplugin.Candidate{
		SegmentID:      "s_deep_zero",
		RecordID:       "r_deep_early",
		PartKey:        "sidebar",
		Start:          0,
		End:            400,
		PassageOrdinal: intPtr(1),
		TotalPassages:  5,
		Text:           "Rappel sur la grève portuaire.",
		Score:          0.82,
	}
	if isLeadSegment(deepPartZero) {
		t.Fatal("expected PassageOrdinal>0 to be treated as deep passage even when Start==0")
	}

	deepTail := quivrplugin.Candidate{
		SegmentID:      "s_deep_tail",
		RecordID:       "r_deep_tail",
		PartKey:        "body",
		Start:          4000,
		End:            4500,
		PassageOrdinal: intPtr(4),
		TotalPassages:  5,
		Text:           "Rappel sur la grève portuaire.",
		Score:          0.82,
	}
	floor := quivrplugin.Candidate{
		SegmentID:      "s_floor",
		RecordID:       "r_floor",
		PartKey:        "body",
		Start:          0,
		End:            300,
		PassageOrdinal: intPtr(0),
		TotalPassages:  2,
		Text:           "Autre sujet.",
		Score:          0.40,
	}

	req := &quivrplugin.SearchRequest{Profile: "default", Round: 2, Limit: 5}
	req.Query.Text = "grève portuaire"
	req.Query.Mode = "semantic"
	cfg, _ := readConfig(json.RawMessage(`{"title_lead_weight":0,"metadata_overlap_weight":0,"date_alignment_weight":0,"passage_ratio_weight":0.30}`))
	bundles, _ := fuseAndScore(req, cfg, []quivrplugin.Candidate{deepTail, deepPartZero, leadAfterDateline, floor}, nil, nil)
	if len(bundles) != 4 {
		t.Fatalf("expected 4 bundles, got %d", len(bundles))
	}
	if bundles[0].RecordID != "r_lead" || bundles[1].RecordID != "r_deep_early" || bundles[2].RecordID != "r_deep_tail" {
		t.Fatalf("expected single-passage lead > early deep (ord 1/5) > buried tail (ord 4/5); got %s, %s, %s",
			bundles[0].RecordID, bundles[1].RecordID, bundles[2].RecordID)
	}
}

func TestCommonMetadataOverlapDateAlignmentAndPoolRecency(t *testing.T) {
	mkCand := func(id string, score float64, meta *quivrplugin.CommonMetadata) quivrplugin.Candidate {
		return quivrplugin.Candidate{
			SegmentID:      "seg_" + id,
			RecordID:       "rec_" + id,
			PartKey:        "body",
			Start:          0,
			End:            80,
			Text:           "Communiqué sur le budget public.",
			PassageOrdinal: intPtr(0),
			TotalPassages:  1,
			CommonMetadata: meta,
			Score:          score,
		}
	}

	// 1. Metadata facet overlap + date-mention alignment (EN/FR month+year & year, including lowercase RFC3339 t/z) boost matching candidate.
	cMatch := mkCand("match", 0.78, &quivrplugin.CommonMetadata{
		PublishedAt: "2025-03-12t09:00:00z",
		Subjects:    []string{"finances publiques"},
		Tags:        []string{"budget"},
		Place:       []string{"Paris"},
		Author:      []string{"Claire Moreau"},
	})
	cStale := mkCand("stale", 0.80, &quivrplugin.CommonMetadata{
		PublishedAt: "2021-07-04T09:00:00Z",
		Subjects:    []string{"sport"},
		Place:       []string{"Lyon"},
	})
	cFloor := mkCand("floor", 0.30, nil)

	req := &quivrplugin.SearchRequest{Profile: "default", Round: 2, Limit: 5}
	req.Query.Text = "budget Paris mars 2025 Claire Moreau"
	req.Query.Mode = "semantic"

	cfgOn, _ := readConfig(json.RawMessage(`{"title_lead_weight":0,"passage_ratio_weight":0,"passage_support_weight":0,"metadata_overlap_weight":0.10,"date_alignment_weight":0.08}`))
	onBundles, _ := fuseAndScore(req, cfgOn, []quivrplugin.Candidate{cStale, cMatch, cFloor}, nil, nil)
	if onBundles[0].RecordID != "rec_match" {
		t.Fatalf("expected metadata+date match to outrank stale candidate, got %s first", onBundles[0].RecordID)
	}

	// Opt-out with 0 weights restores pure Stage-1 dense order.
	cfgOff, _ := readConfig(json.RawMessage(`{"title_lead_weight":0,"passage_ratio_weight":0,"passage_support_weight":0,"metadata_overlap_weight":0,"date_alignment_weight":0}`))
	offBundles, _ := fuseAndScore(req, cfgOff, []quivrplugin.Candidate{cStale, cMatch, cFloor}, nil, nil)
	if offBundles[0].RecordID != "rec_stale" {
		t.Fatalf("expected 0 weights to disable metadata/date boosting, got %s first", offBundles[0].RecordID)
	}

	// 2. Opt-in deterministic pool-relative recency boost promotes fresher dispatch when enabled.
	reqNoDate := &quivrplugin.SearchRequest{Profile: "default", Round: 2, Limit: 5}
	reqNoDate.Query.Text = "budget public"
	reqNoDate.Query.Mode = "semantic"
	cFresh := mkCand("fresh", 0.78, &quivrplugin.CommonMetadata{PublishedAt: "2026-11-27T10:00:00Z"})
	cOld := mkCand("old", 0.80, &quivrplugin.CommonMetadata{PublishedAt: "2026-06-01T10:00:00Z"})

	cfgDefaultRecency, _ := readConfig(json.RawMessage(`{"title_lead_weight":0,"passage_ratio_weight":0,"passage_support_weight":0,"metadata_overlap_weight":0,"date_alignment_weight":0}`))
	bArchival, _ := fuseAndScore(reqNoDate, cfgDefaultRecency, []quivrplugin.Candidate{cOld, cFresh, cFloor}, nil, nil)
	if bArchival[0].RecordID != "rec_old" {
		t.Fatalf("expected recency_weight=0 default to preserve archival order, got %s first", bArchival[0].RecordID)
	}

	cfgRecencyOn, _ := readConfig(json.RawMessage(`{"title_lead_weight":0,"passage_ratio_weight":0,"passage_support_weight":0,"metadata_overlap_weight":0,"date_alignment_weight":0,"recency_weight":0.10,"recency_half_life_days":30}`))
	bLive1, _ := fuseAndScore(reqNoDate, cfgRecencyOn, []quivrplugin.Candidate{cOld, cFresh, cFloor}, nil, nil)
	bLive2, _ := fuseAndScore(reqNoDate, cfgRecencyOn, []quivrplugin.Candidate{cOld, cFresh, cFloor}, nil, nil)
	if bLive1[0].RecordID != "rec_fresh" {
		t.Fatalf("expected recency_weight>0 to boost fresher dispatch, got %s first", bLive1[0].RecordID)
	}
	if bLive1[0].FinalScore != bLive2[0].FinalScore {
		t.Fatalf("pool-relative recency must be strictly deterministic: %f vs %f", bLive1[0].FinalScore, bLive2[0].FinalScore)
	}

	// 3. Date parser handles EN month-day-year, FR day-month-year, ISO, and standalone years.
	dates := extractQueryDates("March 14, 2025 summit and 2024-11 review in 2023")
	if len(dates) != 3 || dates[0] != (queryDate{Year: 2024, Month: 11}) || dates[1] != (queryDate{Year: 2025, Month: 3}) || dates[2] != (queryDate{Year: 2023, Month: 0}) {
		t.Fatalf("unexpected extracted query dates: %+v", dates)
	}
}

func TestLimitGatedRecallBandSkipsWhenLimitAtOrBelowBandStartAndPreservesTop30(t *testing.T) {
	var lastDocs atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Texts []string `json:"texts"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		lastDocs.Store(int32(len(body.Texts)))
		out := make([]map[string]any, len(body.Texts))
		for i, txt := range body.Texts {
			// Batch-size-independent cross-encoder score per document.
			raw := float64(100-i) * 0.1
			if strings.Contains(txt, "BAND_GEM_DOC") {
				raw = 25.0
			} else if strings.Contains(txt, "HEAD_TOP_00") {
				raw = 15.0
			}
			out[i] = map[string]any{"index": i, "score": 0.5, "raw_score": raw}
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	defer srv.Close()

	mkReq := func(limit int) *quivrplugin.SearchRequest {
		cands := make([]quivrplugin.Candidate, 60)
		for i := range cands {
			txt := fmt.Sprintf("Dispatch body %02d about maritime port negotiations.", i)
			if i == 0 {
				txt = "HEAD_TOP_00 " + txt
			}
			if i == 45 {
				txt = "BAND_GEM_DOC " + txt
			}
			cands[i] = quivrplugin.Candidate{
				SegmentID:      fmt.Sprintf("seg_%02d", i),
				RecordID:       fmt.Sprintf("rec_%02d", i),
				PartKey:        "body",
				Start:          0,
				End:            len(txt),
				Title:          fmt.Sprintf("Title %02d", i),
				Text:           txt,
				PassageOrdinal: intPtr(0),
				TotalPassages:  1,
				Score:          1.0 - float64(i)*0.01,
			}
		}
		req := &quivrplugin.SearchRequest{
			Profile: "deep",
			Round:   2,
			Limit:   limit,
			Configuration: json.RawMessage(fmt.Sprintf(`{
				"rerank_endpoint": %q,
				"rerank_top_k": 40,
				"rerank_band_start": 30,
				"rerank_band_end": 60,
				"rerank_band_weight": 0.95,
				"rerank_parallel_requests": 1,
				"dense_view_mode": "none",
				"lexical_view_mode": "none"
			}`, srv.URL)),
			Spaces: []quivrplugin.SearchSpace{{ID: "sp1", Role: "served"}},
			Served: []quivrplugin.ServedRequest{{
				Round:        1,
				RequestIndex: 0,
				Request:      quivrplugin.CandidateRequest{Primitive: quivrplugin.PrimitiveNearVector, QueryText: "maritime port", Space: "sp1", K: 100},
				Candidates:   cands,
			}},
		}
		req.Query.Text = "maritime port"
		req.Query.Mode = "semantic"
		return req
	}

	ret := retriever{client: srv.Client()}

	// Full limit=60 (> bandStart=30) MUST execute Recall Band (40 head + 20 band = 60 docs).
	ans60, err := ret.Search(context.Background(), mkReq(60))
	if err != nil {
		t.Fatal(err)
	}
	if got := lastDocs.Load(); got != 60 {
		t.Fatalf("expected limit=60 to send 60 docs (head+band), got %d", got)
	}
	if ans60.Ranking[30].SegmentID != "seg_45" || ans60.Ranking[30].Explanation != "newsroom+deep(band,tier=full)" {
		t.Fatalf("expected BAND_GEM_DOC promoted to rank 30 when limit>bandStart, got %+v", ans60.Ranking[30])
	}
	for i, hit := range ans60.Ranking {
		if !strings.Contains(hit.Explanation, "tier=full") {
			t.Fatalf("expected tier=full on all returned hits (index %d): %+v", i, hit)
		}
	}

	// limit=10 (<= bandStart=30) MUST skip Recall Band (only 40 head docs) with identical top-10 scores.
	ans10, err := ret.Search(context.Background(), mkReq(10))
	if err != nil {
		t.Fatal(err)
	}
	if got := lastDocs.Load(); got != 40 {
		t.Fatalf("expected limit=10 to gate Recall Band and send 40 docs, got %d", got)
	}
	for i := 0; i < 10; i++ {
		if ans10.Ranking[i].SegmentID != ans60.Ranking[i].SegmentID || ans10.Ranking[i].Score != ans60.Ranking[i].Score {
			t.Fatalf("top-10 mismatch at %d: limit10=%+v vs limit60=%+v", i, ans10.Ranking[i], ans60.Ranking[i])
		}
	}

	// limit=30 (== bandStart=30) MUST also skip Recall Band with identical top-30 scores.
	ans30, err := ret.Search(context.Background(), mkReq(30))
	if err != nil {
		t.Fatal(err)
	}
	if got := lastDocs.Load(); got != 40 {
		t.Fatalf("expected limit=30 to gate Recall Band and send 40 docs, got %d", got)
	}
	for i := 0; i < 30; i++ {
		if ans30.Ranking[i].SegmentID != ans60.Ranking[i].SegmentID || ans30.Ranking[i].Score != ans60.Ranking[i].Score {
			t.Fatalf("top-30 mismatch at %d: limit30=%+v vs limit60=%+v", i, ans30.Ranking[i], ans60.Ranking[i])
		}
	}

	// limit=31 (> bandStart=30) MUST run Recall Band and return the promoted band hit at rank 30.
	ans31, err := ret.Search(context.Background(), mkReq(31))
	if err != nil {
		t.Fatal(err)
	}
	if got := lastDocs.Load(); got != 60 {
		t.Fatalf("expected limit=31 to run Recall Band and send 60 docs, got %d", got)
	}
	if ans31.Ranking[30].SegmentID != "seg_45" {
		t.Fatalf("expected limit=31 rank 30 to be promoted band hit seg_45, got %+v", ans31.Ranking[30])
	}

	// When rerank_top_k < rerank_band_start (e.g. top_k=20, band_start=30, band_end=50),
	// the configured rerank_band_start=30 governs both gating and reordering without clamping down to 20.
	mkSmallTopKReq := func(limit int) *quivrplugin.SearchRequest {
		req := mkReq(limit)
		req.Configuration = json.RawMessage(fmt.Sprintf(`{
			"rerank_endpoint": %q,
			"rerank_top_k": 20,
			"rerank_band_start": 30,
			"rerank_band_end": 50,
			"rerank_band_weight": 0.95,
			"rerank_parallel_requests": 1,
			"dense_view_mode": "none",
			"lexical_view_mode": "none"
		}`, srv.URL))
		return req
	}
	ans25, err := ret.Search(context.Background(), mkSmallTopKReq(25))
	if err != nil {
		t.Fatal(err)
	}
	if got := lastDocs.Load(); got != 20 {
		t.Fatalf("expected limit=25 <= rerank_band_start=30 to gate Recall Band even when rerank_top_k=20, got %d docs", got)
	}
	for i, hit := range ans25.Ranking {
		if !strings.Contains(hit.Explanation, "tier=full") {
			t.Fatalf("expected tier=full on returned hit %d (including tail beyond topK=20), got %q", i, hit.Explanation)
		}
	}
	ans40, err := ret.Search(context.Background(), mkSmallTopKReq(40))
	if err != nil {
		t.Fatal(err)
	}
	if got := lastDocs.Load(); got != 40 {
		t.Fatalf("expected limit=40 > band_start=30 with top_k=20, band=30..50 to send 20 head + 20 band = 40 docs, got %d", got)
	}
	if ans40.Ranking[30].SegmentID != "seg_45" || ans40.Ranking[30].Explanation != "newsroom+deep(band,tier=full)" {
		t.Fatalf("expected BAND_GEM_DOC promoted to rank 30 (not rank 20), got rank20=%+v rank30=%+v", ans40.Ranking[20], ans40.Ranking[30])
	}
	for i := 0; i < 25; i++ {
		if ans25.Ranking[i].SegmentID != ans40.Ranking[i].SegmentID {
			t.Fatalf("ranks below rerank_band_start=30 must be identical: idx %d limit25=%s vs limit40=%s", i, ans25.Ranking[i].SegmentID, ans40.Ranking[i].SegmentID)
		}
	}
}

func TestAdaptiveCascadeThreeTiersAndSchemaDiagnostics(t *testing.T) {
	// 1. Direct tier decision boundary table.
	th := cascadeThresholds{
		HighJaccard:   0.50,
		HighMargin:    0.15,
		HighDGap:      2.25,
		MediumEnabled: true,
		MediumJaccard: 0.30,
		MediumMargin:  0.08,
		MediumDGap:    1.50,
	}
	cases := []struct {
		name string
		conf stage1Confidence
		th   cascadeThresholds
		want cascadeTier
	}{
		{"high_skip", stage1Confidence{Jaccard10: 0.60, ScoreMargin: 0.25, DenseGap: 2.80}, th, cascadeTierSkip},
		{"medium_fast", stage1Confidence{Jaccard10: 0.40, ScoreMargin: 0.12, DenseGap: 1.90}, th, cascadeTierFast},
		{"low_full_jaccard", stage1Confidence{Jaccard10: 0.20, ScoreMargin: 0.25, DenseGap: 2.80}, th, cascadeTierFull},
		{"low_full_dgap", stage1Confidence{Jaccard10: 0.45, ScoreMargin: 0.14, DenseGap: 1.10}, th, cascadeTierFull},
		{
			"medium_disabled_falls_to_full",
			stage1Confidence{Jaccard10: 0.40, ScoreMargin: 0.12, DenseGap: 1.90},
			cascadeThresholds{HighJaccard: 0.50, HighMargin: 0.15, HighDGap: 2.25, MediumEnabled: false, MediumJaccard: 0.30, MediumMargin: 0.08, MediumDGap: 1.50},
			cascadeTierFull,
		},
	}
	for _, tc := range cases {
		if got := decideCascadeTier(tc.conf, tc.th); got != tc.want {
			t.Fatalf("%s: decideCascadeTier=%q want %q", tc.name, got, tc.want)
		}
	}

	// 2. End-to-end Search() verification for skip, fast, full, and adaptive_cascade=false.
	var mu sync.Mutex
	var calls int
	var receivedDocs []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Texts []string `json:"texts"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		calls++
		receivedDocs = append([]string(nil), body.Texts...)
		mu.Unlock()
		out := make([]map[string]any, len(body.Texts))
		for i := range body.Texts {
			out[i] = map[string]any{"index": i, "score": 0.5, "raw_score": float64(len(body.Texts) - i)}
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	defer srv.Close()

	resetCalls := func() {
		mu.Lock()
		calls = 0
		receivedDocs = nil
		mu.Unlock()
	}

	longBody := strings.Repeat("editorial dispatch content ", 120) // > 3000 chars
	mkServed := func(overlap int, topBoost float64) []quivrplugin.ServedRequest {
		dense := make([]quivrplugin.Candidate, 40)
		for i := range dense {
			score := 0.40 - float64(i)*0.002
			if i < 5 {
				score = 0.40 + topBoost - float64(i)*0.01
			}
			dense[i] = quivrplugin.Candidate{
				SegmentID:      fmt.Sprintf("seg_d_%02d", i),
				RecordID:       fmt.Sprintf("rec_%02d", i),
				VersionID:      "v1",
				PartKey:        "body",
				Start:          0,
				End:            len(longBody),
				Title:          fmt.Sprintf("Headline %02d", i),
				Text:           longBody,
				PassageOrdinal: intPtr(0),
				TotalPassages:  1,
				Score:          score,
			}
		}
		lex := make([]quivrplugin.Candidate, 10)
		for i := 0; i < 10; i++ {
			recID := fmt.Sprintf("rec_lexonly_%02d", i)
			segID := fmt.Sprintf("seg_l_%02d", i)
			if i < overlap {
				recID = fmt.Sprintf("rec_%02d", i)
				segID = fmt.Sprintf("seg_d_%02d", i)
			}
			lex[i] = quivrplugin.Candidate{
				SegmentID:      segID,
				RecordID:       recID,
				VersionID:      "v1",
				PartKey:        "body",
				Start:          0,
				End:            len(longBody),
				Title:          fmt.Sprintf("Lex Headline %02d", i),
				Text:           longBody,
				PassageOrdinal: intPtr(0),
				TotalPassages:  1,
				Score:          20.0 - float64(i)*1.5,
			}
		}
		return []quivrplugin.ServedRequest{
			{
				Round:        1,
				RequestIndex: 0,
				Request:      quivrplugin.CandidateRequest{Primitive: quivrplugin.PrimitiveNearVector, QueryText: "harbour strike", Space: "sp1", K: 100},
				Candidates:   dense,
			},
			{
				Round:        1,
				RequestIndex: 1,
				Request:      quivrplugin.CandidateRequest{Primitive: quivrplugin.PrimitiveBM25, QueryText: "harbour strike", Field: quivrplugin.FieldSource, K: 60, GroupBy: "record"},
				Candidates:   lex,
			},
		}
	}

	mkSearchReq := func(cfgJSON string, limit int, served []quivrplugin.ServedRequest) *quivrplugin.SearchRequest {
		req := &quivrplugin.SearchRequest{
			Profile:       "deep",
			Round:         2,
			Limit:         limit,
			Configuration: json.RawMessage(cfgJSON),
			Spaces:        []quivrplugin.SearchSpace{{ID: "sp1", Role: "served"}},
			Served:        served,
		}
		req.Query.Text = "harbour strike"
		req.Query.Mode = "hybrid"
		return req
	}

	ret := retriever{client: srv.Client()}
	cascadeCfg := fmt.Sprintf(`{
		"rerank_endpoint": %q,
		"rerank_top_k": 35,
		"rerank_max_doc_chars": 2000,
		"rerank_band_start": 25,
		"rerank_band_end": 40,
		"rerank_parallel_requests": 1,
		"dense_view_mode": "none",
		"lexical_view_mode": "none",
		"adaptive_cascade": true,
		"cascade_jaccard_threshold": 0.50,
		"cascade_margin_threshold": 0.15,
		"cascade_dgap_threshold": 2.25,
		"cascade_medium_top_k": 15,
		"cascade_medium_max_doc_chars": 800,
		"cascade_medium_jaccard_threshold": 0.30,
		"cascade_medium_margin_threshold": 0.08,
		"cascade_medium_dgap_threshold": 1.50
	}`, srv.URL)

	// High confidence (overlap=8/10 -> Jaccard10=0.667, large dense gap & margin) -> tier=skip, 0 GPU calls.
	resetCalls()
	ansSkip, err := ret.Search(context.Background(), mkSearchReq(cascadeCfg, 10, mkServed(8, 0.50)))
	if err != nil {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Fatalf("expected 0 reranker calls on high-confidence skip tier, got %d", calls)
	}
	if !strings.Contains(ansSkip.Ranking[0].Explanation, "tier=skip") {
		t.Fatalf("expected tier=skip diagnostic in explanation, got %q", ansSkip.Ranking[0].Explanation)
	}

	// Medium confidence (overlap=5/10 -> Jaccard10=5/15=0.333, below high 0.50, above medium 0.30) -> tier=fast, 15 docs @ <=800 chars, no band even with limit=30.
	resetCalls()
	ansFast, err := ret.Search(context.Background(), mkSearchReq(cascadeCfg, 30, mkServed(5, 0.45)))
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("expected 1 reranker call on medium-confidence fast tier, got %d", calls)
	}
	if len(receivedDocs) != 15 {
		t.Fatalf("expected fast tier to send cascade_medium_top_k=15 docs (no Recall Band), got %d", len(receivedDocs))
	}
	for i, doc := range receivedDocs {
		if n := utf8.RuneCountInString(doc); n > 800 {
			t.Fatalf("fast tier doc %d exceeded cascade_medium_max_doc_chars=800: got %d runes", i, n)
		}
	}
	for i, hit := range ansFast.Ranking {
		if !strings.Contains(hit.Explanation, "tier=fast") {
			t.Fatalf("expected tier=fast diagnostic on every returned hit (including tail hit %d), got %q", i, hit.Explanation)
		}
		if i > 0 && hit.Score > ansFast.Ranking[i-1].Score {
			t.Fatalf("fast tier ranking not monotonic at %d: %f > %f", i, hit.Score, ansFast.Ranking[i-1].Score)
		}
	}

	// Low confidence (overlap=1/10 -> Jaccard10=1/19=0.053) -> tier=full, full rerank_top_k=35 docs @ >800 chars (up to 2000).
	resetCalls()
	ansFull, err := ret.Search(context.Background(), mkSearchReq(cascadeCfg, 10, mkServed(1, 0.05)))
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 || len(receivedDocs) != 35 {
		t.Fatalf("expected full tier (limit=10<=bandStart=25) to send 35 docs in 1 call, got calls=%d docs=%d", calls, len(receivedDocs))
	}
	if n := utf8.RuneCountInString(receivedDocs[0]); n <= 800 || n > 2000 {
		t.Fatalf("expected full tier surrogate between 801..2000 runes, got %d", n)
	}
	if !strings.Contains(ansFull.Ranking[0].Explanation, "tier=full") {
		t.Fatalf("expected tier=full diagnostic in explanation, got %q", ansFull.Ranking[0].Explanation)
	}

	// Default adaptive_cascade=false ignores high confidence and always runs tier=full.
	resetCalls()
	offCfg := strings.Replace(cascadeCfg, `"adaptive_cascade": true`, `"adaptive_cascade": false`, 1)
	ansOff, err := ret.Search(context.Background(), mkSearchReq(offCfg, 10, mkServed(8, 0.50)))
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 || len(receivedDocs) != 35 || !strings.Contains(ansOff.Ranking[0].Explanation, "tier=full") {
		t.Fatalf("expected adaptive_cascade=false to run full tier, got calls=%d docs=%d exp=%q", calls, len(receivedDocs), ansOff.Ranking[0].Explanation)
	}

	// 3. Validate manifest schema (additionalProperties: false) + structured trace log via Plugin.Handler().
	secretBytes := []byte("0123456789abcdef0123456789abcdef")
	secretB64 := base64.RawURLEncoding.EncodeToString(secretBytes)
	t.Setenv(quivrplugin.EnvSigningKeys, fmt.Sprintf(`{"active":"k1","keys":[{"id":"k1","secret":%q,"not_before":0,"not_after":0}]}`, secretB64))
	signRequest := func(method, target string, body []byte) string {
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

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	p, err := quivrplugin.New("../quivr-plugin.yaml", quivrplugin.WithLogger(logger))
	if err != nil {
		t.Fatalf("load manifest: %v", err)
	}
	if err := p.Retrieval(ret); err != nil {
		t.Fatal(err)
	}
	h, err := p.Handler()
	if err != nil {
		t.Fatal(err)
	}

	postSearch := func(cfgObj map[string]any, served []quivrplugin.ServedRequest) *httptest.ResponseRecorder {
		payload := map[string]any{
			"invocation_id":   "inv_cascade_test",
			"contribution":    "retrieval",
			"organization_id": "org_1",
			"configuration":   cfgObj,
			"profile":         "deep",
			"round":           2,
			"query":           map[string]any{"text": "harbour strike", "mode": "hybrid"},
			"limit":           10,
			"scope":           map[string]any{"corpus_ids": []string{"c1"}},
			"spaces":          []map[string]any{{"id": "sp1", "owner": map[string]any{"kind": "engine"}, "model": "google/embeddinggemma-2", "dimensions": 768, "metric": "cosine", "indexes": []string{"hnsw"}, "query_modalities": []string{"text"}, "role": "served", "coverage": map[string]any{"segments": 100, "total": 100}}},
			"served":          served,
		}
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		const target = "/v0/contributions/retrieval/search"
		req := httptest.NewRequest(http.MethodPost, target, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", signRequest(http.MethodPost, target, raw))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	validCfg := map[string]any{
		"rerank_endpoint":                  srv.URL,
		"adaptive_cascade":                 true,
		"cascade_medium_top_k":             20,
		"cascade_medium_max_doc_chars":     1000,
		"cascade_medium_jaccard_threshold": 0.30,
		"cascade_medium_margin_threshold":  0.08,
		"cascade_medium_dgap_threshold":    1.50,
		"rerank_parallel_requests":         1,
		"dense_view_mode":                  "none",
		"lexical_view_mode":                "none",
	}

	// Valid new cascade_medium_* keys are accepted and emit structured trace logs for all 3 tiers.
	for _, tc := range []struct {
		wantTier string
		served   []quivrplugin.ServedRequest
	}{
		{"tier=skip", mkServed(8, 0.50)},
		{"tier=fast", mkServed(5, 0.45)},
		{"tier=full", mkServed(1, 0.05)},
	} {
		logBuf.Reset()
		recOK := postSearch(validCfg, tc.served)
		if recOK.Code != http.StatusOK {
			t.Fatalf("%s: expected HTTP 200 for valid 3-tier cascade config, got %d: %s", tc.wantTier, recOK.Code, recOK.Body.String())
		}
		if !strings.Contains(logBuf.String(), tc.wantTier) {
			t.Fatalf("expected structured trace log containing %q, got %q", tc.wantTier, logBuf.String())
		}
	}

	// Unknown config key must still be rejected under additionalProperties: false.
	recBad := postSearch(map[string]any{"cascade_unknown_knob": 1}, mkServed(8, 0.50))
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("expected HTTP 400 for unknown config property, got %d: %s", recBad.Code, recBad.Body.String())
	}
}

func TestRerankDeadlineSafetyMarginAndSingleShard(t *testing.T) {
	// 1. Deterministic deadline math (no wall-clock waits).
	base := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	started := base
	now := base.Add(20 * time.Millisecond)

	// Tight context deadline (< 300ms remaining) leaves no safe rerank window.
	tightCtx, tightCancel := context.WithDeadline(context.Background(), now.Add(250*time.Millisecond))
	defer tightCancel()
	if _, ok := computeRerankDeadline(tightCtx, nil, 12000, started, now); ok {
		t.Fatal("expected deadline within 300ms safety margin to report exhausted budget")
	}

	// Parent deadline 1000ms away with rerank_timeout_ms=12000 bounds to parent - 300ms = now + 700ms.
	boundedCtx, boundedCancel := context.WithDeadline(context.Background(), now.Add(1000*time.Millisecond))
	defer boundedCancel()
	gotDeadline, ok := computeRerankDeadline(boundedCtx, nil, 12000, started, now)
	if !ok || !gotDeadline.Equal(now.Add(700*time.Millisecond)) {
		t.Fatalf("expected deadline=%v ok=true, got %v ok=%v", now.Add(700*time.Millisecond), gotDeadline, ok)
	}

	// Request budget tighter than context deadline reserves both safety margin (300ms) and
	// inbound transport/decode slack (200ms) on relative RemainingTimeMS snapshots.
	if _, ok := computeRerankDeadline(boundedCtx, &quivrplugin.SearchBudget{RemainingTimeMS: 450}, 12000, started, now); ok {
		t.Fatal("expected relative RemainingTimeMS <= 500ms (safety + transport margin) to report exhausted budget")
	}
	gotBudget, ok := computeRerankDeadline(boundedCtx, &quivrplugin.SearchBudget{RemainingTimeMS: 800}, 12000, started, now)
	wantBudget := started.Add(800*time.Millisecond - rerankBudgetMargin)
	if !ok || !gotBudget.Equal(wantBudget) {
		t.Fatalf("expected budget deadline=%v ok=true, got %v ok=%v", wantBudget, gotBudget, ok)
	}

	// Configured rerank_timeout_ms smaller than remaining - 300ms wins directly without extra margin deduction.
	gotCfg, ok := computeRerankDeadline(boundedCtx, nil, 150, started, now)
	if !ok || !gotCfg.Equal(now.Add(150*time.Millisecond)) {
		t.Fatalf("expected configured timeout deadline=%v ok=true, got %v ok=%v", now.Add(150*time.Millisecond), gotCfg, ok)
	}

	// 2. End-to-end tight-deadline graceful fallback returns Stage-1 hits with 0 error and headroom left.
	var hitCount atomic.Int32
	release := make(chan struct{})
	hangSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitCount.Add(1)
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer func() {
		close(release)
		hangSrv.Close()
	}()

	mkReq := func(cfgJSON string, budget *quivrplugin.SearchBudget) *quivrplugin.SearchRequest {
		req := &quivrplugin.SearchRequest{
			Profile:       "deep",
			Round:         2,
			Limit:         2,
			Budget:        budget,
			Configuration: json.RawMessage(cfgJSON),
			Spaces:        []quivrplugin.SearchSpace{{ID: "sp1", Role: "served"}},
			Served: []quivrplugin.ServedRequest{{
				Round:        1,
				RequestIndex: 0,
				Request:      quivrplugin.CandidateRequest{Primitive: quivrplugin.PrimitiveNearVector, QueryText: "harbour strike", Space: "sp1", K: 100},
				Candidates: []quivrplugin.Candidate{
					{SegmentID: "s1", RecordID: "r1", PartKey: "body", Start: 0, Text: "Harbour strike blocks ships", Score: 0.9},
					{SegmentID: "s2", RecordID: "r2", PartKey: "body", Start: 0, Text: "Other news", Score: 0.5},
				},
			}},
		}
		req.Query.Text = "harbour strike"
		req.Query.Mode = "semantic"
		return req
	}

	ret := retriever{client: hangSrv.Client()}
	cfgJSON := fmt.Sprintf(`{"rerank_endpoint":%q,"rerank_timeout_ms":12000,"rerank_parallel_requests":1,"fallback_on_error":true}`, hangSrv.URL)

	// Sub-margin deadline (200ms < 300ms): immediately falls back to Stage-1 without calling reranker.
	ctxSub, cancelSub := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancelSub()
	ansSub, err := ret.Search(ctxSub, mkReq(cfgJSON, nil))
	if err != nil {
		t.Fatalf("expected graceful Stage-1 fallback under sub-margin deadline, got err=%v", err)
	}
	if hitCount.Load() != 0 {
		t.Fatalf("expected 0 reranker HTTP calls when remaining deadline < 300ms safety margin, got %d", hitCount.Load())
	}
	if len(ansSub.Ranking) != 2 || ansSub.Ranking[0].SegmentID != "s1" || !strings.Contains(ansSub.Ranking[0].Explanation, "fallback=budget") {
		t.Fatalf("unexpected sub-margin fallback ranking: %+v", ansSub.Ranking)
	}

	// Slightly above margin (380ms -> ~80ms rerank window, 300ms margin): hanging reranker is canceled well before parent deadline.
	ctxAbove, cancelAbove := context.WithTimeout(context.Background(), 380*time.Millisecond)
	defer cancelAbove()
	parentDeadline, _ := ctxAbove.Deadline()
	ansAbove, err := ret.Search(ctxAbove, mkReq(cfgJSON, nil))
	if err != nil {
		t.Fatalf("expected graceful Stage-1 fallback when hanging reranker hits bounded deadline, got err=%v", err)
	}
	if ctxAbove.Err() != nil {
		t.Fatalf("parent context must still be alive after bounded rerank fallback, got %v", ctxAbove.Err())
	}
	if rem := time.Until(parentDeadline); rem < 150*time.Millisecond {
		t.Fatalf("expected >=150ms safety margin remaining before parent deadline, got %v", rem)
	}
	if len(ansAbove.Ranking) != 2 || ansAbove.Ranking[0].SegmentID != "s1" || !strings.Contains(ansAbove.Ranking[0].Explanation, "fallback=timeout") {
		t.Fatalf("unexpected timeout fallback ranking: %+v", ansAbove.Ranking)
	}

	// 3. Single-shard option (rerank_parallel_requests: 1) sends a large 50-doc batch in 1 HTTP call.
	var singleCalls atomic.Int32
	var singleDocs atomic.Int32
	singleSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		singleCalls.Add(1)
		var body struct {
			Texts []string `json:"texts"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		singleDocs.Add(int32(len(body.Texts)))
		out := make([]map[string]any, len(body.Texts))
		for i := range body.Texts {
			out[i] = map[string]any{"index": i, "score": 0.5, "raw_score": float64(len(body.Texts) - i)}
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	defer singleSrv.Close()
	retSingle := retriever{client: singleSrv.Client()}
	cfgSingle, err := readConfig(json.RawMessage(fmt.Sprintf(`{"rerank_endpoint":%q,"rerank_parallel_requests":1}`, singleSrv.URL)))
	if err != nil {
		t.Fatal(err)
	}
	docs50 := make([]string, 50)
	for i := range docs50 {
		docs50[i] = fmt.Sprintf("doc_%02d", i)
	}
	if _, err := retSingle.callRerankerSharded(context.Background(), cfgSingle, "q", docs50, cfgSingle.RerankParallelRequests); err != nil {
		t.Fatal(err)
	}
	if singleCalls.Load() != 1 || singleDocs.Load() != 50 {
		t.Fatalf("expected single-shard option to send 50 docs in 1 request, got calls=%d docs=%d", singleCalls.Load(), singleDocs.Load())
	}
}

func BenchmarkDeepRerankLimitGatingAndCascade(b *testing.B) {
	var totalDocs atomic.Int64
	var totalReqBytes atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Texts []string `json:"texts"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		totalDocs.Add(int64(len(body.Texts)))
		totalReqBytes.Add(r.ContentLength)
		out := make([]map[string]any, len(body.Texts))
		for i := range body.Texts {
			out[i] = map[string]any{"index": i, "score": 0.5, "raw_score": float64(len(body.Texts) - i)}
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	defer srv.Close()

	longBody := strings.Repeat("editorial dispatch newsroom passage ", 80)
	mkServed := func(overlap int, topBoost float64) []quivrplugin.ServedRequest {
		dense := make([]quivrplugin.Candidate, 100)
		for i := range dense {
			score := 0.45 - float64(i)*0.002
			if i < 5 {
				score = 0.45 + topBoost - float64(i)*0.01
			}
			dense[i] = quivrplugin.Candidate{
				SegmentID:      fmt.Sprintf("seg_d_%03d", i),
				RecordID:       fmt.Sprintf("rec_%03d", i),
				PartKey:        "body",
				Start:          0,
				End:            len(longBody),
				Title:          fmt.Sprintf("Headline %03d", i),
				Text:           longBody,
				PassageOrdinal: intPtr(0),
				TotalPassages:  1,
				Score:          score,
			}
		}
		lex := make([]quivrplugin.Candidate, 10)
		for i := range lex {
			recID := fmt.Sprintf("rec_l_%03d", i)
			segID := fmt.Sprintf("seg_l_%03d", i)
			if i < overlap {
				recID = fmt.Sprintf("rec_%03d", i)
				segID = fmt.Sprintf("seg_d_%03d", i)
			}
			lex[i] = quivrplugin.Candidate{
				SegmentID:      segID,
				RecordID:       recID,
				PartKey:        "body",
				Start:          0,
				End:            len(longBody),
				Title:          fmt.Sprintf("Lex %03d", i),
				Text:           longBody,
				PassageOrdinal: intPtr(0),
				TotalPassages:  1,
				Score:          20.0 - float64(i),
			}
		}
		return []quivrplugin.ServedRequest{
			{
				Round:        1,
				RequestIndex: 0,
				Request:      quivrplugin.CandidateRequest{Primitive: quivrplugin.PrimitiveNearVector, QueryText: "harbour strike", Space: "sp1", K: 100},
				Candidates:   dense,
			},
			{
				Round:        1,
				RequestIndex: 1,
				Request:      quivrplugin.CandidateRequest{Primitive: quivrplugin.PrimitiveBM25, QueryText: "harbour strike", Field: quivrplugin.FieldSource, K: 60, GroupBy: "record"},
				Candidates:   lex,
			},
		}
	}

	ret := retriever{client: srv.Client()}
	scenarios := []struct {
		name     string
		limit    int
		adaptive bool
		overlap  int
		topBoost float64
	}{
		{"full_limit50_with_band", 50, false, 1, 0.05},
		{"full_limit10_band_gated", 10, false, 1, 0.05},
		{"cascade_fast_limit10", 10, true, 5, 0.45},
		{"cascade_skip_limit10", 10, true, 8, 0.50},
	}

	for _, sc := range scenarios {
		b.Run(sc.name, func(b *testing.B) {
			cfgJSON := json.RawMessage(fmt.Sprintf(`{
				"rerank_endpoint": %q,
				"rerank_parallel_requests": 1,
				"dense_view_mode": "none",
				"lexical_view_mode": "none",
				"adaptive_cascade": %t
			}`, srv.URL, sc.adaptive))
			served := mkServed(sc.overlap, sc.topBoost)
			req := &quivrplugin.SearchRequest{
				Profile:       "deep",
				Round:         2,
				Limit:         sc.limit,
				Configuration: cfgJSON,
				Spaces:        []quivrplugin.SearchSpace{{ID: "sp1", Role: "served"}},
				Served:        served,
			}
			req.Query.Text = "harbour strike"
			req.Query.Mode = "hybrid"

			totalDocs.Store(0)
			totalReqBytes.Store(0)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := ret.Search(context.Background(), req); err != nil {
					b.Fatal(err)
				}
			}
			b.StopTimer()
			b.ReportMetric(float64(totalDocs.Load())/float64(b.N), "docs/op")
			b.ReportMetric(float64(totalReqBytes.Load())/float64(b.N), "req-bytes/op")
		})
	}
}
