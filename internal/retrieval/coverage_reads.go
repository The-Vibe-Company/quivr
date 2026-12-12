package retrieval

import (
	"context"
	"fmt"
	"slices"

	"github.com/The-Vibe-Company/quivr/internal/content"
)

// A rebuild can change the generation ID while preserving all vector
// spaces. Use that description once, without caching it. A promotion can
// reverse the served and evaluation roles, so the caller must route again.
func (r Route) checkCoverage(observed content.Generation) error {
	if observed.SpaceID != "" && observed.SpaceID != r.Generation.SpaceID {
		return ErrRouteChanged
	}
	// Legacy descriptions identify just the primary space. For named
	// spaces, compare the roles the ranker will see, including other
	// owners' served spaces even when the primary space did not change.
	if len(observed.Spaces) == 0 {
		return nil
	}
	same := slices.EqualFunc(observed.Spaces, r.Generation.Spaces, func(a, b content.GenerationSpace) bool {
		return a.ID == b.ID && a.Role == b.Role && a.OwnerPluginID == b.OwnerPluginID
	})
	if !same || observed.SpacesProjected != r.Generation.SpacesProjected {
		return ErrRouteChanged
	}
	return nil
}

// Single reads and batch rows pass through the same generation check,
// including when delegated visibility prevents caching.
func readRouteCoverage(ctx context.Context, registry SpaceRegistry, org string, r Route) (g content.Generation, found routeCoverage, err error) {
	err = guard(ctx, "registry.vector_spaces", func() error {
		var e error
		g, found.spaces, found.total, e = registry.VectorSpaces(ctx, org, r.CorpusID)
		return e
	})
	if err == nil {
		err = r.checkCoverage(g)
	}
	return
}

func supportsVectorSpaceBatch(registry SpaceRegistry) bool {
	if snap, ok := registry.(*SpaceSnapshots); ok {
		_, ok = snap.registry.(VectorSpaceBatchDescriber)
		return ok
	}
	_, ok := registry.(VectorSpaceBatchDescriber)
	return ok
}

type coverageBatch struct {
	generations map[string]content.Generation
	spaces      map[string][]content.SpaceCoverage
	totals      map[string]int64
}

func readCoverageBatch(ctx context.Context, registry SpaceRegistry, org string, ids []string) (batch coverageBatch, err error) {
	err = guard(ctx, "registry.vector_spaces", func() error {
		var e error
		if snap, ok := registry.(*SpaceSnapshots); ok {
			batch.generations, batch.spaces, batch.totals, e = snap.vectorSpacesBatch(ctx, org, ids)
		} else {
			batch.generations, batch.spaces, e = registry.(VectorSpaceBatchDescriber).DescribeVectorSpacesBatch(ctx, org, ids)
		}
		return e
	})
	return
}

func (b coverageBatch) lookup(r Route) (content.Generation, routeCoverage, error) {
	g, hasGeneration := b.generations[r.CorpusID]
	spaces, hasSpaces := b.spaces[r.CorpusID]
	if !hasGeneration || !hasSpaces {
		return content.Generation{}, routeCoverage{}, fmt.Errorf("vector space batch missing corpus %q", r.CorpusID)
	}
	return g, routeCoverage{spaces: spaces, total: b.totals[r.CorpusID]}, r.checkCoverage(g)
}

func readUncachedCoverage(ctx context.Context, registry SpaceRegistry, org string, routes []Route, indexes []int, covered []routeCoverage) error {
	ids := make([]string, 0, len(indexes))
	seen := make(map[string]struct{}, len(indexes))
	for _, index := range indexes {
		id := routes[index].CorpusID
		if _, ok := seen[id]; !ok {
			seen[id] = struct{}{}
			ids = append(ids, id)
		}
	}
	if len(ids) == 1 {
		first := indexes[0]
		g, found, err := readRouteCoverage(ctx, registry, org, routes[first])
		if err != nil {
			return err
		}
		covered[first] = found
		for _, index := range indexes[1:] {
			if err := routes[index].checkCoverage(g); err != nil {
				return err
			}
			covered[index] = found
		}
		return nil
	}
	batch, err := readCoverageBatch(ctx, registry, org, ids)
	if err != nil {
		return err
	}
	for _, index := range indexes {
		_, covered[index], err = batch.lookup(routes[index])
		if err != nil {
			return err
		}
	}
	return nil
}
