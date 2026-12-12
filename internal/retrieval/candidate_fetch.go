package retrieval

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"sync/atomic"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
)

type fetchedCandidates struct {
	unique              []content.Candidate
	vectorRoutes        []Route
	fallbackRoutes      []Route
	phases              Phases
	requestedModalities []string
	modalityOmitted     atomic.Bool
}

// A projection may start before its query vector is ready. Keep the
// encoder duration and charge the index only for additional elapsed time,
// including any parallel keyword lookup that outlasted the vector search.
func (fc *fetchedCandidates) finishPending(start time.Time) {
	remaining := max(0, time.Since(start)-fc.phases.QueryEncoding)
	fc.phases.IndexQuery = min(fc.phases.IndexQuery, remaining)
}

// A primitive inherits the search scope. Its vector space may split the
// routes between the primary index query and a lexical fallback.
type candidatePlan struct {
	query            Request
	routes, fallback []Route
	pendingVector    bool
}

func (sv *server) planCandidate(ctx context.Context, q Request, c plugins.CandidateRequest) (candidatePlan, error) {
	text := c.QueryText
	if text != "" {
		normalized, err := normalizeQuery(text)
		if err != nil {
			return candidatePlan{}, ErrUnsupported
		}
		text = normalized
	}
	pq := Request{
		EvaluationPlugin: q.EvaluationPlugin, Query: text, CorpusIDs: q.CorpusIDs,
		SourceNamespaces: q.SourceNamespaces, Modalities: q.Modalities,
		RegionLabels: q.RegionLabels, ExcludeRegionLabels: q.ExcludeRegionLabels,
		Metadata: q.Metadata, RecordIDs: q.RecordIDs, VersionIDs: q.VersionIDs,
		GroupBy: c.GroupBy, IncludeLead: c.IncludeLead, Space: c.Space, Field: c.EffectiveField(), Limit: c.K,
	}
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
	routes := sv.routes
	var fallback []Route
	if q.Mode == "hybrid" && q.EvaluationPlugin == "" && pq.Mode != "lexical" && sv.s.Registry != nil {
		routes, fallback = sv.routesForSpace(c.Space, pq.Mode == "hybrid")
	}
	pq.K = fetchFor(c.K, routes, pq.Field)
	if err := pq.applyCandidateFilter(c.Filter, routes, fallback); err != nil {
		return candidatePlan{}, err
	}
	plan := candidatePlan{query: pq, routes: routes, fallback: fallback}
	if pq.Mode != "lexical" {
		if err := plan.configureProjection(ctx, sv, c.Vector == nil); err != nil {
			return candidatePlan{}, err
		}
	}
	return plan, nil
}

// Resolve optional adapter capabilities before starting either the encoder
// or the fallback lookup. A failing adapter cannot leave either running.
func (p *candidatePlan) configureProjection(ctx context.Context, sv *server, encode bool) (err error) {
	defer recovered(ctx, "projection.capabilities", &err)
	if pending, ok := sv.s.Projection.(PendingVectorProjection); ok && encode && len(p.routes) > 0 {
		p.pendingVector = pending.AcceptsPendingVector()
	}
	if fusion, ok := sv.s.Projection.(RouteRankFusion); ok && len(p.fallback) > 0 {
		p.query.RankAcrossRoutes = fusion.UsesRouteRankFusion(sv.routes)
	}
	return nil
}

// The outer search already checked its own filters. Validate overrides
// against the routes this primitive or composed profile will actually query.
// A visual query can omit a text-only Corpus that lacks its vector space.
func (q *Request) applyCandidateFilter(filter *plugins.CandidateFilter, groups ...[]Route) error {
	if filter == nil {
		return nil
	}
	if len(filter.SourceNamespaces) > 0 {
		for _, routes := range groups {
			for i := range routes {
				if !routes[i].Generation.SourceNamespaceProjected {
					return ErrSourceFilterUnavailable
				}
			}
		}
		q.SourceNamespaces = filter.SourceNamespaces
	}
	if len(filter.Modalities) > 0 {
		if !validModalities(filter.Modalities) {
			return fmt.Errorf("%w: invalid modality filter", ErrPluginInvalid)
		}
		for _, routes := range groups {
			for i := range routes {
				if !routes[i].Generation.ModalityProjected {
					return ErrModalityFilterUnavailable
				}
			}
		}
		q.Modalities = filter.Modalities
	}
	if len(filter.RegionLabels) > 0 || len(filter.ExcludeRegionLabels) > 0 {
		q.RegionLabels, q.ExcludeRegionLabels = filter.RegionLabels, filter.ExcludeRegionLabels
	}
	return nil
}

// fetchCandidates owns its result, including phase times. The caller
// merges these into the search chain only after all requests have joined.
func (sv *server) fetchCandidates(ctx context.Context, q Request, c plugins.CandidateRequest) (*fetchedCandidates, error) {
	fc := &fetchedCandidates{}
	plan, err := sv.planCandidate(ctx, q, c)
	if err != nil {
		return fc, err
	}
	fc.requestedModalities = plan.query.Modalities
	if len(fc.requestedModalities) > 0 {
		ctx = WithModalityOmissionTracker(ctx, &fc.modalityOmitted)
	}
	found, err := fc.search(ctx, sv, plan, c)
	if err != nil {
		return fc, err
	}
	// Keep the first object of each segment: the index returns the best first.
	seen := make(map[string]bool, len(found))
	fc.unique = make([]content.Candidate, 0, len(found))
	for _, f := range found {
		if sv.byGeneration[f.GenerationID] == nil || seen[f.SegmentID] {
			continue
		}
		seen[f.SegmentID] = true
		f.EvaluationPlugin, f.EvaluationSpace = q.EvaluationPlugin, q.Space
		fc.unique = append(fc.unique, f)
	}
	return fc, nil
}

func (fc *fetchedCandidates) queryProjection(ctx context.Context, sv *server, routes []Route, q Request) (found []content.Candidate, err error) {
	start := time.Now()
	err = guard(ctx, "projection.search", func() (err error) {
		found, err = sv.s.Projection.Search(ctx, routes, sv.scope, q)
		return err
	})
	fc.phases.IndexQuery += time.Since(start)
	return found, err
}

func (fc *fetchedCandidates) search(ctx context.Context, sv *server, plan candidatePlan, c plugins.CandidateRequest) ([]content.Candidate, error) {
	pq := &plan.query
	if pq.Mode == "lexical" || len(plan.routes) == 0 {
		return fc.queryIndex(ctx, ctx, sv, &plan, nil)
	}
	if c.Vector != nil {
		pq.Vector = plugins.Float32s(c.Vector)
		return fc.queryIndex(ctx, ctx, sv, &plan, nil)
	}
	space, blobID, filter, text := c.Space, c.QueryBlobID, c.Filter, pq.Query
	encode := func(ctx context.Context) ([]float32, time.Duration, error) {
		if blobID != "" {
			// The session admits only the search's verified query Blob.
			return sv.encodeImage(ctx, space, blobID)
		}
		return sv.encode(ctx, space, text, queryTargets(filter))
	}
	if plan.pendingVector {
		// An encoder failure stops the projection waiting for its vector.
		// The keyword fallback inherits the original request's context.
		searchCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		defer fc.finishPending(time.Now())
		enc := startEncode(ctx, encode, cancel)
		defer enc.stop()
		pq.Pending = enc.vector
		return fc.queryIndex(ctx, searchCtx, sv, &plan, enc)
	}
	vector, elapsed, err := encode(ctx)
	fc.phases.QueryEncoding += elapsed
	if err != nil {
		return nil, err
	}
	pq.Vector = vector
	return fc.queryIndex(ctx, ctx, sv, &plan, nil)
}

// Query the served space and its independent lexical fallback in parallel.
// Encoder and primary index errors retain precedence over fallback errors.
func (fc *fetchedCandidates) queryIndex(ctx, searchCtx context.Context, sv *server, plan *candidatePlan, enc *pendingEncode) ([]content.Candidate, error) {
	pq := &plan.query
	var kw *keywordLeg
	if len(plan.fallback) > 0 {
		kw = sv.startKeywordFallback(ctx, *pq, plan.fallback)
		defer kw.stop()
	}
	var found []content.Candidate
	var primaryDone time.Time
	if len(plan.routes) > 0 {
		var err error
		found, err = fc.queryProjection(searchCtx, sv, plan.routes, *pq)
		if kw != nil {
			primaryDone = time.Now()
		}
		if enc != nil {
			// If the projection failed first, stop the encoder and join it.
			if err != nil {
				enc.stop()
			}
			<-enc.finished
			fc.phases.QueryEncoding += enc.elapsed
			if enc.failed {
				return nil, enc.err
			}
		}
		if err != nil {
			return nil, unavailable(err)
		}
		if pq.EvaluationPlugin == "" && pq.Mode != "lexical" {
			fc.vectorRoutes = plan.routes
		}
	}
	if kw == nil {
		return found, nil
	}
	more, elapsed, err := kw.wait(primaryDone)
	fc.phases.IndexQuery += elapsed
	if err != nil {
		return nil, err
	}
	fc.fallbackRoutes = plan.fallback
	return mergeFallback(found, more, pq.RankAcrossRoutes), nil
}

func mergeFallback(found, more []content.Candidate, rankAcrossRoutes bool) []content.Candidate {
	if !rankAcrossRoutes {
		found, more = NormalizeCandidateRanks(found), NormalizeCandidateRanks(more)
	}
	found = append(found, more...)
	slices.SortStableFunc(found, func(a, b content.Candidate) int {
		return cmp.Or(cmp.Compare(b.Score, a.Score), cmp.Compare(a.SegmentID, b.SegmentID))
	})
	return found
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
