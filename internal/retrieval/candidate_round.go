package retrieval

import (
	"context"
	"sync"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
)

// maxHydrationBatches bounds the hydration batches of one candidate request.
const maxHydrationBatches = 3

// server serves the candidate requests of one search.
type server struct {
	s            Service
	api          plugins.API
	scope        corpus.Scope
	routes       []Route
	byGeneration map[string]*Route
	spaces       []plugins.SearchSpace
	plan         spacePlan
	mu           sync.Mutex
	// hydrated indexes hydrated segments for ranking replies and transcript checks.
	hydrated map[string]hydratedCandidate
	// The hydration caches are local to this profile invocation's fixed scope.
	// Delegated reads always hydrate against the live authorization fence.
	leads  map[segmentationKey]*content.Lead
	absent map[candidateKey]bool
	// vectors caches query encodings when no pin-aware encoder is configured.
	vectors map[string][]float32
	// One lexical fallback per effective request across healthy spaces.
	keywords    map[string]*keywordCall
	timing      *Phases
	chain       *searchChain
	frames      []*profileSpend
	canFallback bool
	fallback    *Result
}

// serveRound preserves request order even when the primitive searches overlap.
// A lone request needs no goroutines, sibling cancellation or shared fences.
func (sv *server) serveRound(ctx context.Context, q Request, requests []plugins.CandidateRequest) ([][]plugins.Candidate, error) {
	switch len(requests) {
	case 0:
		return [][]plugins.Candidate{}, nil
	case 1:
		return sv.serveSingle(ctx, q, requests)
	}
	w := newCandidateWave(ctx, sv, q, requests)
	defer w.cancel()
	if err := w.fetch(ctx, false); err != nil {
		return nil, err
	}
	current, err := w.current(ctx)
	if err != nil {
		return nil, err
	}
	if !current {
		if err := w.retry(ctx); err != nil {
			return nil, err
		}
	}
	for i, fc := range w.fetched {
		if sv.fallback == nil {
			sv.fallback = w.jobs[i].fallback
		}
		if fc != nil {
			sv.chain.addVectors(fc.vectorRoutes)
			sv.chain.addDegraded(fc.fallbackRoutes)
		}
	}
	if err := sv.hydrateRound(ctx, q, requests, w.fetched, w.served); err != nil {
		return nil, err
	}
	return w.served, nil
}

func (sv *server) serveSingle(ctx context.Context, q Request, requests []plugins.CandidateRequest) ([][]plugins.Candidate, error) {
	c := requests[0]
	if c.Primitive == plugins.PrimitiveProfile {
		candidates, fallback, phases, err := sv.serveProfile(ctx, q, c)
		sv.timing.add(phases)
		if err != nil {
			return nil, err
		}
		if sv.fallback == nil {
			sv.fallback = fallback
		}
		return [][]plugins.Candidate{candidates}, nil
	}
	fc, err := sv.fetchCandidates(ctx, q, c)
	sv.timing.add(fc.phases)
	if err != nil {
		return nil, err
	}
	sv.chain.addVectors(fc.vectorRoutes)
	sv.chain.addDegraded(fc.fallbackRoutes)
	served := make([][]plugins.Candidate, 1)
	if err := sv.hydrateRound(ctx, q, requests, []*fetchedCandidates{fc}, served); err != nil {
		return nil, err
	}
	return served, nil
}

// Each request owns one slot. Only its goroutine writes the result, and
// the caller reads the slots in request order after all workers have joined.
type candidateJob struct {
	ctx      context.Context
	cancel   context.CancelFunc
	fallback *Result
	err      error
}

type candidateWave struct {
	server     *server
	query      Request
	requests   []plugins.CandidateRequest
	jobs       []candidateJob
	fetched    []*fetchedCandidates
	served     [][]plugins.Candidate
	phases     []Phases
	profiles   []int
	visibility *roundVisibility
	modality   *roundModality
}

func newCandidateWave(ctx context.Context, sv *server, q Request, requests []plugins.CandidateRequest) *candidateWave {
	n := len(requests)
	w := &candidateWave{
		server: sv, query: q, requests: requests, jobs: make([]candidateJob, n),
		fetched: make([]*fetchedCandidates, n), served: make([][]plugins.Candidate, n), phases: make([]Phases, n),
	}
	for i := range requests {
		w.jobs[i].ctx, w.jobs[i].cancel = context.WithCancel(ctx)
		if requests[i].Primitive == plugins.PrimitiveProfile {
			w.profiles = append(w.profiles, i)
		}
	}
	// Composed profiles enforce their own checks. A single primitive can
	// use its projection's normal checks without round-wide bookkeeping.
	if n-len(w.profiles) > 1 {
		w.modality = &roundModality{checks: make(map[roundModalityScope]map[string]uint8)}
		if _, enforced := visibility.Principals(ctx); enforced {
			w.visibility = &roundVisibility{checks: make(map[roundVisibilityScope]map[string]int64)}
		}
	}
	return w
}

func (w *candidateWave) cancel() {
	for i := range w.jobs {
		w.jobs[i].cancel()
	}
}

// Only later requests may be canceled. An earlier error takes precedence.
func (w *candidateWave) fail(i int, err error) {
	w.jobs[i].err = err
	for j := i + 1; j < len(w.jobs); j++ {
		w.jobs[j].cancel()
	}
}

func (w *candidateWave) fetch(ctx context.Context, retry bool) error {
	start := time.Now()
	var wg sync.WaitGroup
	for i := range w.requests {
		if w.requests[i].Primitive == plugins.PrimitiveProfile {
			continue
		}
		w.startPrimitive(&wg, i, retry)
	}
	if !retry && len(w.profiles) > 0 {
		w.startProfiles(ctx, &wg)
	}
	wg.Wait()
	w.server.timing.add(mergeWavePhases(w.phases, time.Since(start)))
	for i := range w.jobs {
		if err := w.jobs[i].err; err != nil {
			return err
		}
	}
	return nil
}

func (w *candidateWave) startPrimitive(wg *sync.WaitGroup, i int, forceModality bool) {
	ctx := w.jobs[i].ctx
	if w.visibility != nil {
		ctx = context.WithValue(ctx, roundVisibilityKey{}, w.visibility)
	}
	if w.modality != nil {
		ctx = context.WithValue(ctx, roundModalityKey{}, w.modality)
	}
	if forceModality {
		ctx = WithForceModalityFilter(ctx)
	}
	recoverGo(ctx, wg, "candidate_request", func() error {
		fc, err := w.server.fetchCandidates(ctx, w.query, w.requests[i])
		w.fetched[i] = fc
		w.phases[i] = fc.phases
		return err
	}, func(err error) { w.fail(i, err) })
}

// Run all composed profiles in one goroutine alongside the primitives.
// Each profile sees the budget left by its predecessors. Their durations
// add up within this one lane before merging the concurrent phase times.
func (w *candidateWave) startProfiles(ctx context.Context, wg *sync.WaitGroup) {
	current := w.profiles[0]
	total := &w.phases[current]
	recoverGo(ctx, wg, "profile_requests", func() error {
		for _, i := range w.profiles {
			current = i
			if err := w.jobs[i].ctx.Err(); err != nil {
				return err
			}
			candidates, fallback, phases, err := w.server.serveProfile(w.jobs[i].ctx, w.query, w.requests[i])
			total.add(phases)
			if err != nil {
				return err
			}
			w.served[i], w.jobs[i].fallback = candidates, fallback
		}
		return nil
	}, func(err error) { w.fail(current, err) })
}

// current checks the index snapshot before hydration. A visibility read
// error stops the search. An uncertain modality can instead be retried
// with explicit filters, just like a change to either snapshot.
func (w *candidateWave) current(ctx context.Context) (bool, error) {
	checkModality := w.modality.hasChecks()
	if w.visibility == nil && !checkModality {
		return true, nil
	}
	start := time.Now()
	defer func() { w.server.timing.IndexQuery += time.Since(start) }()
	visCurrent, modCurrent := true, true
	var visErr, modErr error
	if w.visibility == nil {
		modCurrent, modErr = w.modality.current(ctx)
	} else {
		var wg sync.WaitGroup
		if checkModality {
			wg.Go(func() { modCurrent, modErr = w.modality.current(ctx) })
		}
		visCurrent, visErr = w.visibility.current(ctx)
		wg.Wait()
	}
	if visErr != nil {
		return false, unavailable(visErr)
	}
	return visCurrent && modErr == nil && modCurrent, nil
}

// Retry only the primitive searches, at most once. Profiles have already
// spent their budgets and checked their results on independent snapshots.
func (w *candidateWave) retry(ctx context.Context) error {
	if w.visibility != nil {
		clear(w.visibility.checks)
	}
	w.modality.reset()
	clear(w.server.keywords)
	clear(w.phases)
	if err := w.fetch(ctx, true); err != nil {
		return err
	}
	current, err := w.current(ctx)
	if err != nil {
		return err
	}
	if !current {
		return ErrUnavailable
	}
	return nil
}
