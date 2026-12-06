package plugin

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

func TestAdaptiveDepthThroughSearch(t *testing.T) {
	t.Setenv("RERANKER_API_KEY", "")
	for _, tc := range []struct {
		name, mode, options string
		first, second       float64
		limit, wantDepth    int
	}{
		{"default", "hybrid", "", 1, .5, 3, 50},
		{"skip at boundary", "hybrid", `,"skip_rerank_margin":0.5,"rerank_top_score_floor":1`, 1, .5, 3, 0},
		{"narrow at boundary", "hybrid", `,"skip_rerank_margin":0.5,"narrow_rerank_margin":0.25`, 1, .75, 3, 15},
		{"respect limit", "hybrid", `,"narrow_rerank_margin":0.25`, 1, .75, 18, 18},
		{"respect top floor", "hybrid", `,"skip_rerank_margin":0.25,"rerank_top_score_floor":0.8`, .75, .5, 3, 50},
		{"below threshold", "hybrid", `,"skip_rerank_margin":0.25,"narrow_rerank_margin":0.25`, 1, .76, 3, 50},
		{"lexical", "lexical", `,"skip_rerank_margin":0.25`, 1, .5, 3, 50},
		{"invalid gap", "hybrid", `,"skip_rerank_margin":0.25`, math.Inf(1), .5, 3, 50},
		{"tied scores", "hybrid", `,"skip_rerank_margin":0.25,"narrow_rerank_margin":0.25`, 1, 1, 3, 50},
	} {
		t.Run(tc.name, func(t *testing.T) {
			depths := make(chan int, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct{ Texts []string }
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error(err)
					http.Error(w, "bad request", 400)
					return
				}
				depths <- len(request.Texts)
				output := make([]map[string]int, len(request.Texts))
				for i := range output {
					output[i] = map[string]int{"index": i, "score": i}
				}
				_ = json.NewEncoder(w).Encode(output)
			}))
			defer server.Close()
			req := searchRequest(server.URL, tc.options)
			req.Query.Mode = tc.mode
			req.Limit = tc.limit
			req.Served[0].Candidates = make([]quivrplugin.Candidate, 50)
			for i := range req.Served[0].Candidates {
				id := fmt.Sprint(i)
				req.Served[0].Candidates[i] = quivrplugin.Candidate{SegmentID: id, Text: id}
			}
			req.Served[0].Candidates[0].Score = tc.first
			req.Served[0].Candidates[1].Score = tc.second
			result, err := New().Search(t.Context(), req)
			if err != nil || len(result.Ranking) != req.Limit {
				t.Fatalf("search returned %+v, %v", result, err)
			}
			got := 0
			select {
			case got = <-depths:
			default:
			}
			if got != tc.wantDepth {
				t.Fatalf("scored %d candidates, want %d", got, tc.wantDepth)
			}
			first := result.Ranking[0]
			if got == 0 && (first.SegmentID != "0" || first.Score != tc.first) {
				t.Fatalf("skip changed the base ranking: %+v", result.Ranking)
			}
			if got > 0 && first.SegmentID != fmt.Sprint(got-1) {
				t.Fatalf("rerank head = %s, want last candidate in depth %d", first.SegmentID, got)
			}
		})
	}
}
