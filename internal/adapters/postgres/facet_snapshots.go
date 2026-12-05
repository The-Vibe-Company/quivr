package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/lifecycle"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
)

// Fast facet counting (THE-1387). Exact aggregation reads every current
// document and takes tens of seconds on a million of them. A fast request is
// answered, in order, from:
//   - each Corpus's stored snapshot of its unfiltered counts, labelled with
//     the time it was taken, when the request has no predicate, or only
//     whole UTC days of the date field it counts;
//   - an exact count, when it ends within a short attempt;
//   - a uniform sample of the Corpora's Records, scaled and labelled.
//
// Reading a snapshot that is missing or old refreshes it in the background,
// at most once at a time per process and per Corpus across processes.
const (
	facetExactAttempt = time.Second
	// About this many Records are counted in a sample.
	facetSampleRecords = 15000
	// A snapshot keeps this many values of a field, and days of a date field.
	facetSnapshotValues = 1000
	facetSnapshotDays   = 100000
	// A snapshot is refreshed once older than ten times its last refresh,
	// and never more than once a minute: upkeep costs at most a tenth of one
	// connection per Corpus being read.
	facetSnapshotMinAge = time.Minute
	facetSnapshotCost   = 10
	// A refresh holds its lease while running; on failure it shrinks the lease
	// to a short back-off so transient failures recover promptly.
	// A snapshot includes a membership scan, the unfiltered count, and up
	// to four modality counts in the same repeatable-read transaction.
	facetSnapshotStatementDeadline = 5 * time.Minute
	facetSnapshotDeadline          = 6 * facetSnapshotStatementDeadline
	facetSnapshotLease             = facetSnapshotDeadline + time.Minute
	facetSnapshotFailBackoff       = 30 * time.Second
	facetSnapshotWorkMem           = "64MB"
	// Record IDs are this prefix and a SHA-256 in hex: a range of IDs is a
	// uniform sample, read from the catalog index.
	recordIDPrefix = "record_"
	// SQLSTATE of a statement stopped by statement_timeout.
	queryCanceled = "57014"
)

var errSnapshotRouteChanged = errors.New("facet snapshot generation changed during refresh")

var _ content.FastFacetReader = RecordStore{}

// One snapshot refresh at a time in this process.
var facetRefreshes = make(chan struct{}, 1)

type facetSnapshot struct {
	Fields     map[string]snapshotField    `json:"fields"`
	Modalities map[string]snapshotModality `json:"modalities,omitempty"`
}

type snapshotModality struct {
	Count  int64                    `json:"count"`
	Fields map[string]snapshotField `json:"fields"`
}
type snapshotField struct {
	Type string `json:"type"`
	// Complete when the field has fewer values than the snapshot keeps.
	Complete bool        `json:"complete"`
	Buckets  []rawBucket `json:"buckets"`
}

// dayRange is the whole UTC days a timeline request keeps; zero is unbounded.
type dayRange struct{ from, to time.Time }

func (s RecordStore) CountFacetsFast(ctx context.Context, org string, q content.FacetQuery) (content.FacetCounts, error) {
	if err := q.ResolveModality(); err != nil {
		return content.FacetCounts{}, err
	}
	if len(q.Records.FilterRoutes) == 0 || len(q.Fields) == 0 {
		items, err := decodeFacets(q.Fields, make([][]rawBucket, len(q.Fields)))
		return content.FacetCounts{Items: items}, err
	}
	// Shared snapshots contain corpus-wide counts. Delegated reads instead
	// take the bounded live count below, then a caller-scoped sample on timeout.
	checkedSlow, skipExact := false, false
	if _, enforced := visibility.Principals(ctx); !enforced {
		if days, ok := snapshotScope(q); ok {
			counts, ok, slow, err := s.snapshotFacets(ctx, org, q, days)
			if err != nil || ok {
				return counts, err
			}
			checkedSlow, skipExact = true, slow
		}
	}
	if !checkedSlow {
		slow, err := s.snapshotDurationExceedsExactAttempt(ctx, org, q.Records.FilterRoutes)
		if err != nil {
			return content.FacetCounts{}, err
		}
		skipExact = slow
	}
	// If prior snapshot builds for these corpora already exceeded facetExactAttempt,
	// skip the doomed 1s exact attempt and go straight to sampling. Small corpora
	// still return exact unmarked counts because sampleFacets sets below="".
	if skipExact {
		return s.sampleFacets(ctx, org, q)
	}
	counted, err := s.boundedFacetRows(ctx, org, q, "", facetExactAttempt, "")
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == queryCanceled && ctx.Err() == nil {
		return s.sampleFacets(ctx, org, q)
	}
	if err != nil {
		return content.FacetCounts{}, err
	}
	items, err := decodeFacets(q.Fields, counted)
	return content.FacetCounts{Items: items}, err
}

func (s RecordStore) snapshotDurationExceedsExactAttempt(ctx context.Context, org string, routes []content.CatalogFilterRoute) (bool, error) {
	ids := make([]string, 0, len(routes))
	for _, r := range routes {
		ids = append(ids, r.CorpusID)
	}
	var slow bool
	err := database(ctx, s.Pool).QueryRow(ctx, `SELECT COALESCE(SUM(s.duration_ms),0) > $3
 FROM corpora c JOIN facet_snapshots s ON s.organization=c.organization AND s.corpus_id=c.id
 WHERE c.organization=$1 AND c.id=ANY($2::text[]) AND NOT c.archived AND s.data IS NOT NULL`,
		org, ids, facetExactAttempt.Milliseconds()).Scan(&slow)
	return slow, err
}

// boundedFacetRows counts in a read-only transaction whose statement
// PostgreSQL stops itself after limit. A cancelled context only closes the
// client's connection, and the server would finish the scan regardless.
// Pool connections set PostgreSQL 17's transaction_timeout (default 30s),
// which PostgreSQL arms at BEGIN from the session setting; raise it on the
// acquired connection before BEGIN and RESET it before release. Callers that
// run serialized background refreshes pass a non-empty workMem to avoid spills
// without expanding memory on concurrent request-path fallback queries.
func (s RecordStore) boundedFacetRows(ctx context.Context, org string, q content.FacetQuery, below string, limit time.Duration, workMem string) ([][]rawBucket, error) {
	var out [][]rawBucket
	// Readiness and the count must share a snapshot: a concurrent publication
	// can commit a row left unindexed while the managed indexes were building.
	err := s.bounded(ctx, limit, limit, workMem, pgx.RepeatableRead, func(tx pgx.Tx) error {
		sql, args, indexed, err := planFacetRows(ctx, tx, s.Pool, org, q, below)
		if err != nil {
			return err
		}
		if indexed {
			if err = hashJoinsOnly(ctx, tx); err != nil {
				return err
			}
		}
		out, err = scanFacetRows(ctx, tx, len(q.Fields), sql, args)
		return err
	})
	return out, err
}

// All fields share the compact scan when it is ready. During the backfill,
// fields supported by the legacy index still share its scan, with canonical
// JSON aggregation for the other fields.
func countSnapshotFields(ctx context.Context, tx pgx.Tx, pool *pgxpool.Pool, org string, q content.FacetQuery) ([][]rawBucket, error) {
	if len(q.Fields) == 0 {
		return nil, nil
	}
	ready, retired, err := facetPostingStatus(org, q.Records.FilterRoutes, func(sql string, args []any, dest ...any) error {
		return tx.QueryRow(ctx, sql, args...).Scan(dest...)
	})
	if err != nil {
		return nil, err
	}
	if ready {
		sql, args := compactFacetRowsSQL(ctx, org, q)
		return scanFacetRows(ctx, tx, len(q.Fields), sql, args)
	}
	out := make([][]rawBucket, len(q.Fields))
	var indexed, rest []int
	for i, f := range q.Fields {
		one := q
		one.Fields = []content.FacetField{f}
		if canUseFilterValuesFacets(one) {
			indexed = append(indexed, i)
		} else {
			rest = append(rest, i)
		}
	}
	if len(indexed) > 0 {
		ready, err := filterValuesReady(ctx, tx, org, q.Records.FilterRoutes, pool)
		if err != nil {
			return nil, err
		}
		if !ready || retired {
			indexed, rest = nil, nil
			for i := range q.Fields {
				rest = append(rest, i)
			}
		}
	}
	if len(indexed) > 0 {
		if err := hashJoinsOnly(ctx, tx); err != nil {
			return nil, err
		}
		these := q
		these.Fields = make([]content.FacetField, len(indexed))
		for j, i := range indexed {
			these.Fields[j] = q.Fields[i]
		}
		sql, args := filterValuesFacetRowsSQL(ctx, org, these, "")
		counted, err := scanFacetRows(ctx, tx, len(indexed), sql, args)
		if err != nil {
			return nil, err
		}
		for j, i := range indexed {
			out[i] = counted[j]
		}
	}
	if len(rest) == 0 {
		return out, nil
	}
	// The remaining fields read projection_metadata, where the planner's
	// own join choice stands.
	if _, err := tx.Exec(ctx, `SELECT set_config('enable_nestloop','on',true)`); err != nil {
		return nil, err
	}
	others := q
	others.Fields = make([]content.FacetField, len(rest))
	for j, i := range rest {
		others.Fields[j] = q.Fields[i]
	}
	sql, args := facetRowsSQL(ctx, org, others, "")
	counted, err := scanFacetRows(ctx, tx, len(rest), sql, args)
	if err != nil {
		return nil, err
	}
	for j, i := range rest {
		out[i] = counted[j]
	}
	return out, nil
}

// bounded runs fn in a read-only transaction under the statement limit and
// work_mem it names; see boundedFacetRows for why the timeouts are set so.
func (s RecordStore) bounded(ctx context.Context, limit, transactionBudget time.Duration, workMem string, isolation pgx.TxIsoLevel, fn func(pgx.Tx) error) error {
	conn, err := s.Pool.Acquire(ctx)
	if err != nil {
		return err
	}
	stmtMS := max(limit.Milliseconds(), 1)
	txMS := min(max(stmtMS, transactionBudget.Milliseconds())+5000, int64(2147483647))
	if _, err = conn.Exec(ctx, `SELECT set_config('transaction_timeout',$1,false)`, fmt.Sprint(txMS)); err != nil {
		conn.Release()
		return err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		if _, err := conn.Exec(cleanup, `RESET transaction_timeout`); err != nil {
			_ = conn.Conn().Close(cleanup)
		}
		conn.Release()
	}()
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly, IsoLevel: isolation})
	if err != nil {
		return err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	if _, err = tx.Exec(ctx, `SELECT set_config('statement_timeout',$1,true),set_config('plan_cache_mode','force_custom_plan',true),CASE WHEN $2<>'' THEN set_config('work_mem',$2,true) END`,
		fmt.Sprint(stmtMS), workMem); err != nil {
		return err
	}
	return fn(tx)
}

// snapshotScope says whether snapshots can answer the request exactly: no
// predicate, or only whole UTC days of the single date field it counts.
func snapshotScope(q content.FacetQuery) (dayRange, bool) {
	var days dayRange
	if len(q.SourceNamespaces) > 0 || q.Records.AcceptedAfter != nil || q.Records.AcceptedBefore != nil {
		return days, false
	}
	for i, route := range q.Records.FilterRoutes {
		if len(route.Filters) == 0 {
			if i > 0 && days != (dayRange{}) {
				return days, false
			}
			continue
		}
		f := route.Filters[0]
		if len(route.Filters) > 1 || len(q.Fields) != 1 || q.Fields[0].Type != "datetime" || f.Field != q.Fields[0].Field || len(f.AnyOf) > 0 {
			return days, false
		}
		var r dayRange
		var ok bool
		if r.from, ok = wholeDay(f.Gte, 0); !ok {
			return days, false
		}
		if r.to, ok = wholeDay(f.Lte, time.Millisecond); !ok {
			return days, false
		}
		if i > 0 && r != days {
			return days, false
		}
		days = r
	}
	return days, true
}

// wholeDay reads a bound that lies `before` a UTC midnight: filter dates and
// projected dates are kept to the millisecond, so a day ends 1 ms before the next.
func wholeDay(bound string, before time.Duration) (time.Time, bool) {
	if bound == "" {
		return time.Time{}, true
	}
	t, err := time.Parse(time.RFC3339Nano, bound)
	if err != nil {
		return time.Time{}, false
	}
	t = t.UTC().Add(before)
	day := t.Truncate(24 * time.Hour)
	return day.Add(-before).Truncate(24 * time.Hour), day.Equal(t)
}

// snapshotFacets merges the routed Corpora's snapshots. It answers only when
// every Corpus has one of its routed generation and, across several Corpora,
// every field kept all its values; it refreshes those missing or old. The third
// return value reports whether the non-archived routed Corpora's stored snapshot
// durations already exceed facetExactAttempt.
func (s RecordStore) snapshotFacets(ctx context.Context, org string, q content.FacetQuery, days dayRange) (content.FacetCounts, bool, bool, error) {
	routes := map[string]string{}
	ids := []string{}
	for _, r := range q.Records.FilterRoutes {
		routes[r.CorpusID] = r.GenerationID
		ids = append(ids, r.CorpusID)
	}
	rows, err := database(ctx, s.Pool).Query(ctx, `SELECT c.id,c.archived,s.generation_id,
 CASE WHEN $5::text='' THEN s.data->'fields' ELSE s.data->'modalities'->$5->'fields' END,s.taken_at,
 s.taken_at < now()-greatest($3::float8*interval '1 second',s.duration_ms*$4::float8*interval '1 millisecond'),
 COALESCE(s.duration_ms,0)
 FROM corpora c LEFT JOIN facet_snapshots s ON s.organization=c.organization AND s.corpus_id=c.id AND s.data IS NOT NULL
 WHERE c.organization=$1 AND c.id=ANY($2::text[])`, org, ids, facetSnapshotMinAge.Seconds(), float64(facetSnapshotCost), q.Records.Modality)
	if err != nil {
		return content.FacetCounts{}, false, false, err
	}
	snapshots := []facetSnapshot{}
	var asOf *time.Time
	var totalDurationMS int64
	usable := true
	refresh := []string{}
	for rows.Next() {
		var id string
		var archived bool
		var generation *string
		var data []byte
		var taken *time.Time
		var old *bool
		var durationMS int64
		if err = rows.Scan(&id, &archived, &generation, &data, &taken, &old, &durationMS); err != nil {
			rows.Close()
			return content.FacetCounts{}, false, false, err
		}
		// An archived Corpus counts nothing, as in a live count.
		if archived {
			continue
		}
		totalDurationMS += durationMS
		if generation == nil || *generation != routes[id] || data == nil {
			usable = false
			refresh = append(refresh, id)
			continue
		}
		var snap facetSnapshot
		if err = json.Unmarshal(data, &snap.Fields); err != nil {
			rows.Close()
			return content.FacetCounts{}, false, false, err
		}
		if *old {
			refresh = append(refresh, id)
		}
		snapshots = append(snapshots, snap)
		if asOf == nil || taken.Before(*asOf) {
			asOf = taken
		}
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return content.FacetCounts{}, false, false, err
	}
	stale := []snapshotTarget{}
	for _, id := range refresh {
		if declared, ok := q.Declared[id]; ok {
			stale = append(stale, snapshotTarget{corpusID: id, generation: routes[id], declared: declared})
		}
	}
	if len(stale) > 0 {
		s.refreshLater(ctx, org, stale)
	}
	skipExact := totalDurationMS > facetExactAttempt.Milliseconds()
	if !usable {
		return content.FacetCounts{}, false, skipExact, nil
	}
	merged := make([][]rawBucket, len(q.Fields))
	for i, f := range q.Fields {
		var ok bool
		if merged[i], ok = mergeSnapshots(snapshots, f, days); !ok {
			return content.FacetCounts{}, false, skipExact, nil
		}
	}
	items, err := decodeFacets(q.Fields, merged)
	return content.FacetCounts{Items: items, AsOf: asOf}, err == nil, skipExact, err
}

// mergeSnapshots selects a field's buckets as the live aggregation does:
// the most frequent first, ties by JSON text in byte order, and date periods
// then in time order.
func mergeSnapshots(snapshots []facetSnapshot, f content.FacetField, days dayRange) ([]rawBucket, bool) {
	// Days summed into periods or kept by a window are exact only when every
	// day was kept. An incomplete snapshot kept its most frequent values in
	// the order below, so its first f.Limit are the field's top values alone,
	// and still across Corpora when no other snapshot holds any value of the
	// field and it kept at least f.Limit: merging then adds nothing. Values
	// of two snapshots merge exactly only when both kept every value.
	incomplete, valued := false, 0
	for _, snap := range snapshots {
		field, ok := snap.Fields[f.Field]
		if !ok || field.Type != f.Type {
			return nil, false
		}
		if !field.Complete {
			if f.Type == "datetime" || len(snapshots) > 1 && len(field.Buckets) < f.Limit {
				return nil, false
			}
			incomplete = true
		}
		if len(field.Buckets) > 0 {
			valued++
		}
	}
	if incomplete && valued > 1 {
		return nil, false
	}
	counts := map[string]int64{}
	for _, snap := range snapshots {
		field := snap.Fields[f.Field]
		for _, b := range field.Buckets {
			key := string(b.Value)
			if f.Type == "datetime" {
				var ok bool
				if key, ok = period(b.Value, f.Interval, days); !ok {
					return nil, false
				}
				if key == "" {
					continue
				}
			}
			counts[key] += b.Count
		}
	}
	out := make([]rawBucket, 0, len(counts))
	for key, n := range counts {
		out = append(out, rawBucket{Value: json.RawMessage(key), Count: n})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return bytes.Compare(out[i].Value, out[j].Value) < 0
	})
	if len(out) > f.Limit {
		out = out[:f.Limit]
	}
	if f.Type == "datetime" {
		sort.Slice(out, func(i, j int) bool { return bytes.Compare(out[i].Value, out[j].Value) < 0 })
	}
	return out, true
}

// period is the JSON text of the interval a day bucket falls in, or "" when
// the day lies outside the range kept.
func period(raw json.RawMessage, interval string, days dayRange) (string, bool) {
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return "", false
	}
	day, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return "", false
	}
	if !days.from.IsZero() && day.Before(days.from) || !days.to.IsZero() && day.After(days.to) {
		return "", true
	}
	switch interval {
	case "month":
		day = time.Date(day.Year(), day.Month(), 1, 0, 0, 0, 0, time.UTC)
	case "year":
		day = time.Date(day.Year(), 1, 1, 0, 0, 0, 0, time.UTC)
	}
	text, _ := json.Marshal(day.Format("2006-01-02T15:04:05Z"))
	return string(text), true
}

type snapshotTarget struct {
	corpusID, generation string
	declared             []content.FacetField
}

// refreshLater refreshes, one after another, those of the Corpora whose
// lease it takes. It outlives the request but not the process's grace.
func (s RecordStore) refreshLater(ctx context.Context, org string, targets []snapshotTarget) {
	if _, admitted := lifecycle.Admit(ctx); !admitted {
		return
	}
	select {
	case facetRefreshes <- struct{}{}:
	default:
		return
	}
	work, cancel := lifecycle.CleanupContext(ctx, time.Duration(len(targets))*facetSnapshotDeadline)
	go func() {
		defer func() { <-facetRefreshes }()
		defer cancel()
		for _, t := range targets {
			if err := s.refreshFacetSnapshot(work, org, t.corpusID, t.generation, t.declared); err != nil {
				slog.WarnContext(work, "facet snapshot refresh failed; fast counts fall back to samples", "event", "quivr.facets.snapshot_failed", "corpus_id", t.corpusID, "error", err)
			}
		}
	}()
}

// refreshFacetSnapshot takes the Corpus's refresh lease when its snapshot is
// still missing or old, counts every declared field without predicates, and
// stores the counts with the time the count started.
func (s RecordStore) refreshFacetSnapshot(ctx context.Context, org, corpusID, generation string, declared []content.FacetField) error {
	var started, leaseUntil time.Time
	err := s.Pool.QueryRow(ctx, `INSERT INTO facet_snapshots(organization,corpus_id,refreshing_until) VALUES($1,$2,now()+$4::float8*interval '1 second')
 ON CONFLICT(organization,corpus_id) DO UPDATE SET refreshing_until=EXCLUDED.refreshing_until
 WHERE (facet_snapshots.refreshing_until IS NULL OR facet_snapshots.refreshing_until<now())
 AND (facet_snapshots.data IS NULL OR facet_snapshots.generation_id<>$3 OR NOT (facet_snapshots.data ? 'modalities')
  OR facet_snapshots.taken_at<now()-greatest($5::float8*interval '1 second',facet_snapshots.duration_ms*$6::float8*interval '1 millisecond'))
 RETURNING clock_timestamp(),refreshing_until`, org, corpusID, generation, facetSnapshotLease.Seconds(), facetSnapshotMinAge.Seconds(), float64(facetSnapshotCost)).Scan(&started, &leaseUntil)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	// Shrink only the lease this refresh claimed so a stale failed attempt
	// whose lease already lapsed cannot shorten a newer refresh's lease.
	shrinkLease := func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		_, _ = s.Pool.Exec(cleanup, `UPDATE facet_snapshots SET refreshing_until=LEAST(refreshing_until,now()+$3::float8*interval '1 second') WHERE organization=$1 AND corpus_id=$2 AND refreshing_until=$4`,
			org, corpusID, facetSnapshotFailBackoff.Seconds(), leaseUntil)
	}
	fields := append([]content.FacetField(nil), declared...)
	for i := range fields {
		fields[i].Limit, fields[i].Interval = facetSnapshotValues, ""
		if fields[i].Type == "datetime" {
			fields[i].Limit, fields[i].Interval = facetSnapshotDays, "day"
		}
	}
	q := content.FacetQuery{Records: content.RecordQuery{CorpusIDs: []string{corpusID}, FilterRoutes: []content.CatalogFilterRoute{{CorpusID: corpusID, GenerationID: generation}}}, Fields: fields}
	work, cancel := context.WithTimeout(ctx, facetSnapshotDeadline)
	defer cancel()
	var snap facetSnapshot
	err = s.bounded(work, facetSnapshotStatementDeadline, facetSnapshotDeadline, facetSnapshotWorkMem, pgx.RepeatableRead, func(tx pgx.Tx) error {
		var err error
		snap, err = s.buildFacetSnapshot(work, tx, org, q)
		return err
	})
	if errors.Is(err, errSnapshotRouteChanged) {
		_, err = s.Pool.Exec(ctx, `UPDATE facet_snapshots SET refreshing_until=NULL WHERE organization=$1 AND corpus_id=$2 AND refreshing_until=$3`, org, corpusID, leaseUntil)
		return err
	}
	if err != nil {
		shrinkLease()
		return err
	}
	data, err := json.Marshal(snap)
	if err != nil {
		shrinkLease()
		return err
	}
	_, err = s.Pool.Exec(ctx, `UPDATE facet_snapshots SET generation_id=$3,data=$4,taken_at=$5,duration_ms=$6,refreshing_until=NULL WHERE organization=$1 AND corpus_id=$2 AND refreshing_until=$7`,
		org, corpusID, generation, data, started, time.Since(started).Milliseconds(), leaseUntil)
	if err != nil {
		shrinkLease()
	}
	return err
}

func (s RecordStore) buildFacetSnapshot(ctx context.Context, tx pgx.Tx, org string, q content.FacetQuery) (facetSnapshot, error) {
	var generation *string
	route := q.Records.FilterRoutes[0]
	if err := tx.QueryRow(ctx, "SELECT "+routedGenerationSQL("$1", "$2"), org, route.CorpusID).Scan(&generation); err != nil {
		return facetSnapshot{}, err
	}
	if generation == nil || *generation != route.GenerationID {
		return facetSnapshot{}, errSnapshotRouteChanged
	}
	// Find serving modalities from the same repeatable-read snapshot as the
	// unfiltered and per-modality field counts. DISTINCT counts a Version with
	// multiple passages of one modality only once.
	args := []any{org, q.Records.CorpusIDs}
	where := catalogRange(q.Records, &args)
	rows, err := tx.Query(ctx, `SELECT m.modality,count(*) FROM records
 CROSS JOIN LATERAL (SELECT DISTINCT `+segmentModalitySQL+` AS modality`+
		catalogModalityMembershipSQL(routedGenerationSQL("records.organization", "records.corpus_id"))+`) m
 WHERE `+where+` GROUP BY m.modality`, args...)
	if err != nil {
		return facetSnapshot{}, err
	}
	counts := map[string]int64{}
	var mode string
	var count int64
	_, err = pgx.ForEachRow(rows, []any{&mode, &count}, func() error {
		counts[mode] = count
		return nil
	})
	if err != nil {
		return facetSnapshot{}, err
	}
	counted, err := countSnapshotFields(ctx, tx, s.Pool, org, q)
	if err != nil {
		return facetSnapshot{}, err
	}
	snap := facetSnapshot{Fields: snapshotFields(q.Fields, counted), Modalities: map[string]snapshotModality{}}
	for _, mode := range []string{content.ModalityText, content.ModalityImage, content.ModalityAudio, content.ModalityVideo} {
		var buckets [][]rawBucket
		if counts[mode] > 0 {
			q.Records.Modality = mode
			buckets, err = countSnapshotFields(ctx, tx, s.Pool, org, q)
			if err != nil {
				return facetSnapshot{}, err
			}
		}
		snap.Modalities[mode] = snapshotModality{Count: counts[mode], Fields: snapshotFields(q.Fields, buckets)}
	}
	return snap, nil
}

func snapshotFields(fields []content.FacetField, counted [][]rawBucket) map[string]snapshotField {
	out := make(map[string]snapshotField, len(fields))
	for i, f := range fields {
		var buckets []rawBucket
		if len(counted) > 0 {
			buckets = counted[i]
		}
		out[f.Field] = snapshotField{Type: f.Type, Complete: len(buckets) < f.Limit, Buckets: append([]rawBucket{}, buckets...)}
	}
	return out
}

// sampleFacets counts the Records whose ID falls in a range sized for about
// facetSampleRecords of them, and scales the counts up.
func (s RecordStore) sampleFacets(ctx context.Context, org string, q content.FacetQuery) (content.FacetCounts, error) {
	ids := []string{}
	for _, r := range q.Records.FilterRoutes {
		ids = append(ids, r.CorpusID)
	}
	// 1/256 of the IDs tells the Corpora's size.
	var probe int64
	args := []any{org, ids, recordIDPrefix, recordIDPrefix + "01"}
	acl := visibilityPredicate(ctx, &args, "records")
	if err := database(ctx, s.Pool).QueryRow(ctx, `SELECT count(*) FROM records WHERE organization=$1 AND corpus_id=ANY($2::text[]) AND id COLLATE "C">=$3 AND id COLLATE "C"<$4`+acl, args...).Scan(&probe); err != nil {
		return content.FacetCounts{}, err
	}
	const span = 1 << 16
	bound := span
	if probe > 0 {
		bound = int(math.Ceil(float64(facetSampleRecords) * span / 256 / float64(probe)))
	}
	// The rest of the request's time bounds the count on the server too.
	limit := facetSnapshotStatementDeadline
	if deadline, ok := ctx.Deadline(); ok {
		limit = time.Until(deadline)
	}
	below := ""
	if bound < span {
		below = recordIDPrefix + fmt.Sprintf("%04x", bound)
	}
	counted, err := s.boundedFacetRows(ctx, org, q, below, limit, "")
	if err != nil {
		return content.FacetCounts{}, err
	}
	if below == "" {
		items, err := decodeFacets(q.Fields, counted)
		return content.FacetCounts{Items: items}, err
	}
	fraction := float64(bound) / span
	for _, buckets := range counted {
		for i := range buckets {
			buckets[i].Count = int64(math.Round(float64(buckets[i].Count) / fraction))
		}
	}
	items, err := decodeFacets(q.Fields, counted)
	return content.FacetCounts{Items: items, SampleFraction: fraction}, err
}
