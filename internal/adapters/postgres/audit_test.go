package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/adapters/postgres"
	"github.com/The-Vibe-Company/quivr/internal/audit"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/operations"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// The storage owner proves request-wide atomicity over a single-statement
// command and a nested-transaction command, not a fake implementing the audit.
func TestAuditTransactionAndAppendOnlyRetention(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pool := adapterPool(t, ctx)
	org := fmt.Sprintf("adapter-audit-%d", time.Now().UnixNano())
	store := postgres.AuditStore{Pool: pool}
	corpora := postgres.Store{Pool: pool}
	hooks := 0
	var id string
	for _, outcome := range []string{"refused", "accepted"} {
		e := audit.Event{Actor: "key-id", Action: "corpus.create", TargetType: "corpus", Organization: org, Outcome: outcome, RequestID: "req-1", Detail: audit.Detail{Status: 201}}
		err := store.Record(ctx, &e, func(work context.Context) error {
			audit.AfterCommit(work, func(context.Context) { hooks++ })
			c, _, err := corpora.Create(work, org, corpus.CreateInput{Key: outcome, Name: "Audit", Resolved: corpus.Retrieval{}})
			id = c.ID
			e.TargetID = id
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		var exists bool
		if err = pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM corpora WHERE organization=$1 AND id=$2)`, org, id).Scan(&exists); err != nil || exists != (outcome == "accepted") {
			t.Fatalf("%s action persisted=%v: %v", outcome, exists, err)
		}
	}
	if hooks != 1 {
		t.Fatalf("commit hooks ran for refused action: %d", hooks)
	}
	events, err := store.List(ctx, org, audit.Filter{Limit: 10})
	if err != nil || len(events) != 2 || events[0].ID <= events[1].ID || events[0].Time.IsZero() {
		t.Fatalf("audit entries: %+v %v", events, err)
	}
	// An invalid audit record must roll back the command, even if its own
	// adapter transaction or statement succeeded.
	e := audit.Event{Action: "bad", TargetType: "corpus", Organization: org, Outcome: "invalid"}
	if err = store.Record(ctx, &e, func(work context.Context) error {
		audit.AfterCommit(work, func(context.Context) { hooks++ })
		_, _, err := corpora.Create(work, org, corpus.CreateInput{Key: "must-rollback", Name: "Rollback"})
		return err
	}); err == nil {
		t.Fatal("invalid event committed")
	}
	if hooks != 1 {
		t.Fatalf("commit hook ran after audit failure: %d", hooks)
	}
	var count int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM corpora WHERE organization=$1 AND request_key='must-rollback'`, org).Scan(&count); err != nil || count != 0 {
		t.Fatalf("action survived audit failure: %d %v", count, err)
	}
	for _, sql := range []string{`UPDATE audit_events SET action='changed' WHERE organization=$1`, `DELETE FROM audit_events WHERE organization=$1`, `TRUNCATE audit_events`} {
		var err error
		if sql == "TRUNCATE audit_events" {
			_, err = pool.Exec(ctx, sql)
		} else {
			_, err = pool.Exec(ctx, sql, org)
		}
		if err == nil {
			t.Fatalf("append-only violation: %s", sql)
		}
	}
	// A withdrawal opens an adapter transaction and reads its own receipt
	// afterward. Both must use the audit transaction, including refusal rollback.
	for _, outcome := range []string{"refused", "accepted"} {
		nested := audit.Event{Actor: "key-id", Action: "record.withdraw", TargetType: "record", Organization: org, Outcome: outcome, RequestID: "nested", Detail: audit.Detail{Status: 202}}
		err = store.Record(ctx, &nested, func(work context.Context) error {
			receipt, err := (postgres.SubmissionStore{Pool: pool}).Withdraw(work, corpus.Scope{Organization: org}, content.Withdrawal{Key: "withdraw-" + outcome, Source: content.Source{CorpusID: id, Namespace: "audit", RecordKey: outcome}})
			nested.TargetID = receipt.RecordID
			if err == nil && (receipt.ID == "" || receipt.RecordID == "") {
				t.Fatal("nested receipt cannot see command writes")
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		var withdrawn bool
		err = pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM records WHERE organization=$1 AND id=$2 AND withdrawn)`, org, nested.TargetID).Scan(&withdrawn)
		if err != nil || withdrawn != (outcome == "accepted") {
			t.Fatalf("nested %s withdrawal=%v: %v", outcome, withdrawn, err)
		}
	}
	// First-revision acceptance normally uses an implicit batch. A request
	// transaction must own those writes so its refusal cannot leak accepted work.
	for _, outcome := range []string{"refused", "accepted"} {
		event := audit.Event{Action: "receipt.accept", TargetType: "record", Organization: org, Outcome: outcome}
		err = store.Record(ctx, &event, func(work context.Context) error {
			receipt, err := (postgres.SubmissionStore{Pool: pool}).Accept(work, corpus.Scope{Organization: org}, content.Command{
				Key: "accept-" + outcome, Source: content.Source{CorpusID: id, Namespace: "audit", RecordKey: "accept-" + outcome},
				Content: content.Text{Kind: "text", Text: "Audited acceptance"},
			})
			event.TargetID = receipt.RecordID
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		var exists bool
		err = pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM ingestion_receipts WHERE organization=$1 AND request_key=$2)`, org, "accept-"+outcome).Scan(&exists)
		if err != nil || exists != (outcome == "accepted") {
			t.Fatalf("%s acceptance persisted=%v: %v", outcome, exists, err)
		}
	}
	// A dry-run caches a confirmation estimate but produces no audit entry.
	estimate := audit.Event{Action: "operation.backfill", Organization: org}
	err = store.Record(ctx, &estimate, func(work context.Context) error {
		if err := (postgres.BackfillStore{Pool: pool}).RecordEstimate(work, org, id, "dry", []byte(`{}`), operations.BackfillEstimate{Versions: 2}); err != nil {
			return err
		}
		return audit.ErrReadOnly
	})
	if err != nil || estimate.ID != 0 {
		t.Fatalf("dry-run audit: %+v %v", estimate, err)
	}
	_, cached, err := (postgres.BackfillStore{Pool: pool}).BackfillEstimate(ctx, org, id, "dry")
	if err != nil || cached.Versions != 2 {
		t.Fatalf("confirmation estimate lost: %+v %v", cached, err)
	}
	// Query filtering and cross-organization isolation are owned by SQL.
	filtered, err := store.List(ctx, org, audit.Filter{Limit: 10, Action: "record.withdraw", Actor: "key-id", TargetType: "record", Since: events[0].Time.Add(-time.Second)})
	if err != nil || len(filtered) != 2 {
		t.Fatalf("filtered entries: %+v %v", filtered, err)
	}
	other, err := store.List(ctx, "another-org", audit.Filter{Limit: 10})
	if err != nil || len(other) != 0 {
		t.Fatalf("organization isolation: %+v %v", other, err)
	}
	// PUBLIC must not be able to invoke owner-privileged retention. Operators
	// grant a separate runtime role explicitly; the migration owner still works.
	func() {
		conn, err := pool.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Release()
		role := pgx.Identifier{fmt.Sprintf("audit_untrusted_%d", time.Now().UnixNano())}.Sanitize()
		if _, err = conn.Exec(ctx, "CREATE ROLE "+role); err != nil {
			t.Fatal(err)
		}
		defer func() {
			_, _ = conn.Exec(context.WithoutCancel(ctx), "RESET ROLE")
			_, _ = conn.Exec(context.WithoutCancel(ctx), "DROP ROLE "+role)
		}()
		if _, err = conn.Exec(ctx, "SET ROLE "+role); err != nil {
			t.Fatal(err)
		}
		if _, err = conn.Exec(ctx, `SELECT prune_audit_events(12,1000)`); err == nil {
			t.Fatal("untrusted role invoked privileged audit pruning")
		}
	}()
	// Seed historical INSERTs instead of sleeping or mutating immutable rows.
	if _, err = pool.Exec(ctx, `INSERT INTO audit_events(occurred_at,actor,action,target_type,target_id,organization,outcome,request_id,detail) VALUES(now()-interval '13 months','key-id','old','corpus','old',$1,'accepted','old','{}')`, org); err != nil {
		t.Fatal(err)
	}
	for _, sql := range []string{`SELECT prune_audit_events(12,NULL)`, `SELECT prune_audit_events(NULL,1000)`} {
		if _, err := pool.Exec(ctx, sql); err == nil {
			t.Fatalf("NULL retention arguments must refuse: %s", sql)
		}
	}
	if n, err := store.PruneAudit(ctx, 12, 1000); err != nil || n != 1 {
		t.Fatalf("retention: %d %v", n, err)
	}
	events, err = store.List(ctx, org, audit.Filter{Limit: 10})
	if err != nil || len(events) != 6 {
		t.Fatalf("retention removed live entries: %+v %v", events, err)
	}
	// Standalone access and refusal events commit without a command transaction.
	// Match the actor across distinct keys, and keep legacy rows filterable.
	const actorID = "38e61a6d8a6f4849aca7b0f7dd7880d6"
	const otherActorID = "a64ae2fe48aa443d80c757d5b02eaf26"
	var issued []int64
	for _, row := range []struct{ org, actorID, key string }{
		{org, actorID, "key-1"},
		{org, actorID, "key-2"},
		{org, otherActorID, "key-1"},
		{"other-" + org, actorID, "key-1"},
	} {
		event := audit.Event{Organization: row.org, ActorID: row.actorID, Actor: row.key,
			Action: "permission.refused", TargetType: "http_route", Outcome: "refused", RequestID: "correlation-1",
			Detail: audit.Detail{Status: 403, Route: "/v0/records"}}
		if err := store.Append(ctx, &event); err != nil {
			t.Fatal(err)
		}
		issued = append(issued, event.ID)
	}
	byActor, err := store.List(ctx, org, audit.Filter{ActorID: actorID, Limit: 10})
	if err != nil || len(byActor) != 2 || byActor[0].ID != issued[1] ||
		byActor[1].ID != issued[0] || byActor[0].Actor != "key-2" ||
		byActor[0].ActorID != actorID || byActor[0].RequestID != "correlation-1" ||
		byActor[0].Detail.Status != 403 || byActor[0].Detail.Route != "/v0/records" {
		t.Fatalf("actor results: %+v (%v), want IDs %v", byActor, err, issued[:2])
	}
	paged, err := store.List(ctx, org, audit.Filter{ActorID: actorID, Limit: 1, After: issued[1]})
	if err != nil || len(paged) != 1 || paged[0].ID != issued[0] {
		t.Fatalf("actor next page: %+v (%v), want ID %d", paged, err, issued[0])
	}
	keyOnly, err := store.List(ctx, org, audit.Filter{ActorID: "key-1", Limit: 10})
	if err != nil || len(keyOnly) != 0 {
		t.Fatalf("configured actors matched by their API key ID: %+v (%v)", keyOnly, err)
	}
	legacy, err := store.List(ctx, org, audit.Filter{ActorID: "key-id", Action: "corpus.create", Limit: 10})
	if err != nil || len(legacy) != 2 || legacy[0].ActorID != "key-id" {
		t.Fatalf("legacy actor fallback: %+v (%v)", legacy, err)
	}
	anonymous := audit.Event{Action: "auth.refused", TargetType: "http_route", Outcome: "refused",
		RequestID: "anonymous-" + org, Detail: audit.Detail{Status: 401}}
	if err := store.Append(ctx, &anonymous); err != nil {
		t.Fatal(err)
	}
	unassigned, err := store.List(ctx, "", audit.Filter{Action: "auth.refused", Limit: 1})
	if err != nil || len(unassigned) != 1 || unassigned[0].ID != anonymous.ID ||
		unassigned[0].ActorID != "" || unassigned[0].Actor != "" {
		t.Fatalf("anonymous refusal: %+v (%v)", unassigned, err)
	}
	// A real PostgreSQL transaction abort, after the nested command wrote its
	// Record, must replay the parent and its hooks. HTTP-like callbacks can
	// translate that storage error into a refusal instead of returning it.
	sequence := pgx.Identifier{"audit_retry_" + fmt.Sprint(time.Now().UnixNano())}.Sanitize()
	function := pgx.Identifier{"audit_fail_" + fmt.Sprint(time.Now().UnixNano())}.Sanitize()
	trigger := pgx.Identifier{"audit_trigger_" + fmt.Sprint(time.Now().UnixNano())}.Sanitize()
	if _, err = pool.Exec(ctx, "CREATE SEQUENCE "+sequence); err != nil {
		t.Fatal(err)
	}
	defer pool.Exec(context.Background(), "DROP SEQUENCE "+sequence)
	defer pool.Exec(context.Background(), "DROP FUNCTION "+function+"() CASCADE")
	for _, tc := range []struct {
		name               string
		failures, attempts int
		code               string
		swallow, succeeds  bool
	}{
		{"translated", 2, 3, "40P01", true, true},
		{"exhausted", 9, 3, "40P01", true, false},
		{"other-error", 1, 1, "P0001", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := pool.Exec(ctx, "ALTER SEQUENCE "+sequence+" RESTART WITH 1"); err != nil {
				t.Fatal(err)
			}
			sql := fmt.Sprintf(`CREATE OR REPLACE FUNCTION %s() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
 IF NEW.organization='%s' AND NEW.request_key='retry-%s' AND nextval('%s')<=%d
 THEN RAISE EXCEPTION 'fixture transaction abort' USING ERRCODE='%s'; END IF; RETURN NEW; END $$;
 CREATE TRIGGER %s BEFORE INSERT ON ingestion_receipts FOR EACH ROW EXECUTE FUNCTION %s()`, function, org, tc.name, sequence, tc.failures, tc.code, trigger, function)
			if _, err := pool.Exec(ctx, sql); err != nil {
				t.Fatal(err)
			}
			defer pool.Exec(context.Background(), "DROP TRIGGER "+trigger+" ON ingestion_receipts")
			event := audit.Event{Action: "record.withdraw", TargetType: "record", Organization: org, Outcome: "accepted"}
			attempts, committedHooks := 0, 0
			err := store.Record(ctx, &event, func(work context.Context) error {
				attempts++
				audit.AfterCommit(work, func(context.Context) { committedHooks++ })
				_, err := (postgres.SubmissionStore{Pool: pool}).Withdraw(work, corpus.Scope{Organization: org}, content.Withdrawal{Key: "retry-" + tc.name, Source: content.Source{CorpusID: id, Namespace: "audit", RecordKey: "retry-" + tc.name}})
				if err != nil && tc.swallow {
					event.Outcome = "refused"
					event.Detail.ErrorCode = "storage_unavailable"
					return nil
				}
				return err
			})
			if attempts != tc.attempts || (err == nil) != tc.succeeds || committedHooks != boolInt(tc.succeeds) {
				t.Fatalf("attempts=%d hooks=%d success=%v: %v", attempts, committedHooks, err == nil, err)
			}
			if err != nil {
				var pgErr *pgconn.PgError
				if !errors.As(err, &pgErr) || pgErr.Code != tc.code {
					t.Fatalf("unexpected terminal error: %v", err)
				}
			}
			var receipts, records, auditRows int
			if err = pool.QueryRow(ctx, `SELECT
 (SELECT count(*) FROM ingestion_receipts WHERE organization=$1 AND request_key=$2),
 (SELECT count(*) FROM records WHERE organization=$1 AND record_key=$2),
 (SELECT count(*) FROM audit_events WHERE id=$3)`, org, "retry-"+tc.name, event.ID).Scan(&receipts, &records, &auditRows); err != nil {
				t.Fatal(err)
			}
			want := boolInt(tc.succeeds)
			if receipts != want || records != want || auditRows != want || (tc.succeeds && event.Detail.ErrorCode != "") {
				t.Fatalf("retry leaked command/audit state: receipts=%d records=%d audit=%d event=%+v", receipts, records, auditRows, event)
			}
		})
	}
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// This plan test proves that both identity forms share an index lookup,
// even when most rows carry the actor ID being searched as a key ID.
func TestActorAuditPagesSeekEffectiveActorIndex(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	pool := adapterPool(t, ctx)
	org := fmt.Sprintf("actor-index-%d", time.Now().UnixNano())
	const actorID = "38e61a6d8a6f4849aca7b0f7dd7880d6"
	if err := postgres.EnsureIndexes(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO audit_events(actor,actor_id,action,target_type,target_id,organization,outcome,request_id,detail)
 SELECT CASE WHEN i%2=0 OR i=1 THEN $2 ELSE 'other-key' END,
        CASE WHEN i=2 THEN $2 WHEN i%2=0 THEN 'other-actor' END,
        'http.read','http_route','',$1,'accepted','','{"status":200}'::jsonb
 FROM generate_series(1,10000) AS i`, org, actorID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "ANALYZE audit_events"); err != nil {
		t.Fatal(err)
	}

	trace := &lastReadTrace{}
	cfg := pool.Config().Copy()
	cfg.ConnConfig.Tracer = trace
	traced, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer traced.Close()
	store := postgres.AuditStore{Pool: traced}
	items, err := store.List(ctx, org, audit.Filter{ActorID: actorID, Limit: 2})
	if err != nil || len(items) != 2 || items[0].ID <= items[1].ID ||
		items[0].ActorID != actorID || items[1].ActorID != actorID {
		t.Fatalf("want one explicit actor and one legacy actor in descending order, got %+v (%v)", items, err)
	}

	var raw []byte
	if err := pool.QueryRow(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+trace.query.SQL, trace.query.Args...).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var result []struct{ Plan readPlanNode }
	if err := json.Unmarshal(raw, &result); err != nil || len(result) != 1 {
		t.Fatalf("decode audit page plan: %s (%v)", raw, err)
	}
	scans := 0
	var visit func(readPlanNode)
	visit = func(plan readPlanNode) {
		if plan.Relation == "audit_events" {
			scans++
			if plan.Index != "audit_events_by_actor_id" || !strings.Contains(plan.Condition, "organization =") ||
				!strings.Contains(plan.Condition, "COALESCE(actor_id, actor)") ||
				!strings.Contains(plan.Condition, "id <=") || plan.Rows != 2 || plan.Removed != 0 {
				t.Errorf("audit lookup must seek both matches without scanning their neighbors: %+v", plan)
			}
		}
		for _, child := range plan.Plans {
			visit(child)
		}
	}
	visit(result[0].Plan)
	if scans != 1 {
		t.Fatalf("want one effective actor index scan, got %d: %s", scans, raw)
	}
}
