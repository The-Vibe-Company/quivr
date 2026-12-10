package content

import (
	"context"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/publicerr"
)

// FacetField selects bounded values of one typed projected metadata field.
// Datetime fields require a UTC calendar interval: day, month or year.
type FacetField struct {
	Field    string `json:"field"`
	Limit    int    `json:"limit,omitempty"`
	Interval string `json:"interval,omitempty"`
	Type     string `json:"-"`
}
type FacetBucket struct {
	Value any   `json:"value"`
	Count int64 `json:"count"`
}
type Facet struct {
	Field   string        `json:"field"`
	Buckets []FacetBucket `json:"buckets"`
}
type FacetQuery struct {
	Records          RecordQuery
	Modality         string
	Fields           []FacetField
	SourceNamespaces []string
	// Fast lets the reader answer from a stored snapshot or a uniform sample
	// when exact counting would be slow; FacetCounts says which it used.
	Fast bool
	// Declared holds the typed fields of each routed Generation. A Corpus
	// snapshot counts these for the whole Corpus and for each serving
	// modality. A Version can contribute to several modality rollups.
	Declared map[string][]FacetField
}

// ResolveModality validates the facet selector and copies it to the record
// selection shared by the live, indexed and sampled count plans.
func (q *FacetQuery) ResolveModality() error {
	mode, recordMode := q.Modality, q.Records.Modality
	if !ValidModality(mode) || !ValidModality(recordMode) || (mode != "" && recordMode != "" && mode != recordMode) {
		return ErrInvalid
	}
	if mode != "" {
		q.Records.Modality = mode
	}
	return nil
}

// FacetCounts are counted fields and how they were counted. All markers
// are zero for an exact live count.
// UsesPersons reports whether the count or a predicate needs person metadata.
func (q FacetQuery) UsesPersons() bool {
	if corpus.FiltersPersons(q.Records.Metadata) {
		return true
	}
	for _, f := range q.Fields {
		if f.Field == corpus.PersonsField {
			return true
		}
	}
	return false
}

type FacetCounts struct {
	Items []Facet
	// AsOf is when the stored snapshot that answered was taken (the oldest,
	// across Corpora). Changes accepted since are not counted.
	AsOf *time.Time
	// Approximate is true when counts are estimates — either scaled from a
	// uniform sample of Records, merged from bounded top-K per-Corpus
	// snapshots whose exact global top-K membership or counts cannot be
	// certified, or read from a snapshot that kept only the most frequent
	// values of a field with more values than a refresh can hold.
	Approximate bool
	// SampleFraction, between 0 and 1, is the share of the Corpora's Records
	// counted when counts are estimates scaled from a uniform sample.
	SampleFraction float64
}
type FacetReader interface {
	CountFacets(context.Context, string, FacetQuery) ([]Facet, error)
}

// FastFacetReader answers FacetQuery.Fast requests within a few seconds.
type FastFacetReader interface {
	CountFacetsFast(context.Context, string, FacetQuery) (FacetCounts, error)
}

// CountFacets authorizes all selected Corpora before preparing projection
// routes. A Corpus excluded by a missing field still needs authorization.
// A fast request falls back to exact counting when the reader has no fast path.
func (s Service) CountFacets(ctx context.Context, scope corpus.Scope, q FacetQuery, prepare func() (FacetQuery, error)) (FacetCounts, error) {
	if prepare == nil {
		return s.CountFacetsRouted(ctx, scope, q, nil, nil)
	}
	return s.CountFacetsRouted(ctx, scope, q, nil, func(map[string]CatalogCorpus) (FacetQuery, error) {
		return prepare()
	})
}

// CountFacetsRouted can prepare facet routes from the same batch that checked
// the Corpora. A nil route map leaves routing to the caller.
func (s Service) CountFacetsRouted(ctx context.Context, scope corpus.Scope, q FacetQuery, router CatalogRouter, prepare func(map[string]CatalogCorpus) (FacetQuery, error)) (FacetCounts, error) {
	authorized := append([]string(nil), q.Records.CorpusIDs...)
	routes, err := s.authorizeCatalogCorpora(ctx, scope, authorized, router)
	if err != nil {
		return FacetCounts{}, err
	}
	if prepare != nil {
		q, err = prepare(routes)
		if err != nil {
			return FacetCounts{}, err
		}
	}
	q.Records.CorpusIDs = authorized
	if err := q.ResolveModality(); err != nil {
		return FacetCounts{}, err
	}
	if s.Facets == nil {
		return FacetCounts{}, publicerr.ContentUnavailable
	}
	if fast, ok := s.Facets.(FastFacetReader); ok && q.Fast {
		return fast.CountFacetsFast(ctx, scope.Organization, q)
	}
	items, err := s.Facets.CountFacets(ctx, scope.Organization, q)
	return FacetCounts{Items: items}, err
}
