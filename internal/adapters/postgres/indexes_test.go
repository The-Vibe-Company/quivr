package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestConcurrentIndexDefinitionsInvariants(t *testing.T) {
	t.Parallel()

	seenConcurrent := make(map[string]struct{}, len(concurrentIndexes))
	for i, def := range concurrentIndexes {
		if def.Name == "" || def.Table == "" {
			t.Fatalf("concurrentIndexes[%d]: empty Name (%q) or Table (%q)", i, def.Name, def.Table)
		}
		if len(def.Columns) == 0 && def.ExpressionKeys == "" {
			t.Fatalf("concurrentIndexes[%d] (%s): must specify Columns or ExpressionKeys", i, def.Name)
		}
		if _, dup := seenConcurrent[def.Name]; dup {
			t.Fatalf("concurrentIndexes[%d]: duplicate index name %q", i, def.Name)
		}
		seenConcurrent[def.Name] = struct{}{}
	}

	seenRetired := make(map[string]struct{}, len(retiredIndexes))
	for i, retired := range retiredIndexes {
		name := retired.Index.Name
		if name == "" || retired.Index.Table == "" {
			t.Fatalf("retiredIndexes[%d]: empty Index Name or Table", i)
		}
		if retired.Replacement.Name == "" || retired.Replacement.Table == "" {
			t.Fatalf("retiredIndexes[%d]: empty Replacement Name or Table", i)
		}
		if _, overlap := seenConcurrent[name]; overlap {
			t.Fatalf("retiredIndexes[%d]: retired index %q overlaps concurrentIndexes", i, name)
		}
		if _, dup := seenRetired[name]; dup {
			t.Fatalf("retiredIndexes[%d]: duplicate retired index name %q", i, name)
		}
		seenRetired[name] = struct{}{}
	}

	defs := []indexDefinition{
		{Name: "idx_a", Table: "t1", Columns: []string{"c1"}},
		{Name: "idx_b", Table: "t2", ExpressionKeys: "lower(c1)", Predicate: "(c1 IS NOT NULL)"},
		{Name: "idx_a", Table: "t1", Columns: []string{"c1", "c2"}, Include: []string{"c3"}, Unique: true},
	}
	names, payload, err := buildIndexInspectionQueryArgs(defs)
	if err != nil {
		t.Fatalf("buildIndexInspectionQueryArgs: %v", err)
	}
	if len(names) != 2 || names[0] != "idx_a" || names[1] != "idx_b" {
		t.Fatalf("deduplicated names = %v, want [idx_a idx_b]", names)
	}
	// Nil slices must serialize as [] (never JSON null) for jsonb_to_recordset.
	if strings.Contains(string(payload), ":null") {
		t.Fatalf("serialized spec payload contains JSON null: %s", payload)
	}
	var decoded []indexInspectionSpec
	if err := json.Unmarshal(payload, &decoded); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if len(decoded) != len(defs) {
		t.Fatalf("decoded %d specs, want %d", len(decoded), len(defs))
	}
	for i, spec := range decoded {
		if spec.Ordinal != i || spec.Name != defs[i].Name || spec.Table != defs[i].Table {
			t.Fatalf("spec[%d] = %+v, want ordinal=%d name=%s table=%s", i, spec, i, defs[i].Name, defs[i].Table)
		}
		if spec.Columns == nil || spec.Include == nil {
			t.Fatalf("spec[%d] has nil slice after unmarshal: %+v", i, spec)
		}
	}
}

func TestEnsureIndexesWarmStartupCatalogRTTs(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	pool := indexedAdapterPool(t, ctx)
	trace := &statementTrace{}
	traced := tracedPool(t, ctx, pool, trace)

	if err := EnsureIndexes(ctx, traced); err != nil {
		t.Fatalf("warm EnsureIndexes failed: %v", err)
	}
	stmts := trace.take()

	var catalogInspects int
	for _, sql := range stmts {
		if strings.Contains(sql, "FROM pg_class") {
			catalogInspects++
			if !strings.Contains(sql, "c.relname = ANY($1)") || !strings.Contains(sql, "n.nspname = current_schema()") {
				t.Fatalf("batched catalog query missing expected pg_class/current_schema filter:\n%s", sql)
			}
		}
		if strings.HasPrefix(sql, "CREATE INDEX") {
			t.Fatalf("warm EnsureIndexes unexpectedly created an index: %s", sql)
		}
	}
	if catalogInspects != 1 {
		t.Fatalf("warm EnsureIndexes executed %d pg_class catalog queries, want 1 (total statements=%d)", catalogInspects, len(stmts))
	}
	// Warm startup inspects all concurrent + retired indexes in 1 RTT instead of
	// 38 sequential round trips (total statements: session setup, advisory lock,
	// trigger check, retirement flag, 1 batched catalog query, 2x2 backfill
	// probes, scope prune probe, legacy drop = 11).
	if len(stmts) > 12 {
		t.Fatalf("warm EnsureIndexes executed %d SQL round trips, want <= 12:\n%s", len(stmts), strings.Join(stmts, "\n---\n"))
	}
}

func TestEnsureIndexesBatchedInspectionParity(t *testing.T) {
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

	// 1. Batched inspection matches every expected concurrent, retired, and
	// replacement index (including unique segments_pkey).
	allDefs := make([]indexDefinition, 0, len(concurrentIndexes)+2*len(retiredIndexes))
	allDefs = append(allDefs, concurrentIndexes...)
	for _, retired := range retiredIndexes {
		allDefs = append(allDefs, retired.Index, retired.Replacement)
	}
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got, err := inspectIndexes(ctx, conn.Conn(), allDefs)
	conn.Release()
	if err != nil {
		t.Fatalf("inspectIndexes: %v", err)
	}
	for i, def := range concurrentIndexes {
		if !got[i].found || !got[i].valid || !got[i].matches {
			t.Fatalf("concurrent index %s: got %+v, want found=true valid=true matches=true", def.Name, got[i])
		}
	}
	offset := len(concurrentIndexes)
	for i, retired := range retiredIndexes {
		retState := got[offset+2*i]
		repState := got[offset+2*i+1]
		if retState.found {
			t.Fatalf("retired index %s unexpectedly present: %+v", retired.Index.Name, retState)
		}
		if !repState.found || !repState.valid || !repState.matches {
			t.Fatalf("replacement index %s: got %+v, want found=true valid=true matches=true", retired.Replacement.Name, repState)
		}
	}

	// 2. Non-index pg_class objects with the same name (both column and
	// expression indexes) must fail closed with ErrIndexConflict without
	// triggering a pg_get_indexdef SQL error, and remain untouched.
	for _, name := range []string{"segments_by_segmentation", "audit_events_by_actor_id"} {
		exec("DROP INDEX " + name)
		exec("CREATE VIEW " + name + " AS SELECT 1 AS sentinel")
		err := EnsureIndexes(ctx, pool)
		if !errors.Is(err, ErrIndexConflict) {
			t.Fatalf("non-index object %s: want ErrIndexConflict, got %v", name, err)
		}
		var relkind string
		if err := pool.QueryRow(ctx, `SELECT relkind::text FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE c.relname=$1 AND n.nspname=current_schema()`, name).Scan(&relkind); err != nil || relkind != "v" {
			t.Fatalf("conflicting view %s altered: relkind=%q err=%v", name, relkind, err)
		}
		exec("DROP VIEW " + name)
		if err := EnsureIndexes(ctx, pool); err != nil {
			t.Fatalf("EnsureIndexes after removing conflicting view %s: %v", name, err)
		}
	}

	// 3. Incompatible index definitions across expression, access method,
	// uniqueness, and predicate dimensions must fail closed with ErrIndexConflict.
	conflicts := []struct {
		name      string
		createSQL string
	}{
		{
			name:      "audit_events_by_actor_id",
			createSQL: "CREATE INDEX audit_events_by_actor_id ON audit_events (organization, actor, id)",
		},
		{
			name:      "projection_purges_cleanup_due",
			createSQL: "CREATE INDEX projection_purges_cleanup_due ON projection_purges USING hash (noticed_at) WHERE ((purged_at IS NULL) OR (cleanup_stage < 3))",
		},
		{
			name:      "projection_purges_cleanup_due",
			createSQL: "CREATE INDEX projection_purges_cleanup_due ON projection_purges (noticed_at) WHERE (purged_at IS NULL)",
		},
		{
			name:      "segments_by_segmentation",
			createSQL: "CREATE UNIQUE INDEX segments_by_segmentation ON segments (organization, segmentation_id)",
		},
	}
	for _, tc := range conflicts {
		exec("DROP INDEX " + tc.name)
		exec(tc.createSQL)
		if err := EnsureIndexes(ctx, pool); !errors.Is(err, ErrIndexConflict) {
			t.Fatalf("conflict %s (%s): want ErrIndexConflict, got %v", tc.name, tc.createSQL, err)
		}
		exec("DROP INDEX " + tc.name)
		if err := EnsureIndexes(ctx, pool); err != nil {
			t.Fatalf("EnsureIndexes after clearing conflict %s: %v", tc.name, err)
		}
	}

	// 4. current_schema() scoping: an identically named object in another schema
	// must not shadow or conflict with the current schema's index inspection.
	exec("CREATE SCHEMA other_index_scope")
	exec("CREATE TABLE other_index_scope.segments_by_segmentation (id int)")
	if err := EnsureIndexes(ctx, pool); err != nil {
		t.Fatalf("object in unrelated schema caused EnsureIndexes failure: %v", err)
	}
	exec("DROP SCHEMA other_index_scope CASCADE")

	// 5. Retired index handling: incompatible retired index refuses retirement;
	// matching retired index is dropped once its replacement is verified valid.
	exec("CREATE INDEX segments_lead ON segments (organization, segmentation_id)")
	if err := EnsureIndexes(ctx, pool); !errors.Is(err, ErrIndexConflict) {
		t.Fatalf("incompatible retired index: want ErrIndexConflict, got %v", err)
	}
	exec("DROP INDEX segments_lead")
	exec(`CREATE INDEX segments_lead ON segments (organization, segmentation_id, COALESCE(((derivation ->> 'ordinal'::text))::integer, 0), id) WHERE ((derivation -> 'region'::text) IS NULL)`)
	if err := EnsureIndexes(ctx, pool); err != nil {
		t.Fatalf("retiring matching legacy index failed: %v", err)
	}
	var retiredGone bool
	if err := pool.QueryRow(ctx, "SELECT to_regclass('segments_lead') IS NULL").Scan(&retiredGone); err != nil || !retiredGone {
		t.Fatalf("matching retired index segments_lead not dropped: gone=%t err=%v", retiredGone, err)
	}
}

func TestEnsureIndexesDeterministicOrderAndInvalidRecovery(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()

	pool := indexedAdapterPool(t, ctx)
	for _, name := range []string{"embedding_files_by_version", "audit_events_by_actor_id", "segments_by_segmentation"} {
		if _, err := pool.Exec(ctx, "DROP INDEX "+name); err != nil {
			t.Fatalf("drop %s: %v", name, err)
		}
	}

	// Leave a real invalid segments_by_segmentation catalog entry by canceling a
	// concurrent build while a writer holds ROW EXCLUSIVE on segments.
	writer, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback(ctx)
	if _, err := writer.Exec(ctx, "LOCK TABLE segments IN ROW EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}

	buildErr := make(chan error, 1)
	go func() {
		_, err := pool.Exec(ctx, "CREATE INDEX CONCURRENTLY segments_by_segmentation ON segments (organization, segmentation_id)")
		buildErr <- err
	}()
	for {
		var buildPID int
		if err := pool.QueryRow(ctx, `SELECT COALESCE((SELECT pid FROM pg_stat_activity
WHERE datname=current_database() AND query LIKE 'CREATE INDEX CONCURRENTLY segments_by_segmentation%'
AND wait_event_type='Lock' AND pid<>pg_backend_pid() LIMIT 1), 0)`).Scan(&buildPID); err != nil {
			t.Fatal(err)
		}
		if buildPID != 0 {
			var canceled bool
			if err := pool.QueryRow(ctx, "SELECT pg_cancel_backend($1)", buildPID).Scan(&canceled); err != nil || !canceled {
				t.Fatalf("cancel blocked index build: canceled=%t err=%v", canceled, err)
			}
			break
		}
		select {
		case err := <-buildErr:
			t.Fatalf("concurrent build exited before blocking on writer lock: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		default:
		}
	}
	if err := <-buildErr; err == nil {
		t.Fatal("expected canceled concurrent index build to fail")
	}
	if err := writer.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	var isInvalid bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM pg_index WHERE indexrelid=to_regclass('segments_by_segmentation') AND NOT indisvalid)`).Scan(&isInvalid); err != nil || !isInvalid {
		t.Fatalf("expected invalid segments_by_segmentation catalog entry: isInvalid=%t err=%v", isInvalid, err)
	}

	trace := &statementTrace{}
	traced := tracedPool(t, ctx, pool, trace)
	if err := EnsureIndexes(ctx, traced); err != nil {
		t.Fatalf("EnsureIndexes recovery failed: %v", err)
	}
	stmts := trace.take()

	var createdOrder []string
	var recoveredInvalid bool
	var startupCatalogQueries int
	seenFirstDDL := false
	for _, sql := range stmts {
		if strings.Contains(sql, "DROP INDEX CONCURRENTLY IF EXISTS \"segments_by_segmentation\"") {
			recoveredInvalid = true
			seenFirstDDL = true
		}
		if strings.HasPrefix(sql, "CREATE INDEX CONCURRENTLY IF NOT EXISTS ") {
			seenFirstDDL = true
			rest := strings.TrimPrefix(sql, "CREATE INDEX CONCURRENTLY IF NOT EXISTS ")
			name, _, _ := strings.Cut(rest, " ")
			createdOrder = append(createdOrder, strings.Trim(name, `"`))
		}
		if !seenFirstDDL && strings.Contains(sql, "FROM pg_class") {
			startupCatalogQueries++
		}
	}
	if startupCatalogQueries != 1 {
		t.Fatalf("startup catalog queries before first DDL = %d, want 1", startupCatalogQueries)
	}
	if !recoveredInvalid {
		t.Fatal("EnsureIndexes did not drop invalid segments_by_segmentation before rebuilding")
	}
	wantOrder := []string{"embedding_files_by_version", "audit_events_by_actor_id", "segments_by_segmentation"}
	if len(createdOrder) != len(wantOrder) {
		t.Fatalf("created indexes = %v, want %v", createdOrder, wantOrder)
	}
	for i := range wantOrder {
		if createdOrder[i] != wantOrder[i] {
			t.Fatalf("created order = %v, want deterministic %v", createdOrder, wantOrder)
		}
	}

	var validCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace JOIN pg_index i ON i.indexrelid=c.oid WHERE c.relname = ANY($1) AND n.nspname = current_schema() AND i.indisvalid`, wantOrder).Scan(&validCount); err != nil || validCount != len(wantOrder) {
		t.Fatalf("rebuilt valid indexes = %d, want %d (err=%v)", validCount, len(wantOrder), err)
	}
}

func BenchmarkEnsureIndexesWarmStartup(b *testing.B) {
	ctx := context.Background()
	cfg := AdapterPoolConfig(b, ctx)
	cfg.MaxConns = 4
	trace := &statementTrace{}
	cfg.ConnConfig.Tracer = trace
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(pool.Close)
	if err := EnsureIndexes(ctx, pool); err != nil {
		b.Fatal(err)
	}
	trace.take()

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if err := EnsureIndexes(ctx, pool); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	stmts := trace.take()
	var catalogQueries int
	for _, sql := range stmts {
		if strings.Contains(sql, "FROM pg_class") {
			catalogQueries++
		}
	}
	b.ReportMetric(float64(catalogQueries)/float64(b.N), "catalog-queries/op")
	b.ReportMetric(float64(len(stmts))/float64(b.N), "sql-rtts/op")
}

func BenchmarkInspectIndexesCatalog(b *testing.B) {
	ctx := context.Background()
	cfg := AdapterPoolConfig(b, ctx)
	cfg.MaxConns = 4
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(pool.Close)
	if err := EnsureIndexes(ctx, pool); err != nil {
		b.Fatal(err)
	}

	startupDefs := make([]indexDefinition, 0, len(concurrentIndexes)+len(retiredIndexes))
	startupDefs = append(startupDefs, concurrentIndexes...)
	for _, retired := range retiredIndexes {
		startupDefs = append(startupDefs, retired.Index)
	}

	pooled, err := pool.Acquire(ctx)
	if err != nil {
		b.Fatal(err)
	}
	defer pooled.Release()
	conn := pooled.Conn()

	// Warm statement plan cache before timing.
	if _, err := inspectIndexes(ctx, conn, startupDefs); err != nil {
		b.Fatal(err)
	}

	b.Run("batched_1_rtt", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			res, err := inspectIndexes(ctx, conn, startupDefs)
			if err != nil || len(res) != len(startupDefs) {
				b.Fatalf("inspectIndexes: len=%d err=%v", len(res), err)
			}
		}
		b.ReportMetric(1, "rtts/op")
	})

	b.Run("sequential_38_rtts", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			for _, def := range startupDefs {
				if _, err := inspectIndex(ctx, conn, def); err != nil {
					b.Fatalf("inspectIndex(%s): %v", def.Name, err)
				}
			}
		}
		b.ReportMetric(float64(len(startupDefs)), "rtts/op")
	})
}
