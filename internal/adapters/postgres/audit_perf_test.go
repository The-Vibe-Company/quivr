package postgres_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/adapters/postgres"
	"github.com/The-Vibe-Company/quivr/internal/audit"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// auditStatementTracer records every statement sent to the server. Each one
// costs a round trip, because Begin, savepoints and Commit are plain Execs.
type auditStatementTracer struct {
	mu  sync.Mutex
	sql []string
}

func (t *auditStatementTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	t.mu.Lock()
	t.sql = append(t.sql, strings.ToLower(strings.TrimSpace(d.SQL)))
	t.mu.Unlock()
	return ctx
}

func (*auditStatementTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (t *auditStatementTracer) take() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := t.sql
	t.sql = nil
	return out
}

// control keeps the transaction-control statements and the audit insert, in
// order, so command-internal statements do not make the assertions brittle.
func auditControl(sql []string) []string {
	var out []string
	for _, s := range sql {
		switch {
		case s == "begin", s == "commit", s == "rollback",
			strings.HasPrefix(s, "savepoint "), strings.HasPrefix(s, "release savepoint "), strings.HasPrefix(s, "rollback to savepoint "):
			out = append(out, s)
		case strings.HasPrefix(s, "insert into audit_events"):
			out = append(out, "insert audit")
		}
	}
	return out
}

func tracedAuditPool(t *testing.T, ctx context.Context) (*pgxpool.Pool, *auditStatementTracer) {
	t.Helper()
	cfg := adapterPool(t, ctx).Config().Copy()
	trace := &auditStatementTracer{}
	cfg.ConnConfig.Tracer = trace
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	// Warm a connection so connection setup is not part of a measured record.
	if err := pool.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	trace.take()
	return pool, trace
}

// assertNoLeakedAuditTx proves every pooled connection is back, idle and
// outside any transaction or savepoint after the record finished.
func assertNoLeakedAuditTx(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	if n := pool.Stat().AcquiredConns(); n != 0 {
		t.Fatalf("audit record leaked %d acquired connections", n)
	}
	for _, conn := range pool.AcquireAllIdle(ctx) {
		status := conn.Conn().PgConn().TxStatus()
		conn.Release()
		if status != 'I' {
			t.Fatalf("pooled connection left in transaction status %q", status)
		}
	}
}

// TestAuditRecordSkipsRedundantSavepointRelease proves the accepted and
// read-only paths no longer spend a RELEASE SAVEPOINT round trip, while the
// refused path still rolls the command back and the commit hooks still fire
// only after the outer COMMIT of an accepted action.
func TestAuditRecordSkipsRedundantSavepointRelease(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	pool, trace := tracedAuditPool(t, ctx)
	org := fmt.Sprintf("adapter-audit-perf-%d", time.Now().UnixNano())
	store := postgres.AuditStore{Pool: pool}
	corpora := postgres.Store{Pool: pool}
	persisted := func(t *testing.T, key string) bool {
		t.Helper()
		var exists bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM corpora WHERE organization=$1 AND request_key=$2)`, org, key).Scan(&exists); err != nil {
			t.Fatal(err)
		}
		return exists
	}
	audited := func(t *testing.T, action string) int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE organization=$1 AND action=$2`, org, action).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	type hookSeen struct {
		ran     bool
		visible bool
		control []string
	}
	record := func(t *testing.T, key, outcome string, result error) (error, []string, *hookSeen) {
		t.Helper()
		seen := &hookSeen{}
		e := audit.Event{Actor: "key-id", Action: "perf." + key, TargetType: "corpus", Organization: org, Outcome: outcome, RequestID: "req-" + key}
		trace.take()
		err := store.Record(ctx, &e, func(work context.Context) error {
			audit.AfterCommit(work, func(context.Context) {
				seen.ran = true
				// Capture before the probe query adds its own statements.
				seen.control = auditControl(trace.take())
				seen.visible = persisted(t, key)
			})
			c, _, err := corpora.Create(work, org, corpus.CreateInput{Key: key, Name: "Perf"})
			e.TargetID = c.ID
			if err != nil {
				return err
			}
			return result
		})
		control := auditControl(trace.take())
		if seen.ran {
			control = seen.control
		}
		assertNoLeakedAuditTx(t, ctx, pool)
		return err, control, seen
	}
	// Before this change an accepted record sent
	// begin, savepoint, release savepoint, insert, commit: five round trips.
	cases := []struct {
		name, key, outcome string
		result             error
		want               []string
		hook, kept         bool
		rows               int
	}{
		{"accepted", "accepted", "accepted", nil,
			[]string{"begin", "savepoint sp_1", "insert audit", "commit"}, true, true, 1},
		{"refused", "refused", "refused", nil,
			[]string{"begin", "savepoint sp_1", "rollback to savepoint sp_1", "insert audit", "commit"}, false, false, 1},
		{"read-only", "estimate", "accepted", audit.ErrReadOnly,
			[]string{"begin", "savepoint sp_1", "commit"}, false, true, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err, control, seen := record(t, c.key, c.outcome, c.result)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(control, c.want) {
				t.Fatalf("transaction statements %q, want %q", control, c.want)
			}
			// The hook captured the trace on entry, so a matching trace above
			// also proves COMMIT reached the server before any hook ran.
			if seen.ran != c.hook || seen.visible != c.hook {
				t.Fatalf("commit hook ran=%v saw committed action=%v, want %v", seen.ran, seen.visible, c.hook)
			}
			if persisted(t, c.key) != c.kept || audited(t, "perf."+c.key) != c.rows {
				t.Fatalf("command write kept=%v audit rows=%d, want %v %d", persisted(t, c.key), audited(t, "perf."+c.key), c.kept, c.rows)
			}
		})
	}

	t.Run("audit-failure", func(t *testing.T) {
		// An accepted action's savepoint is still open when its audit insert
		// fails (request_id exceeds 128 bytes); the deferred outer rollback
		// must discard both and no hook may run.
		trace.take()
		e := audit.Event{Actor: "key-id", Action: "perf.bad", TargetType: "corpus", Organization: org, Outcome: "accepted", RequestID: strings.Repeat("x", 129)}
		hooked := false
		err := store.Record(ctx, &e, func(work context.Context) error {
			audit.AfterCommit(work, func(context.Context) { hooked = true })
			_, _, err := corpora.Create(work, org, corpus.CreateInput{Key: "must-rollback", Name: "Rollback"})
			return err
		})
		control := auditControl(trace.take())
		if err == nil {
			t.Fatal("over-long audit row committed")
		}
		if want := []string{"begin", "savepoint sp_1", "insert audit", "rollback"}; hooked || !slices.Equal(control, want) {
			t.Fatalf("failed audit hook=%v control=%q", hooked, control)
		}
		assertNoLeakedAuditTx(t, ctx, pool)
		if persisted(t, "must-rollback") || audited(t, "perf.bad") != 0 {
			t.Fatal("action or audit row survived a failed audit insert")
		}
	})
}
