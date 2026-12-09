package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

func TestStage2ConfigDefaultsUseLiteralKeys(t *testing.T) {
	cfg, err := readConfig(json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	const wantInstruction = "Given a newsroom search query, judge whether the news article directly answers the query"
	if cfg.RerankInstruction != wantInstruction || cfg.RerankMaxDocChars != 2000 ||
		cfg.RerankConfidenceGateLo != -2.2 || cfg.RerankConfidenceGateHi != 2.2 || cfg.RerankDepthPolicy != "fixed" {
		t.Fatalf("unexpected text reranking defaults: %+v", cfg)
	}
	override, err := readConfig(json.RawMessage(`{"rerank_confidence_gate_lo":-1,"rerank_confidence_gate_hi":1,"rerank_depth_policy":"map_fast"}`))
	if err != nil {
		t.Fatal(err)
	}
	if override.RerankConfidenceGateLo != -1 || override.RerankConfidenceGateHi != 1 || override.RerankDepthPolicy != "map_fast" {
		t.Fatalf("explicit overrides were not honored: %+v", override)
	}
	if _, err := readConfig(json.RawMessage(`{"rerank_depth_policy":"map_turbo"}`)); err == nil {
		t.Fatal("accepted unknown rerank depth policy")
	}
}

func TestGatedZBlend(t *testing.T) {
	const w, lo, hi = 0.9, -2.2, 2.2
	base := []float64{3, 2, 1}
	cases := []struct {
		name   string
		logits []float64
		wantWQ float64
	}{
		{"confident: max above hi keeps full weight", []float64{4, 0, -1}, w},
		{"at hi keeps full weight", []float64{2.2, 0, -1}, w},
		{"unsure: max at lo falls back to Stage-1", []float64{-2.2, -3, -4}, 0},
		{"unsure: max below lo falls back to Stage-1", []float64{-5, -6, -7}, 0},
		{"midpoint scales to half weight", []float64{0, -1, -2}, 0.5 * w},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, wq := gatedZBlend(tc.logits, base, w, lo, hi)
			if math.Abs(wq-tc.wantWQ) > 1e-12 {
				t.Fatalf("wq = %v, want %v", wq, tc.wantWQ)
			}
			zr, zb := zScores(tc.logits), zScores(base)
			for i := range got {
				if want := tc.wantWQ*zr[i] + (1-tc.wantWQ)*zb[i]; math.Abs(got[i]-want) > 1e-12 {
					t.Fatalf("blend[%d] = %v, want %v", i, got[i], want)
				}
			}
		})
	}
	// Disabled gate (hi <= lo) keeps the configured weight whatever the confidence.
	for _, g := range [][2]float64{{1, 1}, {2, -2}} {
		if _, wq := gatedZBlend([]float64{-9, -10}, []float64{1, 0}, w, g[0], g[1]); wq != w {
			t.Fatalf("gate lo=%v hi=%v must be disabled, got wq=%v", g[0], g[1], wq)
		}
	}
}

// tei is a fake TEI reranker that records every request and scores documents
// with a caller-provided function of the document text.
type tei struct {
	mu       sync.Mutex
	requests [][]string
	instr    []string
	failFrom int // fail the Nth request (1-based) and later ones; 0 never fails
	score    func(doc string, idx int) float64
	srv      *httptest.Server
}

var docIDPattern = regexp.MustCompile(`T\d{3}`)

func newTEI(t *testing.T, score func(doc string, idx int) float64) *tei {
	t.Helper()
	return newTEIWithScoreSpace(t, score, false)
}

func newTEIWithScoreSpace(t *testing.T, score func(doc string, idx int) float64, probability bool) *tei {
	t.Helper()
	f := &tei{score: score}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Texts       []string `json:"texts"`
			Instruction string   `json:"instruction"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.requests = append(f.requests, body.Texts)
		f.instr = append(f.instr, body.Instruction)
		n := len(f.requests)
		f.mu.Unlock()
		if f.failFrom > 0 && n >= f.failFrom {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		out := make([]map[string]any, len(body.Texts))
		for i, doc := range body.Texts {
			raw := f.score(doc, i)
			score := 0.5
			if probability {
				score = 1 / (1 + math.Exp(-raw))
			}
			out[i] = map[string]any{"index": i, "score": score, "raw_score": raw}
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

// ids returns the record IDs sent in request n (0-based), in document order.
func (f *tei) ids(n int) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.requests[n]))
	for i, d := range f.requests[n] {
		out[i] = docIDPattern.FindString(d)
	}
	return out
}

func (f *tei) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

func confidentScore(string, int) float64 { return 4 }

// poolRequest builds a deep request with a text pool ordered by dense score.
func poolRequest(endpoint, cfgExtra, layout string, scope []string, limit int) *quivrplugin.SearchRequest {
	candidates := make([]quivrplugin.Candidate, 0, len(layout))
	for i := range layout {
		id := fmt.Sprintf("T%03d", i)
		candidates = append(candidates, quivrplugin.Candidate{
			SegmentID: id, RecordID: "rec_" + id, PartKey: "body", Title: id,
			Text: "Newsroom dispatch " + id + " about harbour cranes.", Modality: "text",
			Score: 0.99 - 0.004*float64(i),
		})
	}
	served := []quivrplugin.ServedRequest{{
		Round: 1, RequestIndex: 0,
		Request:    quivrplugin.CandidateRequest{Primitive: quivrplugin.PrimitiveNearVector, QueryText: "harbour cranes", Space: "sp", K: 100},
		Candidates: candidates,
	}}
	cfg := fmt.Sprintf(`{"rerank_endpoint":%q,"rerank_parallel_requests":1,"dense_view_mode":"none","lexical_view_mode":"none","title_lead_weight":0,"passage_ratio_weight":0,"passage_support_weight":0,"metadata_overlap_weight":0,"date_alignment_weight":0%s}`, endpoint, cfgExtra)
	req := &quivrplugin.SearchRequest{
		Profile:       "deep",
		Round:         2,
		Limit:         limit,
		Configuration: json.RawMessage(cfg),
		Spaces:        []quivrplugin.SearchSpace{{ID: "sp", Role: "served", Indexes: []string{"text", "image"}, QueryModalities: []string{"text", "image"}}},
		Served:        served,
	}
	req.Query.Text = "harbour cranes"
	req.Query.Mode = "semantic"
	req.Scope.Modalities = scope
	return req
}

func rankIDs(ans *quivrplugin.SearchAnswer) []string {
	ids := make([]string, len(ans.Ranking))
	for i, h := range ans.Ranking {
		ids[i] = h.SegmentID
	}
	return ids
}

// idRange lists prefix000..prefix(n-1).
func idRange(prefix string, from, to int) []string {
	var out []string
	for i := from; i < to; i++ {
		out = append(out, fmt.Sprintf("%s%03d", prefix, i))
	}
	return out
}

func sortedCopy(in []string) []string {
	out := slices.Clone(in)
	slices.Sort(out)
	return out
}

func TestMapProgressiveTextDepthBudgets(t *testing.T) {
	layout := strings.Repeat("T", 80)
	cases := []struct {
		policy               string
		wantTotal, wantProbe []string
	}{
		{"map_safe", idRange("T", 0, 45), idRange("T", 0, 10)},
		{"map_fast", idRange("T", 0, 50), idRange("T", 0, 10)},
	}
	for _, tc := range cases {
		tc.wantTotal, tc.wantProbe = sortedCopy(tc.wantTotal), sortedCopy(tc.wantProbe)
		t.Run(tc.policy, func(t *testing.T) {
			f := newTEI(t, confidentScore)
			// Limit 60 with the Recall Band off exposes the scored-above-tail order.
			req := poolRequest(f.srv.URL, fmt.Sprintf(`,"rerank_depth_policy":%q,"rerank_band_end":0`, tc.policy), layout, []string{"text"}, 60)
			ans, err := retriever{client: f.srv.Client()}.Search(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			if f.count() != 2 {
				t.Fatalf("expected exactly 2 reranker requests, got %d", f.count())
			}
			probe, extend := f.ids(0), f.ids(1)
			if got := sortedCopy(probe); !slices.Equal(got, tc.wantProbe) {
				t.Fatalf("probe = %v, want %v", got, tc.wantProbe)
			}
			// Each request lists its documents in Stage-1 order.
			stage1 := idRange("T", 0, len(layout))
			for _, ids := range [][]string{probe, extend} {
				if !slices.IsSortedFunc(ids, func(a, b string) int { return slices.Index(stage1, a) - slices.Index(stage1, b) }) {
					t.Fatalf("documents not in Stage-1 order: %v", ids)
				}
			}
			for _, id := range extend {
				if slices.Contains(probe, id) {
					t.Fatalf("probe document %s was scored twice", id)
				}
			}
			got := sortedCopy(slices.Concat(probe, extend))
			if !slices.Equal(got, tc.wantTotal) {
				t.Fatalf("scored set = %v\nwant       %v", got, tc.wantTotal)
			}
			// The scored union ranks above every unscored Stage-1 tail document.
			ranked := rankIDs(ans)
			if head := sortedCopy(ranked[:len(tc.wantTotal)]); !slices.Equal(head, tc.wantTotal) {
				t.Fatalf("top %d hits must be the scored union, got %v", len(tc.wantTotal), ranked)
			}
			var wantTail []string
			for _, id := range stage1 {
				if !slices.Contains(tc.wantTotal, id) {
					wantTail = append(wantTail, id)
				}
			}
			if tail := ranked[len(tc.wantTotal):]; !slices.Equal(tail, wantTail[:len(tail)]) {
				t.Fatalf("unscored tail must keep Stage-1 order:\ngot  %v\nwant %v", tail, wantTail)
			}
		})
	}
}

func TestMapProgressiveProbeShapeAndSkippedExtension(t *testing.T) {
	// A pool the probe fully covers needs only one request.
	f := newTEI(t, confidentScore)
	req := poolRequest(f.srv.URL, `,"rerank_depth_policy":"map_safe"`, "TTTTTT", nil, 10)
	if _, err := (retriever{client: f.srv.Client()}).Search(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if f.count() != 1 {
		t.Fatalf("expected 1 request when the probe covers the pool, got %d", f.count())
	}

	// Recall Band: with a limit above rerank_band_start the band documents ride in
	// the extension request, never in a third one; at or below it they are gated.
	for _, tc := range []struct {
		limit, wantExtend int
	}{{30, 35}, {80, 35 + 35}} {
		f := newTEI(t, confidentScore)
		req := poolRequest(f.srv.URL, `,"rerank_depth_policy":"map_safe"`, strings.Repeat("T", 100), nil, tc.limit)
		if _, err := (retriever{client: f.srv.Client()}).Search(context.Background(), req); err != nil {
			t.Fatal(err)
		}
		if f.count() != 2 || len(f.ids(1)) != tc.wantExtend {
			t.Fatalf("limit %d: requests=%d extension docs=%d, want 2 and %d", tc.limit, f.count(), len(f.ids(1)), tc.wantExtend)
		}
	}
}

func TestMapProgressiveExtensionFailureFallsBackToProbe(t *testing.T) {
	layout := strings.Repeat("T", 100)
	probe := idRange("T", 0, 10)

	f := newTEI(t, confidentScore)
	f.failFrom = 2
	req := poolRequest(f.srv.URL, `,"rerank_depth_policy":"map_safe","rerank_band_end":0`, layout, nil, 60)
	ans, err := retriever{client: f.srv.Client()}.Search(context.Background(), req)
	if err != nil {
		t.Fatalf("fallback_on_error must absorb an extension failure: %v", err)
	}
	if f.count() != 2 {
		t.Fatalf("expected the failed extension to be the 2nd and last request, got %d", f.count())
	}
	if head := sortedCopy(rankIDs(ans)[:len(probe)]); !slices.Equal(head, probe) {
		t.Fatalf("probe documents must rank first on extension failure, got %v", rankIDs(ans))
	}
	if !strings.Contains(ans.Ranking[0].Explanation, "fallback=extend_error") {
		t.Fatalf("expected the degraded explanation to name the failure, got %q", ans.Ranking[0].Explanation)
	}

	// Without fallback the failure surfaces as a retryable error.
	f = newTEI(t, confidentScore)
	f.failFrom = 2
	req = poolRequest(f.srv.URL, `,"rerank_depth_policy":"map_safe","fallback_on_error":false`, layout, nil, 60)
	if _, err := (retriever{client: f.srv.Client()}).Search(context.Background(), req); err == nil {
		t.Fatal("expected an error when the extension fails and fallback_on_error is false")
	}

	// A failing probe degrades to the pure Stage-1 order after a single request.
	f = newTEI(t, confidentScore)
	f.failFrom = 1
	req = poolRequest(f.srv.URL, `,"rerank_depth_policy":"map_safe","rerank_band_end":0`, layout, nil, 12)
	ans, err = retriever{client: f.srv.Client()}.Search(context.Background(), req)
	if err != nil || f.count() != 1 {
		t.Fatalf("probe failure: err=%v requests=%d, want nil and 1", err, f.count())
	}
	if got := rankIDs(ans); !slices.Equal(got[:4], []string{"T000", "T001", "T002", "T003"}) {
		t.Fatalf("expected Stage-1 order after a probe failure, got %v", got)
	}
}

func TestRerankConfidenceGateAndInstructionEndToEnd(t *testing.T) {
	// The cross-encoder prefers later documents. The confidence gate
	// only lets it override Stage-1 when its scores are confident.
	run := func(offset float64) []string {
		t.Helper()
		f := newTEI(t, func(_ string, idx int) float64 { return offset + 0.1*float64(idx) })
		req := poolRequest(f.srv.URL, `,"rerank_band_end":0`, "TTTTTTTT", []string{"text"}, 8)
		ans, err := (retriever{client: f.srv.Client()}).Search(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		if f.count() != 1 || f.instr[0] != defaultRerankInstruction {
			t.Fatalf("expected one text rerank call with its instruction, got %v", f.instr)
		}
		return rankIDs(ans)
	}
	if unsure := run(-6); unsure[0] != "T000" || unsure[7] != "T007" {
		t.Fatalf("an unsure reranker must keep Stage-1 order, got %v", unsure)
	}
	if confident := run(3); confident[0] != "T007" {
		t.Fatalf("a confident reranker must override Stage-1, got %v", confident)
	}
}

func newProbabilityTEI(t *testing.T, score func(string) float64) *tei {
	t.Helper()
	return newTEIWithScoreSpace(t, func(doc string, _ int) float64 { return score(doc) }, true)
}

func TestJointProgressiveShardsAndPreservesRanking(t *testing.T) {
	run := func(parallel int) ([]quivrplugin.RankedHit, *tei) {
		t.Helper()
		f := newTEI(t, func(doc string, _ int) float64 {
			id := docIDPattern.FindString(doc)
			return float64(id[len(id)-1]-'0') + 3 // Equal scores also exercise the tie break.
		})
		req := poolRequest(f.srv.URL, `,"rerank_depth_policy":"joint_15_20","rerank_band_end":0`, strings.Repeat("T", 50), []string{"text"}, 20)
		req.Configuration = json.RawMessage(strings.Replace(string(req.Configuration), `"rerank_parallel_requests":1`, fmt.Sprintf(`"rerank_parallel_requests":%d`, parallel), 1))
		ans, err := (retriever{client: f.srv.Client()}).Search(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		return ans.Ranking, f
	}
	serial, serialTEI := run(1)
	sharded, shardedTEI := run(2)
	if serialTEI.count() != 1 || shardedTEI.count() != 2 {
		t.Fatalf("joint policy requests (serial, sharded) = (%d, %d), want (1, 2)", serialTEI.count(), shardedTEI.count())
	}
	if docs := sortedCopy(slices.Concat(shardedTEI.ids(0), shardedTEI.ids(1))); !slices.Equal(docs, serialTEI.ids(0)) {
		t.Fatalf("sharded documents = %v, want %v", docs, serialTEI.ids(0))
	}
	if !slices.Equal(sharded, serial) {
		t.Fatalf("sharded ranking = %v, want %v", sharded, serial)
	}
}
