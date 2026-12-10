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
	Generation   Generation `json:"-"`
	Filters      []corpus.TypedFilter
}

type RecordQuery struct {
	CorpusIDs       []string
	Metadata        []corpus.MetadataFilter
	Modality        string
	FilterRoutes    []CatalogFilterRoute
	Order           RecordOrder
	AcceptedAfter   *time.Time
	AcceptedBefore  *time.Time
	AfterID         string
	AfterVersionID  string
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
	if !ValidModality(q.Modality) {
		return nil, ErrInvalid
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
	q, err := s.prepareCatalog(ctx, scope, ids, q, router, prepare)
	if err != nil {
		return nil, err
	}
	return s.Catalog.Records(ctx, scope.Organization, ids[0], q)
}

func (s Service) prepareCatalog(ctx context.Context, scope corpus.Scope, ids []string, q RecordQuery, router CatalogRouter, prepare func(map[string]CatalogCorpus) (RecordQuery, error)) (RecordQuery, error) {
	routes, err := s.authorizeCatalogCorpora(ctx, scope, ids, router)
	if err != nil {
		return q, err
	}
	if prepare != nil {
		q, err = prepare(routes)
		if err != nil {
			return q, err
		}
	}
	if !ValidModality(q.Modality) {
		return q, ErrInvalid
	}
	q.CorpusIDs = ids
	return q, nil
}

// CatalogPosition is an exclusive seek key. A nil date marks an undated
// position in acceptance order. An empty RecordID starts at the first item.
type CatalogPosition struct {
	RecordID, VersionID string
	AcceptedAt          *time.Time
}

type CatalogCandidate struct {
	CatalogPosition
	CorpusID, GenerationID string
}

type CatalogSeek func(context.Context, CatalogPosition, int) ([]CatalogCandidate, error)

type CatalogIndex interface {
	OpenCatalogBrowse(context.Context, corpus.Scope, RecordQuery) (CatalogSeek, error)
}

type CatalogFence interface {
	FenceCatalog(context.Context, string, []CatalogCandidate) (map[int]Record, error)
}

type RoutedCatalog struct {
	RecordCatalog
	Index CatalogIndex
	Fence CatalogFence
}

// modalityRecordCatalog is the canonical ordered modality seek offered by
// stores that can read serving membership directly.
type modalityRecordCatalog interface {
	RecordsByModality(context.Context, string, string, RecordQuery) ([]Record, error)
}

// BrowseRecordsAcross authorizes and prepares a page before opening its
// candidate index. The canonical catalog also understands the seek position
// so an unavailable index can fall back at any page boundary.
func (s Service) BrowseRecordsAcross(ctx context.Context, scope corpus.Scope, ids []string, q RecordQuery, router CatalogRouter, prepare func(map[string]CatalogCorpus) (RecordQuery, error)) ([]Record, *CatalogPosition, error) {
	q, err := s.prepareCatalog(ctx, scope, ids, q, router, prepare)
	if err != nil {
		return nil, nil, err
	}
	if q.Limit < 1 {
		return nil, nil, ErrInvalid
	}
	read := s.Catalog.Records
	// Person predicates use the canonical read, which checks coverage in the
	// same PostgreSQL snapshot as the page.
	if catalog, ok := s.Catalog.(RoutedCatalog); ok && (len(q.Metadata) > 0 || q.Modality != "") && len(q.FilterRoutes) > 0 && !corpus.FiltersPersons(q.Metadata) {
		// Canonical audio membership also sees Blob Parts behind item
		// anchors projected before audio was included in their modalities.
		if modal, ok := catalog.RecordCatalog.(modalityRecordCatalog); ok && (len(q.Metadata) == 0 || q.Modality == ModalityAudio) {
			read = modal.RecordsByModality
		} else {
			records, next, fallback, err := catalog.browse(ctx, scope, q)
			if !fallback || ctx.Err() != nil {
				return records, next, err
			}
		}
	}
	q.Limit++
	records, err := read(ctx, scope.Organization, ids[0], q)
	if err != nil || len(records) < q.Limit {
		return records, nil, err
	}
	records = records[:q.Limit-1]
	last := records[len(records)-1]
	return records, &CatalogPosition{RecordID: last.ID, VersionID: last.CurrentVersionID, AcceptedAt: last.CurrentAcceptedAt}, nil
}

const (
	catalogRefillBatches = 4
	// Leave time within the HTTP route's deadline for a canonical fallback
	// after a slow schema read, visibility prefilter, or range seek.
	catalogIndexBudget = 3 * time.Second
)

func (c RoutedCatalog) browse(ctx context.Context, scope corpus.Scope, q RecordQuery) ([]Record, *CatalogPosition, bool, error) {
	indexCtx, cancel := context.WithTimeout(ctx, catalogIndexBudget)
	defer cancel()
	seek, err := c.Index.OpenCatalogBrowse(indexCtx, scope, q)
	if err != nil {
		return nil, nil, true, err
	}
	position := CatalogPosition{RecordID: q.AfterID, VersionID: q.AfterVersionID, AcceptedAt: q.AfterAcceptedAt}
	admitted := make([]CatalogCandidate, 0, q.Limit)
	records := make([]Record, 0, q.Limit)
	for range catalogRefillBatches {
		remaining := q.Limit - len(admitted)
		window, err := seek(indexCtx, position, remaining+1)
		if err != nil {
			return nil, nil, true, err
		}
		more := len(window) > remaining
		window = window[:min(len(window), remaining)]
		if len(window) > 0 {
			position = window[len(window)-1].CatalogPosition
		}
		// Recheck earlier admissions in the same snapshot as the refill.
		// This is the final authorization read after the asynchronous seek.
		batch := append(admitted, window...)
		fenced, err := c.Fence.FenceCatalog(ctx, scope.Organization, batch)
		if err != nil {
			return nil, nil, false, err
		}
		admitted = admitted[:0]
		records = records[:0]
		seen := make(map[string]bool, len(fenced))
		for i, hit := range batch {
			if r, ok := fenced[i]; ok && !seen[r.ID] {
				records = append(records, r)
				admitted = append(admitted, hit)
				seen[r.ID] = true
			}
		}
		if !more {
			return records, nil, false, nil
		}
		if len(records) == q.Limit {
			break
		}
	}
	return records, &position, false, nil
}
