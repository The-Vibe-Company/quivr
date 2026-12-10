package weaviate

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"weak"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/The-Vibe-Company/quivr/internal/telemetry"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
	pb "github.com/weaviate/weaviate/grpc/generated/protocol/v1"
	"golang.org/x/sync/errgroup"
)

const (
	catalogAcceptedAt    = "acceptedAt"
	catalogIndexed       = "catalogIndexed"
	catalogSchemaRefresh = 30 * time.Second
	// catalogLegacyCap bounds the routes remembered as free of legacy items.
	catalogLegacyCap = 4096
)

var errCatalogBrowseUnavailable = errors.New("catalog item index unavailable")

func catalogProperties() []map[string]any {
	return []map[string]any{
		{"name": catalogAcceptedAt, "dataType": []string{"date"}, "indexRangeFilters": true, "indexFilterable": true, "indexSearchable": false},
		{"name": catalogIndexed, "dataType": []string{"boolean"}, "indexFilterable": true},
	}
}

// Cache successful probes of the managed collection for a bounded interval.
// An unavailable schema can recover as soon as its properties are reconciled.
func (s *Store) catalogSchemaReady(ctx context.Context, collection string) error {
	if collection != InitialCollection {
		return s.checkCatalogSchema(ctx, collection)
	}
	if expiry := s.catalogSchemaExpiry.Load(); expiry != nil && time.Now().Before(*expiry) {
		return nil
	}
	s.metadataMu.Lock()
	lock := s.collectionSchemaLock(collection)
	s.metadataMu.Unlock()
	if err := lock.Acquire(ctx, 1); err != nil {
		return err
	}
	defer lock.Release(1)
	now := time.Now()
	if expiry := s.catalogSchemaExpiry.Load(); expiry != nil && now.Before(*expiry) {
		return nil
	}
	if err := s.checkCatalogSchema(ctx, collection); err != nil {
		return err
	}
	expiry := now.Add(catalogSchemaRefresh)
	s.catalogSchemaExpiry.Store(&expiry)
	return nil
}

// Inspect the schema without mutating it: null indexing can only be enabled
// at collection creation. The marker distinguishes an undated Version from
// a pre-upgrade item that never projected its acceptance time.
func (s *Store) checkCatalogSchema(ctx context.Context, collection string) error {
	var schema struct {
		InvertedIndexConfig struct {
			IndexNullState bool `json:"indexNullState"`
		} `json:"invertedIndexConfig"`
		Properties []struct {
			Name            string   `json:"name"`
			DataType        []string `json:"dataType"`
			IndexRange      bool     `json:"indexRangeFilters"`
			IndexFilterable bool     `json:"indexFilterable"`
			IndexSearchable bool     `json:"indexSearchable"`
		} `json:"properties"`
	}
	if _, err := s.call(ctx, "GET", "/v1/schema/"+collection, nil, &schema); err != nil {
		return err
	}
	if !schema.InvertedIndexConfig.IndexNullState {
		return errCatalogBrowseUnavailable
	}
	var date, marker, modalities bool
	for _, p := range schema.Properties {
		switch p.Name {
		case catalogAcceptedAt:
			date = slices.Equal(p.DataType, []string{"date"}) && p.IndexFilterable && p.IndexRange && !p.IndexSearchable
		case catalogIndexed:
			marker = slices.Equal(p.DataType, []string{"boolean"}) && p.IndexFilterable
		case modalitiesProperty:
			modalities = slices.Equal(p.DataType, []string{"text[]"}) && p.IndexFilterable && !p.IndexSearchable
		}
	}
	if !date || !marker || !modalities {
		return errCatalogBrowseUnavailable
	}
	return nil
}

// catalogLegacyKey names one projection route of one Store. The weak store
// pointer keeps the process-wide cache from retaining closed stores.
type catalogLegacyKey struct {
	store                                   weak.Pointer[Store]
	collection, org, corpusID, generationID string
}

// catalogLegacyCache remembers, for catalogSchemaRefresh, routes whose
// legacy-item probe found nothing. Only clean probes are recorded: a route
// with legacy items or a failed probe is probed again on the next open, so a
// generation that finishes its upgrade becomes browsable immediately.
type catalogLegacyCache struct {
	mu     sync.Mutex
	expiry map[catalogLegacyKey]time.Time
}

var catalogLegacyClean catalogLegacyCache

func (c *catalogLegacyCache) fresh(key catalogLegacyKey, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	expiry, ok := c.expiry[key]
	if ok && !now.Before(expiry) {
		delete(c.expiry, key)
		return false
	}
	return ok
}

// record keeps at most catalogLegacyCap entries. When full it drops one
// arbitrary entry in constant time: forgetting a clean route only costs a
// probe, and lookups drop expired entries.
func (c *catalogLegacyCache) record(key catalogLegacyKey, expiry time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.expiry == nil {
		c.expiry = make(map[catalogLegacyKey]time.Time)
	}
	if _, ok := c.expiry[key]; !ok && len(c.expiry) >= catalogLegacyCap {
		for k := range c.expiry {
			delete(c.expiry, k)
			break
		}
	}
	c.expiry[key] = expiry
}

// catalogLegacyFree reports whether a route holds no pre-upgrade item, the
// items written before catalogIndexed existed. A clean answer is reused for
// catalogSchemaRefresh, the same staleness the schema probe accepts.
func (s *Store) catalogLegacyFree(ctx context.Context, org string, route retrieval.Route, base filter) (bool, error) {
	key := catalogLegacyKey{weak.Make(s), route.Generation.Collection, org, route.CorpusID, route.Generation.ID}
	now := time.Now()
	if catalogLegacyClean.fresh(key, now) {
		return true, nil
	}
	legacy := filter{operator: pb.Filters_OPERATOR_NOT_EQUAL, field: catalogIndexed, jsonKey: "valueBoolean", value: true}
	found, err := s.projectionRows(ctx, route.Generation.Collection, and(base, legacy), 1, searchOrder{}, nil, false)
	if err != nil || len(found) != 0 {
		return false, err
	}
	catalogLegacyClean.record(key, now.Add(catalogSchemaRefresh))
	return true, nil
}

type catalogRoute struct {
	retrieval.Route
	where filter
}

// The pinned engine indexes dates as signed Unix nanoseconds. A date
// outside that interval wraps, so the range cannot serve a canonical page.
func catalogDateSupported(at *time.Time) bool {
	return at == nil || at.Equal(time.Unix(0, at.UnixNano()))
}

func catalogMetadataDatesSupported(g content.Generation, metadata map[string]any) bool {
	for _, field := range corpus.FilterFields(g.Fields) {
		if field.Type != "datetime" {
			continue
		}
		if raw, ok := metadata[metadataPropertyFor(g, field)].(string); ok && !catalogDateFilterValueSupported(raw) {
			return false
		}
	}
	return true
}

func catalogDateFilterValueSupported(raw string) bool {
	at, err := time.Parse(time.RFC3339Nano, raw)
	return err == nil && catalogDateSupported(&at)
}

func catalogDatePredicateSupported(f corpus.TypedFilter) bool {
	if (f.Gte != "" && !catalogDateFilterValueSupported(f.Gte)) ||
		(f.Lte != "" && !catalogDateFilterValueSupported(f.Lte)) {
		return false
	}
	for _, value := range f.AnyOf {
		raw, ok := value.(string)
		if !ok || !catalogDateFilterValueSupported(raw) {
			return false
		}
	}
	return true
}

func (s *Store) OpenCatalogBrowse(ctx context.Context, scope corpus.Scope, q content.RecordQuery) (content.CatalogSeek, error) {
	if !catalogDateSupported(q.AcceptedAfter) || !catalogDateSupported(q.AcceptedBefore) || !catalogDateSupported(q.AfterAcceptedAt) {
		return nil, errCatalogBrowseUnavailable
	}
	routes := make([]retrieval.Route, 0, len(q.FilterRoutes))
	checked := make(map[string]bool)
	for _, selection := range q.FilterRoutes {
		g := selection.Generation
		if !scope.Contains(selection.CorpusID) || !className.MatchString(g.Collection) || g.ID == "" ||
			g.ID != selection.GenerationID || !g.ItemKeywordsProjected || !g.ModalityProjected ||
			(len(selection.Filters) > 0 && !g.MetadataProjected) {
			return nil, errCatalogBrowseUnavailable
		}
		for _, predicate := range selection.Filters {
			if predicate.Type == "datetime" && !catalogDatePredicateSupported(predicate) {
				return nil, errCatalogBrowseUnavailable
			}
		}
		if !checked[g.Collection] {
			if err := s.catalogSchemaReady(ctx, g.Collection); err != nil {
				return nil, err
			}
			checked[g.Collection] = true
		}
		routes = append(routes, retrieval.Route{CorpusID: selection.CorpusID, Generation: g})
	}
	var visibilityFilters map[string]filter
	if principals, enforced := visibility.Principals(ctx); enforced {
		if s.Visibility == nil {
			return nil, errCatalogBrowseUnavailable
		}
		var err error
		routes, visibilityFilters, _, err = s.resolveVisibility(ctx, routes, scope, principals, false)
		if err != nil {
			return nil, err
		}
	}

	prepared := make([]catalogRoute, len(routes))
	group, gctx := errgroup.WithContext(ctx)
	group.SetLimit(maxVisibilityConcurrency)
	for i, route := range routes {
		group.Go(func() error {
			tctx, err := tenantContext(gctx, route.Generation.Collection, scope.Organization, route.CorpusID, route.Generation.ID)
			if err != nil {
				return err
			}
			base := and(equal(itemKind, "item"), generationFilter(tctx, scope.Organization, route.Generation.ID))
			if tenantFrom(tctx) == "" {
				base = and(base, equal("corpusId", route.CorpusID))
			}
			clean, err := s.catalogLegacyFree(tctx, scope.Organization, route, base)
			if err != nil {
				return err
			}
			if !clean {
				return errCatalogBrowseUnavailable
			}
			conditions := []filter{base, visibilityFilters[route.CorpusID]}
			for _, selection := range q.FilterRoutes {
				if selection.CorpusID == route.CorpusID {
					for _, predicate := range selection.Filters {
						conditions = append(conditions, metadataConditionFor(route.Generation, predicate))
					}
					break
				}
			}
			if q.Modality != "" {
				conditions = append(conditions, containsAny(modalitiesProperty, []string{q.Modality}))
			}
			if q.AcceptedAfter != nil {
				conditions = append(conditions, catalogDateFilter(pb.Filters_OPERATOR_GREATER_THAN_EQUAL, *q.AcceptedAfter))
			}
			if q.AcceptedBefore != nil {
				conditions = append(conditions, catalogDateFilter(pb.Filters_OPERATOR_LESS_THAN, *q.AcceptedBefore))
			}
			prepared[i] = catalogRoute{Route: route, where: and(conditions...)}
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}
	return func(ctx context.Context, after content.CatalogPosition, limit int) ([]content.CatalogCandidate, error) {
		return s.seekCatalog(ctx, scope.Organization, prepared, q, after, limit)
	}, nil
}

func catalogDateFilter(op pb.Filters_Operator, at time.Time) filter {
	return filter{operator: op, field: catalogAcceptedAt, jsonKey: "valueDate", value: at.UTC().Format(time.RFC3339Nano)}
}

func catalogIDSeek(after content.CatalogPosition, descending bool) filter {
	if after.RecordID == "" {
		return filter{}
	}
	op := pb.Filters_OPERATOR_GREATER_THAN
	if descending {
		op = pb.Filters_OPERATOR_LESS_THAN
	}
	byRecord := filter{operator: op, field: "recordId", jsonKey: "valueText", value: after.RecordID}
	if after.VersionID == "" {
		return byRecord
	}
	byVersion := filter{operator: op, field: "versionId", jsonKey: "valueText", value: after.VersionID}
	return or(byRecord, and(equal("recordId", after.RecordID), byVersion))
}

func (s *Store) seekCatalog(ctx context.Context, org string, routes []catalogRoute, q content.RecordQuery, after content.CatalogPosition, limit int) ([]content.CatalogCandidate, error) {
	pages := make([][]content.CatalogCandidate, len(routes))
	group, gctx := errgroup.WithContext(ctx)
	group.SetLimit(maxVisibilityConcurrency)
	for i, route := range routes {
		group.Go(func() error {
			tctx, err := tenantContext(gctx, route.Generation.Collection, org, route.CorpusID, route.Generation.ID)
			if err != nil {
				return err
			}
			pages[i], err = s.seekCatalogRoute(tctx, route, q, after, limit)
			return err
		})
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}
	var merged []content.CatalogCandidate
	for _, page := range pages {
		merged = append(merged, page...)
	}
	slices.SortFunc(merged, func(a, b content.CatalogCandidate) int {
		return compareCatalogPosition(a.CatalogPosition, b.CatalogPosition, q.Order)
	})
	merged = merged[:min(len(merged), limit)]
	for _, hit := range merged {
		if after.RecordID != "" && compareCatalogPosition(after, hit.CatalogPosition, q.Order) >= 0 {
			return nil, errCatalogBrowseUnavailable
		}
		after = hit.CatalogPosition
	}
	return merged, nil
}

func compareCatalogPosition(a, b content.CatalogPosition, order content.RecordOrder) int {
	if order == content.AcceptedAtDesc {
		switch {
		case a.AcceptedAt != nil && b.AcceptedAt != nil:
			if byTime := b.AcceptedAt.Compare(*a.AcceptedAt); byTime != 0 {
				return byTime
			}
		case a.AcceptedAt == nil && b.AcceptedAt != nil:
			return 1
		case a.AcceptedAt != nil && b.AcceptedAt == nil:
			return -1
		}
		a, b = b, a
	}
	if byRecord := cmp.Compare(a.RecordID, b.RecordID); byRecord != 0 {
		return byRecord
	}
	return cmp.Compare(a.VersionID, b.VersionID)
}

func (s *Store) seekCatalogRoute(ctx context.Context, route catalogRoute, q content.RecordQuery, after content.CatalogPosition, limit int) ([]content.CatalogCandidate, error) {
	byID := []string{"recordId", "versionId"}
	if q.Order != content.AcceptedAtDesc {
		return s.catalogRows(ctx, route, and(route.where, catalogIDSeek(after, false)), byID, q.Order, limit)
	}
	isNull := filter{operator: pb.Filters_OPERATOR_IS_NULL, field: catalogAcceptedAt, jsonKey: "valueBoolean", value: false}
	var dated []content.CatalogCandidate
	if after.RecordID == "" || after.AcceptedAt != nil {
		seek := filter{}
		if after.AcceptedAt != nil {
			seek = or(catalogDateFilter(pb.Filters_OPERATOR_LESS_THAN, *after.AcceptedAt),
				and(catalogDateFilter(pb.Filters_OPERATOR_EQUAL, *after.AcceptedAt), catalogIDSeek(after, true)))
		}
		var err error
		dated, err = s.catalogRows(ctx, route, and(route.where, isNull, seek), []string{catalogAcceptedAt, "recordId", "versionId"}, q.Order, limit)
		if err != nil || len(dated) == limit {
			return dated, err
		}
		after = content.CatalogPosition{}
	}
	if q.AcceptedAfter != nil || q.AcceptedBefore != nil {
		return dated, nil
	}
	isNull.value = true
	undated, err := s.catalogRows(ctx, route, and(route.where, isNull, catalogIDSeek(after, true)), byID, q.Order, limit-len(dated))
	return append(dated, undated...), err
}

type catalogItemRow struct {
	RecordID   string     `json:"recordId"`
	VersionID  string     `json:"versionId"`
	AcceptedAt *time.Time `json:"acceptedAt"`
}

func (s *Store) catalogRows(ctx context.Context, route catalogRoute, where filter, by []string, order content.RecordOrder, limit int) ([]content.CatalogCandidate, error) {
	collection := route.Generation.Collection
	var rows []catalogItemRow
	if s.grpc != nil {
		request, err := searchRequest(collection, searchBranch{}, where, searchOrder{}, limit, []string{"recordId", "versionId", catalogAcceptedAt})
		if err != nil {
			return nil, err
		}
		for _, field := range by {
			request.SortBy = append(request.SortBy, &pb.SortBy{Path: []string{field}, Ascending: order != content.AcceptedAtDesc})
		}
		results, err := s.grpcSearch(ctx, request, telemetry.OpRead, 2<<20, false)
		if err != nil {
			return nil, err
		}
		for _, result := range results {
			fields := result.GetProperties().GetNonRefProps().GetFields()
			row := catalogItemRow{RecordID: fields["recordId"].GetTextValue(), VersionID: fields["versionId"].GetTextValue()}
			if raw := fields[catalogAcceptedAt].GetDateValue(); raw != "" {
				at, err := time.Parse(time.RFC3339Nano, raw)
				if err != nil {
					return nil, err
				}
				row.AcceptedAt = &at
			}
			rows = append(rows, row)
		}
	} else {
		sorts := make([]string, len(by))
		for i, field := range by {
			direction := "asc"
			if order == content.AcceptedAtDesc {
				direction = "desc"
			}
			sorts[i] = "{path:[" + quote(field) + "],order:" + direction + "}"
		}
		query := "{Get{" + collection + "(" + tenantArgument(ctx) + where.graphql() + "limit:" + strconv.Itoa(limit) +
			",sort:[" + strings.Join(sorts, ",") + "]){recordId versionId acceptedAt}}}"
		var response struct {
			Data struct {
				Get map[string][]catalogItemRow `json:"Get"`
			} `json:"data"`
			Errors []any `json:"errors"`
		}
		if _, err := s.call(ctx, "POST", "/v1/graphql", map[string]any{"query": query}, &response); err != nil {
			return nil, err
		}
		rows = response.Data.Get[collection]
		if len(response.Errors) != 0 || rows == nil {
			return nil, errCatalogBrowseUnavailable
		}
	}
	if len(rows) > limit {
		return nil, errCatalogBrowseUnavailable
	}
	out := make([]content.CatalogCandidate, 0, len(rows))
	for _, row := range rows {
		if row.RecordID == "" || row.VersionID == "" ||
			(order == content.AcceptedAtDesc && (row.AcceptedAt != nil) != (by[0] == catalogAcceptedAt)) {
			return nil, errCatalogBrowseUnavailable
		}
		out = append(out, content.CatalogCandidate{
			CatalogPosition: content.CatalogPosition{RecordID: row.RecordID, VersionID: row.VersionID, AcceptedAt: row.AcceptedAt},
			CorpusID:        route.CorpusID, GenerationID: route.Generation.ID,
		})
	}
	return out, nil
}
