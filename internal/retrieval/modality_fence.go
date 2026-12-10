package retrieval

import (
	"context"
	"sync"
	"sync/atomic"

	"github.com/The-Vibe-Company/quivr/internal/content"
)

// ModalityProjection supplies the Corpus modality resolver used by a projection
// to fence searches that omit redundant modality filters on single-modality
// corpora.
type ModalityProjection interface {
	ModalityResolver() content.CorpusModalityResolver
}

type forceModalityFilterKey struct{}

// WithForceModalityFilter marks ctx so projections must not omit modality
// filters (for example, when retrying a round after a newly ingested modality
// invalidated an unfiltered attempt).
func WithForceModalityFilter(ctx context.Context) context.Context {
	return context.WithValue(ctx, forceModalityFilterKey{}, true)
}

// ForceModalityFilter reports whether ctx requires projections to retain the
// explicit modality filter.
func ForceModalityFilter(ctx context.Context) bool {
	forced, _ := ctx.Value(forceModalityFilterKey{}).(bool)
	return forced
}

type modalityOmissionTrackerKey struct{}

// WithModalityOmissionTracker attaches a per-leg flag that projections flip to
// true whenever they omit a redundant modality filter for that leg.
func WithModalityOmissionTracker(ctx context.Context, omitted *atomic.Bool) context.Context {
	if omitted == nil {
		return ctx
	}
	return context.WithValue(ctx, modalityOmissionTrackerKey{}, omitted)
}

// NoteModalityOmitted records that a projection omitted the modality filter for
// the request carried by ctx.
func NoteModalityOmitted(ctx context.Context) {
	if omitted, _ := ctx.Value(modalityOmissionTrackerKey{}).(*atomic.Bool); omitted != nil {
		omitted.Store(true)
	}
}

type roundModalityKey struct{}

type roundModalityScope struct {
	projection ModalityProjection
	org        string
}

type roundModality struct {
	mu     sync.Mutex
	checks map[roundModalityScope]map[string]uint8
}

// DeferRoundModality registers the Corpora whose modality filters were omitted
// during an index search. When it returns true, the engine fences the whole
// candidate wave before hydration and retries the wave with modality filters
// enforced if any Corpus gained a new modality.
func DeferRoundModality(ctx context.Context, projection ModalityProjection, org string, expected map[string]uint8) bool {
	if len(expected) == 0 || projection == nil {
		return false
	}
	round, _ := ctx.Value(roundModalityKey{}).(*roundModality)
	if round == nil {
		return false
	}
	round.mu.Lock()
	defer round.mu.Unlock()
	scope := roundModalityScope{projection: projection, org: org}
	merged := round.checks[scope]
	if merged == nil {
		merged = make(map[string]uint8, len(expected))
		round.checks[scope] = merged
	}
	for corpusID, mask := range expected {
		if prev, ok := merged[corpusID]; ok {
			// Intersecting masks requires the Corpus to remain a subset of
			// every leg's requested modalities.
			merged[corpusID] = prev & mask
		} else {
			merged[corpusID] = mask
		}
	}
	return true
}

func (r *roundModality) hasChecks() bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	n := len(r.checks)
	r.mu.Unlock()
	return n > 0
}

func (r *roundModality) reset() {
	if r == nil {
		return
	}
	r.mu.Lock()
	clear(r.checks)
	r.mu.Unlock()
}

func (r *roundModality) current(ctx context.Context) (bool, error) {
	if r == nil {
		return true, nil
	}
	r.mu.Lock()
	if len(r.checks) == 0 {
		r.mu.Unlock()
		return true, nil
	}
	snapshot := make(map[roundModalityScope]map[string]uint8, len(r.checks))
	for scope, expected := range r.checks {
		copied := make(map[string]uint8, len(expected))
		for k, v := range expected {
			copied[k] = v
		}
		snapshot[scope] = copied
	}
	r.mu.Unlock()

	for scope, expected := range snapshot {
		resolver := scope.projection.ModalityResolver()
		if resolver == nil {
			return false, nil
		}
		var current bool
		err := guard(ctx, "projection.modality_current", func() error {
			var err error
			current, err = resolver.CorpusModalitiesCurrent(ctx, scope.org, expected)
			return err
		})
		if err != nil || !current {
			return false, err
		}
	}
	return true, nil
}
