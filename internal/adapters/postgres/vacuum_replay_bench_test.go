package postgres_test

import (
	"fmt"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/adapters/postgres"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/workqueue"
	"github.com/jackc/pgx/v5/pgxpool"
)

// BenchmarkVacuumReplay requires a fresh adapter database for each run. It measures
// storage acceptance, dispatch and canonical publication without external
// payload transfers or inference. Run with -benchtime 1x.
func BenchmarkVacuumReplay(b *testing.B) {
	if b.N != 1 {
		b.Fatal("use -benchtime 1x")
	}
	const waves, pageSize = 600, 25
	const sampleEvery, warmupWaves = 20, 200
	const org = "vacuum-replay"
	ctx := b.Context()
	// Flush statistics on the same backend that performs every replay write.
	cfg := adapterPool(b, ctx).Config()
	cfg.MaxConns = 1
	cfg.MinConns = 0
	cfg.MinIdleConns = 0
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(pool.Close)
	tables := []string{"records", "record_versions", "ingestion_receipts", "corpus_record_observations",
		"ingestion_outbox", "bulk_ingestion_outbox", "change_events"}
	var used bool
	err = pool.QueryRow(ctx, `SELECT EXISTS (SELECT FROM corpora) OR EXISTS (
 SELECT FROM pg_stat_user_tables
 WHERE schemaname='public' AND relname=ANY($1::text[])
 AND (n_live_tup>0 OR n_dead_tup>0 OR n_tup_ins>0 OR n_tup_upd>0 OR n_tup_del>0 OR autovacuum_count>0)
)`, tables).Scan(&used)
	if err != nil {
		b.Fatal(err)
	}
	if used {
		b.Fatal("point QUIVR_ADAPTER_CONFIG at a fresh database for each vacuum replay")
	}
	scope := corpus.Scope{Organization: org, Corpora: []string{"*"}}
	c, _, err := (postgres.Store{Pool: pool}).Create(ctx, org, corpus.CreateInput{Key: "replay", Name: "Replay"})
	if err != nil {
		b.Fatal(err)
	}
	store := contentStores(pool)
	generation, err := store.Generation(ctx, org, c.ID)
	if err != nil {
		b.Fatal(err)
	}
	peaks := make(map[string]float64, len(tables))
	ratios := make(map[string]float64, len(tables))
	durations := make([]time.Duration, 0, waves-warmupWaves)
	start := time.Now()
	for wave := range waves {
		lane := workqueue.Live
		if wave%2 == 0 {
			lane = workqueue.Bulk
		}
		write := workqueue.WithClass(ctx, lane)
		commands := make([]content.Command, pageSize)
		for i := range commands {
			key := fmt.Sprintf("document-%d", wave*pageSize+i)
			commands[i] = content.Command{
				Key: key, Source: content.Source{CorpusID: c.ID, Namespace: "replay", RecordKey: key},
				Content: content.Text{Kind: "text", Text: key},
			}
		}
		before := time.Now()
		batch, err := (postgres.SubmissionStore{Pool: pool}).AcceptFirstRevisions(write, scope, commands, 0)
		if wave >= warmupWaves {
			durations = append(durations, time.Since(before))
		}
		if err != nil || len(batch.Receipts) != pageSize {
			b.Fatalf("accept wave %d: %d receipts, err=%v", wave, len(batch.Receipts), err)
		}
		batches, err := store.ClaimIngestionBatches(write, 1)
		if err != nil || len(batches) != 1 || len(batches[0].Receipts) != pageSize {
			b.Fatalf("dispatch wave %d: %+v, err=%v", wave, batches, err)
		}
		if err = store.IngestionBatchDispatched(write, batches[0].ID); err != nil {
			b.Fatal(err)
		}
		publications := make([]content.PublicationCommit, 0, pageSize)
		for i, receipt := range batch.Receipts {
			w, resolved, err := store.Work(ctx, org, receipt.ID)
			if err != nil || resolved {
				b.Fatalf("work for %s: resolved=%v, err=%v", receipt.ID, resolved, err)
			}
			key := commands[i].Key
			version := content.Version{ID: w.VersionID, RecordID: w.RecordID, Manifest: content.ManifestFor(commands[i])}
			seg, err := wholeParts(org, version)
			if err != nil {
				b.Fatal(err)
			}
			publications = append(publications, content.PublicationCommit{
				Work: w, Segmentation: seg, Generation: generation,
				Publication: publication(
					content.Blob{Key: key, SHA256: key, Size: int64(len(key))},
					content.Blob{Key: key + "/manifest", SHA256: key + "/manifest", Size: 2},
				),
			})
		}
		if err := commitPrepared(ctx, store, publications); err != nil {
			b.Fatalf("publish wave %d: %v", wave, err)
		}
		if wave+1 <= warmupWaves || (wave+1)%sampleEvery != 0 {
			continue
		}
		if _, err := pool.Exec(ctx, "SELECT pg_stat_force_next_flush()"); err != nil {
			b.Fatal(err)
		}
		rows, err := pool.Query(ctx, `SELECT relname, n_live_tup, n_dead_tup, n_tup_ins, n_tup_upd, n_tup_del, autovacuum_count
FROM pg_stat_user_tables WHERE schemaname='public' AND relname=ANY($1::text[]) ORDER BY relname`, tables)
		if err != nil {
			b.Fatal(err)
		}
		for rows.Next() {
			var table string
			var live, dead, inserts, updates, deletes, vacuums int64
			if err := rows.Scan(&table, &live, &dead, &inserts, &updates, &deletes, &vacuums); err != nil {
				rows.Close()
				b.Fatal(err)
			}
			ratio := float64(dead) / float64(max(1, live))
			peaks[table] = max(peaks[table], ratio)
			ratios[table] += ratio
			if wave+1 == waves {
				b.Logf("%s inserts=%d updates=%d deletes=%d live=%d dead=%d ratio=%.4f mean_ratio=%.4f peak_ratio=%.4f autovacuums=%d",
					table, inserts, updates, deletes, live, dead, ratio, ratios[table]/((waves-warmupWaves)/sampleEvery), peaks[table], vacuums)
			}
		}
		if err := rows.Err(); err != nil {
			b.Fatal(err)
		}
	}
	slices.Sort(durations)
	p95 := durations[int(math.Ceil(0.95*float64(len(durations))))-1]
	b.Logf("waves=%d documents=%d elapsed=%s accept_p95_ms=%.3f", waves, waves*pageSize, time.Since(start).Round(time.Millisecond), float64(p95)/float64(time.Millisecond))
}
