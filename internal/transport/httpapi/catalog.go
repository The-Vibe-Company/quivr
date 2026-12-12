package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/publicerr"
	transport "github.com/The-Vibe-Company/quivr/internal/transport/generated"
	"github.com/The-Vibe-Company/quivr/internal/transport/pagetoken"
)

// recordPage binds the Corpus, authorization scope, order and time-bound
// instants. Version 1 ID cursors remain valid for the original unbounded catalog.
type recordPage struct {
	Version         int                 `json:"v"`
	Corpus          string              `json:"c"`
	Scope           string              `json:"s"`
	After           string              `json:"a"`
	Order           content.RecordOrder `json:"o,omitempty"`
	AcceptedAfter   *time.Time          `json:"lo,omitempty"`
	AcceptedBefore  *time.Time          `json:"hi,omitempty"`
	AfterAcceptedAt *time.Time          `json:"at,omitempty"`
	AfterVersion    string              `json:"av,omitempty"`
	Bucket          string              `json:"b,omitempty"`
	FilterScope     string              `json:"f,omitempty"`
}

var errPageScope = errors.New("cursor_scope_changed")

func (a *API) encodeRecordPage(p recordPage) string { return a.encodePage(recordPageDomain, p) }

func sameTime(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}

func (a *API) decodeRecordPage(token, corpusID string, s corpus.Scope, q content.RecordQuery) (content.RecordQuery, error) {
	var p recordPage
	var valid bool
	if strings.HasPrefix(token, "sealed.") {
		valid = pagetoken.Open(a.CursorKey, recordPageDomain, token, &p) == nil &&
			p.Version == 4 && p.AfterVersion != "" && p.Bucket == catalogBucket(p.Order, p.AfterAcceptedAt)
	} else {
		valid = a.decodePage(recordPageDomain, token, &p) == nil && p.Version >= 1 && p.Version <= 3 &&
			p.AfterVersion == "" && p.Bucket == ""
	}
	if !valid || p.After == "" {
		return q, errors.New("invalid_cursor")
	}
	order := p.Order
	if order == "" {
		order = content.RecordIDOrder
	}
	if p.Corpus != corpusID || p.Scope != scopeDigest(s) || order != q.Order || !sameTime(p.AcceptedAfter, q.AcceptedAfter) || !sameTime(p.AcceptedBefore, q.AcceptedBefore) || p.FilterScope != catalogFilterScope(q) {
		return q, errPageScope
	}
	q.AfterID, q.AfterAcceptedAt, q.AfterVersionID = p.After, p.AfterAcceptedAt, p.AfterVersion
	return q, nil
}

func (a *API) recordQuery(w http.ResponseWriter, r *http.Request, count bool) (string, content.RecordQuery, bool) {
	values := r.URL.Query()
	q := content.RecordQuery{Order: content.RecordIDOrder}
	for k, v := range values {
		allowed := k == "corpus_id" || k == "accepted_after" || k == "accepted_before" || (!count && (k == "order" || k == "page_cursor" || k == "limit" || k == "corpus_ids" || k == "metadata" || k == "modality"))
		if !allowed || len(v) != 1 {
			writeError(w, publicerr.InvalidQuery, nil)
			return "", q, false
		}
	}
	corpusID := values.Get("corpus_id")
	if !count && values.Has("corpus_ids") {
		if values.Has("corpus_id") {
			writeError(w, publicerr.InvalidQuery, nil)
			return "", q, false
		}
		q.CorpusIDs = strings.Split(values.Get("corpus_ids"), ",")
		if len(q.CorpusIDs) > 16 {
			writeError(w, publicerr.InvalidQuery, nil)
			return "", q, false
		}
		sort.Strings(q.CorpusIDs)
		for i, id := range q.CorpusIDs {
			if id == "" || (i > 0 && id == q.CorpusIDs[i-1]) {
				writeError(w, publicerr.InvalidQuery, nil)
				return "", q, false
			}
		}
		corpusID = strings.Join(q.CorpusIDs, ",")
	}
	if corpusID == "" {
		writeError(w, publicerr.InvalidQuery, nil)
		return "", q, false
	}
	if len(q.CorpusIDs) == 0 {
		q.CorpusIDs = []string{corpusID}
	}
	if !count && values.Has("metadata") {
		raw := values.Get("metadata")
		if len(raw) > maxCatalogMetadataBytes {
			writeError(w, publicerr.InvalidQuery, nil)
			return "", q, false
		}
		filters, err := decodeCatalogMetadata(raw)
		if err != nil {
			writeError(w, publicerr.InvalidQuery, nil)
			return "", q, false
		}
		q.Metadata = filters
	}
	if values.Has("modality") {
		q.Modality = values.Get("modality")
		if q.Modality == "" || !content.ValidModality(q.Modality) {
			writeError(w, publicerr.InvalidQuery, nil)
			return "", q, false
		}
	}
	if values.Has("order") {
		q.Order = content.RecordOrder(values.Get("order"))
		if q.Order != content.RecordIDOrder && q.Order != content.AcceptedAtDesc {
			writeError(w, publicerr.InvalidQuery, nil)
			return "", q, false
		}
	}
	var ok bool
	if q.AcceptedAfter, ok = recordTime(w, values, "accepted_after"); !ok {
		return "", q, false
	}
	if q.AcceptedBefore, ok = recordTime(w, values, "accepted_before"); !ok {
		return "", q, false
	}
	if q.AcceptedAfter != nil && q.AcceptedBefore != nil && q.AcceptedAfter.After(*q.AcceptedBefore) {
		writeError(w, publicerr.InvalidQuery, nil)
		return "", q, false
	}
	return corpusID, q, true
}

const maxCatalogMetadataBytes = 262144

// decodeCatalogMetadata parses the metadata query parameter in a single pass.
// It applies the structural rules that the MetadataFilter schema adds on top of
// the shared corpus contract (unknown keys, explicit null, union member types)
// without a second unmarshal or per-predicate schema reflection.
// corpus.ValidateFilters still owns field names, scalar bounds, dates and
// uniqueness, so the accepted input set is unchanged.
func decodeCatalogMetadata(raw string) ([]corpus.MetadataFilter, error) {
	d := catalogMetadataDecoder{jsonScanner: jsonScanner{data: []byte(raw)}}
	d.skipWS()
	filters, err := d.parseFilters()
	if err != nil {
		return nil, err
	}
	d.skipWS()
	if d.pos != len(d.data) || len(filters) == 0 || corpus.ValidateFilters(filters) != nil {
		return nil, corpus.ErrInvalidFilter
	}
	return filters, nil
}

// catalogMetadataDecoder mirrors the MetadataFilter schema over the shared
// zero-copy JSON scanner. Dates stay as their raw strings so filter validation
// keeps rejecting comma fractions and out-of-range offsets.
type catalogMetadataDecoder struct {
	jsonScanner
}

func (d *catalogMetadataDecoder) parseFilters() ([]corpus.MetadataFilter, error) {
	if d.pos >= len(d.data) || d.data[d.pos] != '[' {
		return nil, corpus.ErrInvalidFilter
	}
	d.pos++
	d.skipWS()
	if d.pos < len(d.data) && d.data[d.pos] == ']' {
		return nil, corpus.ErrInvalidFilter
	}
	out := make([]corpus.MetadataFilter, 0, 4)
	for {
		f, err := d.parseFilter()
		if err != nil {
			return nil, err
		}
		if len(out) >= corpus.MaxMetadataFilters {
			return nil, corpus.ErrInvalidFilter
		}
		out = append(out, f)
		d.skipWS()
		if d.pos >= len(d.data) {
			return nil, corpus.ErrInvalidFilter
		}
		switch d.data[d.pos] {
		case ',':
			d.pos++
			d.skipWS()
		case ']':
			d.pos++
			return out, nil
		default:
			return nil, corpus.ErrInvalidFilter
		}
	}
}

func (d *catalogMetadataDecoder) parseFilter() (corpus.MetadataFilter, error) {
	if d.pos >= len(d.data) || d.data[d.pos] != '{' {
		return corpus.MetadataFilter{}, corpus.ErrInvalidFilter
	}
	d.pos++
	d.skipWS()
	if d.pos < len(d.data) && d.data[d.pos] == '}' {
		return corpus.MetadataFilter{}, corpus.ErrInvalidFilter
	}
	const (
		hasField uint8 = 1 << iota
		hasAnyOf
		hasGte
		hasLte
	)
	var (
		f          corpus.MetadataFilter
		seen       uint8
		conditions uint8
	)
	for {
		key, err := d.scanKey()
		if err != nil {
			return corpus.MetadataFilter{}, err
		}
		if err := d.expectColon(); err != nil {
			return corpus.MetadataFilter{}, err
		}
		switch string(key) {
		case "field":
			f.Field, err = d.decodeCatalogString()
			if err != nil {
				return corpus.MetadataFilter{}, err
			}
			seen |= hasField
		case "any_of":
			f.AnyOf, err = d.parseAnyOf()
			if err != nil {
				return corpus.MetadataFilter{}, err
			}
			conditions |= hasAnyOf
		case "gte":
			f.Gte, err = d.decodeCatalogString()
			if err != nil {
				return corpus.MetadataFilter{}, err
			}
			conditions |= hasGte
		case "lte":
			f.Lte, err = d.decodeCatalogString()
			if err != nil {
				return corpus.MetadataFilter{}, err
			}
			conditions |= hasLte
		default:
			return corpus.MetadataFilter{}, corpus.ErrInvalidFilter
		}
		d.skipWS()
		if d.pos >= len(d.data) {
			return corpus.MetadataFilter{}, corpus.ErrInvalidFilter
		}
		switch d.data[d.pos] {
		case ',':
			d.pos++
			d.skipWS()
		case '}':
			d.pos++
			if seen&hasField == 0 || conditions == 0 {
				return corpus.MetadataFilter{}, corpus.ErrInvalidFilter
			}
			return f, nil
		default:
			return corpus.MetadataFilter{}, corpus.ErrInvalidFilter
		}
	}
}

func (d *catalogMetadataDecoder) parseAnyOf() ([]any, error) {
	if d.pos >= len(d.data) || d.data[d.pos] != '[' {
		return nil, corpus.ErrInvalidFilter
	}
	d.pos++
	d.skipWS()
	if d.pos < len(d.data) && d.data[d.pos] == ']' {
		return nil, corpus.ErrInvalidFilter
	}
	out := make([]any, 0, 4)
	for {
		if d.pos >= len(d.data) {
			return nil, corpus.ErrInvalidFilter
		}
		if len(out) >= corpus.MaxFilterValues {
			return nil, corpus.ErrInvalidFilter
		}
		var elem any
		switch d.data[d.pos] {
		case '"':
			v, err := d.decodeCatalogString()
			if err != nil {
				return nil, err
			}
			elem = v
		case 't':
			if d.pos+4 > len(d.data) || string(d.data[d.pos:d.pos+4]) != "true" {
				return nil, corpus.ErrInvalidFilter
			}
			d.pos += 4
			elem = true
		case 'f':
			if d.pos+5 > len(d.data) || string(d.data[d.pos:d.pos+5]) != "false" {
				return nil, corpus.ErrInvalidFilter
			}
			d.pos += 5
			elem = false
		case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
			start := d.pos
			if err := d.skipNumber(); err != nil {
				return nil, err
			}
			n, err := strconv.ParseFloat(string(d.data[start:d.pos]), 64)
			if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
				return nil, corpus.ErrInvalidFilter
			}
			elem = n
		default:
			return nil, corpus.ErrInvalidFilter
		}
		out = append(out, elem)
		d.skipWS()
		if d.pos >= len(d.data) {
			return nil, corpus.ErrInvalidFilter
		}
		switch d.data[d.pos] {
		case ',':
			d.pos++
			d.skipWS()
		case ']':
			d.pos++
			return out, nil
		default:
			return nil, corpus.ErrInvalidFilter
		}
	}
}

// Go's layout parser also accepts a one-digit hour, comma fractions and
// out-of-range zone offsets. Require the RFC3339 shape before calendar parsing.
var recordTimestamp = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d{1,9})?(Z|[+-]([01]\d|2[0-3]):[0-5]\d)$`)

func recordTime(w http.ResponseWriter, values url.Values, key string) (*time.Time, bool) {
	if !values.Has(key) {
		return nil, true
	}
	value := values.Get(key)
	if !recordTimestamp.MatchString(value) {
		writeError(w, publicerr.InvalidQuery, nil)
		return nil, false
	}
	t, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		writeError(w, publicerr.InvalidQuery, nil)
		return nil, false
	}
	return &t, true
}

// listRecords serves independent authorized catalog pages. The default ID
// order is the resynchronization entry point; withdrawn Records are included.
func (a *API) listRecords(w http.ResponseWriter, r *http.Request, s corpus.Scope) {
	corpusID, query, ok := a.recordQuery(w, r, false)
	if !ok {
		return
	}
	values := r.URL.Query()
	if values.Has("page_cursor") && values.Get("page_cursor") == "" {
		writeError(w, publicerr.InvalidCursor, nil)
		return
	}
	limit, ok := pageLimit(w, values, 100, 100)
	if !ok {
		return
	}
	query.Limit = limit
	var exclusions []corpus.CorpusExclusion
	var router content.CatalogRouter
	if len(query.Metadata) > 0 || query.Modality != "" {
		router, _ = a.Retrieval.Routing.(content.CatalogRouter)
	}
	records, position, err := a.Content.BrowseRecordsAcross(r.Context(), s, query.CorpusIDs, query, router, func(routes map[string]content.CatalogCorpus) (content.RecordQuery, error) {
		var filterErr error
		query, exclusions, filterErr = a.catalogFilters(r.Context(), s, query, routes)
		if filterErr != nil {
			return query, filterErr
		}
		if !values.Has("page_cursor") {
			return query, nil
		}
		decoded, err := a.decodeRecordPage(values.Get("page_cursor"), corpusID, s, query)
		if errors.Is(err, errPageScope) {
			writeCatalogScopeError(w, query.CorpusIDs)
			return query, errResponseWritten
		}
		if err != nil {
			writeError(w, publicerr.InvalidCursor, nil)
			return query, errResponseWritten
		}
		return decoded, nil
	})
	if errors.Is(err, errResponseWritten) {
		return
	}
	if err != nil {
		writeError(w, err, publicerr.ContentUnavailable)
		return
	}
	page := transport.RecordPage{ExcludedCorpora: exclusionsToTransport(exclusions), Items: make([]transport.Record, 0, len(records))}
	for _, record := range records {
		page.Items = append(page.Items, recordToTransport(record))
	}
	if position != nil {
		p := recordPage{Version: 3, FilterScope: catalogFilterScope(query), Corpus: corpusID, Scope: scopeDigest(s), After: position.RecordID, Order: query.Order, AcceptedAfter: query.AcceptedAfter, AcceptedBefore: query.AcceptedBefore}
		if query.Order == content.AcceptedAtDesc {
			p.AfterAcceptedAt = position.AcceptedAt
		}
		var next string
		if position.VersionID != "" && (len(query.Metadata) > 0 || query.Modality != "") {
			p.Version, p.AfterVersion = 4, position.VersionID
			p.Bucket = catalogBucket(p.Order, p.AfterAcceptedAt)
			next, _ = pagetoken.Seal(a.CursorKey, recordPageDomain, p)
		} else {
			next = a.encodeRecordPage(p)
		}
		page.NextPageCursor = &next
	}
	send(w, 200, page)
}

func catalogBucket(order content.RecordOrder, at *time.Time) string {
	if order == content.RecordIDOrder {
		return "id"
	}
	if at == nil {
		return "undated"
	}
	return "dated"
}

func (a *API) countRecords(w http.ResponseWriter, r *http.Request, s corpus.Scope) {
	corpusID, query, ok := a.recordQuery(w, r, true)
	if !ok {
		return
	}
	count, err := a.Content.RecordCount(r.Context(), s, corpusID, query)
	if err != nil {
		writeError(w, err, publicerr.ContentUnavailable)
		return
	}
	send(w, 200, count)
}

func catalogFilterScope(q content.RecordQuery) string {
	if len(q.Metadata) == 0 && q.Modality == "" {
		return ""
	}
	raw, _ := json.Marshal(struct {
		Metadata []corpus.MetadataFilter
		Routes   []content.CatalogFilterRoute
		Modality string `json:",omitempty"`
	}{q.Metadata, q.FilterRoutes, q.Modality})
	return content.Hash(raw)
}
func (a *API) catalogFilters(ctx context.Context, s corpus.Scope, q content.RecordQuery, routes map[string]content.CatalogCorpus) (content.RecordQuery, []corpus.CorpusExclusion, error) {
	if len(q.Metadata) == 0 && q.Modality == "" {
		return q, nil, nil
	}
	if a.Retrieval.Routing == nil {
		if len(q.Metadata) == 0 {
			return q, nil, nil
		}
		return q, nil, publicerr.ContentUnavailable
	}
	generations, errs := a.routedGenerations(ctx, s.Organization, q.CorpusIDs, routes)
	q, excluded, routeErr := resolveCatalogFilters(q, generations, errs)
	if corpus.FiltersPersons(q.Metadata) {
		if err := a.requireCatalogPersons(ctx, s.Organization, q.FilterRoutes); err != nil {
			return q, nil, err
		}
	}
	return q, excluded, routeErr
}

func resolveCatalogFilters(q content.RecordQuery, generations []content.Generation, errs []error) (content.RecordQuery, []corpus.CorpusExclusion, error) {
	var excluded []corpus.CorpusExclusion
	fields := corpus.FieldNames(q.Metadata)
	for i, id := range q.CorpusIDs {
		g := generations[i]
		if errs[i] != nil {
			return q, nil, publicerr.ContentUnavailable
		}
		filters, missing, err := corpus.ResolveFilters(q.Metadata, g.Fields)
		if err != nil {
			return q, nil, err
		}
		if len(missing) > 0 {
			excluded = append(excluded, corpus.CorpusExclusion{CorpusID: id, Fields: missing})
			continue
		}
		if len(filters) > 0 && !g.ProjectsFilter(fields...) {
			return q, nil, publicerr.MetadataFilterUnavailable
		}
		q.FilterRoutes = append(q.FilterRoutes, content.CatalogFilterRoute{CorpusID: id, GenerationID: g.ID, Generation: g, Filters: filters})
	}
	return q, excluded, nil
}
func exclusionsToTransport(excluded []corpus.CorpusExclusion) *[]transport.CorpusExclusion {
	if len(excluded) == 0 {
		return nil
	}
	out := make([]transport.CorpusExclusion, len(excluded))
	for i, e := range excluded {
		out[i] = transport.CorpusExclusion{CorpusId: e.CorpusID, Fields: e.Fields}
	}
	return &out
}

func writeCatalogScopeError(w http.ResponseWriter, ids []string) {
	status, body := errorResponse(publicerr.CursorScopeChanged, nil)
	values := url.Values{}
	if len(ids) == 1 {
		values.Set("corpus_id", ids[0])
	} else {
		values.Set("corpus_ids", strings.Join(ids, ","))
	}
	resync := "/v0/records?" + values.Encode()
	body.ResyncUrl = &resync
	body.Message += "; resynchronize"
	send(w, status, body)
}

// decodeCatalogString keeps encoding/json's replacement of invalid UTF-8 so
// the scanner accepts exactly the strings the previous decoder accepted.
func (d *catalogMetadataDecoder) decodeCatalogString() (string, error) {
	s, err := d.decodeString()
	if err != nil || utf8.ValidString(s) {
		return s, err
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		b.WriteRune(r)
	}
	return b.String(), nil
}
