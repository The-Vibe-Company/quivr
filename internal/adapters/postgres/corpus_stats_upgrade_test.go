package postgres_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/adapters/postgres"
	"github.com/The-Vibe-Company/quivr/internal/app"
	"github.com/The-Vibe-Company/quivr/internal/content"
)

func TestCorpusStatsUpgradeWithOmittedBootstrapKey(t *testing.T) {
	parallelAdapterTest(t)
	pool := scratchDatabase(t, t.Context())
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := postgres.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	// Historical records predate the totals ledger.
	if _, err := pool.Exec(ctx, `
INSERT INTO corpora(organization,id,request_key,canonical_request,name,retrieval)
 VALUES('example','corpus','corpus','','Upgrade fixture','{}');
INSERT INTO records(organization,id,corpus_id,namespace,record_key)
 VALUES('example','one','corpus','source','one'),('example','two','corpus','source','two');`); err != nil {
		t.Fatal(err)
	}
	store := postgres.CorpusStatsStore{Pool: pool}
	read := func() content.CorpusStats {
		t.Helper()
		stats, err := store.CorpusStats(ctx, "example", "corpus", content.CorpusStatsQuery{})
		if err != nil {
			t.Fatal(err)
		}
		return stats
	}

	var disabled app.Config
	if err := json.Unmarshal([]byte(`{"corpus_stats":{"bootstrap_enabled":false}}`), &disabled); err != nil {
		t.Fatal(err)
	}
	if task := disabled.CorpusStats.BootstrapTask(store); task != nil {
		t.Fatal("explicit opt-out scheduled the corpus totals initializer")
	}
	before := read()
	t.Logf("explicit opt-out: complete=%t catalog=%d", before.Complete, before.CatalogTotal)
	if before.Complete || before.CatalogTotal != 0 {
		t.Fatalf("opt-out initialized historical totals: %+v", before)
	}

	var upgraded app.Config
	if err := json.Unmarshal([]byte(`{}`), &upgraded); err != nil {
		t.Fatal(err)
	}
	bootstrap := upgraded.CorpusStats.BootstrapTask(store)
	if bootstrap == nil {
		t.Fatalf("omitted key disabled bootstrap: complete=%t catalog=%d", before.Complete, before.CatalogTotal)
	}
	running, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		bootstrap(running)
	}()
	defer func() {
		stop()
		<-done
	}()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		stats := read()
		if stats.Complete {
			t.Logf("omitted key: complete=%t catalog=%d", stats.Complete, stats.CatalogTotal)
			if stats.Approximate || stats.CatalogTotal != 2 {
				t.Fatalf("upgraded totals: %+v, want 2 exact records", stats)
			}
			return
		}
		select {
		case <-done:
			t.Fatalf("omitted key stopped bootstrap: complete=%t catalog=%d", stats.Complete, stats.CatalogTotal)
		case <-ctx.Done():
			t.Fatalf("bootstrap did not converge: %+v", stats)
		case <-ticker.C:
		}
	}
}
