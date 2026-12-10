package weaviate

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"slices"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/semaphore"
)

// maxTenantSearches bounds the tenant queries one search has in flight. It
// matches the route cap of Search, so a multi-corpus search waits for its
// slowest tenant instead of for rounds of them. Callers may cap routes lower.
const maxTenantSearches = 64

// logRecoveredPanic records the panic type and stack without logging raw panic
// values, which could contain tenant text, queries, or credentials.
func logRecoveredPanic(ctx context.Context, path string, recovered any) {
	slog.ErrorContext(ctx, "recovered weaviate panic",
		"component", "weaviate",
		"path", path,
		"panic_type", fmt.Sprintf("%T", recovered),
		"stack", string(debug.Stack()),
	)
}

// goRecover launches fn on group and converts any panic into
// retrieval.ErrUnavailable so sibling legs are cancelled via the group's
// context instead of crashing the process.
func goRecover(ctx context.Context, group *errgroup.Group, path string, fn func() error) {
	group.Go(func() (err error) {
		defer func() {
			if r := recover(); r != nil {
				logRecoveredPanic(ctx, path, r)
				err = retrieval.ErrUnavailable
			}
		}()
		return fn()
	})
}

func (s *Store) UsesRouteRankFusion(routes []retrieval.Route) bool {
	return len(routes) > 1 && slices.ContainsFunc(routes, func(r retrieval.Route) bool {
		return r.Generation.Collection == InitialCollection || r.Generation.Collection != routes[0].Generation.Collection
	})
}

// AcceptsPendingVector reports that Search reads a Request's vector through
// QueryVector, only where it queries a vector index: the keyword leg and the
// visibility reads start without it.
func (s *Store) AcceptsPendingVector() bool { return true }

func (s *Store) VisibilityResolver() visibility.Resolver { return s.Visibility }

func (s *Store) Search(ctx context.Context, routes []retrieval.Route, scope corpus.Scope, q retrieval.Request) ([]content.Candidate, error) {
	if len(routes) == 0 || len(routes) > maxTenantSearches {
		return nil, errors.New("invalid projection route count")
	}
	principals, enforced := visibility.Principals(ctx)
	if !enforced {
		return s.searchUnrestricted(ctx, routes, scope, q)
	}
	if s.Visibility == nil {
		return nil, retrieval.ErrUnavailable
	}
	// Decide the score scale on every route, before visibility narrows them,
	// so one or several admitted routes answer on the same scale.
	if !comparableSemanticScores(routes, q) {
		q.RankAcrossRoutes = q.RankAcrossRoutes || s.UsesRouteRankFusion(routes)
	}
	// Item searches with a dense leg can omit visibility filters per route.
	// The revision check covers the whole candidate set.
	fencedItemSearch := s.grpc != nil && q.Mode != "lexical" && q.Field != retrieval.FieldLexical
	for attempt := range 2 {
		allowed, filters, revisions, err := s.resolveVisibility(ctx, routes, scope, principals, fencedItemSearch)
		if err != nil {
			return nil, err
		}
		var omitted map[string]uint8
		if attempt == 0 && len(allowed) > 0 && len(q.Modalities) > 0 && q.EvaluationPlugin == "" {
			omitted = s.resolveModalityOmission(ctx, allowed, scope.Organization, q.Modalities)
		}
		rows := []content.Candidate{}
		if len(allowed) > 0 {
			searchCtx := context.WithValue(ctx, routeVisibilityKey{}, filters)
			if len(omitted) > 0 {
				searchCtx = withOmittedModalities(searchCtx, omitted)
			} else if attempt > 0 {
				searchCtx = retrieval.WithForceModalityFilter(searchCtx)
			}
			rows, err = s.searchRouted(searchCtx, allowed, scope, q)
			if err != nil {
				return nil, err
			}
		}
		if retrieval.DeferRoundVisibility(ctx, s, scope.Organization, revisions) {
			if len(omitted) > 0 {
				if !retrieval.DeferRoundModality(ctx, s, scope.Organization, omitted) {
					modCurrent, modErr := s.checkModalityCurrent(ctx, scope.Organization, omitted)
					if modErr != nil || !modCurrent {
						continue
					}
				}
			}
			return rows, nil
		}
		visCurrent, visErr, modCurrent, modErr := s.fenceVisibilityAndModality(ctx, scope.Organization, revisions, omitted)
		if visErr != nil {
			return nil, visErr
		}
		if visCurrent && modErr == nil && modCurrent {
			return rows, nil
		}
		// A concurrent change can admit or remove namespaces, or introduce a
		// new modality, while the index ranks. Discard the entire candidate set
		// and resolve again (attempt 1 always retains the explicit modality filter).
	}
	return nil, retrieval.ErrUnavailable
}

func (s *Store) searchRouted(ctx context.Context, routes []retrieval.Route, scope corpus.Scope, q retrieval.Request) ([]content.Candidate, error) {
	if len(routes) == 1 {
		rows, err := s.searchRoute(ctx, routes[0], scope, q)
		if err == nil && q.RankAcrossRoutes {
			rows = retrieval.NormalizeCandidateRanks(rows)
		}
		return rows, err
	}
	var offsets [maxTenantSearches]float64
	centerer := s.activeModalityCenterer(routes, q)
	centered := centerer != nil && centerer.offsets(ctx, s, routes, scope, q, offsets[:len(routes)])
	// Keep shared ranking while centroids warm.
	if !q.RankAcrossRoutes && !s.UsesRouteRankFusion(routes) && !centered {
		return s.searchCollection(ctx, routes, scope, q)
	}
	if slices.ContainsFunc(routes, func(r retrieval.Route) bool { return generationShardCount(r.Generation) > 1 }) {
		// Sub-tenant queries of every route share one budget, so a search
		// keeps at most maxTenantSearches of them in flight.
		ctx = context.WithValue(ctx, shardSlotsKey{}, semaphore.NewWeighted(maxTenantSearches))
	}
	group, work := errgroup.WithContext(ctx)
	group.SetLimit(maxTenantSearches)
	results := make([][]content.Candidate, len(routes))
	for i, route := range routes {
		if work.Err() != nil {
			break
		}
		goRecover(work, group, "search_route", func() error {
			if err := work.Err(); err != nil {
				return err
			}
			rows, err := s.searchRoute(work, route, scope, q)
			results[i] = rows
			return err
		})
	}
	err := group.Wait()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, err
	}
	limit := cmp.Or(q.K, retrieval.CandidateLimit)
	if comparableSemanticScores(routes, q) {
		if centered {
			applyCentroidOffsets(results, offsets[:len(routes)])
		}
		return mergeRouteScores(results, limit), nil
	}
	// Tenant-local BM25 and hybrid scores only rank their own candidate
	// lists, and vectors of different spaces are not comparable: merge them
	// by rank.
	return fuseRouteRanks(results, limit), nil
}

// comparableSemanticScores reports whether every route ranks a semantic query
// in one vector space with one index distance and the caller did not ask for
// ranks. A semantic score is 1 minus the query's distance to the object's
// vector, so in one space it does not depend on the tenant or the index that
// found the object, as searchCollection already relies on across named
// vectors.
func comparableSemanticScores(routes []retrieval.Route, q retrieval.Request) bool {
	if q.Mode != "semantic" || q.RankAcrossRoutes || len(routes) == 0 {
		return false
	}
	space, metric := routeSpace(routes[0], q.Space)
	for _, r := range routes[1:] {
		if other, otherMetric := routeSpace(r, q.Space); other != space || otherMetric != metric {
			return false
		}
	}
	return true
}

// routeSpace is the space a route's vector query ranks in and the distance
// its index uses for it: a generation recorded before named spaces records no
// metric, and its index measures cosine.
func routeSpace(r retrieval.Route, requested string) (string, string) {
	space := cmp.Or(requested, r.Generation.SpaceID)
	for _, sp := range r.Generation.Spaces {
		if sp.ID == space {
			return space, distance(sp.Metric)
		}
	}
	return space, distance("")
}

// mergeRouteScores merges tenant lists whose scores share one scale: each
// segment keeps its best object and the merged list is ordered by score.
func mergeRouteScores(results [][]content.Candidate, limit int) []content.Candidate {
	total := 0
	for _, rows := range results {
		total += len(rows)
	}
	pool := make(map[candidateID]content.Candidate, total)
	for _, rows := range results {
		for _, row := range rows {
			keepBest(pool, row, false)
		}
	}
	out := ordered(pool)
	if limit > 0 && len(out) > limit {
		return out[:limit]
	}
	return out
}

func (s *Store) searchRoute(ctx context.Context, route retrieval.Route, scope corpus.Scope, q retrieval.Request) ([]content.Candidate, error) {
	if n := generationShardCount(route.Generation); n > 1 {
		return s.searchShards(ctx, route, scope, q, n)
	}
	ctx, err := tenantContext(ctx, route.Generation.Collection, scope.Organization, route.CorpusID, route.Generation.ID)
	if err != nil {
		return nil, err
	}
	return s.searchCollection(ctx, []retrieval.Route{route}, scope, q)
}

type shardSlotsKey struct{}

// acquireShardSlot takes a slot of the search's shared sub-tenant budget, if
// it has one, and returns its release.
func acquireShardSlot(ctx context.Context) (func(), error) {
	slots, _ := ctx.Value(shardSlotsKey{}).(*semaphore.Weighted)
	if slots == nil {
		return func() {}, nil
	}
	if err := slots.Acquire(ctx, 1); err != nil {
		return nil, err
	}
	return func() { slots.Release(1) }, nil
}

// shardRanking is one sub-tenant's ranked candidates and the rows that can
// carry their display payloads.
type shardRanking struct {
	rows        []content.Candidate
	displayRows map[displayRowID]itemRow
}

// searchShards ranks every sub-tenant of a sharded generation in parallel and
// merges them as one tenant would rank them. Each sub-tenant returns its own
// full top K, so the merged top K is exact; ties keep sub-tenant order.
// Filters, visibility and grouping apply inside each sub-tenant unchanged: a
// Version never spans two. Display is loaded only for the merged window.
// Semantic scores are comparable across sub-tenants as they are; BM25 and
// hybrid scores use each sub-tenant's statistics, which uniform placement
// keeps close at the sizes sharding is for.
func (s *Store) searchShards(ctx context.Context, route retrieval.Route, scope corpus.Scope, q retrieval.Request, shardCount int) ([]content.Candidate, error) {
	g := route.Generation
	shards := make([]shardRanking, shardCount)
	group, work := errgroup.WithContext(ctx)
	group.SetLimit(maxTenantSearches)
	for i := range shards {
		if work.Err() != nil {
			break
		}
		goRecover(work, group, "search_shard", func() error {
			release, err := acquireShardSlot(work)
			if err != nil {
				return err
			}
			defer release()
			if err := work.Err(); err != nil {
				return err
			}
			sctx, err := shardContext(work, g.Collection, scope.Organization, route.CorpusID, g.ID, shardCount, i)
			if err != nil {
				return err
			}
			rows, displayRows, err := s.rankCollection(sctx, []retrieval.Route{route}, scope, q)
			shards[i] = shardRanking{rows: rows, displayRows: displayRows}
			return err
		})
	}
	err := group.Wait()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, err
	}
	merged, owners := mergeShardRankings(shards, cmp.Or(q.K, retrieval.CandidateLimit))
	if len(merged) == 0 || !g.ItemKeywordsProjected {
		return merged, nil
	}
	return merged, s.attachShardDisplay(ctx, route, scope, q, shardCount, shards, merged, owners)
}

// mergeShardRankings stably orders the sub-tenant lists, concatenated in
// shard order, by the order one tenant ranks with, and keeps the top k.
// owners[i] is the sub-tenant of merged[i].
func mergeShardRankings(shards []shardRanking, k int) ([]content.Candidate, []int) {
	type owned struct {
		c     content.Candidate
		shard int
	}
	total := 0
	for _, sh := range shards {
		total += len(sh.rows)
	}
	all := make([]owned, 0, total)
	for i, sh := range shards {
		for _, c := range sh.rows {
			all = append(all, owned{c: c, shard: i})
		}
	}
	slices.SortStableFunc(all, func(a, b owned) int { return compareRanked(a.c, b.c) })
	if k > 0 && len(all) > k {
		all = all[:k]
	}
	merged := make([]content.Candidate, len(all))
	owners := make([]int, len(all))
	for i, o := range all {
		merged[i], owners[i] = o.c, o.shard
	}
	return merged, owners
}

// attachShardDisplay loads display payloads for the merged window, each
// candidate from the sub-tenant that ranked it, in parallel. Like the
// single-tenant path it is best effort: only a recovered panic fails it.
func (s *Store) attachShardDisplay(ctx context.Context, route retrieval.Route, scope corpus.Scope, q retrieval.Request, shardCount int, shards []shardRanking, merged []content.Candidate, owners []int) error {
	g := route.Generation
	positions := make([][]int, shardCount)
	for i, shard := range owners {
		positions[shard] = append(positions[shard], i)
	}
	var group errgroup.Group
	group.SetLimit(maxTenantSearches)
	for shard, at := range positions {
		if len(at) == 0 {
			continue
		}
		sctx, err := shardContext(ctx, g.Collection, scope.Organization, route.CorpusID, g.ID, shardCount, shard)
		if err != nil {
			return err
		}
		goRecover(ctx, &group, "search_shard_display", func() error {
			window := make([]content.Candidate, len(at))
			for j, i := range at {
				window[j] = merged[i]
			}
			s.attachCollectionDisplay(sctx, []retrieval.Route{route}, scope, q, window, shards[shard].displayRows)
			// Each goroutine writes only its own positions.
			for j, i := range at {
				merged[i] = window[j]
			}
			return nil
		})
	}
	return group.Wait()
}

func fuseRouteRanks(results [][]content.Candidate, limit int) []content.Candidate {
	total := 0
	for _, rows := range results {
		total += len(rows)
	}
	fused := make(map[candidateID]content.Candidate, total)
	for _, rows := range results {
		for _, row := range retrieval.NormalizeCandidateRanks(rows) {
			key := candidateKey(row, false)
			row.Score += fused[key].Score
			fused[key] = row
		}
	}
	out := ordered(fused)
	if limit > 0 && len(out) > limit {
		return out[:limit]
	}
	return out
}
