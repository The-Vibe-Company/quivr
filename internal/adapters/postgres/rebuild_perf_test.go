package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/The-Vibe-Company/quivr/internal/adapters/postgres"
	"github.com/The-Vibe-Company/quivr/internal/app"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/operations"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
)

// Statement markers of the pipelined rebuild exchanges.
const (
	rebuildRoutingLock   = `pg_advisory_xact_lock_shared($1) FROM mode`
	rebuildJournalInsert = `INSERT INTO organization_journals`
	rebuildJournalLock   = `FROM organization_journals WHERE organization=$1`
	rebuildOperationRead = `FROM operations WHERE organization=$1 AND id=$2`
	rebuildDigests       = `SELECT s.digest FROM unnest(`
	rebuildTarget        = `SELECT space_id,spaces,spaces_projected FROM`
	rebuildValidation    = `SELECT fingerprint,scanned,owner_gap FROM projection_rebuild_validation`
	rebuildFingerprint   = `SELECT jsonb_build_object('epoch'`
)

type rebuildPerfFixture struct {
	controlFixture
	corpusID string
	segs     []content.Segmentation
	op       operations.Operation
}

// newRebuildPerfFixture promotes n Versions on the prior generation and
// starts a rebuild Operation for them.
func newRebuildPerfFixture(t *testing.T, ctx context.Context, org string, n int) rebuildPerfFixture {
	t.Helper()
	pool := postgres.MigratedAdapterPool(t, ctx)
	if err := app.BootstrapDatabase(ctx, pool, app.Config{}.DeploymentSpaces(nil)); err != nil {
		t.Fatal(err)
	}
	f := rebuildPerfFixture{controlFixture: controlFixture{t: t, ctx: ctx, pool: pool, org: org, store: contentStores(pool)}}
	f.corpusID = f.corpus("perf")
	scope := corpus.Scope{Organization: f.org, Actions: []string{"content:write"}, Corpora: []string{"*"}}
	for i := range n {
		f.segs = append(f.segs, rebuildSegmentation(t, ctx, f.store, scope, f.corpusID, fmt.Sprint(i)))
	}
	sort.Slice(f.segs, func(i, j int) bool { return f.segs[i].VersionID < f.segs[j].VersionID })
	prior, err := f.store.Generation(ctx, f.org, f.corpusID)
	if err != nil {
		t.Fatal(err)
	}
	for _, seg := range f.segs {
		if err = f.store.Promote(ctx, f.org, seg, prior); err != nil {
			t.Fatal(err)
		}
	}
	f.op = f.rebuild(f.corpusID, "perf")
	if _, err = f.store.BeginRebuild(ctx, f.org, f.op.ID); err != nil {
		t.Fatal(err)
	}
	return f
}

// traced returns a one-connection RebuildStore: a batch left undrained on any
// path makes the following call fail with a busy connection.
func (f rebuildPerfFixture) traced() (postgres.RebuildStore, *deliveryExchangeTracer) {
	f.t.Helper()
	tracer := &deliveryExchangeTracer{}
	cfg := f.pool.Config()
	cfg.MaxConns, cfg.MinConns = 1, 0
	cfg.ConnConfig.Tracer = tracer
	traced, err := pgxpool.NewWithConfig(f.ctx, cfg)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(traced.Close)
	return postgres.RebuildStore{Pool: traced}, tracer
}

func (f rebuildPerfFixture) items(segs ...content.Segmentation) []retrieval.RebuildCoverage {
	out := make([]retrieval.RebuildCoverage, len(segs))
	for i, seg := range segs {
		out[i] = retrieval.RebuildCoverage{Segmentation: seg}
	}
	return out
}

func (f rebuildPerfFixture) covered(want int) {
	f.t.Helper()
	read, err := f.store.Operation(f.ctx, f.org, f.op.ID)
	if err != nil || read.Counters["versions_covered"] != want {
		f.t.Fatalf("counters %+v %v, want %d Versions covered", read.Counters, err, want)
	}
}

// pipelined finds the one exchange whose statements contain markers in that
// order, and fails if any marker but the re-entrant routing fence also ran
// as its own exchange.
func pipelined(t *testing.T, exchanges [][]string, markers ...string) []string {
	t.Helper()
	var found []string
	for _, e := range exchanges {
		if len(e) == 1 {
			for _, m := range markers {
				// prepareJournal re-enters the shared routing fence alone.
				if m != rebuildRoutingLock && strings.Contains(e[0], m) {
					t.Fatalf("%q ran in its own round trip: %q", m, e[0])
				}
			}
			continue
		}
		at := 0
		for _, s := range e {
			if at < len(markers) && strings.Contains(s, markers[at]) {
				at++
			}
		}
		if at == len(markers) && len(e) == len(markers) {
			if found != nil {
				t.Fatalf("markers %q pipelined twice", markers)
			}
			found = e
		}
	}
	if found == nil {
		t.Fatalf("no exchange pipelines %q in order: %q", markers, exchanges)
	}
	return found
}

// Owns the round-trip contract of CoverRebuildBatch: the routing fence and the
// hint read, the segmentation digests and the target generation, and the
// routing -> journal -> Operation locks each take one exchange. Counters stay
// exact, and a digest conflict still bisects the batch with every pipelined
// result drained on the single pooled connection.
func TestRebuildCoverPipelinesFencesAndReads(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	const versions = 12
	f := newRebuildPerfFixture(t, ctx, "adapter-rebuild-pipeline", versions)
	store, tracer := f.traced()

	tracer.take()
	for i, out := range store.CoverRebuildBatch(ctx, f.org, f.op.ID, f.items(f.segs[:4]...)) {
		if !out.Covered || out.Err != nil {
			t.Fatalf("item %d: %+v", i, out)
		}
	}
	exchanges := tracer.take()
	hint := pipelined(t, exchanges, rebuildRoutingLock, rebuildOperationRead)
	if strings.Contains(hint[1], "FOR UPDATE") {
		t.Fatalf("the hint read locks the Operation before the journal: %q", hint[1])
	}
	if !slices.Equal(exchanges[0], hint) {
		t.Fatalf("first exchange %q, want the routing fence and hint read", exchanges[0])
	}
	pipelined(t, exchanges, rebuildDigests, rebuildTarget)
	locks := pipelined(t, exchanges, rebuildRoutingLock, rebuildJournalInsert, rebuildJournalLock, rebuildOperationRead)
	if !strings.HasSuffix(strings.TrimSpace(locks[3]), "FOR UPDATE") {
		t.Fatalf("the Operation is not locked after the journal: %q", locks[3])
	}
	// Sending these statements one at a time took 13 exchanges.
	if len(exchanges) > 10 {
		t.Fatalf("covering 4 Versions took %d exchanges, want at most 10: %q", len(exchanges), exchanges)
	}
	f.covered(4)

	// Repeated coverage is not counted again; new coverage is.
	for i, out := range store.CoverRebuildBatch(ctx, f.org, f.op.ID, f.items(f.segs[2:6]...)) {
		if !out.Covered || out.Err != nil {
			t.Fatalf("overlapping item %d: %+v", i, out)
		}
	}
	f.covered(6)

	// A digest conflict found in the pipelined read is still bisected down
	// to the conflicting item; the others commit with exact counters.
	tampered := f.segs[8]
	tampered.Segments = []content.Segment{{ID: tampered.Segments[0].ID, PartKey: "body", Start: 0, End: 3, Text: "Reb"}}
	batch := slices.Clone(f.segs[6:])
	batch[2] = tampered
	for i, out := range store.CoverRebuildBatch(ctx, f.org, f.op.ID, f.items(batch...)) {
		if i == 2 {
			if out.Covered || !errors.Is(out.Err, content.ErrConflict) {
				t.Fatalf("conflicting item %+v", out)
			}
		} else if !out.Covered || out.Err != nil {
			t.Fatalf("bisected item %d: %+v", i, out)
		}
	}
	f.covered(versions - 1)
	if covered, err := store.CoverRebuild(ctx, f.org, f.op.ID, f.segs[8], nil); !covered || err != nil {
		t.Fatalf("CoverRebuild after the conflict = %v %v", covered, err)
	}
	f.covered(versions)
}

// Owns the fence of CoverRebuildBatch: coverage prepared while the Operation
// was running rolls back when the pipelined Operation lock, granted after the
// journal lock, sees a committed stop with a fresh READ COMMITTED snapshot.
func TestRebuildCoverFencesOperationStoppedDuringPreparation(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	f := newRebuildPerfFixture(t, ctx, "adapter-rebuild-fence", 2)
	store, tracer := f.traced()

	stop, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer stop.Rollback(context.WithoutCancel(ctx))
	if _, err = stop.Exec(ctx, `UPDATE operations SET state='failed' WHERE organization=$1 AND id=$2`, f.org, f.op.ID); err != nil {
		t.Fatal(err)
	}
	tracer.take()
	done := make(chan []retrieval.RebuildCovered, 1)
	go func() { done <- store.CoverRebuildBatch(ctx, f.org, f.op.ID, f.items(f.segs...)) }()

	// Wait until the covering transaction blocks on the Operation row.
	for {
		var waiting bool
		if err = f.pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND query LIKE '%FROM operations WHERE organization=$1 AND id=$2 FOR UPDATE%')`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		select {
		case out := <-done:
			t.Fatalf("coverage did not wait for the Operation lock: %+v", out)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
	// The journal lock is already held: it is taken before the Operation's.
	_, err = f.pool.Exec(ctx, `SELECT FROM organization_journals WHERE organization=$1 FOR UPDATE NOWAIT`, f.org)
	if pgErr := (*pgconn.PgError)(nil); !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
		t.Fatalf("journal lock while waiting for the Operation = %v, want lock_not_available", err)
	}
	if err = stop.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	for i, out := range <-done {
		if out.Covered || !errors.Is(out.Err, operations.ErrNotRunning) {
			t.Fatalf("item %d after the stop: %+v", i, out)
		}
	}
	exchanges := tracer.take()
	pipelined(t, exchanges, rebuildRoutingLock, rebuildOperationRead)
	pipelined(t, exchanges, rebuildDigests, rebuildTarget)
	pipelined(t, exchanges, rebuildRoutingLock, rebuildJournalInsert, rebuildJournalLock, rebuildOperationRead)

	var prepared int
	if err = f.pool.QueryRow(ctx, `SELECT count(*) FROM projection_coverage WHERE organization=$1 AND generation_id=$2`, f.org, f.op.TargetGenerationID).Scan(&prepared); err != nil || prepared != 0 {
		t.Fatalf("prepared coverage after the stop = %d %v, want rolled back", prepared, err)
	}
	f.covered(0)
	// A stopped Operation is refused before preparing anything.
	if covered, err := store.CoverRebuild(ctx, f.org, f.op.ID, f.segs[0], nil); covered || !errors.Is(err, operations.ErrNotRunning) {
		t.Fatalf("CoverRebuild of a stopped Operation = %v %v", covered, err)
	}
	if _, err = store.CoverRebuild(ctx, f.org, "missing-operation", f.segs[0], nil); !errors.Is(err, corpus.ErrNotFound) {
		t.Fatalf("CoverRebuild of a missing Operation = %v, want not found", err)
	}
}

// Owns the activation probe under a contended routing fence: the validation
// row and the current fingerprint are read in one exchange, a missing row is
// still "not ready" with the discarded read drained, and activation proceeds
// once the fence frees.
func TestRebuildActivationProbePipelinesValidationRead(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	f := newRebuildPerfFixture(t, ctx, "adapter-rebuild-probe", 2)
	if _, err := f.store.RebuildCandidates(ctx, f.org, f.op.ID, 2); err != nil {
		t.Fatal(err)
	}
	store, tracer := f.traced()

	holder, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback(context.WithoutCancel(ctx))
	if _, err = holder.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(642003)`); err != nil {
		t.Fatal(err)
	}
	tracer.take()
	if done, err := store.ActivateRebuild(ctx, f.org, f.op.ID); done || err != nil {
		t.Fatalf("activation with gaps = %v %v, want not ready", done, err)
	}
	pipelined(t, tracer.take(), rebuildValidation, rebuildFingerprint)

	if _, err = f.pool.Exec(ctx, `DELETE FROM projection_rebuild_validation WHERE organization=$1 AND operation_id=$2`, f.org, f.op.ID); err != nil {
		t.Fatal(err)
	}
	if done, err := store.ActivateRebuild(ctx, f.org, f.op.ID); done || err != nil {
		t.Fatalf("activation without validation = %v %v, want not ready", done, err)
	}
	pipelined(t, tracer.take(), rebuildValidation, rebuildFingerprint)
	if err = holder.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	for i, out := range store.CoverRebuildBatch(ctx, f.org, f.op.ID, f.items(f.segs...)) {
		if !out.Covered || out.Err != nil {
			t.Fatalf("item %d: %+v", i, out)
		}
	}
	if done, err := store.ActivateRebuild(ctx, f.org, f.op.ID); !done || err != nil {
		t.Fatalf("activation = %v %v, want done", done, err)
	}
	if state := f.state(f.op.ID); state != operations.StateSucceeded {
		t.Fatalf("Operation state %s, want succeeded", state)
	}
	if routed := f.routed(f.corpusID); routed != f.op.TargetGenerationID {
		t.Fatalf("routed generation %s, want %s", routed, f.op.TargetGenerationID)
	}
}
