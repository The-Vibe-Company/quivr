// Package weaviate adapts the pinned local engine; its physical schema stays private.
package weaviate

import (
	"cmp"
	"context"
	"errors"
	"sort"
	"strconv"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
)

// searchCollection queries routes in partitions that one index request can rank
// together: by recipe (item keywords or passages) and, for a vector search,
// by the named vector that stores the space, which differs between
// generations built with different index settings.
func (s *Store) searchCollection(ctx context.Context, routes []retrieval.Route, scope corpus.Scope, q retrieval.Request) ([]content.Candidate, error) {
	if len(routes) == 0 {
		return nil, errors.New("projection route missing")
	}
	type partition struct {
		item   bool
		routes []retrieval.Route
	}
	partitions := map[string]*partition{}
	var keys []string
	for _, r := range routes {
		// Partitions are merged, so every route must share one collection.
		if r.Generation.Collection != routes[0].Generation.Collection {
			return nil, errors.New("invalid projection route")
		}
		item := r.Generation.ItemKeywordsProjected && q.Field != retrieval.FieldLexical
		key := strconv.FormatBool(item)
		// A single route already forms its own partition. Resolve its
		// graph only when the vector branch needs it.
		if len(routes) > 1 && q.Mode != "lexical" {
			key += "/" + s.VectorName(r.Generation, cmp.Or(q.Space, r.Generation.SpaceID))
		}
		if partitions[key] == nil {
			partitions[key] = &partition{item: item}
			keys = append(keys, key)
		}
		partitions[key].routes = append(partitions[key].routes, r)
	}
	sort.Strings(keys)
	var out []content.Candidate
	displayRows := make(map[displayRowID]itemRow)
	// Each partition's BM25 and hybrid scores are normalized over its own
	// candidates (item and passage BM25 also score different populations).
	// Reciprocal ranks put mixed partitions on a common scale without
	// reapplying hybrid alpha. Semantic scores are 1 minus the distance in
	// one space, comparable as they are.
	mixedRanks := len(keys) > 1 && q.Mode != "semantic"
	for _, key := range keys {
		p := partitions[key]
		var rows []content.Candidate
		var err error
		if p.item {
			rows, err = s.itemSearch(ctx, p.routes, scope, q, displayRows)
		} else {
			if len(q.RecordIDs) > 0 {
				for _, r := range p.routes {
					if !r.Generation.ItemKeywordsProjected {
						return nil, retrieval.ErrMetadataFilterUnavailable
					}
				}
			}
			rows, err = s.searchLegacy(ctx, p.routes, scope, q)
		}
		if err != nil {
			return nil, err
		}
		if mixedRanks {
			rows = retrieval.NormalizeCandidateRanks(rows)
		}
		out = append(out, rows...)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		return out[i].SegmentID < out[j].SegmentID
	})
	if q.K > 0 && len(out) > q.K {
		out = out[:q.K]
	}
	if len(out) > 0 {
		for _, route := range routes {
			g := route.Generation
			if g.ItemKeywordsProjected {
				s.loadCandidateDisplay(ctx, g.Collection, scope.Organization, out, displayRows, q.IncludeLead)
				break
			}
		}
	}
	return out, nil
}

var errMixedVectorTargets = errors.New("routes store different vectors")

// vectorBranch prepares one primary vector and its optional crop vector for a
// partition. Wait for query encoding only after reconciling its named vectors,
// including on empty generations that have yet to publish their first vector.
func (s *Store) vectorBranch(ctx context.Context, routes []retrieval.Route, q retrieval.Request) (searchBranch, string, error) {
	if q.Mode == "lexical" {
		return searchBranch{}, "", nil
	}
	var target, crop string
	for _, r := range routes {
		space := cmp.Or(q.Space, r.Generation.SpaceID)
		names := s.namesForSpace(r.Generation, space)
		if target != "" && names.primary != target {
			return searchBranch{}, "", errMixedVectorTargets
		}
		target, crop = names.primary, names.crop
		if err := s.ensureNamedVectors(ctx, r.Generation, space, names); err != nil {
			return searchBranch{}, "", err
		}
	}
	vector, err := q.QueryVector(ctx)
	if err != nil {
		return searchBranch{}, "", err
	}
	return searchBranch{mode: "semantic", vector: vector, target: target}, crop, nil
}

// searchLegacy queries every routed (Corpus, generation) pair in one request so hybrid
// fusion sees a single candidate set. Routes must share one physical collection.
func (s *Store) searchLegacy(ctx context.Context, routes []retrieval.Route, scope corpus.Scope, q retrieval.Request) ([]content.Candidate, error) {
	if len(routes) == 0 {
		return nil, errors.New("projection route missing")
	}
	collection := routes[0].Generation.Collection
	parts, matched, err := s.projectionWhere(ctx, routes, scope, q, legacyPassage)
	if err != nil {
		return nil, err
	}
	if !matched {
		return []content.Candidate{}, nil
	}
	branch, crop, err := s.vectorBranch(ctx, routes, q)
	if err == errMixedVectorTargets {
		return nil, errors.New("routes store the space under different vectors")
	}
	if err != nil {
		return nil, err
	}
	// The source field ranks the title and body as written; the lexical field
	// ranks the lexical text an ingestion plugin produced.
	branch.mode, branch.query, branch.match = q.Mode, q.Query, q.KeywordMatch
	branch.properties = []string{"title^2", "body"}
	if q.Field == retrieval.FieldLexical {
		branch.properties = []string{lexicalProperty}
	}
	branch.alpha = 0.5
	if q.Hybrid != nil {
		branch.alpha = q.Hybrid.Alpha
		branch.ranked = q.Hybrid.Fusion == retrieval.FusionRanked
	}
	if branch.mode != "semantic" && branch.mode != "hybrid" {
		branch.mode = "lexical"
	}
	branch, where := parts.forBranch(branch, crop, q.RegionLabels)
	limit := retrieval.CandidateLimit
	if q.K > 0 {
		limit = q.K
	}
	var rows []itemRow
	if branch.mode == "hybrid" && (shardFanoutFrom(ctx) != nil || branch.crop != nil) {
		rows, err = s.searchFusedHybrid(ctx, collection, branch, where, limit)
	} else {
		rows, err = s.searchRows(ctx, collection, branch, where, searchOrder{}, limit, false, false)
	}
	if err != nil {
		return nil, err
	}
	result := make([]content.Candidate, 0, len(rows))
	for _, r := range rows {
		if r.SegmentID == "" || r.GenerationID == "" {
			return nil, errors.New("projection candidate invalid")
		}
		candidate := r.candidate(q.Mode == "semantic")
		candidate.VersionID = ""
		result = append(result, candidate)
	}
	return result, nil
}
