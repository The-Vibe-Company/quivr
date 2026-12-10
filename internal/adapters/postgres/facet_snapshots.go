package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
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
	facetExactAttempt   = time.Second
	facetSampleDeadline = 5 * time.Minute
	// About this many Records are counted in a sample. A 24-bit hex prefix span
	// keeps sampled scans tightly bounded (~15k rows) across 1M–800M+ Records
	// without clamping at 1/65536.
	facetSampleRecords = 15000
	facetSampleSpan    = 1 << 24
	// Adaptive ACL probe window cutoffs (catalog records in corpus_record_totals):
	//   <= 4M  -> 1/256   ("01",   <= ~15.6k raw rows)
	//   <= 64M -> 1/4096  ("001",  ~1k–15.6k raw rows)
	//   > 64M  -> 1/65536 ("0001", ~2k rows at 130M, ~12.2k rows at 800M)
	facetProbeMediumCutoff = 4_000_000
	facetProbeLargeCutoff  = 64_000_000
	// A snapshot keeps this many values of a field, and days of a date field.
	facetSnapshotValues = 1000
	facetSnapshotDays   = 100000
	// A snapshot is refreshed once older than ten times its last refresh,
	// and never more than once a minute: upkeep costs at most a tenth of one
	// connection per Corpus being read.
	facetSnapshotMinAge = time.Minute
	facetSnapshotCost   = 10
	// A refresh holds its lease while running; on failure it backs off
	// exponentially (30s -> 1m -> 2m -> 5m -> 15m cap) so persistent failures
	// stop hammering PostgreSQL while transient failures still recover promptly.
	// Small corpora count all modalities in one statement under
	// facetSnapshotDeadline; large corpora partition across records.id COLLATE
	// "C" slices in short-lived READ COMMITTED transactions so MVCC horizons
	// stay short and each slice fits in work_mem without hitting statement_timeout.
	facetSnapshotDeadline           = 2 * time.Minute
	facetSnapshotLease              = facetSnapshotDeadline + time.Minute
	facetSnapshotFailBackoff        = 30 * time.Second
	facetSnapshotMaxFailBackoff     = 15 * time.Minute
	facetSnapshotWorkMem            = "64MB"
	facetSnapshotSliceThreshold     = 200_000
	facetSnapshotSliceTarget        = 200_000
	facetSnapshotMinSlices          = 4
	facetSnapshotMaxSlices          = 4096
	facetSnapshotHexSpan            = 1 << 12 // 4096 = 0x1000
	facetSnapshotSliceDeadline      = 30 * time.Second
	facetSnapshotTotalBudget        = 30 * time.Minute
	facetSnapshotLeaseRenewInterval = facetSnapshotLease / 3
	facetSnapshotBackoffCacheLimit  = 4096
	// Record IDs are this prefix and a SHA-256 in hex: a range of IDs is a
	// uniform sample, read from the catalog index.
	recordIDPrefix = "record_"
	// SQLSTATE of a statement stopped by statement_timeout.
	queryCanceled = "57014"
)

var (
	errSnapshotRouteChanged = errors.New("facet snapshot generation changed during refresh")
	errSnapshotLeaseLost    = errors.New("facet snapshot lease lost during refresh")
)

var facetSnapshotFailBackoffs = [...]time.Duration{
	facetSnapshotFailBackoff,
	1 * time.Minute,
	2 * time.Minute,
	5 * time.Minute,
	facetSnapshotMaxFailBackoff,
}

func facetSnapshotBackoffDuration(failures int) time.Duration {
	if failures <= 1 {
		return facetSnapshotFailBackoffs[0]
	}
	return facetSnapshotFailBackoffs[min(failures-1, len(facetSnapshotFailBackoffs)-1)]
}

type snapshotBackoffKey struct {
	pool     *pgxpool.Pool
	org      string
	corpusID string
}

type snapshotBackoffEntry struct {
	generation  string
	failures    int
	lastFailure time.Time
	lastTakenAt time.Time
}

type snapshotBackoffTracker struct {
	mu      sync.Mutex
	entries map[snapshotBackoffKey]snapshotBackoffEntry
}

var facetSnapshotBackoffs = &snapshotBackoffTracker{
	entries: make(map[snapshotBackoffKey]snapshotBackoffEntry),
}

func (t *snapshotBackoffTracker) recordFailure(pool *pgxpool.Pool, org, corpusID, generation string, takenAt *time.Time) time.Duration {
	return t.recordFailureAt(pool, org, corpusID, generation, takenAt, time.Now())
}

func (t *snapshotBackoffTracker) recordFailureAt(pool *pgxpool.Pool, org, corpusID, generation string, takenAt *time.Time, now time.Time) time.Duration {
	key := snapshotBackoffKey{pool: pool, org: org, corpusID: corpusID}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.entries == nil {
		t.entries = make(map[snapshotBackoffKey]snapshotBackoffEntry)
	}
	if _, exists := t.entries[key]; !exists && len(t.entries) >= facetSnapshotBackoffCacheLimit {
		clear(t.entries)
	}
	entry := t.entries[key]
	// Reset stale per-process failure counts when another replica succeeded
	// (advancing facet_snapshots.taken_at) or after 2*maxBackoff quiet time.
	recoveredElsewhere := takenAt != nil && ((entry.lastTakenAt.IsZero() && entry.failures > 0) || (!entry.lastTakenAt.IsZero() && takenAt.After(entry.lastTakenAt)))
	decayed := !entry.lastFailure.IsZero() && now.Sub(entry.lastFailure) > 2*facetSnapshotMaxFailBackoff
	if entry.generation != generation || recoveredElsewhere || decayed {
		entry = snapshotBackoffEntry{generation: generation}
	}
	if takenAt != nil {
		entry.lastTakenAt = *takenAt
	}
	entry.failures++
	entry.lastFailure = now
	t.entries[key] = entry
	return facetSnapshotBackoffDuration(entry.failures)
}

func (t *snapshotBackoffTracker) reset(pool *pgxpool.Pool, org, corpusID string) {
	key := snapshotBackoffKey{pool: pool, org: org, corpusID: corpusID}
	t.mu.Lock()
	delete(t.entries, key)
	t.mu.Unlock()
}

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
	Complete bool `json:"complete"`
	// Approximate when the refresh could not hold every value of the field
	// and dropped its least frequent ones as it counted: the counts kept are
	// then lower bounds, and the values kept may omit some that rank higher.
	// A Corpus's other fields stay exact.
	Approximate bool        `json:"approximate,omitempty"`
	Buckets     []rawBucket `json:"buckets"`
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
	days, snapshotable := snapshotScope(q)
	var durationMS int64
	var snap snapshotFacetResult
	if _, enforced := visibility.Principals(ctx); !enforced && snapshotable {
		var err error
		snap, err = s.snapshotFacets(ctx, org, q, days)
		if err != nil {
			return content.FacetCounts{}, err
		}
		if snap.usable && len(snap.missingIdx) == 0 {
			return content.FacetCounts{
				Items:       snap.items,
				AsOf:        snap.asOf,
				Approximate: snap.approximate,
			}, nil
		}
		durationMS = snap.durationMS
	} else {
		duration, err := s.facetSnapshotDuration(ctx, org, q.Records.FilterRoutes)
		if err != nil {
			return content.FacetCounts{}, err
		}
		durationMS = duration
	}
	fallbackQ := q
	partialSnapshot := snap.usable && len(snap.missingIdx) < len(q.Fields)
	if partialSnapshot {
		missingFields := make([]content.FacetField, len(snap.missingIdx))
		for i, idx := range snap.missingIdx {
			missingFields[i] = q.Fields[idx]
		}
		fallbackQ.Fields = missingFields
	}
	fallback, err := s.countFacetsFallback(ctx, org, fallbackQ, durationMS, snapshotable, days)
	if err != nil {
		return content.FacetCounts{}, err
	}
	if !partialSnapshot {
		return fallback, nil
	}
	items := snap.items
	for i, idx := range snap.missingIdx {
		items[idx] = fallback.Items[i]
	}
	return content.FacetCounts{
		Items:          items,
		AsOf:           snap.asOf,
		Approximate:    snap.approximate || fallback.Approximate || fallback.SampleFraction > 0,
		SampleFraction: fallback.SampleFraction,
	}, nil
}

func (s RecordStore) countFacetsFallback(ctx context.Context, org string, q content.FacetQuery, durationMS int64, snapshotable bool, days dayRange) (content.FacetCounts, error) {
	// Previous slow builds predict that an exact count will exhaust its budget.
	if durationMS > facetExactAttempt.Milliseconds() {
		return s.sampleFacets(ctx, org, q)
	}
	// For a cold, broad modal request, probe the sample range before starting
	// a full membership scan. Selective filters still get an exact attempt.
	if durationMS == 0 && snapshotable && days == (dayRange{}) && q.Records.Modality != "" {
		bound, err := s.facetSampleBound(ctx, org, q)
		if err != nil {
			return content.FacetCounts{}, err
		}
		if bound <= facetSampleSpan/4 {
			return s.countFacetSample(ctx, org, q, bound)
		}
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

func (s RecordStore) facetSnapshotDuration(ctx context.Context, org string, routes []content.CatalogFilterRoute) (int64, error) {
	ids := make([]string, 0, len(routes))
	for _, r := range routes {
		ids = append(ids, r.CorpusID)
	}
	var duration int64
	err := database(ctx, s.Pool).QueryRow(ctx, `SELECT COALESCE(SUM(s.duration_ms),0)
 FROM corpora c JOIN facet_snapshots s ON s.organization=c.organization AND s.corpus_id=c.id
 WHERE c.organization=$1 AND c.id=ANY($2::text[]) AND NOT c.archived AND s.data IS NOT NULL`,
		org, ids).Scan(&duration)
	return duration, err
}

// boundedFacetRows counts in a read-only transaction whose statement
// PostgreSQL stops itself after limit. A cancelled context only closes the
// client's connection, and the server would finish the scan regardless.
// Pool connections set PostgreSQL 17's transaction_timeout (default 30s),
// which PostgreSQL arms at BEGIN from the session setting; bounded() disarms
// and re-arms it locally inside BeginQuery so the session value restores
// automatically on rollback without extra setup or cleanup round trips.
// Callers that run serialized background refreshes pass a non-empty workMem
// to avoid spills without expanding memory on concurrent request-path
// fallback queries.
func (s RecordStore) boundedFacetRows(ctx context.Context, org string, q content.FacetQuery, below string, limit time.Duration, workMem string) ([][]rawBucket, error) {
	var out [][]rawBucket
	// Readiness and the count must share a snapshot: a concurrent publication
	// can commit a row left unindexed while the managed indexes were building.
	err := s.bounded(ctx, limit, limit, workMem, pgx.RepeatableRead, func(tx pgx.Tx) error {
		if q.UsesPersons() {
			if err := requireCatalogPersons(ctx, tx, org, q.Records.FilterRoutes); err != nil {
				return err
			}
		}
		sql, args, indexed, err := planFacetRows(ctx, tx, s.Pool, org, q, below)
		if err != nil {
			return err
		}
		out, err = scanFacetRowsWithHashJoins(ctx, tx, len(q.Fields), sql, args, indexed)
		return err
	})
	return out, err
}

// bounded runs fn in a read-only transaction under the statement limit and
// work_mem it names; see boundedFacetRows for why the timeouts are set so.
func (s RecordStore) bounded(ctx context.Context, limit, transactionBudget time.Duration, workMem string, isolation pgx.TxIsoLevel, fn func(pgx.Tx) error) error {
	stmtMS := min(max(limit.Milliseconds(), 1), int64(2147483647))
	txMS := min(max(stmtMS, transactionBudget.Milliseconds())+5000, int64(2147483647))
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{
		BeginQuery: boundedBeginQuery(txMS, stmtMS, workMem, isolation),
	})
	if err != nil {
		return err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	return fn(tx)
}

// boundedBeginQuery opens the read-only transaction and configures its
// timeouts and planner settings in one simple-protocol round trip. Clearing
// transaction_timeout to 0 before setting txMS disarms any tighter timer
// PostgreSQL 17 armed at BEGIN from the pool's session setting, and SET LOCAL
// restores the session value automatically when the transaction ends.
// Compilation can consume most of the short facet budget on installations
// with JIT enabled, even when the indexed sample itself is small.
func boundedBeginQuery(txMS, stmtMS int64, workMem string, isolation pgx.TxIsoLevel) string {
	var b strings.Builder
	b.Grow(224)
	b.WriteString("BEGIN")
	if isolation != "" {
		b.WriteString(" ISOLATION LEVEL ")
		b.WriteString(strings.ToUpper(string(isolation)))
	}
	fmt.Fprintf(&b,
		" READ ONLY; SET LOCAL transaction_timeout='0'; SET LOCAL transaction_timeout='%d'; SET LOCAL statement_timeout='%d'; SET LOCAL plan_cache_mode='force_custom_plan'; SET LOCAL jit='off'",
		txMS, stmtMS)
	if workMem != "" {
		fmt.Fprintf(&b, "; SET LOCAL work_mem='%s'", strings.ReplaceAll(workMem, "'", "''"))
	}
	return b.String()
}

// snapshotScope says whether snapshots can answer the request exactly: no
// predicate, or only whole UTC days of the single date field it counts.
func snapshotScope(q content.FacetQuery) (dayRange, bool) {
	var days dayRange
	// A shared snapshot may have been built while a previous writer
	// left a Version without person metadata.
	if q.UsesPersons() || len(q.SourceNamespaces) > 0 || q.Records.AcceptedAfter != nil || q.Records.AcceptedBefore != nil {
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

// facetSnapshotReadSQL reads only the requested fields ($6::text[]) from each
// Corpus's stored snapshot JSONB object, returning '{}' when the snapshot (and
// requested modality rollup, if any) exists as a JSONB object even if none of
// the requested keys are present, and NULL only when the snapshot or modality
// rollup itself is absent.
const facetSnapshotReadSQL = `SELECT c.id,c.archived,s.generation_id,
 CASE WHEN jsonb_typeof(f.fields_obj)='object'
  THEN COALESCE((SELECT jsonb_object_agg(k,f.fields_obj->k) FROM unnest($6::text[]) AS k WHERE f.fields_obj ? k),'{}'::jsonb)
  ELSE NULL
 END,
 s.taken_at,
 s.taken_at < now()-greatest($3::float8*interval '1 second',s.duration_ms*$4::float8*interval '1 millisecond'),
 COALESCE(s.duration_ms,0)
 FROM corpora c
 LEFT JOIN facet_snapshots s ON s.organization=c.organization AND s.corpus_id=c.id AND s.data IS NOT NULL
 CROSS JOIN LATERAL (SELECT CASE WHEN $5::text='' THEN s.data->'fields' ELSE s.data->'modalities'->$5->'fields' END AS fields_obj) f
 WHERE c.organization=$1 AND c.id=ANY($2::text[])`

type snapshotFacetResult struct {
	usable      bool
	items       []content.Facet
	missingIdx  []int
	asOf        *time.Time
	approximate bool
	durationMS  int64
}

// snapshotFacets reads the requested fields from the routed Corpora's snapshots
// and resolves each field independently via mergeSnapshots. Corpora with
// missing, retired, or old snapshots are refreshed in the background. When all
// non-archived routed Corpora have usable snapshots, fields that cannot be
// answered from snapshots are reported in missingIdx so the caller only falls
// back for that subset.
func (s RecordStore) snapshotFacets(ctx context.Context, org string, q content.FacetQuery, days dayRange) (snapshotFacetResult, error) {
	routes := map[string]string{}
	ids := make([]string, 0, len(q.Records.FilterRoutes))
	for _, r := range q.Records.FilterRoutes {
		routes[r.CorpusID] = r.GenerationID
		ids = append(ids, r.CorpusID)
	}
	fieldNames := make([]string, 0, len(q.Fields))
	seenFields := make(map[string]struct{}, len(q.Fields))
	for _, f := range q.Fields {
		if _, dup := seenFields[f.Field]; dup {
			continue
		}
		seenFields[f.Field] = struct{}{}
		fieldNames = append(fieldNames, f.Field)
	}
	rows, err := database(ctx, s.Pool).Query(ctx, facetSnapshotReadSQL,
		org, ids, facetSnapshotMinAge.Seconds(), float64(facetSnapshotCost), q.Records.Modality, fieldNames)
	if err != nil {
		return snapshotFacetResult{}, err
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
			return snapshotFacetResult{}, err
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
			return snapshotFacetResult{}, err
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
		return snapshotFacetResult{}, err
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
	if !usable {
		return snapshotFacetResult{durationMS: totalDurationMS}, nil
	}
	merged := make([][]rawBucket, len(q.Fields))
	var missingIdx []int
	anyApprox := false
	for i, f := range q.Fields {
		buckets, ok, approx := mergeSnapshots(snapshots, f, days)
		if !ok {
			missingIdx = append(missingIdx, i)
			continue
		}
		merged[i] = buckets
		if approx {
			anyApprox = true
		}
	}
	if len(missingIdx) == len(q.Fields) {
		return snapshotFacetResult{
			usable:     true,
			missingIdx: missingIdx,
			durationMS: totalDurationMS,
		}, nil
	}
	items, err := decodeFacets(q.Fields, merged)
	if err != nil {
		return snapshotFacetResult{}, err
	}
	return snapshotFacetResult{
		usable:      true,
		items:       items,
		missingIdx:  missingIdx,
		asOf:        asOf,
		approximate: anyApprox,
		durationMS:  totalDurationMS,
	}, nil
}

// mergeSnapshots selects a field's buckets as the live aggregation does:
// the most frequent first, ties by JSON text in byte order, and date periods
// then in time order.
//
// The second return value reports whether the snapshots can answer the field;
// the third reports whether the merged top-K is approximate: when a snapshot
// counted the field from a bounded number of values, or when multiple
// non-empty snapshots include at least one bounded top-K snapshot and
// Fagin/threshold bounds cannot mathematically certify exact top-K membership
// and counts.
func mergeSnapshots(snapshots []facetSnapshot, f content.FacetField, days dayRange) ([]rawBucket, bool, bool) {
	// Days summed into periods or kept by a window are exact only when every
	// day was kept. An incomplete non-datetime snapshot kept its most frequent
	// values in descending (count, value) order; across multiple Corpora it
	// must have kept at least f.Limit values (and at least one) to provide a
	// valid tail floor.
	incomplete, approximate, valued := false, false, 0
	for _, snap := range snapshots {
		field, ok := snap.Fields[f.Field]
		if !ok || field.Type != f.Type {
			return nil, false, false
		}
		approximate = approximate || field.Approximate
		if !field.Complete {
			if f.Type == "datetime" || (len(snapshots) > 1 && (len(field.Buckets) < f.Limit || len(field.Buckets) == 0)) {
				return nil, false, false
			}
			incomplete = true
		}
		if len(field.Buckets) > 0 {
			valued++
		}
	}
	if incomplete && valued > 1 {
		buckets, ok, approx := mergeSnapshotsBounded(snapshots, f)
		return buckets, ok, approx || approximate
	}
	counts := map[string]int64{}
	for _, snap := range snapshots {
		field := snap.Fields[f.Field]
		for _, b := range field.Buckets {
			if f.Type == "datetime" {
				key, ok := period(b.Value, f.Interval, days)
				if !ok {
					return nil, false, false
				}
				if key == "" {
					continue
				}
				counts[key] += b.Count
				continue
			}
			counts[string(b.Value)] += b.Count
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
	return out, true, approximate
}

// mergeSnapshotsBounded merges a non-datetime field across multiple non-empty
// snapshots when at least one snapshot is bounded (!Complete). Each bounded
// snapshot i has a strict upper bound tailFloor[i] on any value it omitted (its
// minimum kept bucket count). Using Fagin/threshold bounds:
//   - LB(v) = sum of known counts for v across all snapshots;
//   - UB(v) = LB(v) + sum_{i where v not in snap[i]} tailFloor[i];
//   - unseenUB = sum_i tailFloor[i].
//
// The merged top-K is certified exact (approx=false) only when every returned
// item has UB(v) == LB(v) (exact count) AND, when filling all f.Limit slots,
// the last returned item's exact count is strictly greater than both unseenUB
// and UB(u) for every seen candidate u outside the top-K. Otherwise it still
// returns the merged top-K with approx=true rather than falling back to a slow
// live scan.
func mergeSnapshotsBounded(snapshots []facetSnapshot, f content.FacetField) ([]rawBucket, bool, bool) {
	tailFloors := make([]int64, len(snapshots))
	var totalTailFloor int64
	for i, snap := range snapshots {
		field := snap.Fields[f.Field]
		if field.Complete || len(field.Buckets) == 0 {
			continue
		}
		floor := field.Buckets[len(field.Buckets)-1].Count
		for _, b := range field.Buckets[:len(field.Buckets)-1] {
			if b.Count < floor {
				floor = b.Count
			}
		}
		tailFloors[i] = floor
		totalTailFloor += floor
	}
	type boundedCount struct {
		count       int64
		presentTail int64
	}
	merged := make(map[string]boundedCount)
	for i, snap := range snapshots {
		field := snap.Fields[f.Field]
		floor := tailFloors[i]
		for _, b := range field.Buckets {
			key := string(b.Value)
			entry := merged[key]
			entry.count += b.Count
			entry.presentTail += floor
			merged[key] = entry
		}
	}
	type mergedCandidate struct {
		rawBucket
		missingTail int64
	}
	candidates := make([]mergedCandidate, 0, len(merged))
	for key, entry := range merged {
		candidates = append(candidates, mergedCandidate{
			rawBucket:   rawBucket{Value: json.RawMessage(key), Count: entry.count},
			missingTail: max(totalTailFloor-entry.presentTail, 0),
		})
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].Count != candidates[j].Count {
			return candidates[i].Count > candidates[j].Count
		}
		return bytes.Compare(candidates[i].Value, candidates[j].Value) < 0
	})
	limit := max(f.Limit, 0)
	n := min(len(candidates), limit)
	exact := len(candidates) >= limit || totalTailFloor == 0
	if exact {
		for i := range n {
			if candidates[i].missingTail > 0 {
				exact = false
				break
			}
		}
	}
	if exact && n > 0 && n == limit {
		maxOutsideUB := totalTailFloor
		for i := n; i < len(candidates); i++ {
			if ub := candidates[i].Count + candidates[i].missingTail; ub > maxOutsideUB {
				maxOutsideUB = ub
			}
		}
		if candidates[n-1].Count <= maxOutsideUB {
			exact = false
		}
	}
	out := make([]rawBucket, n)
	for i := range n {
		out[i] = candidates[i].rawBucket
	}
	return out, true, !exact
}

// period is the JSON text of the interval a day bucket falls in, or "" when
// the day lies outside the range kept.
func period(raw json.RawMessage, interval string, days dayRange) (string, bool) {
	// A snapshot's day bucket is already the canonical JSON text of the day
	// PostgreSQL truncated it to. The fixed layout has no quotes, escapes or
	// control characters, so its text is also the merge key for a day
	// interval and never needs the general decoder, a second scan or a
	// re-encode. Canonical text is the common case: a refresh writes every
	// day of a Corpus this way.
	if canonicalDayText(raw) {
		quoted := string(raw)
		day, err := time.Parse(time.RFC3339, quoted[1:21])
		if err != nil {
			return "", false
		}
		if !days.from.IsZero() && day.Before(days.from) || !days.to.IsZero() && day.After(days.to) {
			return "", true
		}
		if interval == "day" {
			return quoted, true
		}
		switch interval {
		case "month":
			day = time.Date(day.Year(), day.Month(), 1, 0, 0, 0, 0, time.UTC)
		case "year":
			day = time.Date(day.Year(), 1, 1, 0, 0, 0, 0, time.UTC)
		}
		return quoteDay(day), true
	}
	value, ok := snapshotDateText(raw)
	if !ok {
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
	return quoteDay(day), true
}

// snapshotDateText unquotes a snapshot bucket's JSON string without the
// allocation and reflection of json.Unmarshal. Dates never need escaping, but
// an escaped or non-string value still takes the general decoder so the merge
// keeps refusing anything a plain JSON read would refuse.
func snapshotDateText(raw []byte) (string, bool) {
	if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
		inner := raw[1 : len(raw)-1]
		simple := true
		for _, c := range inner {
			if c == '"' || c == '\\' || c < 0x20 {
				simple = false
				break
			}
		}
		if simple {
			return string(inner), true
		}
	}
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return "", false
	}
	return value, true
}

// canonicalDayText reports that raw is exactly a quoted 2006-01-02T15:04:05Z
// instant, the layout quoteDay writes. Formatting such an instant returns its
// own text, so interval "day" can keep it instead of re-encoding it.
func canonicalDayText(raw []byte) bool {
	if len(raw) != 22 || raw[0] != '"' || raw[21] != '"' {
		return false
	}
	inner := raw[1:21]
	for i, c := range inner {
		switch i {
		case 4, 7:
			if c != '-' {
				return false
			}
		case 10:
			if c != 'T' {
				return false
			}
		case 13, 16:
			if c != ':' {
				return false
			}
		case 19:
			if c != 'Z' {
				return false
			}
		default:
			if c < '0' || c > '9' {
				return false
			}
		}
	}
	return true
}

// quoteDay writes the JSON text of a day the way json.Marshal would, without
// the string copy and reflection. The layout is fixed ASCII, so it never needs
// escaping.
func quoteDay(day time.Time) string {
	var buf [22]byte
	buf[0] = '"'
	b := day.AppendFormat(buf[:1], "2006-01-02T15:04:05Z")
	b = append(b, '"')
	return string(b)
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
	work, cancel := lifecycle.CleanupContext(ctx, time.Duration(len(targets))*facetSnapshotTotalBudget)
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

// facetSnapshotEstimateSQL estimates one Corpus's catalog record count in one
// round trip: O(1) from striped corpus_record_totals when bootstrapped, or a
// bounded 1/1024 prefix probe on records_catalog_order otherwise.
const facetSnapshotEstimateSQL = `SELECT CASE WHEN status.ready THEN (
 SELECT GREATEST(coalesce(sum(t.catalog),0)::bigint,0)
 FROM corpus_record_totals t
 WHERE t.organization=$1 AND t.corpus_id=$2
) ELSE (
 SELECT count(*)::bigint * 1024
 FROM records
 WHERE organization=$1 AND corpus_id=$2 AND id COLLATE "C">=$3 AND id COLLATE "C"<$4
) END
FROM (SELECT coalesce(b.complete,false) AS ready
 FROM (SELECT $1::text AS organization, $2::text AS corpus_id) req
 LEFT JOIN corpus_record_bootstrap b ON (b.organization,b.corpus_id)=(req.organization,req.corpus_id)
 OFFSET 0) status`

func (s RecordStore) estimateFacetSnapshotRecords(ctx context.Context, org, corpusID string) (int64, error) {
	var total int64
	err := s.Pool.QueryRow(ctx, facetSnapshotEstimateSQL, org, corpusID, recordIDPrefix, recordIDPrefix+"004").Scan(&total)
	return total, err
}

func (s RecordStore) renewFacetSnapshotLease(ctx context.Context, org, corpusID string, leaseUntil time.Time) (time.Time, error) {
	var renewed time.Time
	err := s.Pool.QueryRow(ctx, `UPDATE facet_snapshots
 SET refreshing_until=now()+$3::float8*interval '1 second'
 WHERE organization=$1 AND corpus_id=$2 AND refreshing_until=$4
 RETURNING refreshing_until`,
		org, corpusID, facetSnapshotLease.Seconds(), leaseUntil).Scan(&renewed)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, errSnapshotLeaseLost
	}
	return renewed, err
}

func (s RecordStore) buildFacetSnapshotSliced(ctx context.Context, org string, q content.FacetQuery, sliceCount int, leaseUntil time.Time, startMono time.Time, renewInterval time.Duration) (facetSnapshot, time.Time, error) {
	slices := facetSnapshotSlices(sliceCount)
	acc := newFacetSnapshotAccumulator(q.Fields)
	corpusID := q.Records.FilterRoutes[0].CorpusID
	lastRenewed := startMono

	for i := range slices {
		if err := ctx.Err(); err != nil {
			return facetSnapshot{}, leaseUntil, err
		}
		if time.Since(lastRenewed) >= renewInterval {
			renewed, err := s.renewFacetSnapshotLease(ctx, org, corpusID, leaseUntil)
			if err != nil {
				return facetSnapshot{}, leaseUntil, err
			}
			leaseUntil = renewed
			lastRenewed = time.Now()
			renewInterval = facetSnapshotLeaseRenewInterval
		}
		sliceLimit := facetSnapshotSliceDeadline
		if deadline, ok := ctx.Deadline(); ok {
			if rem := time.Until(deadline); rem < sliceLimit {
				sliceLimit = rem
			}
		}
		if sliceLimit <= 0 {
			return facetSnapshot{}, leaseUntil, context.DeadlineExceeded
		}
		slice := slices[i]
		err := s.bounded(ctx, sliceLimit, sliceLimit, facetSnapshotWorkMem, pgx.ReadCommitted, func(tx pgx.Tx) error {
			return s.scanFacetSnapshotSlice(ctx, tx, org, q, slice, acc)
		})
		if err != nil {
			return facetSnapshot{}, leaseUntil, err
		}
	}
	return acc.build(), leaseUntil, nil
}

// refreshFacetSnapshot takes the Corpus's refresh lease when its snapshot is
// still missing or old, counts every declared field without predicates, and
// stores the counts with the time the count started.
func (s RecordStore) refreshFacetSnapshot(ctx context.Context, org, corpusID, generation string, declared []content.FacetField) error {
	var started, leaseUntil time.Time
	var prevTakenAt *time.Time
	err := s.Pool.QueryRow(ctx, `INSERT INTO facet_snapshots(organization,corpus_id,refreshing_until) VALUES($1,$2,now()+$4::float8*interval '1 second')
 ON CONFLICT(organization,corpus_id) DO UPDATE SET refreshing_until=EXCLUDED.refreshing_until
 WHERE (facet_snapshots.refreshing_until IS NULL OR facet_snapshots.refreshing_until<now())
 AND (facet_snapshots.data IS NULL OR facet_snapshots.generation_id<>$3 OR NOT (facet_snapshots.data ? 'modalities')
  OR facet_snapshots.taken_at<now()-greatest($5::float8*interval '1 second',facet_snapshots.duration_ms*$6::float8*interval '1 millisecond'))
 RETURNING clock_timestamp(),refreshing_until,taken_at`, org, corpusID, generation, facetSnapshotLease.Seconds(), facetSnapshotMinAge.Seconds(), float64(facetSnapshotCost)).Scan(&started, &leaseUntil, &prevTakenAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	startMono := time.Now()
	renewInterval := min(facetSnapshotLeaseRenewInterval, max(leaseUntil.Sub(started)/3, 0))
	// Update only the lease this refresh owns so a stale failed attempt whose
	// lease was already replaced cannot overwrite a newer refresh's lease.
	backoffLease := func() {
		backoff := facetSnapshotBackoffs.recordFailure(s.Pool, org, corpusID, generation, prevTakenAt)
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		_, _ = s.Pool.Exec(cleanup, `UPDATE facet_snapshots SET refreshing_until=now()+$3::float8*interval '1 second' WHERE organization=$1 AND corpus_id=$2 AND refreshing_until=$4`,
			org, corpusID, backoff.Seconds(), leaseUntil)
	}
	clearLease := func() error {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		_, err := s.Pool.Exec(cleanup, `UPDATE facet_snapshots SET refreshing_until=NULL WHERE organization=$1 AND corpus_id=$2 AND refreshing_until=$3`, org, corpusID, leaseUntil)
		return err
	}
	fields := slices.DeleteFunc(slices.Clone(declared), func(f content.FacetField) bool {
		return f.Field == corpus.PersonsField
	})
	for i := range fields {
		fields[i].Limit, fields[i].Interval = facetSnapshotValues, ""
		if fields[i].Type == "datetime" {
			fields[i].Limit, fields[i].Interval = facetSnapshotDays, "day"
		}
	}
	q := content.FacetQuery{Records: content.RecordQuery{CorpusIDs: []string{corpusID}, FilterRoutes: []content.CatalogFilterRoute{{CorpusID: corpusID, GenerationID: generation}}}, Fields: fields}
	estimated, err := s.estimateFacetSnapshotRecords(ctx, org, corpusID)
	if err != nil {
		backoffLease()
		return err
	}
	sliceCount := facetSnapshotSliceCount(estimated)
	var snap facetSnapshot
	if sliceCount <= 1 {
		work, cancel := context.WithTimeout(ctx, facetSnapshotDeadline)
		defer cancel()
		err = s.bounded(work, facetSnapshotDeadline, facetSnapshotDeadline, facetSnapshotWorkMem, pgx.ReadCommitted, func(tx pgx.Tx) error {
			var err error
			snap, err = s.buildFacetSnapshot(work, tx, org, q)
			return err
		})
	} else {
		work, cancel := context.WithTimeout(ctx, facetSnapshotTotalBudget)
		defer cancel()
		snap, leaseUntil, err = s.buildFacetSnapshotSliced(work, org, q, sliceCount, leaseUntil, startMono, renewInterval)
	}
	if errors.Is(err, errSnapshotRouteChanged) {
		facetSnapshotBackoffs.reset(s.Pool, org, corpusID)
		return clearLease()
	}
	if errors.Is(err, errSnapshotLeaseLost) {
		return err
	}
	if err != nil {
		backoffLease()
		return err
	}
	data, err := json.Marshal(snap)
	if err != nil {
		backoffLease()
		return err
	}
	tag, err := s.Pool.Exec(ctx, `UPDATE facet_snapshots SET generation_id=$3,data=$4,taken_at=$5,duration_ms=$6,refreshing_until=NULL
 WHERE organization=$1 AND corpus_id=$2 AND refreshing_until=$7
 AND COALESCE(`+routedGenerationSQL("$1", "$2")+`=$3,false)`,
		org, corpusID, generation, data, started, max(time.Since(startMono).Milliseconds(), 0), leaseUntil)
	if err != nil {
		backoffLease()
		return err
	}
	facetSnapshotBackoffs.reset(s.Pool, org, corpusID)
	if tag.RowsAffected() == 0 {
		// Either the route changed after the final slice or our lease was
		// replaced. Clear refreshing_until only if we still own it.
		_ = clearLease()
	}
	return nil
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

const (
	// facetSampleStatusFromSQL checks whether every active requested Corpus has
	// completed corpus_record_totals bootstrap. OFFSET 0 isolates the check so
	// PostgreSQL only executes the selected CASE branch at runtime.
	facetSampleStatusFromSQL = ` FROM (SELECT coalesce(bool_and(coalesce(b.complete,false)),true) AS ready
 FROM unnest($2::text[]) req(corpus_id)
 LEFT JOIN corpora c ON (c.organization,c.id)=($1,req.corpus_id)
 LEFT JOIN corpus_record_bootstrap b ON (b.organization,b.corpus_id)=($1,req.corpus_id)
 WHERE NOT coalesce(c.archived,false) OFFSET 0) status`

	// facetSampleUnrestrictedSQL reads the striped corpus_record_totals (at most
	// 16 rows per Corpus) in one round trip when bootstrap is complete, scaled to
	// the same 1/256 probe unit as the fallback prefix scan on records so
	// PostgreSQL skips scanning records entirely while preserving single-RTT
	// fallback when uninitialized.
	facetSampleUnrestrictedSQL = `SELECT CASE WHEN status.ready THEN (
 SELECT (GREATEST(coalesce(sum(t.catalog),0)::bigint,0) / 256)
 FROM corpus_record_totals t
 JOIN corpora c ON (c.organization,c.id)=(t.organization,t.corpus_id)
 WHERE t.organization=$1 AND t.corpus_id=ANY($2::text[]) AND NOT c.archived
) ELSE (
 SELECT count(*) FROM records WHERE organization=$1 AND corpus_id=ANY($2::text[]) AND id COLLATE "C">=$3 AND id COLLATE "C"<$4
) END` + facetSampleStatusFromSQL

	// facetSampleTotalsSQL reads the bootstrapped catalog total so ACL-restricted
	// requests can adaptively narrow their records prefix probe window.
	facetSampleTotalsSQL = `SELECT status.ready, CASE WHEN status.ready THEN (
 SELECT GREATEST(coalesce(sum(t.catalog),0)::bigint,0)
 FROM corpus_record_totals t
 JOIN corpora c ON (c.organization,c.id)=(t.organization,t.corpus_id)
 WHERE t.organization=$1 AND t.corpus_id=ANY($2::text[]) AND NOT c.archived
) ELSE 0::bigint END` + facetSampleStatusFromSQL
)

// sampleFacets counts the Records whose ID falls in a range sized for about
// facetSampleRecords of them, and scales the counts up.
func (s RecordStore) sampleFacets(ctx context.Context, org string, q content.FacetQuery) (content.FacetCounts, error) {
	bound, err := s.facetSampleBound(ctx, org, q)
	if err != nil {
		return content.FacetCounts{}, err
	}
	return s.countFacetSample(ctx, org, q, bound)
}

func (s RecordStore) facetSampleBound(ctx context.Context, org string, q content.FacetQuery) (int, error) {
	ids := make([]string, 0, len(q.Records.FilterRoutes))
	for _, r := range q.Records.FilterRoutes {
		ids = append(ids, r.CorpusID)
	}
	if len(ids) == 0 {
		return facetSampleSpan, nil
	}
	if _, enforced := visibility.Principals(ctx); !enforced {
		var probe int64
		if err := database(ctx, s.Pool).QueryRow(ctx, facetSampleUnrestrictedSQL, org, ids, recordIDPrefix, recordIDPrefix+"01").Scan(&probe); err != nil {
			return 0, err
		}
		return facetSampleBoundForProbe(probe, 256), nil
	}
	var ready bool
	var corpusTotal int64
	if err := database(ctx, s.Pool).QueryRow(ctx, facetSampleTotalsSQL, org, ids).Scan(&ready, &corpusTotal); err != nil {
		return 0, err
	}
	if ready && corpusTotal == 0 {
		return facetSampleSpan, nil
	}
	upper, divisor := facetSampleProbeWindow(corpusTotal, ready)
	probe, err := s.probeFacetSampleRecords(ctx, org, ids, upper)
	if err != nil {
		return 0, err
	}
	// A 1/65536 probe can miss sparse ACL grants (~15k–100k visible records out
	// of >64M); widen one step to 1/4096 (~3.7+ expected hits at 15k visible)
	// without falling all the way back to a 1/256 scan.
	if probe == 0 && divisor > 4096 {
		upper, divisor = recordIDPrefix+"001", 4096
		probe, err = s.probeFacetSampleRecords(ctx, org, ids, upper)
		if err != nil {
			return 0, err
		}
	}
	return facetSampleBoundForProbe(probe, divisor), nil
}

func (s RecordStore) probeFacetSampleRecords(ctx context.Context, org string, ids []string, upper string) (int64, error) {
	var probe int64
	args := []any{org, ids, recordIDPrefix, upper}
	acl := visibilityPredicate(ctx, &args, "records")
	err := database(ctx, s.Pool).QueryRow(ctx, `SELECT count(*) FROM records WHERE organization=$1 AND corpus_id=ANY($2::text[]) AND id COLLATE "C">=$3 AND id COLLATE "C"<$4`+acl, args...).Scan(&probe)
	return probe, err
}

func facetSampleProbeWindow(corpusTotal int64, ready bool) (upper string, divisor int64) {
	if ready {
		switch {
		case corpusTotal > facetProbeLargeCutoff:
			return recordIDPrefix + "0001", 65536
		case corpusTotal > facetProbeMediumCutoff:
			return recordIDPrefix + "001", 4096
		}
	}
	return recordIDPrefix + "01", 256
}

func facetSampleBoundForProbe(probe, divisor int64) int {
	if probe <= 0 || divisor <= 0 {
		return facetSampleSpan
	}
	total := float64(probe) * float64(divisor)
	if total <= facetSampleRecords {
		return facetSampleSpan
	}
	bound := int(math.Ceil(float64(facetSampleRecords) * float64(facetSampleSpan) / total))
	return min(max(bound, 1), facetSampleSpan)
}

func facetSamplePrefix(bound int) string {
	if bound <= 0 || bound >= facetSampleSpan {
		return ""
	}
	return recordIDPrefix + fmt.Sprintf("%06x", bound)
}

func facetSampleFraction(bound int) float64 {
	if bound <= 0 || bound >= facetSampleSpan {
		return 1
	}
	return float64(bound) / float64(facetSampleSpan)
}

func (s RecordStore) countFacetSample(ctx context.Context, org string, q content.FacetQuery, bound int) (content.FacetCounts, error) {
	// The rest of the request's time bounds the count on the server too.
	limit := facetSampleDeadline
	if deadline, ok := ctx.Deadline(); ok {
		limit = time.Until(deadline)
	}
	below := facetSamplePrefix(bound)
	counted, err := s.boundedFacetRows(ctx, org, q, below, limit, "")
	if err != nil {
		return content.FacetCounts{}, err
	}
	if below == "" {
		items, err := decodeFacets(q.Fields, counted)
		return content.FacetCounts{Items: items}, err
	}
	fraction := facetSampleFraction(bound)
	for _, buckets := range counted {
		for i := range buckets {
			buckets[i].Count = int64(math.Round(float64(buckets[i].Count) / fraction))
		}
	}
	items, err := decodeFacets(q.Fields, counted)
	return content.FacetCounts{Items: items, Approximate: true, SampleFraction: fraction}, err
}
