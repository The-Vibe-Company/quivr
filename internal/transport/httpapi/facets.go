package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"sort"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/publicerr"
	transport "github.com/The-Vibe-Company/quivr/internal/transport/generated"
)

const maxConcurrentFacets = 8

// Wait briefly for an in-flight facet slot before rejecting a burst (for
// example, an explorer page issuing more than maxConcurrentFacets reads at once).
const facetAdmissionWait = 250 * time.Millisecond

// Exact aggregation has more work than one bounded catalog page. Keep response
// headroom within the server's 30-second write deadline.
const facetTimeout = 25 * time.Second

func (a *API) CountFacets(ctx context.Context, in transport.CountFacetsRequestObject) (transport.CountFacetsResponseObject, error) {
	return transport.CountFacetsResponseFunc(func(w http.ResponseWriter) { a.countFacets(w, in.HTTPRequest, requestScope(ctx)) }), nil
}

// facetQueryFromValidated projects the already validated OpenAPI document.
func facetQueryFromValidated(input map[string]any) (content.FacetQuery, error) {
	var q content.FacetQuery
	corpusIDs := input["corpus_ids"].([]any)
	q.Records.CorpusIDs = make([]string, len(corpusIDs))
	for i, id := range corpusIDs {
		q.Records.CorpusIDs[i] = id.(string)
	}
	q.Modality, _ = input["modality"].(string)
	q.Fast = input["accuracy"] == "fast"
	fields := input["fields"].([]any)
	q.Fields = make([]content.FacetField, len(fields))
	for i, item := range fields {
		field := item.(map[string]any)
		q.Fields[i].Field = field["field"].(string)
		q.Fields[i].Interval, _ = field["interval"].(string)
		if number, ok := field["limit"].(json.Number); ok {
			// Keep encoding/json's integer syntax and the schema's range.
			limit, err := number.Int64()
			if err != nil {
				return q, err
			}
			q.Fields[i].Limit = int(limit)
		}
	}
	filter, _ := input["filter"].(map[string]any)
	if sources, ok := filter["source_namespaces"].([]any); ok {
		q.SourceNamespaces = make([]string, len(sources))
		for i, source := range sources {
			q.SourceNamespaces[i] = source.(string)
		}
	}
	if metadata, ok := filter["metadata"].([]any); ok {
		q.Records.Metadata = make([]corpus.MetadataFilter, len(metadata))
		for i, item := range metadata {
			raw := item.(map[string]any)
			predicate := &q.Records.Metadata[i]
			predicate.Field = raw["field"].(string)
			predicate.Gte, _ = raw["gte"].(string)
			predicate.Lte, _ = raw["lte"].(string)
			predicate.AnyOf, _ = raw["any_of"].([]any)
			for j, value := range predicate.AnyOf {
				if number, ok := value.(json.Number); ok {
					// The previous wire decoder exposed numeric predicates as float64.
					decoded, err := number.Float64()
					if err != nil {
						return q, err
					}
					predicate.AnyOf[j] = decoded
				}
			}
		}
	}
	return q, nil
}

func (a *API) countFacets(w http.ResponseWriter, r *http.Request, scope corpus.Scope) {
	raw, ok := decodeRequest(w, r, a.schemas["FacetRequest"])
	if !ok {
		return
	}
	input := raw.(map[string]any)
	q, err := facetQueryFromValidated(input)
	if err != nil {
		writeError(w, publicerr.InvalidSchema, nil)
		return
	}
	values := url.Values{}
	for _, key := range []string{"accepted_after", "accepted_before"} {
		if value, exists := input[key]; exists {
			values.Set(key, value.(string))
		}
	}
	if q.Records.AcceptedAfter, ok = recordTime(w, values, "accepted_after"); !ok {
		return
	}
	if q.Records.AcceptedBefore, ok = recordTime(w, values, "accepted_before"); !ok {
		return
	}
	if q.Records.AcceptedAfter != nil && q.Records.AcceptedBefore != nil && q.Records.AcceptedAfter.After(*q.Records.AcceptedBefore) {
		writeError(w, publicerr.InvalidQuery, nil)
		return
	}
	seen := map[string]bool{}
	for i, f := range q.Fields {
		if seen[f.Field] {
			writeError(w, publicerr.InvalidQuery, nil)
			return
		}
		seen[f.Field] = true
		if f.Limit == 0 {
			q.Fields[i].Limit = 20
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), facetTimeout)
	defer cancel()
	select {
	case a.facets <- struct{}{}:
		defer func() { <-a.facets }()
	default:
		wait := time.NewTimer(facetAdmissionWait)
		select {
		case a.facets <- struct{}{}:
			wait.Stop()
			defer func() { <-a.facets }()
		case <-wait.C:
			w.Header().Set("Retry-After", "1")
			writeError(w, publicerr.ContentUnavailable, nil)
			return
		case <-ctx.Done():
			wait.Stop()
			writeError(w, ctx.Err(), publicerr.ContentUnavailable)
			return
		}
	}
	var excluded []corpus.CorpusExclusion
	router, _ := a.Retrieval.Routing.(content.CatalogRouter)
	counts, err := a.Content.CountFacetsRouted(ctx, scope, q, router, func(routes map[string]content.CatalogCorpus) (content.FacetQuery, error) {
		var err error
		q, excluded, err = a.facetRoutes(ctx, scope, q, routes)
		return q, err
	})
	if err != nil {
		writeError(w, err, publicerr.ContentUnavailable)
		return
	}
	if counts.AsOf != nil {
		utc := counts.AsOf.UTC()
		counts.AsOf = &utc
	}
	// Exact counts carry neither marker, so their answer is unchanged.
	send(w, 200, struct {
		Items          []content.Facet              `json:"items"`
		Excluded       *[]transport.CorpusExclusion `json:"excluded_corpora,omitempty"`
		AsOf           *time.Time                   `json:"as_of,omitempty"`
		Approximate    bool                         `json:"approximate,omitempty"`
		SampleFraction float64                      `json:"sample_fraction,omitempty"`
	}{counts.Items, exclusionsToTransport(excluded), counts.AsOf, counts.SampleFraction > 0, counts.SampleFraction})
}

func (a *API) facetRoutes(ctx context.Context, scope corpus.Scope, q content.FacetQuery, routes map[string]content.CatalogCorpus) (content.FacetQuery, []corpus.CorpusExclusion, error) {
	if a.Retrieval.Routing == nil {
		return q, nil, publicerr.ContentUnavailable
	}
	var excluded []corpus.CorpusExclusion
	types := map[string]string{}
	generations, errs := a.routedGenerations(ctx, scope.Organization, q.Records.CorpusIDs, routes)
	for i, id := range q.Records.CorpusIDs {
		g := generations[i]
		if errs[i] != nil {
			return q, nil, publicerr.ContentUnavailable
		}
		filters, missing, err := corpus.ResolveFilters(q.Records.Metadata, g.Fields)
		if err != nil {
			return q, nil, err
		}
		declared := map[string]corpus.Field{}
		for _, f := range corpus.FilterFields(g.Fields) {
			declared[f.Name] = f
		}
		var snapshot []content.FacetField
		if q.Fast {
			for _, f := range corpus.FilterFields(g.Fields) {
				snapshot = append(snapshot, content.FacetField{Field: f.Name, Type: f.Type})
			}
		}
		absent := map[string]bool{}
		for _, f := range missing {
			absent[f] = true
		}
		for _, f := range q.Fields {
			if _, ok := declared[f.Field]; !ok {
				absent[f.Field] = true
			}
		}
		if len(absent) > 0 {
			fields := []string{}
			for f := range absent {
				fields = append(fields, f)
			}
			sort.Strings(fields)
			excluded = append(excluded, corpus.CorpusExclusion{CorpusID: id, Fields: fields})
			continue
		}
		if !g.MetadataProjected {
			return q, nil, publicerr.MetadataFilterUnavailable
		}
		for i, f := range q.Fields {
			typ := declared[f.Field].Type
			if previous, ok := types[f.Field]; ok && previous != typ {
				return q, nil, publicerr.InvalidQuery
			}
			if (typ == "datetime") != (f.Interval != "") {
				return q, nil, publicerr.InvalidQuery
			}
			types[f.Field] = typ
			q.Fields[i].Type = typ
		}
		q.Records.FilterRoutes = append(q.Records.FilterRoutes, content.CatalogFilterRoute{CorpusID: id, GenerationID: g.ID, Filters: filters})
		if q.Fast {
			if q.Declared == nil {
				q.Declared = map[string][]content.FacetField{}
			}
			q.Declared[id] = snapshot
		}
	}
	return q, excluded, nil
}
