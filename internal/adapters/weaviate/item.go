package weaviate

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"math"
	"slices"
	"sort"

	"golang.org/x/sync/errgroup"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/keywords"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
)

const (
	maxItemPassages       = 2400
	minDensePassageScan   = 64
	minHybridGroupingScan = 40
	maxDensePassageScan   = maxItemPassages
)

type itemPartition struct {
	routes    []retrieval.Route
	fields    []corpus.Field
	analyzers []keywords.Analyzer
}

// Routes can share a BM25 query only when they use the same fields, boosts
// and analyzers. Keep partition order deterministic across executions.
func (s *Store) itemPartitions(ctx context.Context, routes []retrieval.Route) ([]*itemPartition, error) {
	partitions := map[string]*itemPartition{}
	var keys []string
	for _, r := range routes {
		if r.Generation.Collection != routes[0].Generation.Collection {
			return nil, errors.New("invalid projection route")
		}
		if err := s.ensureItemSchema(ctx, r.Generation); err != nil {
			return nil, err
		}
		fields := content.ItemFields(r.Generation.Fields)
		if len(routes) == 1 {
			return []*itemPartition{{routes: routes, fields: fields, analyzers: fieldAnalyzers(fields)}}, nil
		}
		b, _ := json.Marshal(fields)
		key := string(b)
		if partitions[key] == nil {
			partitions[key] = &itemPartition{fields: fields, analyzers: fieldAnalyzers(fields)}
			keys = append(keys, key)
		}
		partitions[key].routes = append(partitions[key].routes, r)
	}
	sort.Strings(keys)
	ordered := make([]*itemPartition, len(keys))
	for i, key := range keys {
		ordered[i] = partitions[key]
	}
	return ordered, nil
}

// itemSearch consolidates sparse copies and max passage scores before fusion.
// Alpha is applied once to one sparse/dense score per item, irrespective of
// the number of passages, analyzers, or Corpus configuration partitions.
func (s *Store) itemSearch(ctx context.Context, routes []retrieval.Route, scope corpus.Scope, q retrieval.Request, displayRows map[displayRowID]itemRow) ([]content.Candidate, error) {
	collection := routes[0].Generation.Collection
	grouped := q.GroupBy == "record"
	limit := cmp.Or(q.K, retrieval.CandidateLimit)
	orderedPartitions, err := s.itemPartitions(ctx, routes)
	if err != nil {
		return nil, err
	}
	alpha, fusion := 0.5, retrieval.FusionRelativeScore
	if q.Hybrid != nil {
		alpha, fusion = q.Hybrid.Alpha, q.Hybrid.Fusion
	}
	var sparse, dense map[candidateID]content.Candidate
	var sparseDisplayRows map[displayRowID]itemRow
	legs, legCtx := errgroup.WithContext(ctx)
	denseDone := make(chan struct{})
	if q.Mode != "lexical" {
		goRecover(legCtx, legs, "item_dense", func() error {
			defer close(denseDone)
			var err error
			dense, err = s.itemDense(legCtx, collection, routes, scope, q, limit, grouped, displayRows)
			return err
		})
	}
	if q.Mode != "semantic" {
		goRecover(legCtx, legs, "item_sparse", func() error {
			sparse = make(map[candidateID]content.Candidate, limit)
			sparseDisplayRows = make(map[displayRowID]itemRow)
			var densePassages func() map[candidateID]content.Candidate
			if q.Mode != "lexical" && alpha > 0 && fusion != retrieval.FusionRanked {
				densePassages = func() map[candidateID]content.Candidate {
					select {
					case <-denseDone:
						return dense
					case <-legCtx.Done():
						return nil
					}
				}
			}
			for _, part := range orderedPartitions {
				if err := s.itemSparse(legCtx, collection, part, scope, q, limit, grouped, sparse, densePassages, sparseDisplayRows); err != nil {
					return err
				}
			}
			return nil
		})
	}
	if err := legs.Wait(); err != nil {
		return nil, err
	}
	maps.Copy(displayRows, sparseDisplayRows)
	if q.Mode == "lexical" {
		return ordered(sparse), nil
	}
	if q.Mode == "semantic" {
		return ordered(dense), nil
	}
	return fuseItems(sparse, dense, alpha, fusion, grouped), nil
}

type candidateID struct {
	generationID string
	id           string
}

func candidateKey(c content.Candidate, grouped bool) candidateID {
	if grouped {
		return candidateID{generationID: c.GenerationID, id: c.VersionID}
	}
	return candidateID{generationID: c.GenerationID, id: c.SegmentID}
}

func rowCandidateKey(r itemRow, grouped bool) candidateID {
	if grouped {
		return candidateID{generationID: r.GenerationID, id: r.VersionID}
	}
	return candidateID{generationID: r.GenerationID, id: r.SegmentID}
}

func keepBest(pool map[candidateID]content.Candidate, c content.Candidate, grouped bool) {
	key := candidateKey(c, grouped)
	prev, ok := pool[key]
	if !ok || c.Score > prev.Score || (c.Score == prev.Score && c.SegmentID < prev.SegmentID) {
		pool[key] = c
	}
}

func ordered(pool map[candidateID]content.Candidate) []content.Candidate {
	out := make([]content.Candidate, 0, len(pool))
	for _, c := range pool {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		if out[i].SegmentID != out[j].SegmentID {
			return out[i].SegmentID < out[j].SegmentID
		}
		if out[i].GenerationID != out[j].GenerationID {
			return out[i].GenerationID < out[j].GenerationID
		}
		return out[i].VersionID < out[j].VersionID
	})
	return out
}

func fuseItems(sparse, dense map[candidateID]content.Candidate, alpha float64, fusion string, grouped bool) []content.Candidate {
	out := make(map[candidateID]content.Candidate, max(len(sparse), len(dense)))
	for _, leg := range []struct {
		pool   map[candidateID]content.Candidate
		weight float64
		dense  bool
	}{{sparse, 1 - alpha, false}, {dense, alpha, true}} {
		rows := ordered(leg.pool)
		if len(rows) == 0 || leg.weight == 0 {
			continue
		}
		lo, hi := rows[len(rows)-1].Score, rows[0].Score
		for i, c := range rows {
			score := 1.0
			if fusion == retrieval.FusionRanked {
				score = 1 / float64(60+i+1)
			} else if hi != lo {
				score = (c.Score - lo) / (hi - lo)
			}
			key := candidateKey(c, grouped)
			prev, ok := out[key]
			if ok {
				if leg.dense {
					c.Score = prev.Score
				} else {
					c = prev
				}
			} else {
				c.Score = 0
			}
			c.Score += leg.weight * score
			out[key] = c
		}
	}
	return ordered(out)
}

func (s *Store) itemDense(ctx context.Context, collection string, routes []retrieval.Route, scope corpus.Scope, q retrieval.Request, limit int, grouped bool, displayRows map[displayRowID]itemRow) (map[candidateID]content.Candidate, error) {
	parts, matched, err := s.projectionWhere(ctx, routes, scope, q, "vector")
	if err != nil || !matched {
		return nil, err
	}
	branch, crop, err := s.vectorBranch(ctx, routes, q)
	if err != nil {
		return nil, err
	}
	branch, where := parts.forBranch(branch, crop, q.RegionLabels)
	dense := make(map[candidateID]content.Candidate, limit)
	maxDepth := limit
	startDepth := limit
	if grouped {
		maxDepth = min(maxItemPassages, max(limit, min(maxDensePassageScan, max(minDensePassageScan, limit*4))))
		startDepth = min(maxDepth, limit*2)
	}
	fetched := max(startDepth, min(maxDepth, minDensePassageScan))
	// The shared legacy collection can hold one Version in several generations.
	if grouped && s.grpc != nil && len(routes) == 1 {
		smallSemantic := q.Mode == "semantic" && limit < minDensePassageScan/2
		// Hybrid needs the original passage ladder. Relative score uses the
		// range of that window, and a lower-ranked dense group can still
		// contribute through a sparse match in ranked fusion. Keep the
		// wider initial read for short windows to preserve the ANN prefix.
		shortHybridGrouping := q.Mode == "hybrid" && startDepth >= minHybridGroupingScan && startDepth < fetched
		if smallSemantic || shortHybridGrouping || startDepth == fetched {
			depth := fetched
			if shortHybridGrouping {
				depth = startDepth
			}
			checkPassageTies := smallSemantic || (q.Mode == "hybrid" && depth >= minHybridGroupingScan)
			// searchCollection keeps only the top K of a semantic answer;
			// fusion and an unbounded K consume the whole grouped pool.
			wholePool := q.Mode != "semantic" || q.K <= 0
			byVersion, err := s.itemDenseGrouped(ctx, collection, branch, where, limit, depth, maxDepth, smallSemantic, checkPassageTies, wholePool, displayRows)
			if !errors.Is(err, errGroupByUnavailable) {
				return byVersion, err
			}
			if smallSemantic {
				startDepth = fetched
			}
		}
	}
	// The passages of a depth are the best first of a deeper request, so one
	// request of firstDepth answers the first depths of the doubling ladder
	// from its prefix: the same candidates as a request per depth, in one
	// round trip. A deeper request is made only when the ladder passes a
	// full answer.
	var rows []itemRow
	// Removing the full-corpus ACL bitmap can move the query from a flat
	// scan to HNSW. A wider limit raises dynamic ef. Group on segment ID
	// so Weaviate returns only the top hits from that wider search.
	const unfilteredPassageScan = 48
	visibilityFilters, _ := ctx.Value(routeVisibilityKey{}).(map[string]filter)
	unfiltered := !grouped && len(visibilityFilters) > 0 && s.grpc != nil && where.operator == 0 && fetched < unfilteredPassageScan
	if unfiltered && q.Mode == "hybrid" {
		// Widen HNSW's search while still feeding the original K-passage
		// prefix to fusion so its normalization window stays the same.
		fetched = unfilteredPassageScan
	}
	if unfiltered && q.Mode == "semantic" {
		fetched = unfilteredPassageScan
		bySegment := branch
		bySegment.groupBy = "segmentId"
		bySegment.groupCount = min(fetched, limit+2)
		rows, err = s.searchRankedPassages(ctx, collection, bySegment, where, fetched)
		cappedTie := err == nil && bySegment.groupCount < fetched &&
			len(rows) == bySegment.groupCount && groupCapCouldHideTie(rows, limit)
		if errors.Is(err, errGroupByUnavailable) || cappedTie {
			rows, err = s.searchRankedPassages(ctx, collection, branch, where, fetched)
		}
		startDepth = fetched
	} else {
		rows, err = s.searchRankedPassages(ctx, collection, branch, where, fetched)
	}
	if err != nil {
		return nil, err
	}
	next := 0
	for depth := startDepth; ; depth = min(maxDepth, depth*2) {
		if depth > fetched && len(rows) == fetched {
			if rows, err = s.searchRankedPassages(ctx, collection, branch, where, depth); err != nil {
				return nil, err
			}
			fetched = depth
		}
		end := min(depth, len(rows))
		for _, r := range rows[next:end] {
			if r.SegmentID != "" {
				keepBest(dense, r.candidate(true), grouped)
				r.rememberDisplay(displayRows)
			}
		}
		next = end
		if !grouped || len(dense) >= limit || len(rows) < depth || depth >= maxDepth {
			return dense, nil
		}
	}
}

// Weaviate applies the passage depth before grouping. Relative score fusion
// keeps every group in the returned passage window to retain its score range.
func (s *Store) itemDenseGrouped(ctx context.Context, collection string, branch searchBranch, where filter, limit, depth, maxDepth int, capped, checkPassageTies, wholePool bool, displayRows map[displayRowID]itemRow) (map[candidateID]content.Candidate, error) {
	branch.groupBy = "versionId"
	if checkPassageTies {
		// A runner-up lets us detect ties hidden by one passage per group.
		branch.groupSize = 2
	}
	initialDepth := depth
	// A short group reply can represent a full page of passages; continue
	// the ladder until enough versions are found or the budget is exhausted.
	for ; ; depth = min(maxDepth, depth*2) {
		branch.groupCount = depth
		if capped {
			branch.groupCount = limit + 2
		}
		rows, err := s.searchRankedPassages(ctx, collection, branch, where, depth)
		if err != nil {
			return nil, err
		}
		if capped && len(rows) == branch.groupCount && groupCapCouldHideTie(rows, limit) {
			return nil, errGroupByUnavailable
		}
		// A serving tenant uses one shard. Its first full hybrid window
		// shares the raw ANN depth, so a worse leader proves the entire
		// interior tie is visible. Fusion consumes the whole pool, so
		// keep the fallback at the lowest score. Short and expanded
		// windows can use different raw depths. Across shards, groups
		// and raw passages are merged under different limits.
		boundaryOnly := !capped && checkPassageTies && tenantFrom(ctx) != "" &&
			depth == initialDepth && depth >= minDensePassageScan && len(rows) >= limit
		if boundaryOnly && worstGroupScoreCount(rows) > 1 {
			return nil, errGroupByUnavailable
		}
		dense := make(map[candidateID]content.Candidate, len(rows))
		for _, row := range rows {
			candidate := row.candidate(true)
			key := candidateKey(candidate, true)
			if _, duplicate := dense[key]; duplicate {
				return nil, errGroupByUnavailable
			}
			dense[key] = candidate
		}
		if !capped && !boundaryOnly && groupTieCouldCrossCutoff(rows, limit, wholePool) {
			// Preserve the original tie handling for the fusion pool.
			return nil, errGroupByUnavailable
		}
		for _, row := range rows {
			row.rememberDisplay(displayRows)
		}
		if len(dense) >= limit || len(dense) == 0 || depth >= maxDepth {
			return dense, nil
		}
	}
}

// Weaviate keeps the groups with the best minimum distances. An omitted
// group can at best tie the worst retained score. When K ranks strictly
// better than that score, Go can order any ties among the returned groups.
func groupCapCouldHideTie(rows []itemRow, limit int) bool {
	return len(rows)-worstGroupScoreCount(rows) < limit
}

// groupTieCouldCrossCutoff reports a tie between returned group leaders that
// the raw passage window could resolve differently from the grouped reply.
// Go orders the returned groups deterministically (ordered), so a tie only
// matters where a group could fall on either side of a cutoff:
//   - at the worst retained score, where the passage depth or group cap
//     decides which tied groups are kept. That matters when the caller uses
//     the whole pool (fusion, or no K cut), or when the tie reaches into
//     the top limit;
//   - across the top-limit boundary (ranks limit and limit+1), where a merge
//     across shards can place the raw window's cutoff, and where the final
//     K cut orders equal scores by segment ID across partitions.
//
// Any other tie scores strictly better than the worst retained leader, so
// every raw read of the same depth holds both tied groups and the same
// leaders, and the tie order comes from Go. Coarse quantized (RQ-8)
// distances make such interior ties common in deep windows, where each one
// used to rerun the whole read ungrouped at the same depth.
func groupTieCouldCrossCutoff(rows []itemRow, limit int, wholePool bool) bool {
	if len(rows) < 2 {
		return false
	}
	if worst := worstGroupScoreCount(rows); worst > 1 && (wholePool || len(rows)-worst < limit) {
		return true
	}
	if limit <= 0 || len(rows) <= limit {
		return false
	}
	scores := make([]float64, len(rows))
	for i, row := range rows {
		// Matches row.candidate(true), which ranks the groups.
		scores[i] = row.candidate(true).Score
	}
	slices.SortFunc(scores, func(a, b float64) int { return cmp.Compare(b, a) })
	return scores[limit-1] == scores[limit]
}

func worstGroupScoreCount(rows []itemRow) int {
	worst := math.Inf(1)
	ties := 0
	for _, row := range rows {
		// Native grouping requires a distance for every returned leader.
		score := 1 - row.distanceVal
		if score < worst {
			worst, ties = score, 0
		}
		if score == worst {
			ties++
		}
	}
	return ties
}
