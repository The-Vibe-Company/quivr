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
	seedQueueCorpus(t, ctx, db, "example")
	if _, err := db.Exec(ctx, `ALTER TABLE ingestion_receipts ADD COLUMN observed_wait interval
 DEFAULT current_setting('lock_timeout')::interval`); err != nil {
		t.Fatal(err)
	}
	cfg := db.Config()
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	s := content.Service{Submissions: SubmissionStore{Pool: pool}}
	scope := corpus.Scope{Organization: "example", Corpora: []string{"corpus"}, Actions: []string{"content:write"}}
	for _, tc := range []struct {
		set  string
		want int
	}{{"0", 250}, {"2s", 250}, {"17ms", 17}} {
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
		err := pool.QueryRow(ctx, `SELECT current_setting('lock_timeout'),ARRAY(
 SELECT request_key FROM ingestion_receipts WHERE organization=$1 AND request_key=ANY($2)
 AND observed_wait=$3::int*interval '1 ms' ORDER BY request_key)`,
			scope.Organization, wantKeys, tc.want).Scan(&setting, &keys)
		if err != nil || setting != tc.set || !slices.Equal(keys, wantKeys) {
			t.Errorf("session %s after batch: %q, receipts with %d ms wait: %v, error: %v", tc.set, setting, tc.want, keys, err)
		}
	}
}
