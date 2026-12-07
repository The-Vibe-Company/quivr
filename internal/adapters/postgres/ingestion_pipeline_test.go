package postgres

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/processing"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Exercise the deployed modality trigger through a fresh grouped commit,
// then check that a no-op baseline replay preserves both canonical tuples.
func TestCommitIngestionKeepsModalityAndReplayTuples(t *testing.T) {
	ctx := t.Context()
	pool := queueWorkPool(t, ctx)
	if err := Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	const org = "pipeline-modality"
	seedQueueCorpus(t, ctx, pool, org)
	trigger, err := os.ReadFile("../../../scripts/record_catalog_modality_sync.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, string(trigger)); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO projection_generations(id,collection,profile_version,active) VALUES('fixture-generation','fixture','1',true)`); err != nil {
		t.Fatal(err)
	}
	g, err := (ProjectionStore{Pool: pool}).Generation(ctx, org, "corpus")
	if err != nil {
		t.Fatal(err)
	}
	var entries []content.IngestionCommit
	for _, key := range []string{"schedule", "report"} {
		entries = append(entries, offloadedCommitEntry(t, ctx, pool, org, content.Command{
			Key: key, Source: content.Source{CorpusID: "corpus", Namespace: "articles", RecordKey: key},
			Content: content.Text{Kind: "text", Text: "A ferry crosses the harbor."},
		}, g))
	}
	cfg := pool.Config()
	cfg.ConnConfig.Tracer = pipelineBenchmarkTrace{}
	traced, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer traced.Close()
	var sample pipelineBenchmarkSample
	groupCtx := context.WithValue(ctx, pipelineBenchmarkKey{}, &sample)
	for i := range entries {
		entries[i].Context = groupCtx
	}
	if err := errors.Join((MaterializationStore{Pool: traced}).CommitIngestion(groupCtx, entries)...); err != nil {
		t.Fatal(err)
	}
	if sample.guardBatches != 1 || sample.pipeline == 0 {
		t.Fatalf("publication did not commit through one pipeline: %+v", sample)
	}
	store := MaterializationStore{Pool: pool}

	type canonicalTuples struct{ record, version string }
	read := func(entry content.IngestionCommit) canonicalTuples {
		t.Helper()
		var tuples canonicalTuples
		var recordMask, segmentMask int16
		var current string
		var segmented bool
		err := pool.QueryRow(ctx, `SELECT r.current_version_id,r.current_modality_mask,s.modality_mask,
 v.segmented_at IS NOT NULL,r.ctid::text,v.ctid::text
 FROM records r JOIN record_versions v ON (v.organization,v.record_id,v.id)=(r.organization,r.id,r.current_version_id)
 JOIN segmentations s ON (s.organization,s.version_id,s.id)=(r.organization,v.id,$3)
 WHERE (r.organization,r.id)=($1,$2)`, org, entry.RecordID, entry.Publication.Segmentation.ID).
			Scan(&current, &recordMask, &segmentMask, &segmented, &tuples.record, &tuples.version)
		if err != nil || current != entry.Publication.Work.VersionID || recordMask != 1 || segmentMask != 1 || !segmented {
			t.Fatalf("record %s: want current version %s with a finalized text segmentation, got version %s, masks %d/%d, segmented %t: %v",
				entry.RecordID, entry.Publication.Work.VersionID, current, recordMask, segmentMask, segmented, err)
		}
		return tuples
	}
	before := make([]canonicalTuples, len(entries))
	replay := make([]content.IngestionCommit, len(entries))
	for i, entry := range entries {
		before[i] = read(entry)
		replay[i] = content.IngestionCommit{
			Context: ctx, Kind: content.CommitBaseline, Organization: org, RecordID: entry.RecordID,
			Segmentation: entry.Publication.Segmentation, Generation: g,
		}
	}
	if err := errors.Join(store.CommitIngestion(ctx, replay)...); err != nil {
		t.Fatal(err)
	}
	for i, entry := range entries {
		if after := read(entry); after != before[i] {
			t.Errorf("baseline replay rewrote canonical tuples for %s: %+v -> %+v", entry.RecordID, before[i], after)
		}
	}
}

// Use a disposable PostgreSQL database via QUIVR_ADAPTER_CONFIG and shape
// the connection to 1 ms RTT externally. Acceptance and warm-up are untimed.
// The exchange counter tracks pgx batch calls; cold statement preparation can
// add protocol exchanges beneath that tracer.
func BenchmarkJournalPipeline(b *testing.B) {
	for _, workers := range []int{1, 4} {
		b.Run(fmt.Sprintf("workers=%d", workers), func(b *testing.B) {
			b.StopTimer()
			ctx := b.Context()
			pool, traced := pipelineBenchmarkPools(b)
			const org = "pipeline-bench"
			seedQueueCorpus(b, ctx, pool, org)
			pipelineBenchmarkExec(b, pool, `INSERT INTO projection_generations(id,collection,profile_version,active) VALUES('fixture-generation','fixture','1',true)`)
			generation, err := (ProjectionStore{Pool: pool}).Generation(ctx, org, "corpus")
			if err != nil {
				b.Fatal(err)
			}
			store := MaterializationStore{Pool: traced}
			var samples []time.Duration
			var statements, exchanges int
			for round := 0; round <= b.N; round++ {
				groups := make([][]content.IngestionCommit, workers)
				for worker := range groups {
					for i := range content.MaxIngestionCommitGroup {
						key := fmt.Sprintf("document-%d-%d-%d", round, worker, i)
						cmd := content.Command{
							Key: key, Source: content.Source{CorpusID: "corpus", Namespace: "articles", RecordKey: key},
							Content: content.Text{Kind: "text", Text: "A ferry crosses the harbor."},
						}
						groups[worker] = append(groups[worker], offloadedCommitEntry(b, ctx, pool, org, cmd, generation))
					}
				}
				metrics := make([]pipelineBenchmarkSample, workers)
				outcomes := make([]error, workers)
				var done sync.WaitGroup
				if round > 0 {
					b.StartTimer()
				}
				for worker, entries := range groups {
					done.Go(func() {
						ctx := context.WithValue(ctx, pipelineBenchmarkKey{}, &metrics[worker])
						for i := range entries {
							entries[i].Context = ctx
						}
						outcomes[worker] = errors.Join(store.CommitIngestion(ctx, entries)...)
					})
				}
				done.Wait()
				b.StopTimer()
				for i, sample := range metrics {
					if outcomes[i] != nil || sample.pipeline == 0 || sample.guardBatches != 1 {
						b.Fatalf("worker %d did not commit via pipeline: %v", i, outcomes[i])
					}
					if round > 0 {
						samples = append(samples, sample.pipeline)
						statements += sample.statements
						exchanges += sample.exchanges
					}
				}
			}
			reportPipelineLatency(b, samples)
			b.ReportMetric(float64(statements)/float64(len(samples)), "sql/batch")
			b.ReportMetric(float64(exchanges)/float64(len(samples)), "pg-exchanges/batch")
			b.ReportMetric(float64(len(samples))/b.Elapsed().Seconds(), "tx/s")
		})
	}
}

// Measure CommitEnrichment up to the journal writer handoff. The batch sink
// isolates the pre-enqueue path from shared journal and transaction costs.
func BenchmarkCommitEnrichmentEnqueue(b *testing.B) {
	b.StopTimer()
	ctx := b.Context()
	pool, traced := pipelineBenchmarkPools(b)
	const org = "enrichment-bench"
	seedQueueCorpus(b, ctx, pool, org)
	pipelineBenchmarkExec(b, pool, `INSERT INTO projection_generations(id,collection,profile_version,active) VALUES('fixture-generation','fixture','1',true)`)
	generation, err := (ProjectionStore{Pool: pool}).Generation(ctx, org, "corpus")
	if err != nil {
		b.Fatal(err)
	}
	entry := offloadedCommitEntry(b, ctx, pool, org, content.Command{
		Key: "enrichment", Source: content.Source{CorpusID: "corpus", Namespace: "articles", RecordKey: "enrichment"},
		Content: content.Text{Kind: "text", Text: "A ferry crosses the harbor."},
	}, generation)
	if err := errors.Join((MaterializationStore{Pool: pool}).CommitIngestion(ctx, []content.IngestionCommit{entry})...); err != nil {
		b.Fatal(err)
	}
	ctx, closeBatch := (content.Service{Materialization: enrichmentBenchmarkSink{record: entry.RecordID}}).BeginIngestionBatch(ctx)
	defer closeBatch()
	ctx = processing.WithEnrichmentRecord(ctx, org, content.Version{ID: entry.Publication.Work.VersionID, RecordID: entry.RecordID})
	var samples []time.Duration
	var exchanges int
	for i := 0; i <= b.N; i++ {
		var sample pipelineBenchmarkSample
		ctx := context.WithValue(ctx, pipelineBenchmarkKey{}, &sample)
		if i > 0 {
			b.StartTimer()
		}
		start := time.Now()
		err := (EmbeddingStore{Pool: traced}).CommitEnrichment(ctx, org, entry.Publication.Segmentation, generation, nil)
		elapsed := time.Since(start)
		b.StopTimer()
		if err != nil {
			b.Fatal(err)
		}
		if i > 0 {
			samples = append(samples, elapsed)
			exchanges += sample.queries
		}
	}
	reportPipelineLatency(b, samples)
	b.ReportMetric(float64(exchanges)/float64(b.N), "pg-exchanges/op")
}

type enrichmentBenchmarkSink struct {
	content.MaterializationStore
	record string
}

func (s enrichmentBenchmarkSink) CommitIngestion(_ context.Context, entries []content.IngestionCommit) []error {
	outcomes := make([]error, len(entries))
	for i, entry := range entries {
		if entry.Kind != content.CommitVectors || entry.RecordID != s.record {
			outcomes[i] = fmt.Errorf("unexpected enqueue %v for record %s", entry.Kind, entry.RecordID)
		}
	}
	return outcomes
}

func pipelineBenchmarkPools(b *testing.B) (*pgxpool.Pool, *pgxpool.Pool) {
	b.Helper()
	pool := queueWorkPool(b, b.Context())
	if err := Migrate(b.Context(), pool); err != nil {
		b.Fatal(err)
	}
	if err := EnsureIndexes(b.Context(), pool); err != nil {
		b.Fatal(err)
	}
	cfg := pool.Config()
	cfg.ConnConfig.Tracer = pipelineBenchmarkTrace{}
	traced, err := pgxpool.NewWithConfig(b.Context(), cfg)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(traced.Close)
	return pool, traced
}

func reportPipelineLatency(b *testing.B, samples []time.Duration) {
	slices.Sort(samples)
	b.ReportMetric(float64(samples[(len(samples)-1)/2].Nanoseconds())/1e6, "ms/p50")
	b.ReportMetric(float64(samples[(len(samples)*95+99)/100-1].Nanoseconds())/1e6, "ms/p95")
}

type pipelineBenchmarkKey struct{}

type pipelineBenchmarkSample struct {
	batchStart, guardStart time.Time
	batchStatements        int
	foundGuard             bool
	foundReceiptWrite      bool
	foundJournalAppend     bool
	guardBatches           int
	pipeline               time.Duration
	statements, exchanges  int
	queries                int
}

type pipelineBenchmarkTrace struct{}

func (pipelineBenchmarkTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	if sample, ok := ctx.Value(pipelineBenchmarkKey{}).(*pipelineBenchmarkSample); ok {
		sample.queries++
	}
	return ctx
}

func (pipelineBenchmarkTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (pipelineBenchmarkTrace) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	if sample, ok := ctx.Value(pipelineBenchmarkKey{}).(*pipelineBenchmarkSample); ok {
		sample.batchStart = time.Now()
		sample.batchStatements = 0
		sample.foundGuard = false
		sample.foundReceiptWrite = false
		sample.foundJournalAppend = false
	}
	return ctx
}

func (pipelineBenchmarkTrace) TraceBatchQuery(ctx context.Context, _ *pgx.Conn, data pgx.TraceBatchQueryData) {
	if sample, ok := ctx.Value(pipelineBenchmarkKey{}).(*pipelineBenchmarkSample); ok {
		sample.batchStatements++
		sample.foundGuard = sample.foundGuard || data.SQL == ingestionPipelineGuardSQL
		sample.foundReceiptWrite = sample.foundReceiptWrite || strings.HasPrefix(data.SQL, "UPDATE ingestion_receipts")
		sample.foundJournalAppend = sample.foundJournalAppend || strings.Contains(data.SQL, "INSERT INTO change_events")
	}
}

func (pipelineBenchmarkTrace) TraceBatchEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceBatchEndData) {
	if sample, ok := ctx.Value(pipelineBenchmarkKey{}).(*pipelineBenchmarkSample); ok {
		if sample.foundGuard {
			sample.guardBatches++
			if data.Err != nil {
				return
			}
			sample.guardStart = sample.batchStart
			sample.statements = sample.batchStatements
			sample.exchanges = 1
		} else if data.Err == nil && !sample.guardStart.IsZero() && sample.pipeline == 0 && sample.foundReceiptWrite && sample.foundJournalAppend {
			sample.pipeline = time.Since(sample.guardStart)
			sample.statements += sample.batchStatements
			sample.exchanges++
		}
	}
}

func pipelineBenchmarkExec(b *testing.B, pool *pgxpool.Pool, sql string) {
	b.Helper()
	if _, err := pool.Exec(b.Context(), sql); err != nil {
		b.Fatal(err)
	}
}
