package plugin

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

func TestRerankCacheThroughSearch(t *testing.T) {
	t.Setenv("RERANKER_API_KEY", "")
	const allKnobs = `,"rerank_max_doc_chars":220,"adaptive_cascade":true,"rerank_query_snippets":true,"rerank_metadata_header":true,"near_dup_jaccard":0.99,"genre_prior_weight":0.1,"genre_phrases":["briefing"],"bm25_soft_and_ratio":0.5,"lexical_coverage_power":0.5,"fast_photo_full_frame_rrf":true,"visual_query_prefix":"photo of ","visual_regions":["full"],"entity_gate_strength":0.2,"entity_gate_mode":"multi","entity_gate_proximity":0.2,"relevance_floor":0.01,"relevance_cutoff_fill":true,"relevance_fill_min_prefix":2,"tail_drop_gap":15,"abstention_logit_floor":0.01,"soft_abstention":true,"recency_weight":0.05,"fallback_on_error":false,"fusion":"asinh_rrf"`
	const cache = `,"cache_scores":true,"cache_max_entries":64,"cache_ttl_seconds":60`

	fixtures := []struct {
		language, query, filler, evidence, marker string
	}{
		{"en", "harbour cranes coastal rail", " The region issued a detailed infrastructure plan.",
			" Coastal rail links are part of the plan for new cranes.", "Coastal rail"},
		{"fr", "grues portuaires trains électriques", " Le comité a présenté le plan des infrastructures.",
			" Les trains électriques desservent les nouvelles grues portuaires.", "trains électriques"},
	}
	configs := []struct{ space, depth string }{
		{"logit", "fixed"}, {"logit", "map_safe"},
		{"prob", "fixed"}, {"prob", "map_safe"},
	}
	for _, fixture := range fixtures {
		for _, config := range configs {
			space, depth := config.space, config.depth
			t.Run(fixture.language+"/"+space+"/"+depth, func(t *testing.T) {
				tei := newProbabilityTEI(t, func(doc string) float64 {
					if strings.Contains(doc, "T009") {
						return 5
					}
					return 2
				})
				ranker := New()
				cfg := allKnobs + fmt.Sprintf(`,"rerank_score_space":%q,"rerank_depth_policy":%q,"rerank_parallel_requests":2`, space, depth)
				run := func(org, extra string, n int, scope []string, photo bool) []quivrplugin.RankedHit {
					t.Helper()
					req := poolRequest(tei.srv.URL, cfg+extra, strings.Repeat("T", n), scope, n)
					req.OrganizationID = org
					req.Query.Text, req.Query.Mode = fixture.query, "hybrid"
					candidates := req.Served[0].Candidates
					for i := range candidates {
						c := &candidates[i]
						c.CommonMetadata = &quivrplugin.CommonMetadata{
							PublishedAt: fmt.Sprintf("2026-01-%02dT00:00:00Z", 28-i),
							Place:       []string{"Harbour"},
							Subjects:    []string{"Transport"},
						}
						c.Text += strings.Repeat(fixture.filler, 9) + fixture.evidence
					}
					if photo {
						c := &candidates[n-1]
						c.SegmentID, c.Modality = "photo", "image"
					}
					lexical := slices.Clone(candidates[max(0, n-2):])
					for i := range lexical {
						lexical[i].Score = float64(7 - i)
					}
					req.Served = append(req.Served, quivrplugin.ServedRequest{
						Round: 1, RequestIndex: 1,
						Request: quivrplugin.CandidateRequest{
							Primitive: quivrplugin.PrimitiveBM25, QueryText: req.Query.Text,
							Field: quivrplugin.FieldSource, K: 60, GroupBy: "record",
						},
						Candidates: lexical,
					})
					answer, err := ranker.Search(t.Context(), req)
					if err != nil {
						t.Fatal(err)
					}
					return answer.Ranking
				}
				text := []string{"text"}
				first := run("a", cache, 10, text, false)
				coldCalls := tei.count()
				if coldCalls == 0 || len(first) == 0 || first[0].SegmentID != "T009" {
					t.Fatalf("cold ranking %v and %d calls; want reranked T009 first", first, coldCalls)
				}
				tei.mu.Lock()
				firstDoc := tei.requests[0][0]
				tei.mu.Unlock()
				if !strings.Contains(firstDoc, "[LOCATION] Harbour") || !strings.Contains(firstDoc, fixture.marker) {
					t.Fatalf("composition fixture did not exercise the metadata header and focused snippet: %q", firstDoc)
				}
				if warm := run("a", cache, 10, text, false); !slices.Equal(warm, first) || tei.count() != coldCalls {
					t.Fatalf("warm ranking %v and %d calls; want %v and %d", warm, tei.count(), first, coldCalls)
				}
				partial := run("a", cache, 12, text, false)
				var missed []string
				for call := coldCalls; call < tei.count(); call++ {
					missed = append(missed, tei.ids(call)...)
				}
				slices.Sort(missed)
				if !slices.Equal(missed, []string{"T010", "T011"}) {
					t.Fatalf("partial hit must send only T010 and T011, sent %v", missed)
				}
				beforeUncached := tei.count()
				if uncached := run("a", "", 12, text, false); !slices.Equal(partial, uncached) || tei.count() == beforeUncached {
					t.Fatalf("partial and uncached rankings %v and %v; uncached calls = %d", partial, uncached, tei.count()-beforeUncached)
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
					if with := run("a", cache, n, scope, true); !slices.ContainsFunc(with, func(hit quivrplugin.RankedHit) bool { return hit.SegmentID == "photo" }) || !slices.Equal(with, without) || tei.count() != prev {
						t.Fatalf("scope %v ranked %v with cache versus %v without cache, rerank calls %d", scope, with, without, tei.count()-prev)
					}
				}
			})
		}
	}
}

func TestPairCacheLRUAndTTL(t *testing.T) {
	var cache pairCache
	cache.mu.Lock()
	defer cache.mu.Unlock()
	now := time.Unix(100, 0)
	ttl := time.Minute
	a := pairKey{organizationID: "org-a", model: "a"}
	b := pairKey{organizationID: "org-a", model: "b"}
	c := pairKey{organizationID: "org-a", model: "c"}
	other := pairKey{organizationID: "org-b", model: "a"}
	want := pairScore{prob: 0.9, raw: 4.5}
	cache.putLocked(a, want, now, ttl, 2)
	cache.putLocked(b, pairScore{}, now, ttl, 2)
	if got, ok := cache.getLocked(a, now.Add(time.Second), ttl); !ok || got != want {
		t.Fatalf("fresh entry = %v, %t; want %v", got, ok, want)
	}
	cache.putLocked(other, want, now, ttl, 1)
	if got, ok := cache.getLocked(a, now, ttl); !ok || got != want {
		t.Fatalf("another organization's lower limit evicted a live entry: %v, %t", got, ok)
	}
	cache.putLocked(c, pairScore{}, now, ttl, 2)
	if got, ok := cache.getLocked(other, now, ttl); !ok || got != want {
		t.Fatalf("another organization's lower limit or eviction changed the entry: %v, %t", got, ok)
	}
	if _, ok := cache.getLocked(other, now.Add(2*time.Second), time.Second); ok {
		t.Fatal("entry reused beyond a shortened TTL")
	}
	if _, ok := cache.getLocked(b, now, ttl); ok {
		t.Fatal("least recently used entry survived capacity")
	}
	if _, ok := cache.getLocked(a, now.Add(ttl), 2*ttl); ok {
		t.Fatal("expired entry reused after TTL increased")
	}
}

func TestMixedRawResponseUsesLogOddsAcrossBatch(t *testing.T) {
	const body = `[{"index":0,"score":0.75,"raw_score":5},{"index":1,"score":0.5}]`
	scores, err := decodeRerankScoresFull([]byte(body), "tei", 2)
	if err != nil {
		t.Fatal(err)
	}
	if got := scores.logitSpace(); !slices.Equal(got, []float64{math.Log(3), 0}) {
		t.Fatalf("mixed raw scores = %v; want log-odds for every document", got)
	}
}
