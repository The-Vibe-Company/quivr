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
	bySpace      map[string][]Route
	carried      map[string][]Route
	fallback     []Route
	empty        bool
	emptyCorpora map[string]bool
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

func searchSpaces(routes []Route, covered []routeCoverage, hybrid bool) spacePlan {
	plan := spacePlan{spaces: []plugins.SearchSpace{}, bySpace: map[string][]Route{}, carried: map[string][]Route{}, empty: len(covered) > 0, emptyCorpora: map[string]bool{}}
	var out []plugins.SearchSpace
	for i, coverage := range covered {
		r := routes[i]
		existing := len(out)
		spaces, total := coverage.spaces, coverage.total
		byID := map[string]content.SpaceCoverage{}
		corpusEmpty := len(spaces) > 0 && spaces[0].CorpusEmpty
		plan.emptyCorpora[r.CorpusID] = corpusEmpty
		plan.empty = plan.empty && corpusEmpty
		served := false
		for _, c := range spaces {
			if r.Generation.Carries(c.ID) {
				noProjection := c.ServingSegments != nil && *c.ServingSegments == 0
				noVectors := !c.CoverageUnknown && c.CoverageAgeMS == nil && c.TotalSegments != nil && c.Segments == 0
				if noProjection || noVectors {
					c.GenerationRole = content.SpaceEvaluation
				} else {
					plan.carried[c.ID] = append(plan.carried[c.ID], r)
					if c.GenerationRole == content.SpaceServed {
						plan.bySpace[c.ID] = append(plan.bySpace[c.ID], r)
						served = true
					}
				}
				byID[c.ID] = c
			}
		}
		if !served && !corpusEmpty {
			plan.fallback = append(plan.fallback, r)
		}
		if i == 0 || hybrid {
			for _, listed := range spaces {
				c, ok := byID[listed.ID]
				if !ok || slices.ContainsFunc(out, func(sp plugins.SearchSpace) bool { return sp.ID == c.ID }) {
					continue
				}
				owner := plugins.SpaceOwner{Kind: "engine"}
				if c.OwnerPluginID != "" {
					owner = plugins.SpaceOwner{Kind: "plugin", PluginID: c.OwnerPluginID, PluginVersion: c.OwnerPluginVersion}
				}
				out = append(out, plugins.SearchSpace{ID: c.ID, Owner: owner, Model: c.Model, Dimensions: c.VectorSpace.Dimensions, Metric: c.Metric,
					Indexes: nonNil(c.Indexes), QueryModalities: nonNil(c.QueryModalities), Role: c.GenerationRole, Coverage: plugins.SpaceCoverage{Segments: c.Segments, Total: ownerTotal(c, total), Unknown: c.CoverageUnknown, AgeMS: c.CoverageAgeMS}})
			}
			if i == 0 {
				continue
			}
		}
		// Explicit semantic/evaluation selections still require a common space.
		if !hybrid {
			out = slices.DeleteFunc(out, func(sp plugins.SearchSpace) bool {
				_, ok := byID[sp.ID]
				return !ok
			})
		}
		for j := range out {
			if hybrid && j >= existing {
				continue // A newly offered space already includes this Corpus.
			}
			if c, ok := byID[out[j].ID]; ok {
				if c.GenerationRole == content.SpaceServed {
					out[j].Role = content.SpaceServed
				}
				out[j].Coverage.Segments += c.Segments
				out[j].Coverage.Total += ownerTotal(c, total)
				out[j].Coverage.Unknown = out[j].Coverage.Unknown || c.CoverageUnknown
				if c.CoverageAgeMS != nil && (out[j].Coverage.AgeMS == nil || *c.CoverageAgeMS > *out[j].Coverage.AgeMS) {
					out[j].Coverage.AgeMS = c.CoverageAgeMS
				}
			}
		}
	}
	if out == nil {
		out = []plugins.SearchSpace{}
	}
	plan.spaces = out
	return plan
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
