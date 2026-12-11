package retrieval_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/adapters/weaviate"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
)

type wavePolicy struct {
	visibility.Resolver
	revoked atomic.Bool
	checks  atomic.Int32
}

func (p *wavePolicy) Sources(context.Context, string, string, []string) (visibility.Sources, error) {
	if p.revoked.Load() {
		return visibility.Sources{Revision: 2}, nil
	}
	return visibility.Sources{Revision: 1, Allowed: []string{"public"}}, nil
}

func (p *wavePolicy) Current(_ context.Context, _ string, revisions map[string]int64) (bool, error) {
	p.checks.Add(1)
	want := int64(1)
	if p.revoked.Load() {
		want = 2
	}
	return revisions["corpus"] == want, nil
}

// Two actual index legs finish on a shared fence. On revocation both stale
// results are discarded before either reaches hydration or the ranker.
func TestDelegatedCandidateRoundChecksVisibilityAfterEveryLeg(t *testing.T) {
	for _, revoked := range []bool{false, true} {
		t.Run(fmt.Sprintf("revoked=%t", revoked), func(t *testing.T) {
			policy := &wavePolicy{}
			var indexed atomic.Int32
			ready := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/schema/Shared":
					fmt.Fprint(w, `{"properties":[{"name":"recordAcl"},{"name":"recordAclRestricted"}]}`)
				case "/v1/graphql":
					if indexed.Add(1) == 2 {
						policy.revoked.Store(revoked)
						close(ready)
					}
					select {
					case <-ready:
						fmt.Fprint(w, `{"data":{"Get":{"Shared":[{"segmentId":"one","generationId":"gen","_additional":{"score":"1","distance":0.1}}]}}}`)
					case <-r.Context().Done():
					}
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			index := weaviate.New(server.URL)
			index.Visibility = policy
			s := service(nil)
			ranker := &scriptedRanker{answer: fusion}
			s.Projection, s.Ranker = index, ranker
			ctx := visibility.WithPrincipals(t.Context(), []string{"role:reader"})
			result, err := s.Search(ctx, searchScope, retrieval.Request{Query: "example", CorpusIDs: []string{"corpus"}})
			wantChecks, wantHits := int32(1), 1
			if revoked {
				wantChecks, wantHits = 2, 0
			}
			if err != nil || policy.checks.Load() != wantChecks || indexed.Load() != 2 || len(result.Hits) != wantHits {
				t.Fatalf("hits=%d index legs=%d checks=%d err=%v, want hits=%d, two index legs and checks=%d",
					len(result.Hits), indexed.Load(), policy.checks.Load(), err, wantHits, wantChecks)
			}
			if revoked {
				for _, leg := range ranker.sent[1].Served {
					if len(leg.Candidates) != 0 {
						t.Fatalf("ranker received stale candidates: %+v", leg.Candidates)
					}
				}
			}
		})
	}
}
