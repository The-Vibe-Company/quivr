package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
)

var _ content.FacetReader = RecordStore{}

// CountFacets aggregates current eligible Record Versions in one statement,
// so every field sees the same snapshot. Arrays count documents, not members.
func (s RecordStore) CountFacets(ctx context.Context, org string, q content.FacetQuery) ([]content.Facet, error) {
	if err := q.ResolveModality(); err != nil {
		return nil, err
	}
	if len(q.Records.FilterRoutes) == 0 || len(q.Fields) == 0 {
		return decodeFacets(q.Fields, make([][]rawBucket, len(q.Fields)))
	}
	db := database(ctx, s.Pool)
	pool, ownTransaction := db.(*pgxpool.Pool)
	if ownTransaction {
		// A transaction of its own carries the planner settings; inside a
		// caller's transaction they would outlive this read.
		tx, err := pool.BeginTx(ctx, pgx.TxOptions{
			BeginQuery: "BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY; " + customFacetPlansSQL,
		})
		if err != nil {
			return nil, err
		}
		defer tx.Rollback(context.WithoutCancel(ctx))
		db = tx
	}
	if q.UsesPersons() {
		if err := requireCatalogPersons(ctx, db, org, q.Records.FilterRoutes); err != nil {
			return nil, err
		}
	}
	sql, args, indexed, err := planFacetRows(ctx, db, pool, org, q, "")
	if err != nil {
		return nil, err
	}
	counted, err := scanFacetRowsWithHashJoins(ctx, db, len(q.Fields), sql, args, indexed && ownTransaction)
	if err != nil {
		return nil, err
	}
	return decodeFacets(q.Fields, counted)
}

// rawBucket keeps PostgreSQL's JSON text of a value: ties order by it.
type rawBucket struct {
	Value json.RawMessage `json:"v"`
	Count int64           `json:"n"`
}

func decodeFacets(fields []content.FacetField, counted [][]rawBucket) ([]content.Facet, error) {
	out := make([]content.Facet, len(fields))
	for i, f := range fields {
		buckets := make([]content.FacetBucket, len(counted[i]))
		for j, raw := range counted[i] {
			b := content.FacetBucket{Count: raw.Count}
			if err := json.Unmarshal(raw.Value, &b.Value); err != nil {
				return nil, err
			}
			buckets[j] = b
		}
		out[i] = content.Facet{Field: f.Field, Buckets: buckets}
	}
	return out, nil
}

// facetRows counts each field's buckets; below, when set, keeps only Records
// whose ID sorts under it: a uniform sample, since Record IDs are hashes.
func facetRows(ctx context.Context, db querier, org string, q content.FacetQuery, below string) ([][]rawBucket, error) {
	pool, _ := db.(*pgxpool.Pool)
	sql, args, _, err := planFacetRows(ctx, db, pool, org, q, below)
	if err != nil {
		return nil, err
	}
	return scanFacetRows(ctx, db, len(q.Fields), sql, args)
}

// planFacetRows picks the statement that counts a query. The third result
// reports a full scan of the filter-values index, which wants hash joins.
//
// Only a count over every Record reads the filter values. A sample of about
// 15 000 Records is read from projection_metadata instead: finding those
// Records' values in the filter-values table takes one index probe for each
// field of each Record, many times the work of reading their metadata rows.
func planFacetRows(ctx context.Context, db querier, pool *pgxpool.Pool, org string, q content.FacetQuery, below string) (string, []any, bool, error) {
	if len(q.Records.FilterRoutes) == 0 || len(q.Fields) == 0 {
		return "", nil, false, nil
	}
	if below == "" {
		from, err := facetPostingSource(ctx, db, pool, org, q)
		if err != nil {
			return "", nil, false, err
		}
		switch from {
		case compactPostings:
			sql, args := compactFacetRowsSQL(ctx, org, q)
			return sql, args, false, nil
		case legacyPostings:
			sql, args := filterValuesFacetRowsSQL(ctx, org, q, below)
			return sql, args, true, nil
		}
	}
	sql, args := facetRowsSQL(ctx, org, q, below)
	return sql, args, false, nil
}

// customFacetPlansSQL plans each facet statement for the values it is given. The
// connection pool prepares statements, and from its sixth run of one the
// server may keep a generic plan: it knows neither the Corpus, the field nor
// how few Records a sample keeps, so it estimates every count as small, and
// the nested-loop plans it chooses read a field one index probe at a time.
const customFacetPlansSQL = `SELECT set_config('plan_cache_mode','force_custom_plan',true),set_config('jit','off',true)`

// hashJoinsOnlySQL makes the planner join with hashes for the rest of the
// transaction. The filter-values index holds one row for each field of each
// Record, and the planner takes a field's rows for a handful: it estimates
// the dates index at about a hundredth of its rows, then joins every one of a
// million rows to its Record and Version by index probes. Such a count reads
// every current Record, so hashing the Records once is always the cheaper way.
const hashJoinsOnlySQL = `SELECT set_config('enable_nestloop','off',true)`

func hashJoinsOnly(ctx context.Context, tx querier) error {
	_, err := tx.Exec(ctx, hashJoinsOnlySQL)
	return err
}

type batchQuerier interface {
	querier
	SendBatch(ctx context.Context, b *pgx.Batch) pgx.BatchResults
}

// scanFacetRowsWithHashJoins pipelines hashJoinsOnly with the facet count in
// one pgx.Batch when hashJoins is requested on a batch-capable transaction.
// Transaction-level timeouts (statement_timeout and any session lock_timeout)
// are already in force before this batch, so both cold-connection parse-time
// lock acquisition and warm execution preserve 55P03 and 57014 classification.
func scanFacetRowsWithHashJoins(ctx context.Context, db querier, fields int, sql string, args []any, hashJoins bool) ([][]rawBucket, error) {
	if sql == "" {
		return make([][]rawBucket, fields), nil
	}
	if !hashJoins {
		return scanFacetRows(ctx, db, fields, sql, args)
	}
	if batcher, ok := db.(batchQuerier); ok {
		return scanFacetRowsBatched(ctx, batcher, fields, sql, args)
	}
	if err := hashJoinsOnly(ctx, db); err != nil {
		return nil, err
	}
	return scanFacetRows(ctx, db, fields, sql, args)
}

func scanFacetRowsBatched(ctx context.Context, db batchQuerier, fields int, sql string, args []any) ([][]rawBucket, error) {
	batch := &pgx.Batch{}
	batch.Queue(hashJoinsOnlySQL)
	batch.Queue(sql, args...)
	results := db.SendBatch(ctx, batch)
	defer results.Close()
	if _, err := results.Exec(); err != nil {
		return nil, err
	}
	rows, err := results.Query()
	if err != nil {
		return nil, err
	}
	out, err := readFacetRows(rows, fields)
	if err != nil {
		return nil, err
	}
	if err = results.Close(); err != nil {
		return nil, err
	}
	return out, nil
}

func scanFacetRows(ctx context.Context, db querier, fields int, sql string, args []any) ([][]rawBucket, error) {
	if sql == "" {
		return make([][]rawBucket, fields), nil
	}
	rows, err := db.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return readFacetRows(rows, fields)
}

func readFacetRows(rows pgx.Rows, fields int) ([][]rawBucket, error) {
	defer rows.Close()
	out := make([][]rawBucket, fields)
	for rows.Next() {
		var i int
		var raw []byte
		b := rawBucket{}
		if err := rows.Scan(&i, &raw, &b.Count); err != nil {
			return nil, err
		}
		b.Value = raw
		out[i] = append(out[i], b)
	}
	rows.Close()
	return out, rows.Err()
}

// canUseFilterValuesFacets reports whether a query can aggregate directly from
// projection_metadata_filter_values instead of detoasting projection_metadata.data.
// Only string, string_array and datetime fields without datetime range
// predicates use the index-only path so timestamp parsing and microsecond
// bounds keep exact parity. A datetime field is bucketed from the epoch
// milliseconds stored at publication: projections keep it as a strict
// millisecond RFC 3339 instant (corpus.FilterDate), which that column holds
// for every row, so no value is lost by reading the column instead of the JSON.
// A stored value that is no such instant has no epoch: the index leaves it
// out of the count, where reading the JSON would fail the whole count.
func canUseFilterValuesFacets(q content.FacetQuery) bool {
	if len(q.Fields) == 0 || len(q.Records.FilterRoutes) == 0 {
		return false
	}
	for _, f := range q.Fields {
		if f.Type != "string" && f.Type != "string_array" && f.Type != "datetime" {
			return false
		}
	}
	for _, route := range q.Records.FilterRoutes {
		for _, rf := range route.Filters {
			if rf.Gte != "" || rf.Lte != "" || len(rf.AnyOf) == 0 {
				return false
			}
		}
	}
	return true
}

// Index validity can be reused briefly. The pending marker must still be
// read in the query's snapshot: a publisher can leave a row unindexed while
// another transaction is building or replacing a managed index.
const filterIndexReadyTTL = 30 * time.Second
const filterIndexCacheLimit = 1024

type filterIndexKey struct {
	pool       *pgxpool.Pool
	org        string
	generation string
}

var filterIndexReadiness = struct {
	sync.Mutex
	expires map[filterIndexKey]time.Time
}{expires: make(map[filterIndexKey]time.Time)}

const filterIndexesValidSQL = `(SELECT count(*)=4 FROM pg_index WHERE indexrelid IN
 (to_regclass('projection_metadata_filter_source'),to_regclass('projection_metadata_filter_values_lookup'),
  to_regclass('projection_metadata_filter_dates_lookup'),to_regclass('projection_metadata_filter_pending')) AND indisvalid)`

const noPendingFilterValuesSQL = `NOT EXISTS(SELECT FROM projection_metadata
 WHERE organization=$1 AND generation_id=ANY($2::text[]) AND NOT filter_indexed)`

func filterValuesReady(ctx context.Context, db querier, org string, routes []content.CatalogFilterRoute, transactionPool ...*pgxpool.Pool) (bool, error) {
	pool, _ := db.(*pgxpool.Pool)
	if len(transactionPool) > 0 {
		pool = transactionPool[0]
	}
	return checkFilterValuesReady(pool, org, routes, func(sql string, args []any, dest ...any) error {
		return db.QueryRow(ctx, sql, args...).Scan(dest...)
	})
}

func checkFilterValuesReady(pool *pgxpool.Pool, org string, routes []content.CatalogFilterRoute, scan func(string, []any, ...any) error) (bool, error) {
	gens := make([]string, 0, len(routes))
	for _, r := range routes {
		gens = append(gens, r.GenerationID)
	}
	now := time.Now()
	cached := pool != nil
	if cached {
		filterIndexReadiness.Lock()
		for _, gen := range gens {
			if !now.Before(filterIndexReadiness.expires[filterIndexKey{pool, org, gen}]) {
				cached = false
				break
			}
		}
		filterIndexReadiness.Unlock()
	}
	var noPending bool
	if cached {
		err := scan("SELECT "+noPendingFilterValuesSQL, []any{org, gens}, &noPending)
		return noPending, err
	}
	var valid bool
	err := scan(`SELECT valid, CASE WHEN valid THEN `+noPendingFilterValuesSQL+` ELSE false END
 FROM (SELECT `+filterIndexesValidSQL+` AS valid OFFSET 0) indexes`, []any{org, gens}, &valid, &noPending)
	if err == nil && valid && pool != nil {
		filterIndexReadiness.Lock()
		if len(filterIndexReadiness.expires)+len(gens) > filterIndexCacheLimit {
			clear(filterIndexReadiness.expires)
		}
		for _, gen := range gens {
			filterIndexReadiness.expires[filterIndexKey{pool, org, gen}] = now.Add(filterIndexReadyTTL)
		}
		filterIndexReadiness.Unlock()
	}
	return valid && noPending, err
}

type facetPostingStore uint8

const (
	projectionJSON facetPostingStore = iota
	legacyPostings
	compactPostings
)

// A ready scope and its publication markers are read in the same snapshot as
// the consumer. If some routes are still pending and any route has retired its
// legacy rows, the canonical JSON projection can answer for all routes.
// A missing scope with no pending sources contributes zero postings.
const compactFacetStatusSelectSQL = `SELECT EXISTS(SELECT FROM facet_legacy_retirement) AND coalesce(bool_and(NOT coalesce(s.compact_unavailable,false) AND NOT EXISTS(
 SELECT FROM projection_metadata pm WHERE pm.organization=$1 AND pm.generation_id=route.generation_id AND NOT pm.compact_indexed)),false),
 coalesce(bool_or(s.legacy_retired),false) OR EXISTS(SELECT FROM facet_legacy_retirement WHERE retired)`

const compactFacetStatusScopeSQL = ` LEFT JOIN facet_scopes s ON (s.organization,s.corpus_id,s.generation_id)=($1,route.corpus_id,route.generation_id)`

const compactFacetStatusSQL = compactFacetStatusSelectSQL + ` FROM unnest($2::text[],$3::text[]) route(corpus_id,generation_id)` + compactFacetStatusScopeSQL

func facetPostingStatus(org string, routes []content.CatalogFilterRoute, scan func(string, []any, ...any) error) (ready, retired bool, err error) {
	corpora, generations := make([]string, len(routes)), make([]string, len(routes))
	for i, r := range routes {
		corpora[i], generations[i] = r.CorpusID, r.GenerationID
	}
	err = scan(compactFacetStatusSQL, []any{org, corpora, generations}, &ready, &retired)
	return
}

func facetPostingSource(ctx context.Context, db querier, pool *pgxpool.Pool, org string, q content.FacetQuery) (facetPostingStore, error) {
	for _, f := range q.Fields {
		switch f.Type {
		case "string", "string_array", "datetime", "number", "boolean":
		default:
			return projectionJSON, nil
		}
	}
	for _, route := range q.Records.FilterRoutes {
		for _, f := range route.Filters {
			if f.NumberRange != nil {
				return projectionJSON, nil
			}
		}
	}
	ready, retired, err := facetPostingStatus(org, q.Records.FilterRoutes, func(sql string, args []any, dest ...any) error {
		return db.QueryRow(ctx, sql, args...).Scan(dest...)
	})
	if err != nil {
		return projectionJSON, err
	}
	if ready {
		return compactPostings, nil
	}
	if !retired && canUseFilterValuesFacets(q) {
		legacy, err := filterValuesReady(ctx, db, org, q.Records.FilterRoutes, pool)
		if legacy {
			return legacyPostings, nil
		}
		return projectionJSON, err
	}
	return projectionJSON, nil
}

// compactFilterValues matches dictionary entries in a field. The caller can
// use the integer IDs to scan an anchor or probe a known Version's postings.
func compactFilterValues(f corpus.TypedFilter, bind func(any) string) string {
	where := "f.field=" + bind(f.Field) + "::text"
	if len(f.AnyOf) > 0 {
		values := make([]string, len(f.AnyOf))
		for i, value := range f.AnyOf {
			raw, _ := json.Marshal(value)
			values[i] = string(raw)
		}
		// Repeated AnyOf values describe the same membership. Keep bound
		// dictionary probes independent of duplicate request values.
		slices.Sort(values)
		values = slices.Compact(values)
		if len(values) == 1 {
			where += " AND d.value=" + bind(values[0]) + "::jsonb"
		} else {
			where += " AND d.value=ANY(" + bind(values) + "::text[]::jsonb[])"
		}
	}
	if f.Gte != "" {
		where += " AND d.date_epoch_ms>=projection_metadata_filter_epoch(" + bind(f.Gte) + ")"
	}
	if f.Lte != "" {
		where += " AND d.date_epoch_ms<=projection_metadata_filter_epoch(" + bind(f.Lte) + ")"
	}
	return where
}

const compactFilterFrom = ` FROM facet_fields f JOIN facet_values d USING (scope_id,field_id)
 JOIN facet_postings p USING (scope_id,field_id,val_id)`

func compactVersionFilter(f corpus.TypedFilter, versionAlias string, bind func(any) string) string {
	return `EXISTS (SELECT 1` + compactFilterFrom + ` WHERE (p.scope_id,p.version_int)=(` + versionAlias +
		`.scope_id,` + versionAlias + `.version_int) AND ` + compactFilterValues(f, bind) + `) `
}

func compactFacetRowsSQL(ctx context.Context, org string, q content.FacetQuery) (string, []any) {
	args := []any{org, q.Records.CorpusIDs}
	bind := func(v any) string { args = append(args, v); return fmt.Sprintf("$%d", len(args)) }
	where := facetRecordPredicates(ctx, q, "", &args)
	routes := make([]string, 0, len(q.Records.FilterRoutes))
	filtered := false
	for _, route := range q.Records.FilterRoutes {
		filtered = filtered || len(route.Filters) > 0
		scope := `(SELECT scope_id FROM facet_scopes WHERE (organization,corpus_id,generation_id)=($1,` +
			bind(route.CorpusID) + "," + bind(route.GenerationID) + "))"
		conds := []string{"fv.scope_id=" + scope}
		for _, f := range route.Filters {
			// Build the matching posting IDs once per filter. The planner can
			// start with a selective dictionary value before visiting Records.
			conds = append(conds, "fv.version_int IN (SELECT p.version_int"+compactFilterFrom+
				" WHERE p.scope_id="+scope+" AND "+compactFilterValues(f, bind)+")")
		}
		routes = append(routes, "SELECT fv.scope_id,fv.version_id,fv.version_int FROM facet_versions fv WHERE "+strings.Join(conds, " AND "))
	}
	fields := make([]string, len(q.Fields))
	for i, f := range q.Fields {
		fields[i] = f.Field
	}
	// Aggregate integer keys first. Decode the dictionary only once per
	// distinct value before merging buckets across scopes and calendar periods.
	eligible := "NOT MATERIALIZED"
	if q.Records.Modality != "" && !filtered {
		// Membership can inspect several passages. Evaluate it once per
		// eligible Record, before fanning out to that Record's facet values.
		eligible = "MATERIALIZED"
	}
	sql := `WITH eligible AS ` + eligible + ` (
 SELECT records.corpus_id,records.current_version_id FROM records
 JOIN record_versions v ON (v.organization,v.id)=(records.organization,records.current_version_id)
 WHERE ` + where + `
 ), routed_versions AS (` + strings.Join(routes, " UNION ALL ") + `
 ), integer_counts AS (
 SELECT p.scope_id,p.field_id,p.val_id,count(*) AS documents
 FROM routed_versions fv JOIN facet_scopes s USING (scope_id)
 JOIN eligible e ON (e.corpus_id,e.current_version_id)=(s.corpus_id,fv.version_id)
 JOIN facet_postings p USING (scope_id,version_int)
 JOIN facet_fields f USING (scope_id,field_id)
 WHERE f.field=ANY(` + bind(fields) + `::text[])
 GROUP BY p.scope_id,p.field_id,p.val_id
 ), counted AS (
 SELECT f.field,d.value,CASE WHEN d.date_epoch_ms BETWEEN ` + fmt.Sprint(minFacetEpochMS) + ` AND ` + fmt.Sprint(maxFacetEpochMS) + `
 THEN (d.date_epoch_ms+` + fmt.Sprint(-minFacetEpochMS) + `)/86400000 END AS day,ic.documents
 FROM integer_counts ic JOIN facet_fields f USING (scope_id,field_id) JOIN facet_values d USING (scope_id,field_id,val_id)
 ),`
	sql += rankedFacetBuckets(q.Fields, "NOT spec.is_date OR c.day IS NOT NULL", bind)
	return sql, args
}

func filterValuesFacetRowsSQL(ctx context.Context, org string, q content.FacetQuery, below string) (string, []any) {
	args := []any{org, q.Records.CorpusIDs}
	bind := func(v any) string { args = append(args, v); return fmt.Sprintf("$%d", len(args)) }
	records, values := filterValuesScope(ctx, q, below, &args)
	if len(q.Fields) > 1 {
		return filterValuesFieldsSQL(q.Fields, records, values, &args), args
	}

	f := q.Fields[0]
	where := records + " AND " + values + " AND fv.field=" + bind(f.Field) + "::text"
	// record_versions stays joined: eligibleVersionSQL reads v.baseline_ready
	// and v.quarantined, which no other table holds.
	const from = ` FROM projection_metadata_filter_values fv` +
		` JOIN records ON records.organization=fv.organization AND records.corpus_id=fv.corpus_id AND records.current_version_id=fv.version_id` +
		` JOIN record_versions v ON v.organization=records.organization AND v.id=records.current_version_id` +
		` WHERE `
	if f.Type == "datetime" {
		// Count per UTC day first, in integers, straight from the dates index:
		// a day, month or year bucket is a whole number of days, so converting
		// the few distinct days afterwards gives the same buckets as truncating
		// every instant, and a million dates never go through timestamp code.
		// Epochs outside years 1-9999 cannot be formatted as a bucket.
		where += " AND " + filterDatesSQL
		interval := bind(f.Interval)
		limit := bind(f.Limit)
		sql := `SELECT idx,value,count FROM (SELECT ` + bind(0) + `::int AS idx,bucket.value AS value,sum(bucket.documents)::bigint AS count FROM (SELECT ` +
			`to_jsonb(to_char(date_trunc(` + interval + `::text,(date '0001-01-01'+days.day::int)::timestamp),'YYYY-MM-DD"T"HH24:MI:SS"Z"')) AS value,days.documents` +
			` FROM (SELECT ` + filterDaySQL + ` AS day,count(*) AS documents` + from + where + ` GROUP BY 1) days) bucket` +
			` GROUP BY bucket.value ORDER BY count DESC,bucket.value::text COLLATE "C" LIMIT ` + limit + `) counted ORDER BY value::text COLLATE "C"`
		return sql, args
	}
	sql := `SELECT ` + bind(0) + `::int AS idx,fv.value AS value,count(*)::bigint AS count` + from + where +
		` GROUP BY fv.value ORDER BY count DESC,fv.value::text COLLATE "C" LIMIT ` + bind(f.Limit)
	return sql, args
}

// The UTC day of a filter date, counted from 0001-01-01, and the dates that
// can be formatted as a bucket.
var (
	filterDaySQL   = fmt.Sprintf("(fv.date_epoch_ms+%d)/86400000", -minFacetEpochMS)
	filterDatesSQL = fmt.Sprintf("fv.date_epoch_ms IS NOT NULL AND fv.date_epoch_ms BETWEEN %d AND %d", minFacetEpochMS, maxFacetEpochMS)
)

// filterValuesScope returns the predicates a filter-values count shares by
// every field: those on the Records it counts (alias records, joined with
// their current Version v), and those on the filter values (alias fv) that
// route each Corpus to its generation and keep its AnyOf filters.
func filterValuesScope(ctx context.Context, q content.FacetQuery, below string, args *[]any) (records, values string) {
	bind := func(v any) string { *args = append(*args, v); return fmt.Sprintf("$%d", len(*args)) }
	records = facetRecordPredicates(ctx, q, below, args)

	branches := make([]string, 0, len(q.Records.FilterRoutes))
	for _, route := range q.Records.FilterRoutes {
		conds := []string{
			"fv.corpus_id=" + bind(route.CorpusID),
			"fv.generation_id=" + bind(route.GenerationID),
		}
		for _, rf := range route.Filters {
			rawVals := make([]string, 0, len(rf.AnyOf))
			for _, v := range rf.AnyOf {
				raw, _ := json.Marshal(v)
				rawVals = append(rawVals, string(raw))
			}
			conds = append(conds, "EXISTS(SELECT 1 FROM projection_metadata_filter_values mf WHERE mf.organization=fv.organization AND mf.corpus_id=fv.corpus_id AND mf.generation_id=fv.generation_id AND mf.version_id=fv.version_id AND mf.field="+bind(rf.Field)+"::text AND mf.value=ANY("+bind(rawVals)+"::text[]::jsonb[]))")
		}
		branches = append(branches, "("+strings.Join(conds, " AND ")+")")
	}
	values = "fv.organization=$1 AND (" + strings.Join(branches, " OR ") + ")"
	return records, values
}

func facetRecordPredicates(ctx context.Context, q content.FacetQuery, below string, args *[]any) string {
	bind := func(v any) string { *args = append(*args, v); return fmt.Sprintf("$%d", len(*args)) }
	rangeQuery := q.Records
	rangeQuery.Metadata = nil
	where := catalogRange(rangeQuery, args) + visibilityPredicate(ctx, args, "records")
	if len(q.SourceNamespaces) > 0 {
		where += " AND records.namespace=ANY(" + bind(q.SourceNamespaces) + "::text[])"
	}
	if below != "" {
		where += ` AND records.id COLLATE "C" >= ` + bind(recordIDPrefix) + ` AND records.id COLLATE "C" < ` + bind(below)
	}
	return where + " AND " + strings.ReplaceAll(eligibleVersionSQL, "r.", "records.") + catalogModality(q.Records.Modality, true)
}

// filterValuesFieldsSQL counts several fields in one statement. The filter
// values of every field, read from the values index and, for dates, from the
// dates index, join the eligible Records and their Versions once: a statement
// per field would hash every current Record and Version once per field.
// Each field then keeps its buckets as its own statement would: the most
// frequent first, ties by JSON text in byte order, date periods in time order.
func filterValuesFieldsSQL(fields []content.FacetField, records, values string, args *[]any) string {
	bind := func(v any) string { *args = append(*args, v); return fmt.Sprintf("$%d", len(*args)) }
	var plain, dated []string
	for _, f := range fields {
		if f.Type == "datetime" {
			dated = append(dated, f.Field)
		} else {
			plain = append(plain, f.Field)
		}
	}
	// A value row has no day and a date row no value, so one field counted as
	// both keeps two sets of buckets.
	arms := []string{}
	if len(plain) > 0 {
		arms = append(arms, `SELECT fv.organization,fv.corpus_id,fv.version_id,fv.field,NULL::bigint AS day,fv.value FROM projection_metadata_filter_values fv WHERE `+
			values+` AND fv.field=ANY(`+bind(plain)+`::text[])`)
	}
	if len(dated) > 0 {
		arms = append(arms, `SELECT fv.organization,fv.corpus_id,fv.version_id,fv.field,`+filterDaySQL+` AS day,NULL::jsonb AS value FROM projection_metadata_filter_values fv WHERE `+
			values+` AND fv.field=ANY(`+bind(dated)+`::text[]) AND `+filterDatesSQL)
	}
	return `WITH counted AS MATERIALIZED (SELECT fv.field,fv.day,fv.value,count(*) AS documents FROM (` + strings.Join(arms, " UNION ALL ") + `) fv` +
		` JOIN records ON records.organization=fv.organization AND records.corpus_id=fv.corpus_id AND records.current_version_id=fv.version_id` +
		` JOIN record_versions v ON v.organization=records.organization AND v.id=records.current_version_id` +
		` WHERE ` + records + ` GROUP BY 1,2,3),` +
		rankedFacetBuckets(fields, "(c.day IS NOT NULL)=spec.is_date", bind)
}

func rankedFacetBuckets(fields []content.FacetField, dayPredicate string, bind func(any) string) string {
	idx, names, isDate, units, limits := make([]int, len(fields)), make([]string, len(fields)), make([]bool, len(fields)), make([]string, len(fields)), make([]int, len(fields))
	for i, f := range fields {
		idx[i], names[i], isDate[i], units[i], limits[i] = i, f.Field, f.Type == "datetime", "day", f.Limit
		if isDate[i] {
			units[i] = f.Interval
		}
	}
	return ` buckets AS (SELECT spec.idx,spec.is_date,spec.lim,CASE WHEN spec.is_date THEN to_jsonb(to_char(date_trunc(spec.unit,(date '0001-01-01'+c.day::int)::timestamp),'YYYY-MM-DD"T"HH24:MI:SS"Z"')) ELSE c.value END AS value,sum(c.documents)::bigint AS count` +
		` FROM unnest(` + bind(idx) + `::int[],` + bind(names) + `::text[],` + bind(isDate) + `::bool[],` + bind(units) + `::text[],` + bind(limits) + `::int[]) spec(idx,field,is_date,unit,lim)` +
		` JOIN counted c ON c.field=spec.field AND (` + dayPredicate + `) GROUP BY 1,2,3,4)` +
		` SELECT idx,value,count FROM (SELECT b.idx,b.is_date,b.value,b.count,b.lim,row_number() OVER (PARTITION BY b.idx ORDER BY b.count DESC,b.value::text COLLATE "C") AS rank FROM buckets b) ranked` +
		` WHERE rank<=lim ORDER BY idx,CASE WHEN is_date THEN value::text END COLLATE "C",count DESC,value::text COLLATE "C"`
}

// Epoch milliseconds of 0001-01-01T00:00:00Z and 9999-12-31T23:59:59.999Z.
const (
	minFacetEpochMS = -62135596800000
	maxFacetEpochMS = 253402300799999
)

func facetRowsSQL(ctx context.Context, org string, q content.FacetQuery, below string) (string, []any) {
	args := []any{org, q.Records.CorpusIDs}
	bind := func(v any) string { args = append(args, v); return fmt.Sprintf("$%d", len(args)) }
	where := facetRecordPredicates(ctx, q, below, &args)
	where += " AND (" + metadataRouteConditions(q.Records, &args) + ")"

	columns := make([]string, 0, len(q.Fields))
	dateFields := []int{}
	for i, f := range q.Fields {
		column := fmt.Sprintf("f%d", i)
		raw := "pm.data -> " + bind(f.Field) + "::text"
		expr := "NULLIF(" + raw + ",'null'::jsonb)"
		if f.Type == "datetime" {
			// Truncate timestamps to their UTC calendar bucket before grouping
			// so distinct millisecond instants collapse to days/months/years.
			intervalArg := bind(f.Interval)
			expr = "CASE WHEN " + raw + " IS NOT NULL AND " + raw + " <> 'null'::jsonb THEN to_jsonb(to_char(date_trunc(" + intervalArg + "::text,(" + raw + " #>> '{}')::timestamptz AT TIME ZONE 'UTC'),'YYYY-MM-DD\"T\"HH24:MI:SS\"Z\"')) END"
			dateFields = append(dateFields, i)
		}
		columns = append(columns, expr+" AS "+column)
	}

	const baseFrom = ` FROM records
 JOIN record_versions v ON v.organization=records.organization AND v.id=records.current_version_id
 JOIN projection_metadata pm ON pm.organization=records.organization AND pm.version_id=v.id
 WHERE `

	var sql string
	if len(q.Fields) == 1 {
		// A single field aggregates directly in a parallel scan without
		// materializing intermediate rows. Build exactly one branch so every
		// bound placeholder is referenced in the SQL.
		f := q.Fields[0]
		var branch string
		if f.Type == "string_array" {
			// Count equal arrays first so repeated arrays deduplicate once.
			branch = "(SELECT " + bind(0) + "::int AS idx,member.value AS value,sum(grouped.documents)::bigint AS count FROM (SELECT m.f0 AS raw_value,count(*) AS documents FROM matched m WHERE m.f0 IS NOT NULL GROUP BY 1) grouped CROSS JOIN LATERAL (SELECT DISTINCT value FROM jsonb_array_elements(grouped.raw_value)) member GROUP BY 2 ORDER BY count DESC,member.value::text COLLATE \"C\" LIMIT " + bind(f.Limit) + ")"
		} else {
			branch = "(SELECT " + bind(0) + "::int AS idx,m.f0 AS value,count(*)::bigint AS count FROM matched m WHERE m.f0 IS NOT NULL GROUP BY 2 ORDER BY count DESC,m.f0::text COLLATE \"C\" LIMIT " + bind(f.Limit) + ")"
		}
		sql = "WITH matched AS NOT MATERIALIZED (SELECT " + columns[0] + baseFrom + where + ") SELECT idx,value,count FROM " + branch + " counted ORDER BY idx,CASE WHEN idx=ANY(" + bind(dateFields) + `::int[]) THEN value::text END COLLATE "C",count DESC,value::text COLLATE "C"`
	} else {
		// Multiple fields share a single scan via GROUPING SETS so each field
		// aggregates independently (O(sum distinct) instead of the Cartesian
		// product of all fields), avoiding wide-tuple temp spills.
		idxCases := make([]string, len(q.Fields))
		valCases := make([]string, len(q.Fields))
		sets := make([]string, len(q.Fields))
		branches := make([]string, len(q.Fields))
		for i, f := range q.Fields {
			col := fmt.Sprintf("s.f%d", i)
			idxCases[i] = fmt.Sprintf("WHEN GROUPING(%s)=0 THEN %d", col, i)
			valCases[i] = fmt.Sprintf("WHEN GROUPING(%s)=0 THEN %s", col, col)
			sets[i] = "(" + col + ")"
			if f.Type == "string_array" {
				branches[i] = "(SELECT " + bind(i) + "::int AS idx,member.value AS value,sum(g.documents)::bigint AS count FROM grouped g CROSS JOIN LATERAL (SELECT DISTINCT value FROM jsonb_array_elements(g.value)) member WHERE g.idx=" + fmt.Sprint(i) + " GROUP BY 2 ORDER BY count DESC,member.value::text COLLATE \"C\" LIMIT " + bind(f.Limit) + ")"
			} else {
				branches[i] = "(SELECT g.idx,g.value,g.documents AS count FROM grouped g WHERE g.idx=" + fmt.Sprint(i) + " ORDER BY count DESC,g.value::text COLLATE \"C\" LIMIT " + bind(f.Limit) + ")"
			}
		}
		valCase := "CASE " + strings.Join(valCases, " ") + " END"
		sql = "WITH grouped AS MATERIALIZED (SELECT CASE " + strings.Join(idxCases, " ") + " END AS idx," + valCase + " AS value,count(*)::bigint AS documents FROM (SELECT " + strings.Join(columns, ",") + baseFrom + where + ") s GROUP BY GROUPING SETS (" + strings.Join(sets, ",") + ") HAVING " + valCase + " IS NOT NULL) SELECT idx,value,count FROM (" + strings.Join(branches, " UNION ALL ") + ") counted ORDER BY idx,CASE WHEN idx=ANY(" + bind(dateFields) + `::int[]) THEN value::text END COLLATE "C",count DESC,value::text COLLATE "C"`
	}
	return sql, args
}
