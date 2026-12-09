package postgres_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/plugins/devhost/fakeplugin"

	"github.com/The-Vibe-Company/quivr/internal/adapters/postgres"
	"github.com/The-Vibe-Company/quivr/internal/connectors"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/observability"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TestPushHealthComesFromPullReportsAndDeliveriesAndRelaxesPull drives the
// real store: lookup by id alone, the push report of a pull run, the relaxed
// schedule while push is healthy, delivery errors that bring pull back to the
// instance's interval, missed deliveries cleared only by a delivery with
// items, and access refusals shown as Connector Health.
func TestPushHealthComesFromPullReportsAndDeliveriesAndRelaxesPull(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := adapterPool(t, ctx)
	scope := corpus.Scope{Organization: fmt.Sprintf("adapter-push-%d", time.Now().UnixNano()), Actions: []string{"corpora:write", "connectors:write", "connectors:read"}, Corpora: []string{"*"}}
	c, _, err := corpus.Service{Store: postgres.Store{Pool: pool}}.Create(ctx, scope, corpus.CreateInput{Key: "c", Name: "Push"})
	if err != nil {
		t.Fatal(err)
	}
	store := postgres.ConnectorStore{Pool: pool}
	registry, _ := connectors.NewRegistry(fakeplugin.FixtureConnector{})
	sealer, _ := connectors.NewSealer("adapter-test-credential-key-0123456789")
	service := connectors.Service{Store: store, Registry: registry, Sealer: sealer, MinInterval: time.Second}
	minute := 60
	created, err := service.Create(ctx, scope, connectors.CreateInput{Key: "k", CorpusID: c.ID, Namespace: "alerts", Kind: "fixture", Config: json.RawMessage(`{"script":[]}`), IntervalSeconds: &minute})
	if err != nil {
		t.Fatal(err)
	}
	org, id := scope.Organization, created.ID

	target, err := store.LoadDelivery(ctx, id)
	if err != nil || target.Organization != org || target.Health.Push != nil {
		t.Fatalf("lookup by id: %v %+v", err, target)
	}
	if _, err = store.LoadDelivery(ctx, id+"-unknown"); err != corpus.ErrNotFound {
		t.Fatalf("unknown id: %v", err)
	}
	read := func() connectors.Instance {
		t.Helper()
		in, err := store.ReadConnector(ctx, org, id)
		if err != nil {
			t.Fatal(err)
		}
		return in
	}
	nextRunIn := func() float64 {
		t.Helper()
		var seconds float64
		if err := pool.QueryRow(ctx, "SELECT EXTRACT(EPOCH FROM next_run_at-now()) FROM connector_instances WHERE organization=$1 AND id=$2", org, id).Scan(&seconds); err != nil {
			t.Fatal(err)
		}
		return seconds
	}
	run := func(p connectors.Progress) {
		t.Helper()
		loaded, err := store.LoadRun(ctx, org, id)
		if err != nil {
			t.Fatal(err)
		}
		if ok, err := store.CommitCheckpoint(ctx, org, id, loaded.RunSequence, p); err != nil || !ok {
			t.Fatalf("commit %v %v", ok, err)
		}
		if err := store.FinishRun(ctx, org, id, loaded.RunSequence, nil); err != nil {
			t.Fatal(err)
		}
	}

	// A healthy push channel relaxes pull to the reported safety-net interval.
	run(connectors.Progress{Checkpoint: json.RawMessage(`{}`), Push: &connectors.PushStatus{State: connectors.PushActive, PollInterval: 15 * time.Minute}})
	if in := read(); in.Health.Push == nil || in.Health.Push.State() != connectors.PushActive || in.Health.Push.PollInterval != 15*time.Minute {
		t.Fatalf("push %+v", in.Health.Push)
	}
	if in := nextRunIn(); in < 800 {
		t.Fatalf("healthy push did not relax pull: next run in %v s", in)
	}

	// A delivery the core cannot complete degrades push and pulls the next run in.
	if err = store.RecordDelivery(ctx, org, id, connectors.DeliveryOutcome{Failure: &connectors.RunError{Class: connectors.ClassTransient, Code: "plugin_unavailable", At: time.Now()}}); err != nil {
		t.Fatal(err)
	}
	if in := read(); in.Health.Push.State() != connectors.PushDegraded || in.Health.Push.Error().Code != "plugin_unavailable" || in.Health.State != connectors.HealthActive {
		t.Fatalf("health %+v push %+v", in.Health, in.Health.Push)
	}
	if in := nextRunIn(); in > 61 {
		t.Fatalf("degraded push left pull relaxed: next run in %v s", in)
	}
	// The next accepted delivery clears it and counts its reads.
	if err = store.RecordDelivery(ctx, org, id, connectors.DeliveryOutcome{Accepted: true, Reads: 3}); err != nil {
		t.Fatal(err)
	}
	if in := read(); in.Health.Push.State() != connectors.PushActive || in.Health.Push.LastDeliveryAt == nil || in.Health.Usage == nil || in.Health.Usage.ItemsRead != 3 {
		t.Fatalf("health %+v push %+v", in.Health, in.Health.Push)
	}

	// Missed deliveries: cleared only by a delivery that carries items.
	run(connectors.Progress{Checkpoint: json.RawMessage(`{}`), Items: true, Missed: true})
	if in := read(); in.Health.Push.Error() == nil || in.Health.Push.Error().Code != connectors.CodeMissedDeliveries {
		t.Fatalf("push %+v", in.Health.Push)
	}
	if in := nextRunIn(); in > 61 {
		t.Fatalf("missed deliveries left pull relaxed: next run in %v s", in)
	}
	if err = store.RecordDelivery(ctx, org, id, connectors.DeliveryOutcome{Accepted: true}); err != nil {
		t.Fatal(err)
	}
	if in := read(); in.Health.Push.State() != connectors.PushDegraded {
		t.Fatalf("a challenge cleared missed deliveries: %+v", in.Health.Push)
	}
	if err = store.RecordDelivery(ctx, org, id, connectors.DeliveryOutcome{Accepted: true, Carried: true, Fresh: true}); err != nil {
		t.Fatal(err)
	}
	if in := read(); in.Health.Push.State() != connectors.PushActive || in.Health.LastItemAt == nil {
		t.Fatalf("push %+v", in.Health.Push)
	}

	// A push channel refused access is access_error while pull carries on,
	// until the kind reports it active again.
	run(connectors.Progress{Checkpoint: json.RawMessage(`{}`), Push: &connectors.PushStatus{State: connectors.PushFailed, Class: connectors.ClassAccess, Code: "webhook_invalid"}})
	if in := read(); in.Health.State != connectors.HealthAccessError || in.Health.Push.Error().Code != "webhook_invalid" || in.Health.LastSuccessAt == nil {
		t.Fatalf("health %+v push %+v", in.Health, in.Health.Push)
	}
	run(connectors.Progress{Checkpoint: json.RawMessage(`{}`), Push: &connectors.PushStatus{State: connectors.PushActive}})
	if in := read(); in.Health.State != connectors.HealthActive || in.Health.Push.State() != connectors.PushActive {
		t.Fatalf("recovery: health %+v push %+v", in.Health, in.Health.Push)
	}
}

// statementRecorder captures every statement and batch a test pool sends, so a
// test can count the SQL exchanges without inspecting production internals.
type statementRecorder struct {
	mu    sync.Mutex
	stmts []string
}

var _ pgx.QueryTracer = (*statementRecorder)(nil)
var _ pgx.BatchTracer = (*statementRecorder)(nil)

func (r *statementRecorder) record(sql string) {
	r.mu.Lock()
	r.stmts = append(r.stmts, sql)
	r.mu.Unlock()
}

func (r *statementRecorder) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	r.record(data.SQL)
	return ctx
}

func (r *statementRecorder) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (r *statementRecorder) TraceBatchStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceBatchStartData) context.Context {
	for _, q := range data.Batch.QueuedQueries {
		r.record(q.SQL)
	}
	return ctx
}

func (r *statementRecorder) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData) {}
func (r *statementRecorder) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData)     {}

func (r *statementRecorder) reset() {
	r.mu.Lock()
	r.stmts = nil
	r.mu.Unlock()
}

func (r *statementRecorder) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.stmts...)
}

func normalizedSQL(sql string) string {
	return strings.ToLower(strings.Join(strings.Fields(sql), " "))
}

// TestRecordPushUpsertsEveryTierInOneUnnestStatement owns the push journal
// shape: one statement reads the clock and upserts all three resolutions, the
// buckets keep the UTC Truncate alignment, and repeated attempts accumulate.
func TestRecordPushUpsertsEveryTierInOneUnnestStatement(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	recorder := &statementRecorder{}
	cfg := postgres.AdapterPoolConfig(t, ctx)
	cfg.ConnConfig.Tracer = recorder
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	scope := corpus.Scope{Organization: fmt.Sprintf("adapter-push-rollup-%d", time.Now().UnixNano()), Actions: []string{"corpora:write", "connectors:write", "connectors:read"}, Corpora: []string{"*"}}
	c, _, err := (corpus.Service{Store: postgres.Store{Pool: pool}}).Create(ctx, scope, corpus.CreateInput{Key: "c", Name: "Push rollup"})
	if err != nil {
		t.Fatal(err)
	}
	store := postgres.ConnectorStore{Pool: pool}
	registry, _ := connectors.NewRegistry(fakeplugin.FixtureConnector{})
	sealer, _ := connectors.NewSealer("adapter-test-credential-key-0123456789")
	service := connectors.Service{Store: store, Registry: registry, Sealer: sealer, MinInterval: time.Second}
	minute := 60
	created, err := service.Create(ctx, scope, connectors.CreateInput{Key: "k", CorpusID: c.ID, Namespace: "alerts", Kind: "fixture", Config: json.RawMessage(`{"script":[]}`), IntervalSeconds: &minute})
	if err != nil {
		t.Fatal(err)
	}
	org, id := scope.Organization, created.ID
	key := observability.Key(id, "received")
	clock := func() time.Time {
		t.Helper()
		var now time.Time
		if err = pool.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
			t.Fatal(err)
		}
		return now
	}
	rollupStatement := func() (int, string) {
		t.Helper()
		count := 0
		statement := ""
		for _, s := range recorder.snapshot() {
			sql := normalizedSQL(s)
			if sql == "select clock_timestamp()" {
				t.Fatalf("RecordPush issued a standalone clock read: %v", recorder.snapshot())
			}
			if strings.Contains(sql, "insert into observability_rollups") {
				count++
				statement = sql
			}
		}
		return count, statement
	}
	before := clock()
	recorder.reset()
	if err = store.RecordPush(ctx, id, true); err != nil {
		t.Fatal(err)
	}
	if count, sql := rollupStatement(); count != 1 {
		t.Fatalf("first RecordPush issued %d rollup statements, want 1: %v", count, recorder.snapshot())
	} else if !strings.Contains(sql, "unnest") || !strings.Contains(sql, "date_bin") {
		t.Fatalf("rollup statement did not upsert every tier from unnest: %s", sql)
	}
	recorder.reset()
	after := clock()
	type tierRow struct {
		resolution int32
		start      time.Time
		count      int64
		buckets    []int64
	}
	read := func() map[time.Duration]tierRow {
		t.Helper()
		rows, err := pool.Query(ctx, `SELECT resolution_s,bucket_start,count,buckets FROM observability_rollups WHERE organization=$1 AND series=$2 AND key=$3`, org, observability.SeriesConnectorPush, key)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := map[time.Duration]tierRow{}
		for rows.Next() {
			var row tierRow
			if err = rows.Scan(&row.resolution, &row.start, &row.count, &row.buckets); err != nil {
				t.Fatal(err)
			}
			out[time.Duration(row.resolution)*time.Second] = row
		}
		if err = rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	first := read()
	if len(first) != len(observability.Tiers) {
		t.Fatalf("rollup tiers=%d want %d: %+v", len(first), len(observability.Tiers), first)
	}
	for _, tier := range observability.Tiers {
		row, ok := first[tier.Resolution]
		if !ok {
			t.Fatalf("missing %s tier: %+v", tier.Resolution, first)
		}
		if row.count != 1 || len(row.buckets) != observability.Buckets || row.buckets[0] != 1 {
			t.Fatalf("%s tier count=%d buckets=%v, want one first-bucket event", tier.Resolution, row.count, row.buckets)
		}
		wantBefore, wantAfter := before.UTC().Truncate(tier.Resolution), after.UTC().Truncate(tier.Resolution)
		if !row.start.UTC().Equal(wantBefore) && !row.start.UTC().Equal(wantAfter) {
			t.Fatalf("%s bucket start=%s, want %s or %s", tier.Resolution, row.start.UTC(), wantBefore, wantAfter)
		}
		if !row.start.UTC().Equal(row.start.UTC().Truncate(tier.Resolution)) {
			t.Fatalf("%s bucket start=%s is not aligned to its resolution", tier.Resolution, row.start.UTC())
		}
	}
	recorder.reset()
	if err = store.RecordPush(ctx, id, true); err != nil {
		t.Fatal(err)
	}
	if count, _ := rollupStatement(); count != 1 {
		t.Fatalf("second RecordPush issued %d rollup statements, want 1", count)
	}
	second := read()
	for _, tier := range observability.Tiers {
		row := second[tier.Resolution]
		if row.count != 2 || len(row.buckets) != observability.Buckets || row.buckets[0] != 2 {
			t.Fatalf("%s tier after replay count=%d buckets=%v, want two events", tier.Resolution, row.count, row.buckets)
		}
	}
}
