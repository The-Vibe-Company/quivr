package postgres

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

// matchGuardOrder names each queued statement by the fence or read it owns.
// The order is the global lock order shared with every other journal writer.
var matchGuardOrder = []struct{ name, marker string }{
	{"projection routing + journal mode", "pg_advisory_xact_lock_shared($2))"},
	{"record claim insert", "INSERT INTO journal_request_claims"},
	{"record claim lock", "FROM journal_request_claims"},
	{"records", "SELECT id FROM records"},
	{"subscriptions", "SELECT id FROM subscriptions"},
	{"publication guard", "FROM unnest($4::bigint[]) p"},
	{"journal routing", "pg_advisory_xact_lock_shared($2))"},
	{"organization journal insert", "INSERT INTO organization_journals"},
	{"organization journal lock", "FROM organization_journals WHERE organization=$1 AND NOT"},
	{"evaluation intents", "FOR UPDATE OF i"},
}

func TestMatchGuardBatchKeepsLockOrderInOneRoundTrip(t *testing.T) {
	records := []string{"r2", "r1", "r2"}
	subs := []string{"s2", "s1", "s2"}
	batch := matchGuardBatch("org", records, []string{"v2", "v1", "v3"}, subs, []string{"sv2", "sv1", "sv2"}, []int64{3, 1, 2}, []string{"m1", "m2", "m3"})
	if got, want := batch.Len(), len(matchGuardOrder); got != want {
		t.Fatalf("queued %d statements, want %d", got, want)
	}
	if want := evaluationResourceLockStatements + 1 + matchJournalStatements + 1; batch.Len() != want {
		t.Fatalf("readMatchGuards drains %d results, batch has %d", want, batch.Len())
	}
	for i, step := range matchGuardOrder {
		if sql := batch.QueuedQueries[i].SQL; !strings.Contains(sql, step.marker) {
			t.Fatalf("statement %d is not %s:\n%s", i, step.name, sql)
		}
	}
	locked := 0
	for _, q := range batch.QueuedQueries {
		if strings.Contains(q.SQL, "FROM records") && strings.Contains(q.SQL, "FOR UPDATE") && !strings.Contains(q.SQL, "matches") {
			locked++
		}
	}
	if locked != 1 {
		t.Fatalf("records locked by %d statements, want 1", locked)
	}
	for i, want := range map[int][]string{1: {"r1", "r2"}, 2: {"r1", "r2"}, 3: {"r1", "r2"}, 4: {"s1", "s2"}} {
		if got := batch.QueuedQueries[i].Arguments[1]; !reflect.DeepEqual(got, want) {
			t.Fatalf("%s keys = %v, want sorted unique %v", matchGuardOrder[i].name, got, want)
		}
	}
	if !slices.Equal(records, []string{"r2", "r1", "r2"}) || !slices.Equal(subs, []string{"s2", "s1", "s2"}) {
		t.Fatalf("lock key sorting mutated caller inputs: %v %v", records, subs)
	}
	// The candidate read keeps caller order: ordinals map back to inputs.
	if got := batch.QueuedQueries[9].Arguments[1]; !reflect.DeepEqual(got, records) {
		t.Fatalf("candidate inputs = %v, want caller order %v", got, records)
	}
}

func TestEvaluationResourceLocksSkipDuplicateRecordLock(t *testing.T) {
	batch := &pgx.Batch{}
	queueEvaluationResourceLocks(batch, "org", []string{"r"}, []string{"s"})
	if batch.Len() != evaluationResourceLockStatements {
		t.Fatalf("queued %d statements, want %d", batch.Len(), evaluationResourceLockStatements)
	}
	for i, step := range matchGuardOrder[:evaluationResourceLockStatements] {
		if !strings.Contains(batch.QueuedQueries[i].SQL, step.marker) {
			t.Fatalf("statement %d is not %s", i, step.name)
		}
	}
}

func TestReadMatchGuardsReturnsUnpublishedAndCloses(t *testing.T) {
	results := &fakeMatchGuardResults{pending: true}
	candidates, err := readMatchGuards(results)
	if !errors.Is(err, ErrJournalUnpublished) || candidates != nil {
		t.Fatalf("readMatchGuards = %v, %v; want ErrJournalUnpublished", candidates, err)
	}
	if results.closed != 1 || results.queried {
		t.Fatalf("closed=%d queried=%v; want one close and no candidate read", results.closed, results.queried)
	}
	// A later failure reported by Close must not mask the publication refusal.
	results = &fakeMatchGuardResults{pending: true, closeErr: errors.New("late")}
	if _, err = readMatchGuards(results); !errors.Is(err, ErrJournalUnpublished) {
		t.Fatalf("close error replaced refusal: %v", err)
	}
}

func TestReadMatchGuardsClosesOnEveryError(t *testing.T) {
	boom := errors.New("boom")
	for at := range evaluationResourceLockStatements + matchJournalStatements {
		results := &fakeMatchGuardResults{failExec: at + 1, err: boom}
		if _, err := readMatchGuards(results); !errors.Is(err, boom) || results.closed != 1 {
			t.Fatalf("exec %d: err=%v closed=%d", at+1, err, results.closed)
		}
	}
	for name, results := range map[string]*fakeMatchGuardResults{
		"guard": {failGuard: true, err: boom},
		"query": {failQuery: true, err: boom},
		"scan":  {rows: [][]any{{"not an ordinal"}}},
		"close": {closeErr: boom, rows: [][]any{candidateRow(1)}},
	} {
		candidates, err := readMatchGuards(results)
		if err == nil || candidates != nil || results.closed != 1 {
			t.Fatalf("%s: candidates=%v err=%v closed=%d", name, candidates, err, results.closed)
		}
	}
}

func TestReadMatchGuardsCollectsCandidates(t *testing.T) {
	results := &fakeMatchGuardResults{rows: [][]any{candidateRow(1), candidateRow(2)}}
	candidates, err := readMatchGuards(results)
	if err != nil || len(candidates) != 2 || candidates[1].ordinal != 2 || candidates[0].corpusID != "corpus" || results.closed != 1 {
		t.Fatalf("candidates=%+v err=%v closed=%d", candidates, err, results.closed)
	}
	if results.execs != evaluationResourceLockStatements+matchJournalStatements {
		t.Fatalf("drained %d exec results", results.execs)
	}
}

// TestMatchGuardsRealPostgresRoundTrips proves the guard phase and the shared
// evaluation locks are one network exchange each, and that the pipelined
// publication guard still refuses unpublished positions.
func TestMatchGuardsRealPostgresRoundTrips(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	base := MigratedAdapterPool(t, ctx)
	tracer := &acceptMetricsTracer{}
	cfg := base.Config()
	cfg.ConnConfig.Tracer = tracer
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	org := fmt.Sprintf("match-guards-%d", time.Now().UnixNano())
	guard := func(positions []int64) ([]matchCandidate, int64, error) {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(context.WithoutCancel(ctx))
		tracer.reset()
		candidates, err := readMatchGuards(tx.SendBatch(ctx, matchGuardBatch(org, []string{"r2", "r1"}, []string{"v2", "v1"}, []string{"s", "s"}, []string{"sv", "sv"}, positions, []string{"m2", "m1"})))
		trips, _, _ := tracer.snapshot()
		return candidates, trips, err
	}
	candidates, trips, err := guard([]int64{1, 2})
	if err != nil || trips != 1 || len(candidates) != 2 || candidates[0].ordinal != 1 || candidates[1].refused != "ineligible" {
		t.Fatalf("legacy guard: trips=%d candidates=%+v err=%v", trips, candidates, err)
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	tracer.reset()
	if err = lockEvaluationResources(ctx, tx, org, []string{"r"}, []string{"s"}); err != nil {
		t.Fatal(err)
	}
	if trips, _, _ := tracer.snapshot(); trips != 1 {
		t.Fatalf("lockEvaluationResources took %d round trips, want 1", trips)
	}
	if err = tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	// This database is private to the test: mark it parallel with nothing
	// published so any requested position is ahead of the safe prefix.
	if err = (JournalStore{Pool: base}).Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = base.Exec(ctx, `UPDATE change_journal_publication SET parallel=true,published_through=0 WHERE singleton`); err != nil {
		t.Fatal(err)
	}
	if candidates, trips, err = guard([]int64{5, 6}); !errors.Is(err, ErrJournalUnpublished) || trips != 1 || candidates != nil {
		t.Fatalf("parallel guard: trips=%d candidates=%+v err=%v", trips, candidates, err)
	}
}

func candidateRow(ordinal int) []any {
	return []any{ordinal, "query", "query-version", "destination", "corpus", "owner", "", false, false, time.Unix(0, 0)}
}

// fakeMatchGuardResults replays the matchGuardBatch result sequence.
type fakeMatchGuardResults struct {
	pending, failGuard, failQuery, queried bool
	failExec, execs, closed                int
	err, closeErr                          error
	rows                                   [][]any
}

func (f *fakeMatchGuardResults) Exec() (pgconn.CommandTag, error) {
	f.execs++
	if f.execs == f.failExec {
		return pgconn.CommandTag{}, f.err
	}
	return pgconn.CommandTag{}, nil
}

func (f *fakeMatchGuardResults) QueryRow() pgx.Row {
	if f.failGuard {
		return fakeRow{err: f.err}
	}
	return fakeRow{values: []any{f.pending}}
}

func (f *fakeMatchGuardResults) Query() (pgx.Rows, error) {
	f.queried = true
	if f.failQuery {
		return nil, f.err
	}
	return &fakeRows{rows: f.rows}, nil
}

func (f *fakeMatchGuardResults) Close() error {
	f.closed++
	return f.closeErr
}

type fakeRow struct {
	values []any
	err    error
}

func (r fakeRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	return assignFake(r.values, dest)
}

type fakeRows struct {
	rows [][]any
	at   int
}

func (r *fakeRows) Close()                                       {}
func (r *fakeRows) Err() error                                   { return nil }
func (r *fakeRows) CommandTag() pgconn.CommandTag                { return pgconn.CommandTag{} }
func (r *fakeRows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (r *fakeRows) Next() bool                                   { r.at++; return r.at <= len(r.rows) }
func (r *fakeRows) Scan(dest ...any) error                       { return assignFake(r.rows[r.at-1], dest) }
func (r *fakeRows) Values() ([]any, error)                       { return r.rows[r.at-1], nil }
func (r *fakeRows) RawValues() [][]byte                          { return nil }
func (r *fakeRows) Conn() *pgx.Conn                              { return nil }
func (r *fakeRows) TypeMap() *pgtype.Map                         { return nil }

func assignFake(values, dest []any) error {
	if len(values) != len(dest) {
		return fmt.Errorf("scan %d values into %d destinations", len(values), len(dest))
	}
	for i, v := range values {
		target := reflect.ValueOf(dest[i]).Elem()
		value := reflect.ValueOf(v)
		if !value.Type().AssignableTo(target.Type()) {
			return fmt.Errorf("scan %T into %s", v, target.Type())
		}
		target.Set(value)
	}
	return nil
}
