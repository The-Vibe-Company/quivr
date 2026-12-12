package weaviate

import (
	"context"
	"errors"
	"maps"
	"slices"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
)

func identityConditions(q retrieval.Request) []filter {
	var out []filter
	for _, field := range []struct {
		name   string
		values []string
	}{{"recordId", q.RecordIDs}, {"versionId", q.VersionIDs}} {
		if len(field.values) > 0 {
			out = append(out, containsAny(field.name, field.values))
		}
	}
	return out
}

func (s *Store) itemWhere(ctx context.Context, routes []retrieval.Route, scope corpus.Scope, q retrieval.Request, kind string) (filter, error) {
	where, _, err := s.itemWhereMatched(ctx, routes, scope, q, kind)
	return where, err
}

func (s *Store) itemWhereMatched(ctx context.Context, routes []retrieval.Route, scope corpus.Scope, q retrieval.Request, kind string) (filter, bool, error) {
	parts, matched, err := s.projectionWhere(ctx, routes, scope, q, kind)
	if err != nil || !matched {
		return filter{}, matched, err
	}
	return parts.exact(), true, nil
}

// passageWhereMatched returns the passage filter and its version-pinned form.
func (s *Store) passageWhereMatched(ctx context.Context, routes []retrieval.Route, scope corpus.Scope, q retrieval.Request) (passageFilter, bool, error) {
	parts, matched, err := s.projectionWhere(ctx, routes, scope, q, "passage")
	if err != nil || !matched {
		return passageFilter{}, matched, err
	}
	return passageFilter{exact: parts.exact(), pinned: parts.pinned(), modalities: slices.Clone(q.Modalities), pinnable: true}, true, nil
}

// projectionFilters holds the predicates shared by legacy and item searches.
// Keeping the clauses separate also allows version-pinned and crop-tier reads
// to omit just the predicates those reads can resolve themselves.
type projectionFilters struct {
	organization, kinds, routes, namespace, modality, region filter
	identity                                                 []filter
}

func (w projectionFilters) exact() filter {
	all := make([]filter, 0, 6+len(w.identity))
	all = append(all, w.organization, w.kinds, w.routes, w.namespace, w.modality, w.region)
	return and(append(all, w.identity...)...)
}

// pinned omits the object kind and modality clauses. Each matches nearly
// every passage of a large shard, so Weaviate would load two corpus-sized
// bitmaps to intersect them with a few small versionId posting lists. The
// organization, route, visibility, owner, metadata, namespace, region and
// identity clauses all stay on the server.
func (w projectionFilters) pinned() filter {
	all := make([]filter, 0, 4+len(w.identity))
	all = append(all, w.organization, w.routes, w.namespace, w.region)
	return and(append(all, w.identity...)...)
}

func (w projectionFilters) forBranch(branch searchBranch, crop string, regions []string) (searchBranch, filter) {
	where := w.exact()
	if crop == "" || branch.mode == "lexical" {
		return branch, where
	}
	w.region = filter{}
	return cropTierBranch(branch, crop, regions, where, w.exact())
}

// Legacy queries rank passage anchors directly. They share the routing,
// visibility and metadata checks with searches over item projections.
const legacyPassage = "legacy"

// A missing metadata field excludes this route. A declared field whose
// generation predates projection must fail the query to avoid silent omissions.
func (s *Store) routeFilter(ctx context.Context, r retrieval.Route, q retrieval.Request, kind string) (filter, bool, error) {
	g := r.Generation
	typed, missing, err := corpus.ResolveFilters(q.Metadata, g.Fields)
	if err != nil || len(missing) > 0 {
		return filter{}, false, err
	}
	if len(typed) > 0 {
		if !g.ProjectsFilter(corpus.FieldNames(q.Metadata)...) {
			return filter{}, false, retrieval.ErrMetadataFilterUnavailable
		}
		// A routed generation can be queried before its first publication.
		if err := s.ensureMetadata(ctx, g); err != nil {
			return filter{}, false, err
		}
	}
	values := make([]filter, 0, 4+len(typed))
	// Keep the wire order of each recipe. Legacy searches place the
	// visibility predicate after ownership, item searches put it first.
	visibility := routeVisibility(ctx, r.CorpusID)
	if kind != legacyPassage {
		values = append(values, visibility)
	}
	if tenantFrom(ctx) == "" {
		values = append(values, equal("corpusId", r.CorpusID), equal("generationId", g.ID))
	}
	if kind != "item" {
		values = append(values, projectionOwnerFilter(g, q.EvaluationPlugin))
	}
	if kind == legacyPassage {
		values = append(values, visibility)
	}
	for _, f := range typed {
		values = append(values, metadataConditionFor(g, f))
	}
	return and(values...), true, nil
}

func (s *Store) projectionWhere(ctx context.Context, routes []retrieval.Route, scope corpus.Scope, q retrieval.Request, kind string) (projectionFilters, bool, error) {
	clauses := make([]filter, 0, len(routes))
	for _, r := range routes {
		g := r.Generation
		if !className.MatchString(g.Collection) || g.ID == "" || kind == legacyPassage && g.Collection != routes[0].Generation.Collection {
			return projectionFilters{}, false, errors.New("invalid projection route")
		}
		clause, matched, err := s.routeFilter(ctx, r, q, kind)
		if err != nil {
			return projectionFilters{}, false, err
		}
		if matched {
			clauses = append(clauses, clause)
		}
	}
	if len(clauses) == 0 {
		return projectionFilters{}, false, nil
	}
	var parts projectionFilters
	if kind == "item" {
		parts.kinds = equal(itemKind, "item")
	} else if kind == "passage" {
		parts.kinds = or(equal(itemKind, "passage"), equal(itemKind, segmentKind))
	}
	// When kind == "vector", omit the itemKind OR filter: item anchors have no
	// vectors, and nearVector already restricts to objects carrying the named vector.
	if tenantFrom(ctx) == "" {
		parts.organization = equal("organization", scope.Organization)
	}
	parts.routes = or(clauses...)
	if len(q.SourceNamespaces) > 0 {
		parts.namespace = containsAny(sourceNamespaceProperty, q.SourceNamespaces)
	}
	// Item anchors list their segments' modalities; segment and vector
	// objects carry their own.
	property := modalityProperty
	if kind == "item" {
		property = modalitiesProperty
	}
	var err error
	if parts.modality, err = s.modalityFilter(ctx, routes, q.Modalities, property); err != nil {
		return projectionFilters{}, false, err
	}
	if parts.region, err = s.regionFilter(ctx, routes, q.RegionLabels, q.ExcludeRegionLabels, kind); err != nil {
		return projectionFilters{}, false, err
	}
	parts.identity = identityConditions(q)
	return parts, true, nil
}

// projectionOwnerFilter keeps normal search on the served projection(s) of a
// generation. Legacy anchors without ownership remain searchable. An
// evaluation query selects one exact owner and intentionally excludes those
// legacy anchors.
func projectionOwnerFilter(g content.Generation, evaluationPlugin string) filter {
	if evaluationPlugin != "" {
		return equal(projectionPluginProperty, evaluationPlugin)
	}
	routing := g.IngestionRouting
	routed := routing != nil && routing.Default != ""
	known, served := map[string]bool{}, map[string]bool{}
	hasEvaluation := false
	for _, sp := range g.Spaces {
		if sp.Role == content.SpaceEvaluation {
			hasEvaluation = true
		}
		if sp.OwnerPluginID != "" {
			known[sp.OwnerPluginID] = true
			if !routed && sp.Role == content.SpaceServed {
				served[sp.OwnerPluginID] = true
			}
		}
	}
	if routing != nil {
		if routed {
			known[routing.Default], served[routing.Default] = true, true
		}
		for _, owner := range routing.Routes {
			known[owner] = true
		}
	}
	// When every owner serves the same unified projection, the ownership
	// clause is a tautology. Omit it to preserve unfiltered HNSW queries.
	if g.ItemKeywordsProjected && g.SpacesProjected && !hasEvaluation &&
		(routing == nil || len(routing.Routes) == 0) && maps.Equal(known, served) {
		return filter{}
	}

	// NotEqual uses the inverse equality bitmap in the pinned engine, so it
	// includes absent properties on legacy anchors without a null-state index.
	var legacy []filter
	if g.Collection != InitialCollection {
		legacy = append(legacy, equal("generationId", g.ID))
	} else if len(known) == 0 {
		return filter{}
	}
	for _, owner := range sortedKeys(known) {
		legacy = append(legacy, notEqual(projectionPluginProperty, owner))
	}
	operands := []filter{and(legacy...)}
	if routed {
		defaultOperands := []filter{equal(projectionPluginProperty, routing.Default)}
		for _, mediaType := range sortedKeys(routing.Routes) {
			operands = append(operands, and(equal(projectionPluginProperty, routing.Routes[mediaType]), equal(sourceMediaTypeProperty, mediaType)))
			defaultOperands = append(defaultOperands, notEqual(sourceMediaTypeProperty, mediaType))
		}
		operands = append(operands, and(defaultOperands...))
	} else {
		for _, owner := range sortedKeys(served) {
			operands = append(operands, equal(projectionPluginProperty, owner))
		}
	}
	if len(operands) == 1 {
		return operands[0]
	}
	return or(operands...)
}

// Keep predicate order stable without allocating an iterator for every route.
func sortedKeys[V any](values map[string]V) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

// modalityFilter keeps segment objects (property modalityProperty) or item
// anchors (modalitiesProperty) of the requested modalities. Every route must
// be modality projected and its schema reconciled, since an empty generation
// may be routed before its first publication.
func (s *Store) modalityFilter(ctx context.Context, routes []retrieval.Route, modalities []string, property string) (filter, error) {
	if len(modalities) == 0 {
		return filter{}, nil
	}
	for _, r := range routes {
		if !r.Generation.ModalityProjected {
			return filter{}, retrieval.ErrModalityFilterUnavailable
		}
	}
	if canOmitModalityFilter(ctx, routes) {
		retrieval.NoteModalityOmitted(ctx)
		return filter{}, nil
	}
	for _, r := range routes {
		if err := s.ensureModalitySchema(ctx, r.Generation); err != nil {
			return filter{}, err
		}
	}
	return containsAny(property, modalities), nil
}

// regionFilter keeps segment and vector objects whose region label is one of
// include and drops those whose label is one of exclude, so ranking and the
// candidate limit apply after it. NotEqual matches through the inverse
// equality bitmap in the pinned Weaviate, so an exclusion keeps objects
// without a label: text segments and objects written before labels were
// projected. Item anchors have no region and are never filtered. Every routed
// collection declares the property first, since Weaviate rejects a filter on
// an unknown one; a generation that never wrote labels then keeps everything
// under an exclusion or an empty-string inclusion.
func (s *Store) regionFilter(ctx context.Context, routes []retrieval.Route, include, exclude []string, kind string) (filter, error) {
	if kind == "item" || len(include)+len(exclude) == 0 {
		return filter{}, nil
	}
	ensured := map[string]bool{}
	for _, r := range routes {
		if collection := r.Generation.Collection; !ensured[collection] {
			ensured[collection] = true
			if err := s.ensurePropertiesLazy(ctx, collection, regionPropertyNames, regionProperties); err != nil {
				return filter{}, err
			}
		}
	}
	operands := make([]filter, 0, 1+len(exclude))
	if len(include) > 0 {
		included := containsAny(regionLabelProperty, include)
		if slices.Contains(include, "") {
			included = withoutLabel()
			labels := slices.DeleteFunc(slices.Clone(include), func(label string) bool { return label == "" })
			if len(labels) > 0 {
				included = or(containsAny(regionLabelProperty, labels), included)
			}
		}
		operands = append(operands, included)
	}
	for _, label := range exclude {
		operands = append(operands, notEqual(regionLabelProperty, label))
	}
	if len(operands) == 1 {
		return operands[0], nil
	}
	return and(operands...), nil
}
