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
	// keywordCandidates avoids querying the same fallback partition for every
	// healthy space. Keys include the full effective lexical request.
	keywordCandidates map[string][]content.Candidate
	keywordFlights    map[string]*keywordCall
	timing            *Phases
	chain             *searchChain
	frames            []*profileSpend
	requestedProfile  string
	localProfile      string
	canFallback       bool
	fallback          *Result
}

// serveRound executes all candidate requests of one round. When a round issues
// multiple requests, candidate fetching (encoding, index search, composed
// profiles) runs concurrently while preserving deterministic served order and
// lowest-index error precedence, and overlapping segments across requests are
// hydrated together per wave.
func (sv *server) serveRound(ctx context.Context, q Request, requests []plugins.CandidateRequest) ([][]plugins.Candidate, error) {
	if len(requests) == 0 {
		return [][]plugins.Candidate{}, nil
	}
	if len(requests) == 1 {
		c := requests[0]
		if c.Primitive == plugins.PrimitiveProfile {
			cands, fb, phases, err := sv.serveProfile(ctx, q, c)
			if err != nil {
				return nil, err
			}
			if fb != nil && sv.fallback == nil {
				sv.fallback = fb
			}
			sv.timing.add(phases)
			return [][]plugins.Candidate{cands}, nil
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

	n := len(requests)
	served := make([][]plugins.Candidate, n)
	fetched := make([]*fetchedCandidates, n)
	fallbacks := make([]*Result, n)
	legPhases := make([]Phases, n)
	errs := make([]error, n)
	ctxs := make([]context.Context, n)
	cancels := make([]context.CancelFunc, n)
	for i := range n {
		ctxs[i], cancels[i] = context.WithCancel(ctx)
	}
	defer func() {
		for _, cancel := range cancels {
			cancel()
		}
	}()

	profileIndices := make([]int, 0, n)
	for i, c := range requests {
		if c.Primitive == plugins.PrimitiveProfile {
			profileIndices = append(profileIndices, i)
		}
	}
	// When a round composes multiple profile requests, execute those profile
	// calls sequentially in index order so each sees the exact remaining cost
	// allowance after preceding paid work, while still running primitive legs
	// concurrently alongside them.
	serializeProfiles := len(profileIndices) > 1

	// failed records request i's error and cancels only higher-index
	// requests, so lower-index error precedence is never poisoned by a
	// sibling cancellation.
	failed := func(i int) func(error) {
		return func(err error) {
			errs[i] = err
			for _, cancel := range cancels[i+1:] {
				cancel()
			}
		}
	}
	fetchStart := time.Now()
	var wg sync.WaitGroup
	var round *roundVisibility
	_, enforced := visibility.Principals(ctx)
	if enforced && n-len(profileIndices) > 1 {
		round = &roundVisibility{checks: make(map[roundVisibilityScope]map[string]int64)}
	}
	var modRound *roundModality
	if n-len(profileIndices) > 1 {
		modRound = &roundModality{checks: make(map[roundModalityScope]map[string]uint8)}
	}
	fetchPrimitive := func(i int, c plugins.CandidateRequest, forceModality bool) {
		legCtx := ctxs[i]
		if round != nil {
			legCtx = context.WithValue(legCtx, roundVisibilityKey{}, round)
		}
		if modRound != nil {
			legCtx = context.WithValue(legCtx, roundModalityKey{}, modRound)
		}
		if forceModality {
			legCtx = WithForceModalityFilter(legCtx)
		}
		recoverGo(legCtx, &wg, "candidate_request", func() error {
			fc, err := sv.fetchCandidates(legCtx, q, c)
			fetched[i] = fc
			if fc != nil {
				legPhases[i] = fc.phases
			}
			return err
		}, failed(i))
	}
	for i, c := range requests {
		if c.Primitive == plugins.PrimitiveProfile {
			if !serializeProfiles {
				recoverGo(ctxs[i], &wg, "candidate_request", func() error {
					var err error
					served[i], fallbacks[i], legPhases[i], err = sv.serveProfile(ctxs[i], q, c)
					return err
				}, failed(i))
			}
			continue
		}
		fetchPrimitive(i, c, false)
	}
	if serializeProfiles {
		current := profileIndices[0]
		recoverGo(ctx, &wg, "profile_requests", func() error {
			var serialPhases Phases
			// Attribute sequential profile legs as one summed concurrent lane
			// so mergeWavePhases does not collapse their sequential durations via max.
			defer func() { legPhases[profileIndices[0]] = serialPhases }()
			for _, i := range profileIndices {
				current = i
				if err := ctxs[i].Err(); err != nil {
					return err
				}
				var ph Phases
				var err error
				served[i], fallbacks[i], ph, err = sv.serveProfile(ctxs[i], q, requests[i])
				serialPhases.add(ph)
				if err != nil {
					return err
				}
			}
			return nil
		}, func(err error) { failed(current)(err) })
	}
	wg.Wait()
	sv.timing.add(mergeWavePhases(legPhases, time.Since(fetchStart)))

	for i := range n {
		if errs[i] != nil {
			return nil, errs[i]
		}
	}
	if round != nil || modRound.hasChecks() {
		for attempt := range 2 {
			checkStart := time.Now()
			visCurrent, modCurrent := true, true
			var visErr, modErr error
			checkVis := round != nil
			checkMod := modRound.hasChecks()
			if checkVis && checkMod {
				var fenceWG sync.WaitGroup
				fenceWG.Add(1)
				go func() {
					defer fenceWG.Done()
					modCurrent, modErr = modRound.current(ctx)
				}()
				visCurrent, visErr = round.current(ctx)
				fenceWG.Wait()
			} else if checkVis {
				visCurrent, visErr = round.current(ctx)
			} else if checkMod {
				modCurrent, modErr = modRound.current(ctx)
			}
			sv.timing.IndexQuery += time.Since(checkStart)
			if visErr != nil {
				return nil, unavailable(visErr)
			}
			if visCurrent && modErr == nil && modCurrent {
				break
			}
			if !visCurrent && attempt == 1 {
				return nil, ErrUnavailable
			}
			// Discard all primitive rows and retry on a fresh snapshot with
			// explicit modality filters enforced. Composed profiles have their
			// own fences and are not replayed.
			if round != nil {
				clear(round.checks)
			}
			modRound.reset()
			clear(legPhases)
			retryStart := time.Now()
			for i, c := range requests {
				if c.Primitive != plugins.PrimitiveProfile {
					fetchPrimitive(i, c, true)
				}
			}
			wg.Wait()
			sv.timing.add(mergeWavePhases(legPhases, time.Since(retryStart)))
			for _, err := range errs {
				if err != nil {
					return nil, err
				}
			}
			if round == nil {
				break
			}
		}
	}
	for i := range n {
		if fallbacks[i] != nil && sv.fallback == nil {
			sv.fallback = fallbacks[i]
		}
		if fc := fetched[i]; fc != nil {
			sv.chain.addVectors(fc.vectorRoutes)
			sv.chain.addDegraded(fc.fallbackRoutes)
		}
	}
	if err := sv.hydrateRound(ctx, q, requests, fetched, served); err != nil {
		return nil, err
	}
	return served, nil
}
