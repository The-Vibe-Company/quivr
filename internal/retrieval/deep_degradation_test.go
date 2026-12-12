package retrieval_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
)

type namedProfileMap struct {
	entries map[string]struct {
		ranker retrieval.Ranker
		local  string
	}
}

func (p namedProfileMap) Profiles() []retrieval.Profile { return nil }
func (p namedProfileMap) Resolve(name string) (retrieval.Ranker, string, bool) {
	entry, ok := p.entries[name]
	return entry.ranker, entry.local, ok
}

type rerankAccess struct {
	fakeBaseline
	check func() (bool, error)
}

func (a rerankAccess) RecheckHydration(_ context.Context, _ corpus.Scope, candidates []content.Candidate) (map[int]bool, error) {
	if ok, err := a.check(); !ok || err != nil {
		return nil, err
	}
	allowed := make(map[int]bool, len(candidates))
	for i := range candidates {
		allowed[i] = true
	}
	return allowed, nil
}

// Search owns graceful deep -> default degradation across tight deadline budgets
// and reranker timeouts/outages while preserving healthy deep reranking and
// keeping client cancellations and contract errors intact.
func TestDeepProfileDegradesToDefaultUnderBudgetAndRerankerFailure(t *testing.T) {
	newPair := func(rerankRound2 func(context.Context, plugins.SearchRequest) ([]byte, error), rerankRound1Err error, innerDelay time.Duration) (retrieval.Service, *atomic.Int32, *atomic.Int32) {
		var r1Calls, r2Calls atomic.Int32
		baseManifest := plugins.Manifest{
			ID:            "core.retrieve",
			Version:       "1.0.0",
			Compatibility: plugins.Compatibility{PluginAPI: ">=0.13.0 <0.14.0"},
			Contributions: plugins.Contributions{Retrieval: &plugins.Retrieval{
				Profiles: map[string]plugins.RetrievalProfile{
					"default": {MaxLatencyMS: 500, MaxCostCents: 0},
				},
			}},
		}
		deepManifest := plugins.Manifest{
			ID:            "example.rerank",
			Version:       "1.0.0",
			Compatibility: plugins.Compatibility{PluginAPI: ">=0.13.0 <0.14.0"},
			Requires:      []plugins.Requirement{{Plugin: "core.retrieve", Version: ">=1.0.0", Profiles: []string{"default"}}},
			Contributions: plugins.Contributions{Retrieval: &plugins.Retrieval{
				Profiles: map[string]plugins.RetrievalProfile{
					"deep": {MaxLatencyMS: 3000, MaxCostCents: 1},
				},
			}},
		}
		base := &profileRanker{
			m: baseManifest,
			round: func(ctx context.Context, q plugins.SearchRequest) ([]byte, error) {
				if q.Round == 1 {
					if innerDelay > 0 {
						select {
						case <-time.After(innerDelay):
						case <-ctx.Done():
							return nil, ctx.Err()
						}
					}
					return answer(map[string]any{"requests": []any{
						map[string]any{"primitive": "bm25", "query_text": q.Query.Text, "k": q.Limit},
					}})
				}
				hits := make([]any, 0, len(q.Served[0].Candidates))
				for _, c := range q.Served[0].Candidates {
					hits = append(hits, map[string]any{"segment_id": c.SegmentID, "score": c.Score, "explanation": "default hybrid"})
				}
				return answer(map[string]any{"ranking": map[string]any{"hits": hits}})
			},
		}
		deep := &profileRanker{
			m: deepManifest,
			round: func(ctx context.Context, q plugins.SearchRequest) ([]byte, error) {
				if q.Round == 1 {
					r1Calls.Add(1)
					if rerankRound1Err != nil {
						return nil, rerankRound1Err
					}
					return answer(map[string]any{
						"requests": []any{
							map[string]any{"primitive": "profile", "profile": map[string]any{"name": "core.retrieve/default", "mode": "hybrid", "limit": 10}},
						},
						"usage": map[string]any{"paid_calls": 1, "cost_cents": 0.25},
					})
				}
				r2Calls.Add(1)
				return rerankRound2(ctx, q)
			},
		}
		projection := &fakeProjection{candidates: []content.Candidate{
			{SegmentID: "a", GenerationID: "gen", Score: 3},
			{SegmentID: "b", GenerationID: "gen", Score: 2},
			{SegmentID: "c", GenerationID: "gen", Score: 1},
		}}
		s := service(projection)
		s.Registry = nil
		s.MinRerankBudget = 250 * time.Millisecond
		s.ProfilesRouter = namedProfileMap{entries: map[string]struct {
			ranker retrieval.Ranker
			local  string
		}{
			"default":               {ranker: base, local: "default"},
			"core.retrieve/default": {ranker: base, local: "default"},
			"deep":                  {ranker: deep, local: "deep"},
			"example.rerank/deep":   {ranker: deep, local: "deep"},
		}}
		return s, &r1Calls, &r2Calls
	}

	// A dispatched round counts even when it fails. A skipped round does not.
	checkFallbackRounds := func(t *testing.T, usage *retrieval.Usage, deepRounds, answeringRounds int) {
		t.Helper()
		if usage == nil || len(usage.Profiles) != 2 {
			t.Fatalf("want usage for the reranker and its fallback, got %+v", usage)
		}
		deep, base := usage.Profiles[0], usage.Profiles[1]
		if deep.Profile != "example.rerank/deep" || deep.Rounds != deepRounds || base.Profile != "core.retrieve/default" || base.Rounds != 2 {
			t.Fatalf("profile usage %+v, want %d reranker rounds and 2 default rounds", usage.Profiles, deepRounds)
		}
		if usage.Rounds != answeringRounds {
			t.Fatalf("reported %d rounds, answering profile ran %d", usage.Rounds, answeringRounds)
		}
	}

	// 1. Healthy deep returns full reranked order without degradation.
	t.Run("healthy deep keeps reranked order", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s, r1, r2 := newPair(func(_ context.Context, q plugins.SearchRequest) ([]byte, error) {
				cands := q.Served[0].Candidates
				// Reverse default order to prove reranking ran.
				return answer(map[string]any{"ranking": map[string]any{"hits": []any{
					map[string]any{"segment_id": cands[1].SegmentID, "score": 0.99, "explanation": "reranked"},
					map[string]any{"segment_id": cands[0].SegmentID, "score": 0.50, "explanation": "reranked"},
				}}})
			}, nil, 0)
			res, err := s.Search(context.Background(), searchScope, retrieval.Request{Query: "harbour", Mode: "lexical", CorpusIDs: []string{"corpus"}, Profile: "deep", Limit: 2})
			if err != nil {
				t.Fatalf("healthy deep failed: %v", err)
			}
			if r1.Load() != 1 || r2.Load() != 1 {
				t.Fatalf("reranker rounds r1=%d r2=%d; want 1, 1", r1.Load(), r2.Load())
			}
			if res.Profile != "deep" || res.ProfileVersion != "plugin:example.rerank@1.0.0/deep" || len(res.Degraded) != 0 {
				t.Fatalf("healthy deep metadata: profile=%q version=%q degraded=%+v", res.Profile, res.ProfileVersion, res.Degraded)
			}
			if len(res.Hits) != 2 || res.Hits[0].Segment.ID != "b" || res.Hits[1].Segment.ID != "a" {
				t.Fatalf("healthy deep hits: %+v; want [b a]", res.Hits)
			}
		})
	})

	// 2. Remaining budget below reranker threshold after default retrieval skips Round 2.
	t.Run("tight budget after default skips reranker round", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s, r1, r2 := newPair(func(_ context.Context, _ plugins.SearchRequest) ([]byte, error) {
				t.Fatal("reranker round 2 should be skipped when remaining budget is below threshold")
				return nil, nil
			}, nil, 300*time.Millisecond)
			ctx, cancel := context.WithTimeout(context.Background(), 450*time.Millisecond)
			defer cancel()
			res, err := s.Search(ctx, searchScope, retrieval.Request{Query: "harbour", Mode: "lexical", CorpusIDs: []string{"corpus"}, Profile: "deep", Limit: 2})
			if err != nil {
				t.Fatalf("tight-budget deep failed: %v", err)
			}
			if r1.Load() != 1 || r2.Load() != 0 {
				t.Fatalf("reranker rounds r1=%d r2=%d; want 1, 0", r1.Load(), r2.Load())
			}
			checkFallbackRounds(t, res.Usage, 1, 1)
			wantDegraded := []retrieval.Degradation{{Reason: retrieval.DegradationRerankerBudgetExceeded, CorpusIDs: []string{"corpus"}}}
			if res.Profile != "deep" || res.ProfileVersion != "plugin:core.retrieve@1.0.0/default" || !reflect.DeepEqual(res.Degraded, wantDegraded) {
				t.Fatalf("degraded metadata: profile=%q version=%q degraded=%+v", res.Profile, res.ProfileVersion, res.Degraded)
			}
			if len(res.Hits) != 2 || res.Hits[0].Segment.ID != "a" || res.Hits[1].Segment.ID != "b" {
				t.Fatalf("fallback hits: %+v; want default order [a b] sliced to limit 2", res.Hits)
			}
		})
	})

	t.Run("an empty default ranking still lets the reranker answer", func(t *testing.T) {
		s, _, r2 := newPair(func(_ context.Context, q plugins.SearchRequest) ([]byte, error) {
			if len(q.Served) != 1 || len(q.Served[0].Candidates) != 0 {
				t.Fatalf("want a served request with no candidates, got %+v", q.Served)
			}
			return answer(map[string]any{"ranking": map[string]any{"hits": []any{}}})
		}, nil, 0)
		s.Projection = &fakeProjection{}
		ctx := visibility.WithPrincipals(context.Background(), []string{"reader"})
		res, err := s.Search(ctx, searchScope, retrieval.Request{Query: "harbour", Mode: "lexical", CorpusIDs: []string{"corpus"}, Profile: "deep", Limit: 2})
		if err != nil || r2.Load() != 1 || len(res.Hits) != 0 || len(res.Degraded) != 0 {
			t.Fatalf("empty default: reranker calls=%d result=%+v err=%v", r2.Load(), res, err)
		}
	})

	type accessCheck int
	const (
		allow accessCheck = iota
		delay
		interrupt
		expire
		deny
		unavailable
	)
	for _, tc := range []struct {
		name                   string
		inner, outer, delivery accessCheck
		fallback               bool
		hits                   []string
		err                    error
	}{
		{name: "late", outer: delay, fallback: true, hits: []string{"a", "b"}},
		{name: "canceled", outer: interrupt, err: retrieval.ErrUnavailable},
		{name: "expired", outer: expire, err: retrieval.ErrDeadline},
		{name: "denied", outer: deny},
		{name: "denied inner", inner: deny},
		{name: "unavailable inner", inner: unavailable, err: retrieval.ErrUnavailable},
		{name: "revoked at delivery", outer: delay, delivery: deny, fallback: true},
		{name: "unavailable at delivery", outer: delay, delivery: unavailable, err: retrieval.ErrUnavailable},
	} {
		t.Run("access check "+tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				parent := visibility.WithPrincipals(context.Background(), []string{"reader"})
				ctx, cancel := context.WithTimeout(parent, 450*time.Millisecond)
				defer cancel()
				s, r1, r2 := newPair(func(context.Context, plugins.SearchRequest) ([]byte, error) {
					return nil, errors.New("unexpected reranking call")
				}, nil, 0)
				// The uncached blob read, both plugin transcripts and the
				// final reply each ask the store to check access.
				checks := []accessCheck{allow, tc.inner, tc.outer, tc.delivery}
				s.Hydrator.Baseline = rerankAccess{check: func() (bool, error) {
					check := checks[0]
					if len(checks) > 1 {
						checks = checks[1:]
					}
					switch check {
					case interrupt:
						cancel()
					case expire:
						<-ctx.Done()
					case delay:
						time.Sleep(300 * time.Millisecond)
					case unavailable:
						time.Sleep(50 * time.Millisecond)
						return false, errors.New("visibility lookup failed")
					}
					return check != deny, nil
				}}
				res, err := s.Search(ctx, searchScope, retrieval.Request{Query: "harbour", Mode: "lexical", CorpusIDs: []string{"corpus"}, Profile: "deep", Limit: 2})
				if r1.Load() != 1 || r2.Load() != 0 {
					t.Fatalf("reranker rounds r1=%d r2=%d; want 1, 0", r1.Load(), r2.Load())
				}
				if u := res.Usage; u == nil || u.PaidCalls != 1 || u.CostCents != 0.25 {
					t.Fatalf("missing spend for the first round: %+v", u)
				}
				if !errors.Is(err, tc.err) {
					t.Fatalf("got %v, want %v", err, tc.err)
				}
				if tc.inner == unavailable && (res.Usage.Elapsed != 50*time.Millisecond || res.Usage.Phases.Hydration != 50*time.Millisecond) {
					t.Fatalf("want 50 ms for the failed inner check, got %+v", res.Usage)
				}
				if tc.delivery == unavailable && (res.Usage.Elapsed != 350*time.Millisecond || res.Usage.Phases.Hydration != 350*time.Millisecond) {
					t.Fatalf("want 300 ms of revalidation and the failed 50 ms delivery check, got %+v", res.Usage)
				}
				var hits []string
				for _, hit := range res.Hits {
					hits = append(hits, hit.Segment.ID)
				}
				if !reflect.DeepEqual(hits, tc.hits) {
					t.Fatalf("got hits %v, want %v", hits, tc.hits)
				}
				if tc.fallback {
					checkFallbackRounds(t, res.Usage, 1, 1)
					if len(res.Degraded) != 1 || res.Degraded[0].Reason != retrieval.DegradationRerankerBudgetExceeded {
						t.Fatalf("expected a budget fallback, got %+v", res.Degraded)
					}
				} else if len(res.Degraded) != 0 {
					t.Fatalf("unexpected fallback: %+v", res.Degraded)
				}
			})
		})
	}

	// 3. Reranker timeout against the profile deadline falls back to already-retrieved default hits.
	t.Run("reranker timeout falls back to default hits", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s, _, r2 := newPair(func(ctx context.Context, _ plugins.SearchRequest) ([]byte, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			}, nil, 0)
			res, err := s.Search(context.Background(), searchScope, retrieval.Request{Query: "harbour", Mode: "lexical", CorpusIDs: []string{"corpus"}, Profile: "deep", Limit: 2})
			if err != nil {
				t.Fatalf("timeout deep failed: %v", err)
			}
			if r2.Load() != 1 {
				t.Fatalf("reranker round 2 calls=%d; want 1", r2.Load())
			}
			wantDegraded := []retrieval.Degradation{{Reason: retrieval.DegradationRerankerBudgetExceeded, CorpusIDs: []string{"corpus"}}}
			if res.Profile != "deep" || res.ProfileVersion != "plugin:core.retrieve@1.0.0/default" || !reflect.DeepEqual(res.Degraded, wantDegraded) {
				t.Fatalf("timeout degraded metadata: profile=%q version=%q degraded=%+v", res.Profile, res.ProfileVersion, res.Degraded)
			}
			if len(res.Hits) != 2 || res.Hits[0].Segment.ID != "a" || res.Hits[1].Segment.ID != "b" {
				t.Fatalf("timeout fallback hits: %+v; want [a b]", res.Hits)
			}
		})
	})

	// 4. Reranker outage / overload error during Round 2 falls back to default hits.
	t.Run("reranker error falls back to default hits", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s, _, r2 := newPair(func(_ context.Context, _ plugins.SearchRequest) ([]byte, error) {
				return nil, errors.New("reranker overloaded 503")
			}, nil, 0)
			res, err := s.Search(context.Background(), searchScope, retrieval.Request{Query: "harbour", Mode: "lexical", CorpusIDs: []string{"corpus"}, Profile: "deep", Limit: 2})
			if err != nil {
				t.Fatalf("reranker outage deep failed: %v", err)
			}
			checkFallbackRounds(t, res.Usage, 2, 2)
			if r2.Load() != 1 {
				t.Fatalf("reranker round 2 calls=%d; want 1", r2.Load())
			}
			wantDegraded := []retrieval.Degradation{{Reason: retrieval.DegradationRerankerUnavailable, CorpusIDs: []string{"corpus"}}}
			if res.Profile != "deep" || res.ProfileVersion != "plugin:core.retrieve@1.0.0/default" || !reflect.DeepEqual(res.Degraded, wantDegraded) {
				t.Fatalf("outage degraded metadata: profile=%q version=%q degraded=%+v", res.Profile, res.ProfileVersion, res.Degraded)
			}
			if len(res.Hits) != 2 || res.Hits[0].Segment.ID != "a" || res.Hits[1].Segment.ID != "b" {
				t.Fatalf("outage fallback hits: %+v; want [a b]", res.Hits)
			}
		})
	})

	// 5. Pre-flight tight deadline skips deep entirely and runs default directly.
	t.Run("preflight tight budget runs default directly", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s, r1, r2 := newPair(nil, errors.New("should not run"), 0)
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			res, err := s.Search(ctx, searchScope, retrieval.Request{Query: "harbour", Mode: "lexical", CorpusIDs: []string{"corpus"}, Profile: "deep", Limit: 2})
			if err != nil {
				t.Fatalf("preflight fallback failed: %v", err)
			}
			if r1.Load() != 0 || r2.Load() != 0 {
				t.Fatalf("reranker called under tight preflight budget: r1=%d r2=%d", r1.Load(), r2.Load())
			}
			wantDegraded := []retrieval.Degradation{{Reason: retrieval.DegradationRerankerBudgetExceeded, CorpusIDs: []string{"corpus"}}}
			if res.Profile != "deep" || res.ProfileVersion != "plugin:core.retrieve@1.0.0/default" || !reflect.DeepEqual(res.Degraded, wantDegraded) {
				t.Fatalf("preflight degraded metadata: profile=%q version=%q degraded=%+v", res.Profile, res.ProfileVersion, res.Degraded)
			}
			if len(res.Hits) != 2 || res.Hits[0].Segment.ID != "a" {
				t.Fatalf("preflight fallback hits: %+v", res.Hits)
			}
		})
	})

	// 6. Round 1 reranker outage falls back to running default profile.
	t.Run("round 1 reranker unreachable falls back to default", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s, r1, _ := newPair(nil, errors.New("connection refused"), 0)
			res, err := s.Search(context.Background(), searchScope, retrieval.Request{Query: "harbour", Mode: "lexical", CorpusIDs: []string{"corpus"}, Profile: "deep", Limit: 2})
			if err != nil {
				t.Fatalf("round 1 fallback failed: %v", err)
			}
			if r1.Load() != 1 {
				t.Fatalf("round 1 calls=%d; want 1", r1.Load())
			}
			wantDegraded := []retrieval.Degradation{{Reason: retrieval.DegradationRerankerUnavailable, CorpusIDs: []string{"corpus"}}}
			if res.Profile != "deep" || res.ProfileVersion != "plugin:core.retrieve@1.0.0/default" || !reflect.DeepEqual(res.Degraded, wantDegraded) {
				t.Fatalf("round 1 fallback metadata: profile=%q version=%q degraded=%+v", res.Profile, res.ProfileVersion, res.Degraded)
			}
			if len(res.Hits) != 2 || res.Hits[0].Segment.ID != "a" {
				t.Fatalf("round 1 fallback hits: %+v", res.Hits)
			}
		})
	})

	// 7. Caller cancellation, expired caller deadline, and plugin contract violations are never masked.
	t.Run("caller cancel, caller deadline, and contract errors are preserved", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			s, _, _ := newPair(func(rctx context.Context, _ plugins.SearchRequest) ([]byte, error) {
				cancel()
				return nil, rctx.Err()
			}, nil, 0)
			if _, err := s.Search(ctx, searchScope, retrieval.Request{Query: "harbour", Mode: "lexical", CorpusIDs: []string{"corpus"}, Profile: "deep", Limit: 2}); !errors.Is(err, retrieval.ErrUnavailable) {
				t.Fatalf("canceled deep: err=%v; want ErrUnavailable", err)
			}
			expiredCtx, expiredCancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer expiredCancel()
			sExpired, _, _ := newPair(func(rctx context.Context, _ plugins.SearchRequest) ([]byte, error) {
				<-rctx.Done()
				return nil, rctx.Err()
			}, nil, 0)
			if _, err := sExpired.Search(expiredCtx, searchScope, retrieval.Request{Query: "harbour", Mode: "lexical", CorpusIDs: []string{"corpus"}, Profile: "deep", Limit: 2}); !errors.Is(err, retrieval.ErrDeadline) {
				t.Fatalf("caller deadline exceeded during deep: err=%v; want ErrDeadline", err)
			}
			sInvalid, _, _ := newPair(func(_ context.Context, _ plugins.SearchRequest) ([]byte, error) {
				return nil, retrieval.ErrPluginInvalid
			}, nil, 0)
			if _, err := sInvalid.Search(context.Background(), searchScope, retrieval.Request{Query: "harbour", Mode: "lexical", CorpusIDs: []string{"corpus"}, Profile: "deep", Limit: 2}); !errors.Is(err, retrieval.ErrPluginInvalid) {
				t.Fatalf("invalid plugin answer: err=%v; want ErrPluginInvalid", err)
			}
		})
	})

	// 8. Round 1 failure after a wait must keep the reranker wait out of Phases.Routing
	// and preserve the failed deep profile entry in Usage.Profiles.
	t.Run("round 1 delayed failure preserves routing phase and profile chain", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s, _, _ := newPair(nil, nil, 0)
			// Wrap deep ranker with a 200ms delay before failing Round 1.
			base, _, _ := s.ProfilesRouter.Resolve("default")
			origDeep, _, _ := s.ProfilesRouter.Resolve("deep")
			delayedDeep := &profileRanker{
				m: *origDeep.Manifest(),
				round: func(ctx context.Context, _ plugins.SearchRequest) ([]byte, error) {
					time.Sleep(200 * time.Millisecond)
					return nil, errors.New("reranker 503")
				},
			}
			s.ProfilesRouter = namedProfileMap{entries: map[string]struct {
				ranker retrieval.Ranker
				local  string
			}{
				"default":               {ranker: base, local: "default"},
				"core.retrieve/default": {ranker: base, local: "default"},
				"deep":                  {ranker: delayedDeep, local: "deep"},
				"example.rerank/deep":   {ranker: delayedDeep, local: "deep"},
			}}
			res, err := s.Search(context.Background(), searchScope, retrieval.Request{Query: "harbour", Mode: "lexical", CorpusIDs: []string{"corpus"}, Profile: "deep", Limit: 2})
			if err != nil {
				t.Fatalf("delayed round 1 fallback failed: %v", err)
			}
			// A fresh invocation of the default profile answered this search.
			checkFallbackRounds(t, res.Usage, 1, 2)
			if res.Usage.Phases.Routing >= 100*time.Millisecond {
				t.Fatalf("Phases.Routing=%s absorbed reranker wait; want < 100ms", res.Usage.Phases.Routing)
			}
			if res.Usage.Phases.PluginRounds < 200*time.Millisecond {
				t.Fatalf("Phases.PluginRounds=%s missing 200ms reranker wait", res.Usage.Phases.PluginRounds)
			}
		})
	})

	// 9. Scoped inner default profile call (overridden query) must not be cached as fallback.
	t.Run("overridden query inner default call is not reused as fallback", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var rewrittenRun atomic.Int32
			var fallbackRun atomic.Int32
			s, _, _ := newPair(nil, nil, 0)
			origBase, _, _ := s.ProfilesRouter.Resolve("default")
			origDeep, _, _ := s.ProfilesRouter.Resolve("deep")
			trackedBase := &profileRanker{
				m: *origBase.Manifest(),
				round: func(ctx context.Context, q plugins.SearchRequest) ([]byte, error) {
					if q.Round == 1 {
						switch q.Query.Text {
						case "narrow rewritten query":
							rewrittenRun.Add(1)
						case "harbour":
							fallbackRun.Add(1)
						}
					}
					return origBase.Round(ctx, q)
				},
			}
			rewritingDeep := &profileRanker{
				m: *origDeep.Manifest(),
				round: func(_ context.Context, q plugins.SearchRequest) ([]byte, error) {
					if q.Round == 1 {
						return answer(map[string]any{"requests": []any{
							map[string]any{"primitive": "profile", "profile": map[string]any{"name": "core.retrieve/default", "query": "narrow rewritten query", "mode": "hybrid", "limit": 10}},
						}})
					}
					return nil, errors.New("reranker down")
				},
			}
			s.ProfilesRouter = namedProfileMap{entries: map[string]struct {
				ranker retrieval.Ranker
				local  string
			}{
				"default":               {ranker: trackedBase, local: "default"},
				"core.retrieve/default": {ranker: trackedBase, local: "default"},
				"deep":                  {ranker: rewritingDeep, local: "deep"},
				"example.rerank/deep":   {ranker: rewritingDeep, local: "deep"},
			}}
			res, err := s.Search(context.Background(), searchScope, retrieval.Request{Query: "harbour", Mode: "lexical", CorpusIDs: []string{"corpus"}, Profile: "deep", Limit: 2})
			if err != nil {
				t.Fatalf("fallback search failed: %v", err)
			}
			if rewrittenRun.Load() != 1 {
				t.Fatalf("expected nested rewritten query call to run once, got %d", rewrittenRun.Load())
			}
			if fallbackRun.Load() != 1 {
				t.Fatalf("expected clean fallback with original query 'harbour' to run once, got %d", fallbackRun.Load())
			}
			if len(res.Degraded) != 1 || res.Degraded[0].Reason != retrieval.DegradationRerankerUnavailable {
				t.Fatalf("unexpected degradation: %+v", res.Degraded)
			}
		})
	})

	// 10. Non-"deep" composing profile names degrade identically; disabling fallback
	// (via Service or plugin configuration) surfaces the error with Usage + plugin ID.
	t.Run("non-deep composing profile degrades and disabled fallback preserves error diagnostics", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s, _, _ := newPair(func(ctx context.Context, _ plugins.SearchRequest) ([]byte, error) {
				time.Sleep(150 * time.Millisecond)
				return nil, errors.New("reranker 503")
			}, nil, 0)
			base, _, _ := s.ProfilesRouter.Resolve("default")
			origDeep, _, _ := s.ProfilesRouter.Resolve("deep")
			rerankManifest := *origDeep.Manifest()
			rerankManifest.Contributions.Retrieval = &plugins.Retrieval{
				Profiles: map[string]plugins.RetrievalProfile{
					"rerank": {MaxLatencyMS: 3000, MaxCostCents: 1},
				},
			}
			rerank := &profileRanker{
				m: rerankManifest,
				round: func(ctx context.Context, q plugins.SearchRequest) ([]byte, error) {
					return origDeep.Round(ctx, q)
				},
			}
			s.ProfilesRouter = namedProfileMap{entries: map[string]struct {
				ranker retrieval.Ranker
				local  string
			}{
				"default":               {ranker: base, local: "default"},
				"core.retrieve/default": {ranker: base, local: "default"},
				"rerank":                {ranker: rerank, local: "rerank"},
				"example.rerank/rerank": {ranker: rerank, local: "rerank"},
			}}
			// Composing profile named "rerank" degrades cleanly without hardcoded "deep".
			res, err := s.Search(context.Background(), searchScope, retrieval.Request{Query: "harbour", Mode: "lexical", CorpusIDs: []string{"corpus"}, Profile: "rerank", Limit: 2})
			if err != nil {
				t.Fatalf("non-deep composing profile failed: %v", err)
			}
			if res.Profile != "rerank" || res.ProfileVersion != "plugin:core.retrieve@1.0.0/default" ||
				len(res.Degraded) != 1 || res.Degraded[0].Reason != retrieval.DegradationRerankerUnavailable {
				t.Fatalf("non-deep degraded result: %+v", res)
			}

			// Engine-level fallback disabled surfaces ErrUnavailable with Usage + plugin ID.
			noFallback := s
			noFallback.DisableProfileFallback = true
			errRes, err := noFallback.Search(context.Background(), searchScope, retrieval.Request{Query: "harbour", Mode: "lexical", CorpusIDs: []string{"corpus"}, Profile: "rerank", Limit: 2})
			if !errors.Is(err, retrieval.ErrUnavailable) || !strings.Contains(err.Error(), "example.rerank") {
				t.Fatalf("disabled engine fallback err=%v; want ErrUnavailable naming example.rerank", err)
			}
			if errRes.Usage == nil || errRes.Usage.Elapsed < 150*time.Millisecond || errRes.Usage.Phases.PluginRounds < 150*time.Millisecond {
				t.Fatalf("error path missing populated Usage/Phases: %+v", errRes.Usage)
			}

			// Plugin configuration fallback_on_error=false is honored even when engine fallback is enabled.
			rerank.cfg = json.RawMessage(`{"fallback_on_error":false}`)
			cfgErrRes, err := s.Search(context.Background(), searchScope, retrieval.Request{Query: "harbour", Mode: "lexical", CorpusIDs: []string{"corpus"}, Profile: "rerank", Limit: 2})
			if !errors.Is(err, retrieval.ErrUnavailable) || !strings.Contains(err.Error(), "example.rerank") {
				t.Fatalf("fallback_on_error=false err=%v; want ErrUnavailable naming example.rerank", err)
			}
			if cfgErrRes.Usage == nil || cfgErrRes.Usage.Phases.PluginRounds < 150*time.Millisecond {
				t.Fatalf("fallback_on_error=false error path missing Usage: %+v", cfgErrRes.Usage)
			}

			// Deadline timeout error path also populates Usage/Phases and plugin ID.
			rerank.round = func(ctx context.Context, _ plugins.SearchRequest) ([]byte, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			timeoutRes, err := s.Search(context.Background(), searchScope, retrieval.Request{Query: "harbour", Mode: "lexical", CorpusIDs: []string{"corpus"}, Profile: "rerank", Limit: 2})
			if !errors.Is(err, retrieval.ErrDeadline) || !strings.Contains(err.Error(), "example.rerank") {
				t.Fatalf("deadline err=%v; want ErrDeadline naming example.rerank", err)
			}
			if timeoutRes.Usage == nil || timeoutRes.Usage.Elapsed <= 0 || timeoutRes.Usage.Phases.PluginRounds <= 0 {
				t.Fatalf("deadline error path missing Usage/Phases: %+v", timeoutRes.Usage)
			}
		})
	})
}
