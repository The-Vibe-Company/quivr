package retrieval

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync/atomic"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
)

type keywordCall struct {
	done chan struct{}
	res  []content.Candidate
	err  error
	// abandoned reports a leader whose own request was canceled, as when a
	// lower-index sibling failed: its error is not the waiters' to inherit.
	abandoned bool
}

// sharedKeywords answers one keyword fallback request once per server: from
// the cache, by waiting for the request already in flight, or by asking the
// index. A waiter whose leader was canceled asks again under its own context,
// so a sibling's cancellation never replaces a lower-index error.
func (sv *server) sharedKeywords(ctx context.Context, key string, search func() ([]content.Candidate, error)) ([]content.Candidate, error) {
	for {
		sv.mu.Lock()
		if cached, ok := sv.keywordCandidates[key]; ok {
			sv.mu.Unlock()
			return cached, nil
		}
		if flight, ok := sv.keywordFlights[key]; ok {
			sv.mu.Unlock()
			select {
			case <-flight.done:
			case <-ctx.Done():
				return nil, ErrUnavailable
			}
			if flight.err == nil {
				return flight.res, nil
			}
			if flight.abandoned && ctx.Err() == nil {
				continue
			}
			return nil, unavailable(flight.err)
		}
		flight := &keywordCall{done: make(chan struct{})}
		if sv.keywordFlights == nil {
			sv.keywordFlights = map[string]*keywordCall{}
		}
		sv.keywordFlights[key] = flight
		sv.mu.Unlock()

		res, err := search()
		flight.res, flight.err, flight.abandoned = res, err, err != nil && ctx.Err() != nil
		sv.mu.Lock()
		delete(sv.keywordFlights, key)
		if err == nil {
			if sv.keywordCandidates == nil {
				sv.keywordCandidates = map[string][]content.Candidate{}
			}
			sv.keywordCandidates[key] = res
		}
		sv.mu.Unlock()
		close(flight.done)
		if err != nil {
			return nil, unavailable(err)
		}
		return res, nil
	}
}

// keywordLeg is the keyword fallback request of one candidate request,
// running beside its vector search.
type keywordLeg struct {
	cancel context.CancelFunc
	done   chan struct{}
	res    []content.Candidate
	err    error
	// searchStart and searchDone bound this leg's own index query; both stay
	// zero when another leg's identical request answered it.
	searchStart, searchDone time.Time
}

// startKeywordFallback starts the keyword request that the vector request pq
// sends, in its place, to the fallback routes, sharing it within the search
// through sharedKeywords.
func (sv *server) startKeywordFallback(ctx context.Context, k int, pq Request, fallback []Route) *keywordLeg {
	kwCtx, cancel := context.WithCancel(ctx)
	kw := &keywordLeg{cancel: cancel, done: make(chan struct{})}
	keywords := pq
	keywords.Mode, keywords.Space, keywords.Vector, keywords.Pending, keywords.Hybrid = "lexical", "", nil, nil, nil
	keywords.K = fetchFor(k, fallback, keywords.Field)
	keywords.CorpusIDs = nil
	for _, route := range fallback {
		keywords.CorpusIDs = append(keywords.CorpusIDs, route.CorpusID)
	}
	key, err := json.Marshal(keywords)
	if err != nil {
		kw.err = ErrUnsupported
		close(kw.done)
		return kw
	}
	kk := string(key)
	if principals, enforced := visibility.Principals(ctx); enforced {
		// The index filters these candidates by the caller's principals.
		// They are shared only within this search (sv), under the same
		// principals; hydration still rechecks each one, uncached.
		who, err := json.Marshal(principals)
		if err != nil {
			kw.err = ErrUnsupported
			close(kw.done)
			return kw
		}
		kk = string(who) + "\x00" + kk
	}
	if ForceModalityFilter(ctx) {
		kk += "\x01forced"
	}
	go func() {
		defer close(kw.done)
		kw.err = guard(kwCtx, "projection.keyword_fallback", func() (err error) {
			kw.res, err = sv.sharedKeywords(kwCtx, kk, func() (found []content.Candidate, err error) {
				kw.searchStart = time.Now()
				defer func() { kw.searchDone = time.Now() }()
				err = guard(kwCtx, "projection.search", func() (err error) {
					found, err = sv.s.Projection.Search(kwCtx, fallback, sv.scope, keywords)
					return err
				})
				return found, err
			})
			return err
		})
	}()
	return kw
}

// wait returns the keyword candidates once the request ended.
func (kw *keywordLeg) wait() ([]content.Candidate, error) {
	<-kw.done
	return kw.res, kw.err
}

// stop cancels a keyword request whose answer is no longer needed and waits
// for it, so that it never outlives its candidate request.
func (kw *keywordLeg) stop() {
	kw.cancel()
	<-kw.done
}

type fetchedCandidates struct {
	unique              []content.Candidate
	vectorRoutes        []Route
	fallbackRoutes      []Route
	phases              Phases
	requestedModalities []string
	modalityOmitted     atomic.Bool
}

// fetchCandidates runs one non-profile candidate request through query
// encoding and the projection, returning deduplicated index candidates in best-
// first order without mutating sv.timing or sv.chain.
func (sv *server) fetchCandidates(ctx context.Context, q Request, c plugins.CandidateRequest) (*fetchedCandidates, error) {
	fc := &fetchedCandidates{}
	text := c.QueryText
	if text != "" {
		normalized, err := normalizeQuery(text)
		if err != nil {
			return fc, ErrUnsupported
		}
		text = normalized
	}
	pq := Request{EvaluationPlugin: q.EvaluationPlugin, Query: text, CorpusIDs: q.CorpusIDs, SourceNamespaces: q.SourceNamespaces, Modalities: q.Modalities, Metadata: q.Metadata, RecordIDs: q.RecordIDs, VersionIDs: q.VersionIDs, GroupBy: c.GroupBy, IncludeLead: c.IncludeLead, Space: c.Space, Field: c.EffectiveField(), Limit: c.K}
	switch c.Primitive {
	case plugins.PrimitiveBM25:
		pq.Mode, pq.Space = "lexical", ""
	case plugins.PrimitiveNearVector:
		pq.Mode = "semantic"
	case plugins.PrimitiveHybrid:
		pq.Mode = "hybrid"
		pq.Hybrid = &HybridOptions{Alpha: c.EffectiveAlpha(), Fusion: c.EffectiveFusion()}
	}
	if m := c.KeywordMatch; m != nil && pq.Mode != "semantic" {
		pq.KeywordMatch = &KeywordMatch{Operator: m.Operator, MinimumOrTokensMatch: m.MinimumOrTokensMatch}
	}
	pq.RegionLabels, pq.ExcludeRegionLabels = q.RegionLabels, q.ExcludeRegionLabels
	if c.Filter != nil && (len(c.Filter.RegionLabels) > 0 || len(c.Filter.ExcludeRegionLabels) > 0) {
		pq.RegionLabels, pq.ExcludeRegionLabels = c.Filter.RegionLabels, c.Filter.ExcludeRegionLabels
	}
	routes := sv.routes
	var fallback []Route
	if q.Mode == "hybrid" && q.EvaluationPlugin == "" && pq.Mode != "lexical" && sv.s.Registry != nil {
		routes = sv.plan.bySpace[c.Space]
		// A ranker may explicitly select an offered evaluation space of a
		// serving owner. A globally served space uses only each Corpus's
		// served routes, never another Corpus's evaluation vectors.
		if slices.ContainsFunc(sv.spaces, func(sp plugins.SearchSpace) bool { return sp.ID == c.Space && sp.Role == content.SpaceEvaluation }) {
			routes = sv.plan.carried[c.Space]
		}
		if pq.Mode == "hybrid" {
			for _, route := range sv.routes {
				if !sv.plan.emptyCorpora[route.CorpusID] && !slices.ContainsFunc(routes, func(vectorRoute Route) bool { return vectorRoute.CorpusID == route.CorpusID }) {
					fallback = append(fallback, route)
				}
			}
		}
	}
	pq.K = fetchFor(c.K, routes, pq.Field)
	if c.Filter != nil && len(c.Filter.SourceNamespaces) > 0 {
		pq.SourceNamespaces = c.Filter.SourceNamespaces
		for _, r := range routes {
			if !r.Generation.SourceNamespaceProjected {
				return fc, ErrSourceFilterUnavailable
			}
		}
		for _, r := range fallback {
			if !r.Generation.SourceNamespaceProjected {
				return fc, ErrSourceFilterUnavailable
			}
		}
	}
	if c.Filter != nil && len(c.Filter.Modalities) > 0 {
		if !validModalities(c.Filter.Modalities) {
			return fc, fmt.Errorf("%w: invalid modality filter", ErrPluginInvalid)
		}
		pq.Modalities = c.Filter.Modalities
		// Validate modality projection only against routes this candidate leg
		// will actually query: a space-scoped visual leg must not fail because
		// a text-only Corpus in the same search lacks that space and predates
		// modality projection.
		for _, r := range routes {
			if !r.Generation.ModalityProjected {
				return fc, ErrModalityFilterUnavailable
			}
		}
		for _, r := range fallback {
			if !r.Generation.ModalityProjected {
				return fc, ErrModalityFilterUnavailable
			}
		}
	}
	fc.requestedModalities = pq.Modalities
	if len(pq.Modalities) > 0 {
		ctx = WithModalityOmissionTracker(ctx, &fc.modalityOmitted)
	}
	// enc is the query encoding running beside the search, when the
	// projection accepts a pending vector; searchCtx ends if it fails.
	var enc *pendingEncode
	searchCtx := ctx
	if pq.Mode != "lexical" && len(routes) > 0 {
		if c.Vector != nil {
			pq.Vector = plugins.Float32s(c.Vector)
		} else {
			encode := func(ctx context.Context) ([]float32, time.Duration, error) {
				if c.QueryBlobID != "" {
					// The session admits only the search's own query Blob, which
					// Search verified before the first round.
					return sv.encodeImage(ctx, c.Space, c.QueryBlobID)
				}
				return sv.encode(ctx, c.Space, text, queryTargets(c.Filter))
			}
			if pending, ok := sv.s.Projection.(PendingVectorProjection); ok && pending.AcceptsPendingVector() {
				// The projection starts its keyword leg and its visibility
				// reads while the encoder runs, and waits for the vector only
				// where it queries the vector index.
				var cancelSearch context.CancelFunc
				searchCtx, cancelSearch = context.WithCancel(ctx)
				defer cancelSearch()
				enc = startEncode(ctx, encode, cancelSearch)
				defer enc.stop()
				pq.Pending = enc.vector
			} else {
				vector, elapsed, err := encode(ctx)
				fc.phases.QueryEncoding += elapsed
				if err != nil {
					return fc, err
				}
				pq.Vector = vector
			}
		}
	}
	if fusion, ok := sv.s.Projection.(RouteRankFusion); ok && len(fallback) > 0 {
		pq.RankAcrossRoutes = fusion.UsesRouteRankFusion(sv.routes)
	}
	searchIn := func(ctx context.Context, routes []Route, request Request) (found []content.Candidate, err error) {
		phase := time.Now()
		defer func() { fc.phases.IndexQuery += time.Since(phase) }()
		err = guard(ctx, "projection.search", func() (err error) {
			found, err = sv.s.Projection.Search(ctx, routes, sv.scope, request)
			return err
		})
		return found, err
	}
	// The keyword fallback of the Corpora that do not serve the leg's space
	// does not depend on the vector search: it runs beside it, so a mixed
	// multi-Corpus search waits for the slower of the two instead of their
	// sum. Its errors keep their precedence: an encoder or vector failure is
	// returned first and stops the keyword request.
	var kw *keywordLeg
	if len(fallback) > 0 {
		kw = sv.startKeywordFallback(ctx, c.K, pq, fallback)
		defer kw.stop()
	}
	found := []content.Candidate{}
	vectorDone := time.Now()
	if len(routes) > 0 {
		var err error
		found, err = searchIn(searchCtx, routes, pq)
		vectorDone = time.Now()
		if enc != nil {
			// The encoder's own failure is the error, as when it ran first;
			// a search that failed first stops the encoder and waits for it.
			if err != nil {
				enc.stop()
			}
			<-enc.finished
			fc.phases.QueryEncoding += enc.elapsed
			if enc.failed {
				return fc, enc.err
			}
		}
		if err != nil {
			return fc, unavailable(err)
		}
		if q.EvaluationPlugin == "" && pq.Mode != "lexical" {
			fc.vectorRoutes = routes
		}
	}
	if kw != nil {
		more, err := kw.wait()
		// Only the part of the keyword request that outlasted the vector
		// search adds to the leg's index time.
		if !kw.searchDone.IsZero() {
			from := vectorDone
			if kw.searchStart.After(from) {
				from = kw.searchStart
			}
			fc.phases.IndexQuery += max(0, kw.searchDone.Sub(from))
		}
		if err != nil {
			return fc, err
		}
		if !pq.RankAcrossRoutes {
			found, more = NormalizeCandidateRanks(found), NormalizeCandidateRanks(more)
		}
		found = append(found, more...)
		fc.fallbackRoutes = fallback
		slices.SortStableFunc(found, func(a, b content.Candidate) int {
			return cmp.Or(cmp.Compare(b.Score, a.Score), cmp.Compare(a.SegmentID, b.SegmentID))
		})
	}
	routed := map[string]Route{}
	for _, r := range sv.routes {
		routed[r.Generation.ID] = r
	}
	// Keep the first object of each segment: the index returns the best first.
	seen := map[string]bool{}
	for _, f := range found {
		if _, ok := routed[f.GenerationID]; !ok || seen[f.SegmentID] {
			continue
		}
		seen[f.SegmentID] = true
		f.EvaluationPlugin, f.EvaluationSpace = q.EvaluationPlugin, q.Space
		fc.unique = append(fc.unique, f)
	}
	return fc, nil
}

// fetch is how many projected objects serving k candidates asks a legacy
// (non-item-projected) index for: three per candidate, since a segment has up
// to three objects (its lexical anchor and one or, while its embedding is
// replaced, two enriched objects), and never fewer than CandidateLimit, so the
// index query, and therefore its ranking, does not depend on k.
func fetch(k int) int {
	return max(3*k, CandidateLimit)
}

// fetchFor bounds the projection query depth for the routed generations.
// Unified item-keyword generations (ItemKeywordsProjected) already deduplicate
// items/segments inside the projection adapter, so they need only bounded
// hydration headroom above k instead of the 3x legacy overfetch. FieldLexical
// still queries the legacy passage path and keeps the 3x floor.
func fetchFor(k int, routes []Route, field string) int {
	if len(routes) > 0 && field != FieldLexical {
		allItemProjected := true
		for _, r := range routes {
			if !r.Generation.ItemKeywordsProjected {
				allItemProjected = false
				break
			}
		}
		if allItemProjected {
			if k <= 0 {
				return CandidateLimit
			}
			return k + min(max(k/4, 5), 20)
		}
	}
	return fetch(k)
}
