package retrieval

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
)

func visibilityCandidate(h content.Hydrated, q Request) content.Candidate {
	return content.Candidate{
		SegmentID: h.Segment.ID, GenerationID: h.GenerationID,
		EvaluationPlugin: q.EvaluationPlugin, EvaluationSpace: q.Space,
	}
}

// Recheck the transcript before it can be sent again in a later plugin round.
func (sv *server) recheckServed(ctx context.Context, q Request, served []plugins.ServedRequest) (bool, error) {
	if len(served) == 0 {
		return true, nil
	}
	start := time.Now()
	defer func() { sv.timing.Hydration += time.Since(start) }()
	sv.mu.Lock()
	candidates := make([]content.Candidate, 0, len(sv.hydrated))
	seen := make(map[string]bool, len(sv.hydrated))
	for _, batch := range served {
		for _, candidate := range batch.Candidates {
			if !seen[candidate.SegmentID] {
				seen[candidate.SegmentID] = true
				candidates = append(candidates, visibilityCandidate(sv.hydrated[candidate.SegmentID].hit(), q))
			}
		}
	}
	sv.mu.Unlock()
	allowed, err := sv.s.Hydrator.RecheckHydration(ctx, sv.scope, candidates)
	if err != nil {
		return false, ErrUnavailable
	}
	for i := range candidates {
		if !allowed[i] {
			return false, nil
		}
	}
	return true, nil
}

// A saved fallback can finish at the profile deadline. Give the last
// visibility check and signing their own bounds under the caller's context.
func (s Service) finalizeHits(ctx context.Context, scope corpus.Scope, q Request, seen map[content.Candidate]struct{}, out Result) (Result, error) {
	if len(out.Hits) == 0 {
		return out, nil
	}
	if u := out.Usage; u != nil && (len(seen) > 0 || q.IncludeMedia) {
		defer u.finishCheck(time.Now(), &u.Phases.Hydration)
	}
	scope.Corpora = q.CorpusIDs
	var checked checkedCandidates
	if len(seen) > 0 {
		check, stop := context.WithTimeout(ctx, 250*time.Millisecond)
		var err error
		checked, err = s.recheckResult(check, scope, seen, &out)
		stop()
		if err != nil {
			return Result{Usage: out.Usage}, ErrUnavailable
		}
	}
	// A revoked input clears every hit, including any pending thumbnail.
	if q.IncludeMedia && len(out.Hits) > 0 {
		check, stop := context.WithTimeout(ctx, 250*time.Millisecond)
		defer stop()
		if err := s.mintThumbnails(check, scope, q, &out, checked); err != nil {
			return Result{Usage: out.Usage}, ErrUnavailable
		}
	}
	// Hydration packs source excerpts for the whole candidate wave together.
	// Detach only the returned descriptors so a hit cannot keep discarded
	// candidates' text alive. The excerpt strings themselves are immutable.
	for i := range out.Hits {
		segment := &out.Hits[i].Segment
		segment.SourceExcerpts = slices.Clone(segment.SourceExcerpts)
	}
	return out, nil
}

// checkedCandidates is the successful post-rank fence for this request and
// scope. The caller passes it directly to signing before any external work.
type checkedCandidates map[content.Candidate]struct{}

// A ranker can derive scores and explanations from any candidate it received,
// including one served by a composed profile. A revoked input invalidates the
// whole ranking, even if the ranker left that candidate out of its final hits.
func (s Service) recheckResult(ctx context.Context, scope corpus.Scope, seen map[content.Candidate]struct{}, result *Result) (checkedCandidates, error) {
	candidates := make([]content.Candidate, 0, len(seen))
	for c := range seen {
		candidates = append(candidates, c)
	}
	allowed, err := s.Hydrator.RecheckHydration(ctx, scope, candidates)
	if err != nil {
		return nil, err
	}
	for i := range candidates {
		if !allowed[i] {
			result.Hits = []Hit{}
			seen = nil
			break
		}
	}
	return seen, nil
}

// VisibilityProjection supplies the resolver used by the projection for
// delegated searches.
type VisibilityProjection interface {
	VisibilityResolver() visibility.Resolver
}

type roundVisibilityKey struct{}

type roundVisibilityScope struct {
	projection VisibilityProjection
	org        string
}

type roundVisibility struct {
	mu     sync.Mutex
	checks map[roundVisibilityScope]map[string]int64
}

// DeferRoundVisibility registers the revisions used by an index operation.
// When it returns true the engine fences the whole candidate wave before
// hydration. A single search outside a wave checks its own results.
// The projection must have a comparable identity, such as a store pointer.
func DeferRoundVisibility(ctx context.Context, projection VisibilityProjection, org string, revisions map[string]int64) bool {
	round, _ := ctx.Value(roundVisibilityKey{}).(*roundVisibility)
	if round == nil {
		return false
	}
	round.mu.Lock()
	defer round.mu.Unlock()
	scope := roundVisibilityScope{projection, org}
	merged := round.checks[scope]
	if merged == nil {
		merged = make(map[string]int64, len(revisions))
		round.checks[scope] = merged
	}
	for corpusID, revision := range revisions {
		// Visibility revisions advance monotonically. If two legs used
		// different revisions, testing the older one invalidates the wave.
		if old, ok := merged[corpusID]; !ok || revision < old {
			merged[corpusID] = revision
		}
	}
	return true
}

func (r *roundVisibility) current(ctx context.Context) (bool, error) {
	for scope, revisions := range r.checks {
		var current bool
		err := guard(ctx, "projection.visibility_current", func() error {
			var err error
			current, err = scope.projection.VisibilityResolver().Current(ctx, scope.org, revisions)
			return err
		})
		if err != nil || !current {
			return current, err
		}
	}
	return true, nil
}
