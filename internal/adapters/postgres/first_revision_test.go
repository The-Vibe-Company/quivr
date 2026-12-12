package postgres

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Capture the actual lock budget at insert time without making a test wait
// on a lock. All writes reuse one session to expose any leaked setting.
func TestFirstRevisionLockBudget(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	db := MigratedAdapterPool(t, ctx)
	// The shared rows may already exist. Observe attempts before ON CONFLICT,
	// including a stripe reused by two different Organizations.
	if _, err := db.Exec(ctx, `CREATE TABLE observed_wait (relation text, ms int);
 CREATE FUNCTION record_wait() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN
  INSERT INTO observed_wait VALUES (TG_TABLE_NAME,extract(epoch FROM current_setting('lock_timeout')::interval)*1000);
  RETURN NEW;
 END $$`); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"ingestion_receipts", "organization_journals", "change_events", "queue_backlog_totals", "queue_backlog_documents"} {
		if _, err := db.Exec(ctx, "CREATE TRIGGER observe_wait BEFORE INSERT ON "+table+" FOR EACH ROW EXECUTE FUNCTION record_wait()"); err != nil {
			t.Fatal(err)
		}
	}
	cfg := db.Config()
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	s := content.Service{Submissions: SubmissionStore{Pool: pool}}
	scope := corpus.Scope{Corpora: []string{"corpus"}, Actions: []string{"content:write"}}
	for _, tc := range []struct {
		set           string
		entry, shared int
	}{{"0", 250, 2000}, {"3s", 250, 2000}, {"500ms", 250, 500}, {"250ms", 250, 250}, {"17ms", 17, 17}} {
		scope.Organization = "example-" + tc.set
		seedQueueCorpus(t, ctx, db, scope.Organization)
		if _, err := pool.Exec(ctx, "TRUNCATE observed_wait"); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `SELECT set_config('lock_timeout',$1,false)`, tc.set); err != nil {
			t.Fatal(err)
		}
		wantKeys := []string{"a-" + tc.set, "b-" + tc.set}
		commands := make([]content.Command, len(wantKeys))
		for i, key := range wantKeys {
			commands[i] = content.Command{
				Key:     key,
				Source:  content.Source{CorpusID: "corpus", Namespace: "feed", RecordKey: key},
				Content: content.Text{Kind: "text", Text: key},
			}
		}
		if err := s.Batch(scope, func(submit content.Submitter) error {
			for _, r := range submit.AcceptBatch(ctx, commands) {
				if r.Err != nil {
					return r.Err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		var keys []string
		var setting string
		var waits map[string][]int
		err := pool.QueryRow(ctx, `SELECT current_setting('lock_timeout'),ARRAY(
 SELECT request_key FROM ingestion_receipts WHERE organization=$1 ORDER BY request_key),
 (SELECT jsonb_object_agg(relation,limits) FROM (
   SELECT relation,jsonb_agg(DISTINCT ms) AS limits FROM observed_wait GROUP BY relation
 ) observed)`, scope.Organization).Scan(&setting, &keys, &waits)
		if err != nil || setting != tc.set || !slices.Equal(keys, wantKeys) {
			t.Fatalf("session %s after batch: %q, receipts %v, error %v", tc.set, setting, keys, err)
		}
		for table, want := range map[string]int{
			"ingestion_receipts": tc.entry, "change_events": tc.entry, "queue_backlog_documents": tc.entry,
			"organization_journals": tc.shared, "queue_backlog_totals": tc.shared,
		} {
			if !slices.Equal(waits[table], []int{want}) {
				t.Errorf("session %s, %s lock waits %v ms, want only %d ms", tc.set, table, waits[table], want)
			}
		}
	}
}

// A partial reservation must release its keys and report the remaining
// candidates even when the shared journal is unavailable.
func TestPartialFirstRevisionsDoNotWriteTheJournal(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	pool := MigratedAdapterPool(t, ctx)
	const org = "example"
	seedQueueCorpus(t, ctx, pool, org)
	store := SubmissionStore{Pool: pool}
	scope := corpus.Scope{Organization: org, Corpora: []string{"corpus"}}
	// Both inputs are eligible, but the second Record already exists.
	// The first reservation must be rolled back before returning candidates.
	if _, err := pool.Exec(ctx, `INSERT INTO records(organization,id,corpus_id,namespace,record_key)
 VALUES ($1,$2,'corpus','feed','two')`, org, content.StableID("record", org, "corpus", "feed", "two")); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `ALTER TABLE organization_journals ADD CONSTRAINT unavailable CHECK (false) NOT VALID`); err != nil {
		t.Fatal(err)
	}
	first := content.Command{
		Key: "one", Source: content.Source{CorpusID: "corpus", Namespace: "feed", RecordKey: "one"},
		Content: content.Text{Kind: "text", Text: "first"},
	}
	existing := first
	existing.Key, existing.Source.RecordKey = "two", "two"
	r, err := store.AcceptFirstRevisions(ctx, scope, []content.Command{first, existing}, 250*time.Millisecond)
	if err != nil || r.Receipts != nil || !slices.Equal(r.Candidates, []bool{true, false}) {
		t.Fatalf("partial reservation returned %+v, %v", r, err)
	}
	var keys []string
	err = pool.QueryRow(ctx, `SELECT ARRAY(SELECT record_key FROM records WHERE organization=$1)`, org).Scan(&keys)
	if err != nil || !slices.Equal(keys, []string{"two"}) {
		t.Fatalf("records after rollback: %v, %v", keys, err)
	}
}
