package retrieval

import (
	"context"
	"slices"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
)

// spacePlan retains per-Corpus routing alongside the plugin's aggregate space
// descriptions. Unknown coverage does not disable a route. An absent served
// projection or current coverage with no vectors uses keywords instead. A
// background snapshot may predate ingestion and cannot disable a current route.
type spacePlan struct {
	spaces       []plugins.SearchSpace
	bySpace      map[string]routeIndexes
	carried      map[string]routeIndexes
	fallback     []Route
	empty        bool
	emptyCorpora map[string]bool
}

// A generation can carry several spaces. Store its position in the
// authorized routes once per space, without copying the whole generation.
// Contiguous selections borrow the immutable routes of this search.
type routeIndexes []int

func (indexes routeIndexes) selectFrom(routes []Route) []Route {
	if len(indexes) == 0 {
		return nil
	}
	first := indexes[0]
	for i, index := range indexes {
		if index != first+i {
			selected := make([]Route, len(indexes))
			for j, at := range indexes {
				selected[j] = routes[at]
			}
			return selected
		}
	}
	end := first + len(indexes)
	return routes[first:end:end]
}

// A ranker may select an offered evaluation space of a serving owner.
// A globally served space uses only each corpus's served routes.
func (sv *server) routesForSpace(space string, withFallback bool) ([]Route, []Route) {
	indexes := sv.plan.bySpace[space]
	if slices.ContainsFunc(sv.spaces, func(sp plugins.SearchSpace) bool {
		return sp.ID == space && sp.Role == content.SpaceEvaluation
	}) {
		indexes = sv.plan.carried[space]
	}
	var fallback []Route
	if withFallback {
		for i, route := range sv.routes {
			if !sv.plan.emptyCorpora[route.CorpusID] && !slices.Contains(indexes, i) {
				fallback = append(fallback, route)
			}
		}
	}
	return indexes.selectFrom(sv.routes), fallback
}

type routeCoverage struct {
	spaces []content.SpaceCoverage
	total  int64
}

func (s Service) resolveCoverage(ctx context.Context, org string, routes []Route) ([]routeCoverage, error) {
	ctx = s.coverageContext(ctx, org, routes)
	if covered, batched, err := s.Coverage.spacesBatch(ctx, s.Registry, org, routes); batched {
		return covered, err
	}
	covered := make([]routeCoverage, len(routes))
	errs := readEach(ctx, len(routes), "registry.vector_spaces", func(ctx context.Context, i int) (err error) {
		covered[i].spaces, covered[i].total, err = s.Coverage.spaces(ctx, s.Registry, org, routes[i])
		return err
	})
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	return covered, nil
}

// A space's role for this request can differ from the registry's role.
// Keep it alongside a reference to the shared, immutable coverage snapshot.
type offeredSpace struct {
	*content.SpaceCoverage
	role string
}

func searchSpaces(routes []Route, covered []routeCoverage, hybrid bool) spacePlan {
	plan := spacePlan{spaces: []plugins.SearchSpace{}, empty: len(covered) > 0}
	// Only hybrid candidate requests need separate routes per vector space.
	if hybrid {
		plan.bySpace = map[string]routeIndexes{}
		plan.carried = map[string]routeIndexes{}
	}
	byID := map[string]offeredSpace{}
	for i, coverage := range covered {
		clear(byID)
		plan.collect(i, routes[i], coverage.spaces, byID)
		if i > 0 && !hybrid {
			// Explicit semantic and evaluation searches require a common space.
			plan.spaces = slices.DeleteFunc(plan.spaces, func(sp plugins.SearchSpace) bool {
				_, ok := byID[sp.ID]
				return !ok
			})
		}
		// Merge existing offers before adding new ones, so each corpus
		// contributes to a space's coverage exactly once.
		for j := range plan.spaces {
			if current, ok := byID[plan.spaces[j].ID]; ok {
				current.merge(&plan.spaces[j], coverage.total)
			}
		}
		if i == 0 || hybrid {
			for j := range coverage.spaces {
				current, ok := byID[coverage.spaces[j].ID]
				if ok && !slices.ContainsFunc(plan.spaces, func(sp plugins.SearchSpace) bool { return sp.ID == current.ID }) {
					plan.spaces = append(plan.spaces, current.describe(coverage.total))
				}
			}
		}
	}
	return plan
}

func (plan *spacePlan) collect(index int, route Route, spaces []content.SpaceCoverage, byID map[string]offeredSpace) {
	empty := len(spaces) > 0 && spaces[0].CorpusEmpty
	plan.empty = plan.empty && empty
	if empty && plan.bySpace != nil {
		if plan.emptyCorpora == nil {
			plan.emptyCorpora = make(map[string]bool)
		}
		plan.emptyCorpora[route.CorpusID] = true
	}
	served := false
	for i := range spaces {
		c := &spaces[i]
		if !route.Generation.Carries(c.ID) {
			continue
		}
		role := c.GenerationRole
		noProjection := c.ServingSegments != nil && *c.ServingSegments == 0
		noVectors := !c.CoverageUnknown && c.CoverageAgeMS == nil && c.TotalSegments != nil && c.Segments == 0
		if noProjection || noVectors {
			role = content.SpaceEvaluation
		} else if plan.bySpace != nil {
			plan.carried[c.ID] = append(plan.carried[c.ID], index)
			if role == content.SpaceServed {
				plan.bySpace[c.ID] = append(plan.bySpace[c.ID], index)
			}
		}
		served = served || role == content.SpaceServed
		byID[c.ID] = offeredSpace{SpaceCoverage: c, role: role}
	}
	if !served && !empty {
		plan.fallback = append(plan.fallback, route)
	}
}

func (c offeredSpace) describe(total int64) plugins.SearchSpace {
	owner := plugins.SpaceOwner{Kind: "engine"}
	if c.OwnerPluginID != "" {
		owner = plugins.SpaceOwner{Kind: "plugin", PluginID: c.OwnerPluginID, PluginVersion: c.OwnerPluginVersion}
	}
	return plugins.SearchSpace{
		ID: c.ID, Owner: owner, Model: c.Model, Dimensions: c.VectorSpace.Dimensions, Metric: c.Metric,
		Indexes: nonNil(c.Indexes), QueryModalities: nonNil(c.QueryModalities), Role: c.role,
		Coverage: plugins.SpaceCoverage{Segments: c.Segments, Total: ownerTotal(*c.SpaceCoverage, total), Unknown: c.CoverageUnknown, AgeMS: c.CoverageAgeMS},
	}
}

func (c offeredSpace) merge(dst *plugins.SearchSpace, total int64) {
	if c.role == content.SpaceServed {
		dst.Role = content.SpaceServed
	}
	dst.Coverage.Segments += c.Segments
	dst.Coverage.Total += ownerTotal(*c.SpaceCoverage, total)
	dst.Coverage.Unknown = dst.Coverage.Unknown || c.CoverageUnknown
	if c.CoverageAgeMS != nil && (dst.Coverage.AgeMS == nil || *c.CoverageAgeMS > *dst.Coverage.AgeMS) {
		dst.Coverage.AgeMS = c.CoverageAgeMS
	}
}

// rankerSpaces offers the permitted spaces for this profile. A hybrid
// query falls back to lexical only when no served space remains.
func (plan spacePlan) rankerSpaces(q *Request, hasRegistry bool, chain *searchChain) ([]plugins.SearchSpace, error) {
	spaces := plan.spaces
	if q.EvaluationPlugin == "" {
		servingOwners := map[string]bool{}
		for _, sp := range spaces {
			if sp.Role == content.SpaceServed {
				servingOwners[sp.Owner.PluginID] = true
			}
		}
		spaces = slices.DeleteFunc(spaces, func(sp plugins.SearchSpace) bool { return !servingOwners[sp.Owner.PluginID] })
	} else {
		selected := slices.IndexFunc(spaces, func(sp plugins.SearchSpace) bool { return sp.ID == q.Space && sp.Owner.PluginID == q.EvaluationPlugin })
		if selected < 0 {
			return nil, ErrUnsupported
		}
		// The ranker sees the requested evaluation model as this query's primary space.
		spaces = []plugins.SearchSpace{spaces[selected]}
		spaces[0].Role = content.SpaceServed
	}
	// Unioning hybrid routes must still fit the existing Plugin API envelope.
	if len(spaces) > 16 {
		return nil, ErrUnsupported
	}
	hasServed := slices.ContainsFunc(spaces, func(sp plugins.SearchSpace) bool { return sp.Role == content.SpaceServed })
	if q.Mode == "hybrid" && q.EvaluationPlugin == "" && len(plan.fallback) > 0 {
		chain.addDegraded(plan.fallback)
		if !hasServed {
			q.Mode = "lexical"
		}
	}
	// An image query ranks only in served spaces whose owner encodes images.
	if q.QueryBlobID != "" && !slices.ContainsFunc(spaces, func(sp plugins.SearchSpace) bool {
		return sp.Role == content.SpaceServed && slices.Contains(sp.QueryModalities, plugins.QueryModalityImage)
	}) {
		return nil, ErrUnsupported
	}
	// Nor may it rank in an evaluation space: only an explicit evaluation
	// selection, relabeled served above, measures one.
	if q.QueryBlobID != "" && q.EvaluationPlugin == "" {
		spaces = slices.DeleteFunc(slices.Clone(spaces), func(sp plugins.SearchSpace) bool { return sp.Role != content.SpaceServed })
	}
	if q.Mode == "semantic" && hasRegistry && q.EvaluationPlugin == "" && (len(plan.fallback) > 0 || !hasServed) {
		return nil, ErrUnsupported
	}
	return spaces, nil
}

func nonNil(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

func ownerTotal(c content.SpaceCoverage, legacy int64) int64 {
	if c.TotalSegments != nil {
		return *c.TotalSegments
	}
	return legacy
}
