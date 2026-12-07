package plugin

import (
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestRerankCacheThroughSearch(t *testing.T) {
	t.Setenv("RERANKER_API_KEY", "")
	const allKnobs = `,"adaptive_cascade":true,"rerank_query_snippets":true,"rerank_metadata_header":true,"near_dup_jaccard":0.99,"genre_prior_weight":0.1,"genre_phrases":["briefing"],"bm25_soft_and_ratio":0.5,"lexical_coverage_power":0.5,"fast_photo_full_frame_rrf":true,"visual_query_prefix":"photo of ","visual_regions":["full"],"entity_gate_strength":0.2,"entity_gate_mode":"multi","entity_gate_proximity":0.2,"relevance_floor":0.01,"relevance_cutoff_fill":true,"relevance_fill_min_prefix":2,"tail_drop_gap":15,"abstention_logit_floor":0.01,"soft_abstention":true,"recency_weight":0.05,"fallback_on_error":false,"fusion":"asinh_rrf"`
	const cache = `,"cache_scores":true,"cache_max_entries":64,"cache_ttl_seconds":60`

	for _, space := range []string{"logit", "prob"} {
		for _, depth := range []string{"fixed", "map_safe"} {
			t.Run(space+"/"+depth, func(t *testing.T) {
				tei := newProbabilityTEI(t, func(doc string) float64 {
					if strings.Contains(doc, "T009") {
						return 5
					}
					return 2
				})
				ranker := New()
				cfg := allKnobs + fmt.Sprintf(`,"rerank_score_space":%q,"rerank_depth_policy":%q,"rerank_parallel_requests":2`, space, depth)
				run := func(org, extra string, n int, scope []string, photo bool) []string {
					t.Helper()
					req := poolRequest(tei.srv.URL, cfg+extra, strings.Repeat("T", n), scope, n)
					req.OrganizationID = org
					if photo {
						c := &req.Served[0].Candidates[n-1]
						c.SegmentID, c.Modality = "photo", "image"
					}
					answer, err := ranker.Search(t.Context(), req)
					if err != nil {
						t.Fatal(err)
					}
					return rankIDs(answer)
				}
				text := []string{"text"}
				first := run("a", cache, 10, text, false)
				coldCalls := tei.count()
				if coldCalls == 0 || len(first) == 0 || first[0] != "T009" {
					t.Fatalf("cold ranking %v and %d calls; want reranked T009 first", first, coldCalls)
				}
				if warm := run("a", cache, 10, text, false); !slices.Equal(warm, first) || tei.count() != coldCalls {
					t.Fatalf("warm ranking %v and %d calls; want %v and %d", warm, tei.count(), first, coldCalls)
				}
				partial := run("a", cache, 12, text, false)
				if tei.count() != coldCalls+1 || !slices.Equal(tei.ids(coldCalls), []string{"T010", "T011"}) {
					t.Fatalf("partial hit must send only T010 and T011, got %d calls", tei.count()-coldCalls)
				}
				if uncached := run("a", "", 12, text, false); !slices.Equal(partial, uncached) {
					t.Fatalf("partial hit ranking %v differs from uncached ranking %v", partial, uncached)
				}
				for _, org := range []string{"b", "", ""} {
					prev := tei.count()
					if got := run(org, cache, 10, text, false); !slices.Equal(got, first) || tei.count() != prev+coldCalls {
						t.Fatalf("organization %q reused another request's scores: ranking %v, calls %d", org, got, tei.count()-prev)
					}
				}
				prev := tei.count()
				for _, scope := range [][]string{nil, {"image"}} {
					// Mixed and photo-only results stay on their normal Stage-1 routes.
					n := 3
					if scope != nil {
						n = 1
					}
					without := run("a", "", n, scope, true)
					if with := run("a", cache, n, scope, true); !slices.Contains(with, "photo") || !slices.Equal(with, without) || tei.count() != prev {
						t.Fatalf("scope %v ranked %v with cache versus %v without cache, rerank calls %d", scope, with, without, tei.count()-prev)
					}
				}
			})
		}
	}
}

func TestPairCacheLRUAndTTL(t *testing.T) {
	var cache pairCache
	now := time.Unix(100, 0)
	ttl := time.Minute
	a, b, c := pairKey{model: "a"}, pairKey{model: "b"}, pairKey{model: "c"}
	want := pairScore{prob: 0.9, raw: 4.5}
	cache.put(a, want, now, ttl, 2)
	cache.put(b, pairScore{}, now, ttl, 2)
	if got, ok := cache.get(a, now.Add(time.Second), ttl); !ok || got != want {
		t.Fatalf("fresh entry = %v, %t; want %v", got, ok, want)
	}
	cache.put(c, pairScore{}, now, ttl, 2)
	if _, ok := cache.get(b, now, ttl); ok {
		t.Fatal("least recently used entry survived capacity")
	}
	if _, ok := cache.get(a, now.Add(ttl), 2*ttl); ok {
		t.Fatal("expired entry reused after TTL increased")
	}
}

func TestMixedRawResponseUsesLogOddsAcrossBatch(t *testing.T) {
	const body = `[{"index":0,"score":0.75,"raw_score":5},{"index":1,"score":0.5}]`
	scores, err := decodeRerankScoresFull([]byte(body), "tei", 2)
	if err != nil {
		t.Fatal(err)
	}
	if got := scores.logitSpace(); !reflect.DeepEqual(got, []float64{math.Log(3), 0}) {
		t.Fatalf("mixed raw scores = %v; want log-odds for every document", got)
	}
}
