package weaviate

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"golang.org/x/sync/errgroup"
)

// errShardedNativeHybrid rejects Weaviate's own hybrid query on a sharded
// generation: it normalizes each leg within one tenant, so per-sub-tenant
// answers are on different scales. Callers fuse the legs themselves.
var errShardedNativeHybrid = errors.New("native hybrid query on a sharded generation")

// shardFanoutSpans reports whether ctx fans a read over more than one
// sub-tenant for where. Inline passage text and display copies are only
// worth requesting when the read stays on one shard; a fan-out merge would
// discard all but its top window.
func shardFanoutSpans(ctx context.Context, where filter) bool {
	fan := shardFanoutFrom(ctx)
	return fan != nil && len(fan.shards(where)) > 1
}

// searchShardRows is searchRowFields for a sharded generation: the read goes
// to every sub-tenant that can match it, each answering its own top limit,
// and the rows merge in the read's order and keep the top limit. A ranked or
// ordered read thus returns exactly the rows one tenant holding every object
// would return. Equal scores order by segment id, then Version id; one
// tenant orders them by its internal ids instead, so only a tie straddling a
// window's last place can select differently.
//
// Weaviate-side grouping keeps groups by a raw window each sub-tenant
// computes alone, so it reports errGroupByUnavailable and callers read the
// raw passage window instead, which merges exactly.
func (s *Store) searchShardRows(ctx context.Context, fan *shardFanout, collection string, branch searchBranch, where filter, order searchOrder, limit int, item, text bool, extra, display []string) ([]itemRow, error) {
	switch {
	case branch.groupBy != "":
		return nil, errGroupByUnavailable
	case branch.mode == "hybrid":
		return nil, errShardedNativeHybrid
	case order.field != "" && order.field != "segmentId":
		return nil, fmt.Errorf("sharded read ordered by %q", order.field)
	}
	shards := fan.shards(where)
	results := make([][]itemRow, len(shards))
	read := func(ctx context.Context, i int) error {
		release, err := acquireShardSlot(ctx)
		if err != nil {
			return err
		}
		defer release()
		rows, err := s.searchRowFields(fan.context(ctx, shards[i]), collection, branch, where, order, limit, item, text, extra, display)
		results[i] = rows
		return err
	}
	switch len(shards) {
	case 0:
		return []itemRow{}, nil
	case 1:
		// A read pinned to Versions of one sub-tenant needs no goroutine.
		if err := read(ctx, 0); err != nil {
			return nil, err
		}
		return results[0], nil
	}
	group, gctx := errgroup.WithContext(ctx)
	group.SetLimit(maxTenantSearches)
	for i := range shards {
		if gctx.Err() != nil {
			break
		}
		goRecover(gctx, group, "search_shard_rows", func() error { return read(gctx, i) })
	}
	err := group.Wait()
	if ctxErr := ctx.Err(); ctxErr != nil {
		// Sub-reads cut off by the caller report transport errors.
		return nil, ctxErr
	}
	if err != nil {
		return nil, err
	}
	return mergeShardRows(results, branch, order, limit), nil
}

// mergeShardRows concatenates sub-tenant answers in shard order, orders them
// as the read asked and keeps the first limit. A read with neither ranking
// nor order keeps the concatenation order, as Weaviate does not order it.
func mergeShardRows(results [][]itemRow, branch searchBranch, order searchOrder, limit int) []itemRow {
	total := 0
	for _, rows := range results {
		total += len(rows)
	}
	rows := make([]itemRow, 0, total)
	for _, part := range results {
		rows = append(rows, part...)
	}
	switch {
	case branch.mode == "semantic" || branch.mode == "lexical":
		dense := branch.mode == "semantic"
		slices.SortStableFunc(rows, func(a, b itemRow) int {
			sa, sb := a.candidate(dense).Score, b.candidate(dense).Score
			switch {
			case sa > sb:
				return -1
			case sa < sb:
				return 1
			}
			if c := strings.Compare(a.SegmentID, b.SegmentID); c != 0 {
				return c
			}
			// Item anchors carry no segment id.
			return strings.Compare(a.VersionID, b.VersionID)
		})
	case order.field == "segmentId":
		slices.SortStableFunc(rows, func(a, b itemRow) int {
			if order.desc {
				return strings.Compare(b.SegmentID, a.SegmentID)
			}
			return strings.Compare(a.SegmentID, b.SegmentID)
		})
	}
	if limit > 0 && len(rows) > limit {
		rows = rows[:limit]
	}
	return rows
}

// searchFusedHybrid answers a hybrid query on a sharded generation. Weaviate
// fuses within one tenant, so each sub-tenant would rescale its own best
// match to the top. Instead the keyword and vector legs are read as merged
// top-limit windows over all sub-tenants and fused once with the request's
// alpha and fusion, as item search fuses its legs. A crop-tier read fuses the
// same way, its vector leg ranking both graphs.
func (s *Store) searchFusedHybrid(ctx context.Context, collection string, branch searchBranch, where filter, limit int) ([]itemRow, error) {
	lexical := branch
	lexical.mode, lexical.vector, lexical.target, lexical.crop = "lexical", nil, "", nil
	semantic := branch
	semantic.mode, semantic.query, semantic.properties, semantic.match = "semantic", "", nil, nil
	var sparseRows, denseRows []itemRow
	legs, legCtx := errgroup.WithContext(ctx)
	goRecover(legCtx, legs, "hybrid_sparse", func() (err error) {
		sparseRows, err = s.searchRows(legCtx, collection, lexical, where, searchOrder{}, limit, false, false)
		return err
	})
	goRecover(legCtx, legs, "hybrid_dense", func() (err error) {
		denseRows, err = s.searchRows(legCtx, collection, semantic, where, searchOrder{}, limit, false, false)
		return err
	})
	if err := legs.Wait(); err != nil {
		return nil, err
	}
	leg := func(rows []itemRow, dense bool) map[candidateID]content.Candidate {
		pool := make(map[candidateID]content.Candidate, len(rows))
		for _, r := range rows {
			keepBest(pool, r.candidate(dense), false)
		}
		return pool
	}
	fusion := retrieval.FusionRelativeScore
	if branch.ranked {
		fusion = retrieval.FusionRanked
	}
	fused := fuseItems(leg(sparseRows, false), leg(denseRows, true), branch.alpha, fusion, false)
	fused = fused[:min(len(fused), limit)]
	out := make([]itemRow, len(fused))
	for i, c := range fused {
		out[i] = itemRow{SegmentID: c.SegmentID, GenerationID: c.GenerationID, VersionID: c.VersionID, scoreVal: c.Score, hasScore: true}
	}
	return out, nil
}
