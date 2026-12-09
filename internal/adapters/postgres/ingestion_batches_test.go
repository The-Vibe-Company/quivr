package postgres_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/adapters/postgres"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
)

// An identical progress update must preserve the physical tuple, including
// progress written through the prepared publication adapter.
func TestIngestionProgressReplayPreservesTuples(t *testing.T) {
	parallelAdapterTest(t)
	ctx := t.Context()
	pool := adapterPool(t, ctx)
	store := contentStores(pool)
	org := fmt.Sprintf("adapter-progress-%d", time.Now().UnixNano())
	scope := corpus.Scope{Organization: org, Actions: []string{"corpora:write", "content:write"}, Corpora: []string{"*"}}
	c, _, err := (corpus.Service{Store: postgres.Store{Pool: pool}}).Create(ctx, scope, corpus.CreateInput{Key: "progress", Name: "Progress"})
	if err != nil {
		t.Fatal(err)
	}
	service := content.Service{Submissions: store}
	receipt, err := service.Accept(ctx, scope, content.Command{Key: "work", Source: content.Source{CorpusID: c.ID, Namespace: "test", RecordKey: "work"}, Content: content.Text{Kind: "text", Text: "Fixture"}})
	if err != nil {
		t.Fatal(err)
	}

	checkReplay := func(t *testing.T, query, id string, update func() error) {
		t.Helper()
		read := func() string {
			t.Helper()
			var tuple string
			if err := pool.QueryRow(ctx, query, org, id).Scan(&tuple); err != nil {
				t.Fatal(err)
			}
			return tuple
		}
		original := read()
		if err := update(); err != nil {
			t.Fatal(err)
		}
		changed := read()
		if changed == original {
			t.Fatalf("first progress update left tuple %s unchanged", changed)
		}
		if err := update(); err != nil {
			t.Fatal(err)
		}
		if replayed := read(); replayed != changed {
			t.Fatalf("identical progress replay rewrote tuple %s as %s", changed, replayed)
		}
	}
	t.Run("receipt", func(t *testing.T) {
		repo := content.GuardReceiptProgress(store.MaterializationStore)
		checkReplay(t, `SELECT ctid::text FROM ingestion_receipts WHERE organization=$1 AND id=$2`, receipt.ID, func() error {
			return repo.Progress(ctx, org, receipt.ID, "retrying", "fixture_retry")
		})
	})
	work, _, err := store.Work(ctx, org, receipt.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Publish(ctx, work, publication(content.Blob{Key: "fixture/t", SHA256: "text", Size: 7}, content.Blob{Key: "fixture/m", SHA256: "manifest", Size: 2})); err != nil {
		t.Fatal(err)
	}
	const versionTuple = `SELECT ctid::text FROM record_versions WHERE organization=$1 AND id=$2`
	t.Run("baseline", func(t *testing.T) {
		checkReplay(t, versionTuple, work.VersionID, func() error {
			return store.BaselineProgress(ctx, org, work.VersionID, "retrying", "fixture_retry", false)
		})
	})
	if _, err := pool.Exec(ctx, `UPDATE record_versions SET baseline_ready=true,enrichment_state='waiting' WHERE organization=$1 AND id=$2`, org, work.VersionID); err != nil {
		t.Fatal(err)
	}
	t.Run("enrichment", func(t *testing.T) {
		checkReplay(t, versionTuple, work.VersionID, func() error {
			return store.EnrichmentProgress(ctx, org, work.VersionID, "retrying", "fixture_retry")
		})
	})
}
