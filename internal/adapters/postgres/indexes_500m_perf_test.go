package postgres

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

const indexes500mPerfBackfillRows int64 = 12345

type indexes500mPerfDDLRecord struct {
	sql       string
	remaining time.Duration
}

type indexes500mPerfBackfillRecord struct {
	sql       string
	remaining time.Duration
	affected  int64
}

type indexes500mPerfFakeBackend struct {
	mu sync.Mutex

	sessionTimeouts []time.Duration
	lockAcquired    bool
	legacyRetired   bool

	// states maps index name -> current catalog inspection state.
	states map[string]indexInspection

	// createDelays simulates per-index CREATE INDEX CONCURRENTLY duration.
	createDelays map[string]time.Duration
	// createStall hangs the index build until ctx expires, leaving an invalid
	// catalog entry (matching PostgreSQL's canceled concurrent build behavior).
	createStall map[string]bool

	inspectCalls [][]string
	ddlRecords   []indexes500mPerfDDLRecord

	backfillRemaining map[string]int64
	backfillLocked    map[string]bool
	backfillDelay     time.Duration
	backfillRecords   []indexes500mPerfBackfillRecord
}

func indexes500mPerfNewFakeBackend() *indexes500mPerfFakeBackend {
	states := make(map[string]indexInspection, len(concurrentIndexes)+len(retiredIndexes))
	for _, def := range concurrentIndexes {
		states[def.Name] = indexInspection{found: true, valid: true, matches: true}
	}
	for _, retired := range retiredIndexes {
		states[retired.Replacement.Name] = indexInspection{found: true, valid: true, matches: true}
	}
	return &indexes500mPerfFakeBackend{
		lockAcquired:      true,
		states:            states,
		createDelays:      make(map[string]time.Duration),
		createStall:       make(map[string]bool),
		backfillRemaining: make(map[string]int64),
		backfillLocked:    make(map[string]bool),
	}
}

func (f *indexes500mPerfFakeBackend) configureSession(ctx context.Context, perIndexTimeout time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sessionTimeouts = append(f.sessionTimeouts, perIndexTimeout)
	return nil
}

func (f *indexes500mPerfFakeBackend) tryAdvisoryLock(ctx context.Context, _ int64) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lockAcquired, nil
}

func (f *indexes500mPerfFakeBackend) ensureMetadataCatalogSync(ctx context.Context) error {
	return ctx.Err()
}

func (f *indexes500mPerfFakeBackend) legacyFacetsRetired(ctx context.Context) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.legacyRetired, nil
}

func (f *indexes500mPerfFakeBackend) inspectIndexes(ctx context.Context, defs []indexDefinition) ([]indexInspection, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	names := make([]string, len(defs))
	out := make([]indexInspection, len(defs))
	for i, def := range defs {
		names[i] = def.Name
		out[i] = f.states[def.Name]
	}
	f.inspectCalls = append(f.inspectCalls, names)
	return out, nil
}

func indexes500mPerfExtractIndexName(sql string) string {
	for _, prefix := range []string{
		"CREATE INDEX CONCURRENTLY IF NOT EXISTS ",
		"DROP INDEX CONCURRENTLY IF EXISTS ",
	} {
		if strings.HasPrefix(sql, prefix) {
			rest := strings.TrimPrefix(sql, prefix)
			name, _, _ := strings.Cut(rest, " ")
			return strings.Trim(name, `"`)
		}
	}
	return ""
}

func indexes500mPerfParseBackfillSQL(sql string) (marker string, limit int, ok bool) {
	switch {
	case strings.Contains(sql, "WHERE NOT filter_indexed"):
		marker = "filter_indexed"
	case strings.Contains(sql, "WHERE NOT compact_indexed"):
		marker = "compact_indexed"
	default:
		return "", 0, false
	}
	_, after, found := strings.Cut(sql, "LIMIT ")
	if !found {
		return "", 0, false
	}
	limitStr, _, _ := strings.Cut(after, " ")
	n, err := strconv.Atoi(limitStr)
	if err != nil {
		return "", 0, false
	}
	return marker, n, true
}

func indexes500mPerfContextRemaining(ctx context.Context) time.Duration {
	if deadline, ok := ctx.Deadline(); ok {
		return time.Until(deadline)
	}
	return -1
}

func (f *indexes500mPerfFakeBackend) execDDL(ctx context.Context, sql string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	rem := indexes500mPerfContextRemaining(ctx)
	name := indexes500mPerfExtractIndexName(sql)

	f.mu.Lock()
	f.ddlRecords = append(f.ddlRecords, indexes500mPerfDDLRecord{sql: sql, remaining: rem})
	stall := strings.HasPrefix(sql, "CREATE INDEX CONCURRENTLY") && f.createStall[name]
	delay := time.Duration(0)
	if strings.HasPrefix(sql, "CREATE INDEX CONCURRENTLY") {
		delay = f.createDelays[name]
	}
	f.mu.Unlock()

	if stall {
		<-ctx.Done()
		f.mu.Lock()
		f.states[name] = indexInspection{found: true, valid: false, matches: true}
		f.mu.Unlock()
		return ctx.Err()
	}
	if delay > 0 {
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			f.mu.Lock()
			f.states[name] = indexInspection{found: true, valid: false, matches: true}
			f.mu.Unlock()
			return ctx.Err()
		case <-timer.C:
		}
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case strings.HasPrefix(sql, "CREATE INDEX CONCURRENTLY"):
		f.states[name] = indexInspection{found: true, valid: true, matches: true}
	case strings.HasPrefix(sql, "DROP INDEX CONCURRENTLY"):
		delete(f.states, name)
	}
	return nil
}

func (f *indexes500mPerfFakeBackend) execBackfillBatch(ctx context.Context, sql string) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	marker, limit, ok := indexes500mPerfParseBackfillSQL(sql)
	if !ok {
		return 0, fmt.Errorf("unexpected backfill SQL: %s", sql)
	}
	rem := indexes500mPerfContextRemaining(ctx)

	f.mu.Lock()
	delay := f.backfillDelay
	f.mu.Unlock()
	if delay > 0 {
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return 0, ctx.Err()
		case <-timer.C:
		}
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	left := f.backfillRemaining[marker]
	affected := min(left, int64(limit))
	f.backfillRemaining[marker] = left - affected
	f.backfillRecords = append(f.backfillRecords, indexes500mPerfBackfillRecord{
		sql:       sql,
		remaining: rem,
		affected:  affected,
	})
	return affected, nil
}

func (f *indexes500mPerfFakeBackend) hasPendingBackfill(ctx context.Context, marker string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.backfillRemaining[marker] > 0 || f.backfillLocked[marker], nil
}

func (f *indexes500mPerfFakeBackend) pruneLegacyFacets(ctx context.Context, _ IndexMaintenanceOptions) error {
	return ctx.Err()
}

// TestIndexes500mPerfPerIndexTimeoutDoesNotStarveLaterIndexes proves that each
// CREATE INDEX CONCURRENTLY gets its own bounded PerIndexTimeout rather than a
// single shrinking 30-minute shared budget across the entire maintenance pass,
// while already-valid indexes are skipped via a single batched catalog probe.
func TestIndexes500mPerfPerIndexTimeoutDoesNotStarveLaterIndexes(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := indexes500mPerfNewFakeBackend()
		targets := []string{
			"segments_by_segmentation",
			"serving_record_versions",
			"projection_metadata_by_generation",
		}
		for _, name := range targets {
			delete(backend.states, name)
			// 3 × 20m = 60m total (> 30m DefaultIndexStepTimeout), but each
			// individual index completes within its own 30m per-index budget.
			backend.createDelays[name] = 20 * time.Minute
		}

		var progress []IndexMaintenanceProgress
		started := time.Now()
		err := runIndexMaintenance(context.Background(), backend, IndexMaintenanceOptions{
			OnProgress: func(p IndexMaintenanceProgress) {
				progress = append(progress, p)
			},
		})
		elapsed := time.Since(started)
		if err != nil {
			t.Fatalf("runIndexMaintenance failed across 60m multi-index build: %v", err)
		}
		if elapsed != 60*time.Minute {
			t.Fatalf("elapsed virtual time = %s, want 60m", elapsed)
		}

		// Startup catalog probe runs ONCE covering every concurrent + retired
		// index definition; post-build verification inspects only the 3 built
		// indexes, never the 32 already-valid indexes.
		wantStartup := len(concurrentIndexes) + len(retiredIndexes)
		if len(backend.inspectCalls) != 1+len(targets) {
			t.Fatalf("inspectIndexes calls = %d, want %d (1 batched startup + %d post-build verifies)",
				len(backend.inspectCalls), 1+len(targets), len(targets))
		}
		if len(backend.inspectCalls[0]) != wantStartup {
			t.Fatalf("startup batched probe inspected %d defs, want %d", len(backend.inspectCalls[0]), wantStartup)
		}

		var created []string
		for _, rec := range backend.ddlRecords {
			if strings.HasPrefix(rec.sql, "CREATE INDEX CONCURRENTLY") {
				name := indexes500mPerfExtractIndexName(rec.sql)
				created = append(created, name)
				if rec.remaining < DefaultIndexStepTimeout-time.Second || rec.remaining > DefaultIndexStepTimeout {
					t.Fatalf("index %s received remaining budget %s, want fresh %s",
						name, rec.remaining, DefaultIndexStepTimeout)
				}
			}
		}
		if len(created) != len(targets) {
			t.Fatalf("created indexes = %v, want %v", created, targets)
		}
		for i := range targets {
			if created[i] != targets[i] {
				t.Fatalf("created order = %v, want deterministic %v", created, targets)
			}
		}

		var skippedValid, createdProgress, probeProgress int
		for _, p := range progress {
			switch {
			case p.Phase == "inspect" && p.Action == "probe":
				probeProgress++
			case p.Phase == "index" && p.Action == "skip_valid":
				skippedValid++
			case p.Phase == "index" && p.Action == "create":
				createdProgress++
			}
		}
		if probeProgress != 1 || skippedValid != len(concurrentIndexes)-len(targets) || createdProgress != len(targets) {
			t.Fatalf("progress counts: probe=%d skip_valid=%d create=%d, want 1/%d/%d",
				probeProgress, skippedValid, createdProgress, len(concurrentIndexes)-len(targets), len(targets))
		}
	})
}

// TestIndexes500mPerfSingleIndexTimeoutResumableRecovery proves that a single
// stalled index hits its own PerIndexTimeout cleanly without hanging forever,
// preserves previously completed valid indexes, and resumes on retry by
// skipping valid indexes, dropping the invalid catalog entry, and rebuilding
// remaining indexes with fresh per-index budgets.
func TestIndexes500mPerfSingleIndexTimeoutResumableRecovery(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := indexes500mPerfNewFakeBackend()
		first := "embedding_files_by_version"
		stalled := "audit_events_by_actor_id"
		later := "segments_by_segmentation"
		for _, name := range []string{first, stalled, later} {
			delete(backend.states, name)
		}
		backend.createDelays[first] = 20 * time.Minute
		backend.createStall[stalled] = true
		backend.createDelays[later] = 20 * time.Minute

		err := runIndexMaintenance(context.Background(), backend, IndexMaintenanceOptions{})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("first pass with stalled index: got %v, want context.DeadlineExceeded", err)
		}
		if !strings.Contains(err.Error(), "build index "+stalled) {
			t.Fatalf("error %q does not identify stalled index %s", err.Error(), stalled)
		}
		if s := backend.states[first]; !s.found || !s.valid || !s.matches {
			t.Fatalf("first index %s was not preserved as valid: %+v", first, s)
		}
		if s := backend.states[stalled]; !s.found || s.valid || !s.matches {
			t.Fatalf("stalled index %s should be marked invalid in catalog: %+v", stalled, s)
		}

		// Clear the stall and retry: first index must be skipped, stalled index
		// must be dropped and rebuilt, and later index must build with its own
		// full 30m budget (20m + 20m = 40m total on retry).
		backend.createStall[stalled] = false
		backend.createDelays[stalled] = 20 * time.Minute
		backend.ddlRecords = nil
		backend.inspectCalls = nil

		if err := runIndexMaintenance(context.Background(), backend, IndexMaintenanceOptions{}); err != nil {
			t.Fatalf("resumed runIndexMaintenance failed: %v", err)
		}

		var droppedStalled bool
		var rebuilt []string
		for _, rec := range backend.ddlRecords {
			if rec.sql == `DROP INDEX CONCURRENTLY IF EXISTS "audit_events_by_actor_id"` {
				droppedStalled = true
			}
			if strings.HasPrefix(rec.sql, "CREATE INDEX CONCURRENTLY") {
				rebuilt = append(rebuilt, indexes500mPerfExtractIndexName(rec.sql))
				if rec.remaining < DefaultIndexStepTimeout-time.Second {
					t.Fatalf("resumed DDL %q received shrinking budget %s, want ~%s",
						rec.sql, rec.remaining, DefaultIndexStepTimeout)
				}
			}
		}
		if !droppedStalled {
			t.Fatal("resumed pass did not drop invalid catalog entry before rebuilding")
		}
		wantRebuilt := []string{stalled, later}
		if len(rebuilt) != len(wantRebuilt) || rebuilt[0] != wantRebuilt[0] || rebuilt[1] != wantRebuilt[1] {
			t.Fatalf("rebuilt indexes on retry = %v, want %v (already-valid %s must be skipped)",
				rebuilt, wantRebuilt, first)
		}
	})
}

// TestIndexes500mPerfParentCancellationPropagatesImmediately ensures per-index
// step timeouts remain derived from the caller's context so shutdown cancels
// in-flight DDL immediately instead of waiting for PerIndexTimeout.
func TestIndexes500mPerfParentCancellationPropagatesImmediately(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := indexes500mPerfNewFakeBackend()
		delete(backend.states, "segments_by_segmentation")
		backend.createStall["segments_by_segmentation"] = true

		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			errCh <- runIndexMaintenance(ctx, backend, IndexMaintenanceOptions{})
		}()

		time.Sleep(5 * time.Minute)
		cancel()
		err := <-errCh
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("parent cancel during index build: got %v, want context.Canceled", err)
		}
	})
}

// TestIndexes500mPerfFacetBackfillBatchSizeProgressAndPerBatchTimeout verifies:
//   - option defaults (5000) and upper cap (MaxFacetBackfillBatchSize)
//   - literal SQL LIMIT generation and PostgreSQL statement_timeout formatting
//   - 10x larger default batching (12,345 rows -> 3 non-empty batches instead of 25)
//   - per-batch timeout reset across a >30m multi-batch backfill
//   - structured progress reporting and SKIP LOCKED ErrIndexBusy idempotency
func TestIndexes500mPerfFacetBackfillBatchSizeProgressAndPerBatchTimeout(t *testing.T) {
	t.Parallel()

	// Option normalization and safe capping.
	if got := (IndexMaintenanceOptions{}).normalized(); got.FacetBackfillBatchSize != DefaultFacetBackfillBatchSize ||
		got.PerIndexTimeout != DefaultIndexStepTimeout || got.ControlTimeout != DefaultIndexControlTimeout {
		t.Fatalf("zero options normalized to %+v", got)
	}
	if got := (IndexMaintenanceOptions{FacetBackfillBatchSize: -10}).normalized(); got.FacetBackfillBatchSize != DefaultFacetBackfillBatchSize {
		t.Fatalf("negative batch size normalized to %d, want %d", got.FacetBackfillBatchSize, DefaultFacetBackfillBatchSize)
	}
	if got := (IndexMaintenanceOptions{FacetBackfillBatchSize: MaxFacetBackfillBatchSize + 50000}).normalized(); got.FacetBackfillBatchSize != MaxFacetBackfillBatchSize {
		t.Fatalf("oversized batch size normalized to %d, want cap %d", got.FacetBackfillBatchSize, MaxFacetBackfillBatchSize)
	}
	if got := (IndexMaintenanceOptions{FacetBackfillBatchSize: 2500}).normalized(); got.FacetBackfillBatchSize != 2500 {
		t.Fatalf("custom batch size normalized to %d, want 2500", got.FacetBackfillBatchSize)
	}

	// SQL batch limit and statement_timeout formatting invariants.
	defaultBatchSQL := backfillFacetBatchSQL("compact_indexed", "compact_indexed=true", DefaultFacetBackfillBatchSize)
	if !strings.Contains(defaultBatchSQL, "LIMIT 5000 FOR UPDATE SKIP LOCKED") {
		t.Fatalf("default backfill SQL missing LIMIT 5000: %s", defaultBatchSQL)
	}
	if strings.Contains(defaultBatchSQL, "LIMIT 500 ") {
		t.Fatalf("default backfill SQL still uses legacy LIMIT 500: %s", defaultBatchSQL)
	}
	for _, tc := range []struct {
		dur  time.Duration
		want string
	}{
		{30 * time.Minute, "SET lock_timeout = '0'; SET statement_timeout = '30min'"},
		{2 * time.Hour, "SET lock_timeout = '0'; SET statement_timeout = '120min'"},
		{45 * time.Second, "SET lock_timeout = '0'; SET statement_timeout = '45s'"},
		{250 * time.Millisecond, "SET lock_timeout = '0'; SET statement_timeout = '250ms'"},
		{100 * time.Microsecond, "SET lock_timeout = '0'; SET statement_timeout = '1ms'"},
	} {
		if got := sessionTimeoutSQL(tc.dur); got != tc.want {
			t.Fatalf("sessionTimeoutSQL(%s) = %q, want %q", tc.dur, got, tc.want)
		}
	}

	synctest.Test(t, func(t *testing.T) {
		backend := indexes500mPerfNewFakeBackend()
		backend.backfillRemaining["compact_indexed"] = indexes500mPerfBackfillRows
		// 4 batches (5000 + 5000 + 2345 + 0) × 15m = 60m > 30m PerIndexTimeout.
		backend.backfillDelay = 15 * time.Minute

		var progress []IndexMaintenanceProgress
		err := runBackfillFacetIndex(context.Background(), backend, "compact_indexed", "compact_indexed=true", IndexMaintenanceOptions{
			OnProgress: func(p IndexMaintenanceProgress) {
				progress = append(progress, p)
			},
		})
		if err != nil {
			t.Fatalf("multi-batch backfill exceeding 30m total failed: %v", err)
		}

		wantAffected := []int64{5000, 5000, 2345, 0}
		if len(backend.backfillRecords) != len(wantAffected) {
			t.Fatalf("backfill batches executed = %d, want %d", len(backend.backfillRecords), len(wantAffected))
		}
		for i, rec := range backend.backfillRecords {
			if rec.affected != wantAffected[i] {
				t.Fatalf("batch %d affected = %d, want %d", i+1, rec.affected, wantAffected[i])
			}
			if rec.remaining < DefaultIndexStepTimeout-time.Second {
				t.Fatalf("batch %d received shrinking timeout %s, want fresh %s",
					i+1, rec.remaining, DefaultIndexStepTimeout)
			}
		}

		// Progress must report 3 committed batches + 1 completion snapshot.
		if len(progress) != 4 {
			t.Fatalf("progress events = %d (%+v), want 4", len(progress), progress)
		}
		wantTotals := []int64{5000, 10000, 12345}
		for i, wantTotal := range wantTotals {
			p := progress[i]
			if p.Phase != "backfill" || p.Target != "compact_indexed" || p.Action != "batch" ||
				p.BatchNumber != i+1 || p.RowsAffected != wantAffected[i] || p.TotalRows != wantTotal || p.BatchSize != 5000 {
				t.Fatalf("progress[%d] = %+v, want batch=%d rows=%d total=%d size=5000",
					i, p, i+1, wantAffected[i], wantTotal)
			}
		}
		done := progress[3]
		if done.Action != "complete" || done.TotalRows != indexes500mPerfBackfillRows || done.BatchNumber != 3 {
			t.Fatalf("completion progress = %+v, want action=complete total=%d batches=3", done, indexes500mPerfBackfillRows)
		}

		// SKIP LOCKED busy contract: unlocked rows commit, locked rows return ErrIndexBusy.
		backend.backfillDelay = 0
		backend.backfillRemaining["compact_indexed"] = 700
		backend.backfillLocked["compact_indexed"] = true
		if err := runBackfillFacetIndex(context.Background(), backend, "compact_indexed", "compact_indexed=true", IndexMaintenanceOptions{}); !errors.Is(err, ErrIndexBusy) {
			t.Fatalf("locked pending rows: got %v, want ErrIndexBusy", err)
		}
		if backend.backfillRemaining["compact_indexed"] != 0 {
			t.Fatalf("unlocked pending rows were not committed before returning ErrIndexBusy: remaining=%d",
				backend.backfillRemaining["compact_indexed"])
		}
	})
}

func indexes500mPerfSeedPendingMetadata(t *testing.T, ctx context.Context, exec func(string), org string, count int) {
	t.Helper()
	exec(fmt.Sprintf(`INSERT INTO corpora(organization,id,request_key,canonical_request,name,retrieval)
 VALUES('%s','corpus','corpus',decode('','hex'),'Backfill fixture','{}')`, org))
	exec(fmt.Sprintf(`INSERT INTO records(organization,id,corpus_id,namespace,record_key,current_version_id)
 SELECT '%s','r'||lpad(i::text,6,'0'),'corpus','pub','k'||i,'v'||i FROM generate_series(1,%d) i`, org, count))
	exec(fmt.Sprintf(`INSERT INTO accepted_revisions(organization,record_id,slot,digest,version_id,acceptance_order,source_position,command)
 SELECT organization,id,'text',record_key,current_version_id,1,'','{}' FROM records WHERE organization='%s'`, org))
	exec(fmt.Sprintf(`INSERT INTO projection_metadata(organization,version_id,generation_id,data)
 SELECT organization,current_version_id,'gen',jsonb_build_object('kind',CASE WHEN right(record_key,1)='0' THEN 'alpha' ELSE 'beta' END)
 FROM records WHERE organization='%s'`, org))
	exec(fmt.Sprintf(`DELETE FROM projection_metadata_filter_values WHERE organization='%s';
 DELETE FROM facet_postings WHERE scope_id IN (SELECT scope_id FROM facet_scopes WHERE organization='%s');
 UPDATE projection_metadata SET filter_indexed=false,compact_indexed=false WHERE organization='%s'`, org, org, org))
}

// TestIndexes500mPerfPostgresBackfillAndWarmStartup verifies against real
// PostgreSQL (under `make adapter-postgres`) that:
//   - warm startup still uses 1 batched pg_class probe and <= 12 SQL RTTs
//   - default LIMIT 5000 backfills 1,200 pending rows in 1 non-empty batch
//   - a configured FacetBackfillBatchSize=500 executes 3 batches with exact parity
//   - re-running after completion is an idempotent warm no-op
func TestIndexes500mPerfPostgresBackfillAndWarmStartup(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()

	pool := indexedAdapterPool(t, ctx)
	exec := func(sql string) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatalf("exec %q: %v", sql, err)
		}
	}

	// 1. Warm startup keeps 1 batched pg_class probe, <= 12 RTTs, and LIMIT 5000.
	trace := &statementTrace{}
	traced := tracedPool(t, ctx, pool, trace)
	if err := EnsureIndexesWithOptions(ctx, traced, IndexMaintenanceOptions{}); err != nil {
		t.Fatalf("warm EnsureIndexesWithOptions failed: %v", err)
	}
	warmStmts := trace.take()
	var catalogQueries, limit5000Queries int
	for _, sql := range warmStmts {
		if strings.Contains(sql, "FROM pg_class") {
			catalogQueries++
		}
		if strings.Contains(sql, "LIMIT 5000 FOR UPDATE SKIP LOCKED") {
			limit5000Queries++
		}
		if strings.Contains(sql, "LIMIT 500 FOR UPDATE SKIP LOCKED") {
			t.Fatalf("warm startup unexpectedly used legacy LIMIT 500:\n%s", sql)
		}
	}
	if catalogQueries != 1 || limit5000Queries != 2 || len(warmStmts) > 12 {
		t.Fatalf("warm startup stats: catalog=%d limit5000=%d total=%d (want 1/2/<=12)",
			catalogQueries, limit5000Queries, len(warmStmts))
	}

	// 2. Seed 1,200 pending metadata rows and verify default LIMIT 5000 finishes
	// in 1 non-empty batch.
	const rowCount = 1200
	indexes500mPerfSeedPendingMetadata(t, ctx, exec, "org_backfill", rowCount)
	var defaultProgress []IndexMaintenanceProgress
	if err := EnsureIndexesWithOptions(ctx, traced, IndexMaintenanceOptions{
		OnProgress: func(p IndexMaintenanceProgress) {
			if p.Phase == "backfill" {
				defaultProgress = append(defaultProgress, p)
			}
		},
	}); err != nil {
		t.Fatalf("default 5000-batch backfill failed: %v", err)
	}
	trace.take()

	var pending int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM projection_metadata WHERE NOT filter_indexed OR NOT compact_indexed`).Scan(&pending); err != nil || pending != 0 {
		t.Fatalf("pending rows after default backfill = %d (err=%v), want 0", pending, err)
	}
	var filterBatches int
	var filterTotal int64
	for _, p := range defaultProgress {
		if p.Target == "filter_indexed" && p.Action == "batch" {
			filterBatches++
			filterTotal = p.TotalRows
		}
	}
	if filterBatches != 1 || filterTotal != rowCount {
		t.Fatalf("default 5000-batch filter_indexed progress: batches=%d total=%d, want 1/%d (%+v)",
			filterBatches, filterTotal, rowCount, defaultProgress)
	}

	// 3. Re-mark compact_indexed=false on all 1,200 rows and verify configured
	// FacetBackfillBatchSize=500 executes 3 batches (500, 500, 200) and keeps
	// exact legacy/compact parity (verified by retire_legacy_facet_scope).
	exec(`DELETE FROM facet_postings WHERE scope_id IN (SELECT scope_id FROM facet_scopes WHERE organization='org_backfill');
 UPDATE projection_metadata SET compact_indexed=false WHERE organization='org_backfill'`)
	var customProgress []IndexMaintenanceProgress
	if err := EnsureIndexesWithOptions(ctx, traced, IndexMaintenanceOptions{
		FacetBackfillBatchSize: 500,
		OnProgress: func(p IndexMaintenanceProgress) {
			if p.Phase == "backfill" && p.Target == "compact_indexed" && p.Action == "batch" {
				customProgress = append(customProgress, p)
			}
		},
	}); err != nil {
		t.Fatalf("configured 500-batch compact backfill failed: %v", err)
	}
	customStmts := trace.take()
	var sawLimit500 bool
	for _, sql := range customStmts {
		if strings.Contains(sql, "LIMIT 500 FOR UPDATE SKIP LOCKED") {
			sawLimit500 = true
		}
	}
	if !sawLimit500 {
		t.Fatal("configured FacetBackfillBatchSize=500 did not emit LIMIT 500")
	}
	wantSizes := []int64{500, 500, 200}
	if len(customProgress) != len(wantSizes) {
		t.Fatalf("compact_indexed custom batches = %d (%+v), want %d", len(customProgress), customProgress, len(wantSizes))
	}
	for i, want := range wantSizes {
		if customProgress[i].RowsAffected != want {
			t.Fatalf("batch %d rows = %d, want %d", i+1, customProgress[i].RowsAffected, want)
		}
	}
	// retire_legacy_facet_scope verifies exact legacy == compact postings parity.
	exec(`SELECT retire_legacy_facet_scope('org_backfill','corpus','gen')`)

	// 4. Re-running after backfill is idempotent and leaves zero pending work.
	if err := EnsureIndexesWithOptions(ctx, traced, IndexMaintenanceOptions{}); err != nil {
		t.Fatalf("post-backfill EnsureIndexesWithOptions failed: %v", err)
	}
}
