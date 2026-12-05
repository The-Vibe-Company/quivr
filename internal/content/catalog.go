package content

import (
	"context"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/corpus"
)

type RecordOrder string

const (
	RecordIDOrder  RecordOrder = "record_id"
	AcceptedAtDesc RecordOrder = "accepted_at_desc"
)

// RecordQuery selects current-Version acceptance times. Undated Records remain
// in unbounded catalogs, after dated Records in acceptance order. AfterID and
// AfterAcceptedAt form the exclusive keyset position; nil means an undated key.
type CatalogFilterRoute struct {
	CorpusID     string
	GenerationID string
	Filters      []corpus.TypedFilter
}

type RecordQuery struct {
	CorpusIDs       []string
	Metadata        []corpus.MetadataFilter
	FilterRoutes    []CatalogFilterRoute
	Order           RecordOrder
	AcceptedAfter   *time.Time
	AcceptedBefore  *time.Time
	AfterID         string
	AfterAcceptedAt *time.Time
	Limit           int
}

// CatalogCorpus holds the storage authorization result separately from routing
// so all requested Corpora are authorized before any route error is exposed.
type CatalogCorpus struct {
	Err           error
	Generation    Generation
	GenerationErr error
}

type CatalogRouter interface {
	ReadRoutedCatalogCorpora(context.Context, corpus.Store, string, []string) (map[string]CatalogCorpus, error)
}

type catalogCorpusReader interface {
	ReadCatalogCorpora(context.Context, string, []string) (map[string]CatalogCorpus, error)
}

func authorizeCatalogScope(scope corpus.Scope, id string) error {
	if err := scope.Require(corpus.ActionContentRecords); err != nil {
		return err
	}
	if !scope.Contains(id) {
		return corpus.ErrNotFound
	}
	return nil
}

func (s Service) readCatalogCorpus(ctx context.Context, org, id string) error {
	if s.Corpora == nil {
		return nil
	}
	c, err := s.Corpora.Read(ctx, org, id)
	if err == nil && c.Archived {
		return corpus.ErrArchived
	}
	return err
}

func (s Service) authorizeCatalog(ctx context.Context, scope corpus.Scope, id string) error {
	if err := authorizeCatalogScope(scope, id); err != nil {
		return err
	}
	return s.readCatalogCorpus(ctx, scope.Organization, id)
}

func (s Service) authorizeCatalogCorpora(ctx context.Context, scope corpus.Scope, ids []string, router CatalogRouter) (map[string]CatalogCorpus, error) {
	if len(ids) == 0 || len(ids) > 16 {
		return nil, ErrInvalid
	}
	// Only fetch the valid, in-scope prefix. Its storage errors precede the
	// first validation/scope error, just as when each Corpus is read in order.
	seen := map[string]bool{}
	var nextErr error
	n := 0
	for _, id := range ids {
		if id == "" || seen[id] {
			nextErr = ErrInvalid
			break
		}
		if nextErr = authorizeCatalogScope(scope, id); nextErr != nil {
			break
		}
		seen[id] = true
		n++
	}
	if n == 0 {
		return nil, nextErr
	}
	var routed, batch map[string]CatalogCorpus
	var err error
	if router != nil && nextErr == nil {
		routed, err = router.ReadRoutedCatalogCorpora(ctx, s.Corpora, scope.Organization, ids)
		if err != nil {
			return nil, err
		}
		batch = routed
	}
	if batch == nil {
		if reader, ok := s.Corpora.(catalogCorpusReader); ok {
			batch, err = reader.ReadCatalogCorpora(ctx, scope.Organization, ids[:n])
			if err != nil {
				return nil, err
			}
		}
	}
	for _, id := range ids[:n] {
		if batch == nil {
			err = s.readCatalogCorpus(ctx, scope.Organization, id)
		} else if row, ok := batch[id]; ok {
			err = row.Err
		} else {
			err = corpus.ErrNotFound
		}
		if err != nil {
			return nil, err
		}
	}
	return routed, nextErr
}

// Records authorizes before preparing a query, so an invalid or differently
// scoped cursor cannot reveal a Corpus the caller cannot read.
func (s Service) Records(ctx context.Context, scope corpus.Scope, corpusID string, q RecordQuery, prepare ...func() (RecordQuery, error)) ([]Record, error) {
	if err := s.authorizeCatalog(ctx, scope, corpusID); err != nil {
		return nil, err
	}
	for _, load := range prepare {
		var err error
		q, err = load()
		if err != nil {
			return nil, err
		}
	}
	q.CorpusIDs = []string{corpusID}
	return s.Catalog.Records(ctx, scope.Organization, corpusID, q)
}

// CountRecords is an exact independent read with the catalog's authorization,
// time bounds and withdrawn semantics. It does not traverse pages.
func (s Service) CountRecords(ctx context.Context, scope corpus.Scope, corpusID string, q RecordQuery) (int64, error) {
	if err := s.authorizeCatalog(ctx, scope, corpusID); err != nil {
		return 0, err
	}
	q.CorpusIDs = []string{corpusID}
	return s.Catalog.CountRecords(ctx, scope.Organization, corpusID, q)
}

// RecordsAcross authorizes every requested Corpus, including those whose
// mappings exclude it, before evaluating query/cursor details.
func (s Service) RecordsAcross(ctx context.Context, scope corpus.Scope, ids []string, q RecordQuery, prepare func() (RecordQuery, error)) ([]Record, error) {
	if prepare == nil {
		return s.RecordsAcrossRouted(ctx, scope, ids, q, nil, nil)
	}
	return s.RecordsAcrossRouted(ctx, scope, ids, q, nil, func(map[string]CatalogCorpus) (RecordQuery, error) {
		return prepare()
	})
}

// RecordsAcrossRouted can prepare metadata filters from the same batch that
// checked the Corpora. A nil route map leaves routing to the caller.
func (s Service) RecordsAcrossRouted(ctx context.Context, scope corpus.Scope, ids []string, q RecordQuery, router CatalogRouter, prepare func(map[string]CatalogCorpus) (RecordQuery, error)) ([]Record, error) {
	routes, err := s.authorizeCatalogCorpora(ctx, scope, ids, router)
	if err != nil {
		return nil, err
	}
	if prepare != nil {
		q, err = prepare(routes)
		if err != nil {
			return nil, err
		}
	}
	q.CorpusIDs = ids
	return s.Catalog.Records(ctx, scope.Organization, ids[0], q)
}
