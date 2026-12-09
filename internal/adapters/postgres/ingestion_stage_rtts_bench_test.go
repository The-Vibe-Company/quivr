package postgres_test

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/adapters/postgres"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"github.com/The-Vibe-Company/quivr/internal/processing"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// BenchmarkIngestionStageRTTs uses one warmed connection and serial work
// inside each 32-receipt fixture. The tracer models 1 ms per pgx query or
// batch. Acceptance, fixture resets, and outcome checks are untimed.
func BenchmarkIngestionStageRTTs(b *testing.B) {
	ctx := b.Context()
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.DiscardHandler))
	defer slog.SetDefault(previous)
	pool := adapterPool(b, ctx)
	org := fmt.Sprintf("stage-rtts-%d", time.Now().UnixNano())
	c, _, err := (postgres.Store{Pool: pool}).Create(ctx, org, corpus.CreateInput{Key: "bench", Name: "Benchmark"})
	if err != nil {
		b.Fatal(err)
	}
	projection := postgres.ProjectionStore{Pool: pool}
	generation, err := projection.Generation(ctx, org, c.ID)
	if err != nil {
		b.Fatal(err)
	}

	cfg := pool.Config()
	var trace stageRTTTrace
	cfg.ConnConfig.Tracer = &trace
	cfg.MaxConns = 1
	traced, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		b.Fatal(err)
	}
	defer traced.Close()

	mat := postgres.MaterializationStore{Pool: traced}
	router := postgres.ProjectionStore{Pool: traced}
	embeddings := postgres.EmbeddingStore{Pool: traced}
	blobs := &objectMemory{objects: map[string][]byte{}}
	contents := content.Service{Materialization: mat, RecordStore: postgres.RecordStore{Pool: traced}, Blobs: blobs,
		Supersession: postgres.NormalizationStore{Pool: traced}}
	released := make(chan struct{})
	close(released)
	provider := &preparedProvider{space: generation.SpaceID, release: released}
	index := &preparedProjection{}
	service := processing.Service{Content: contents, Routing: router,
		Retrieval: retrieval.Service{Routing: router, Content: contents, Projection: index},
		Plugin:    &processing.PluginDeriver{Content: contents, Plugin: provider}}
	live, err := plugins.NewLive("benchmark-plan", nil)
	if err != nil {
		b.Fatal(err)
	}
	ctx, err = live.Pin(ctx, plugins.Work{Kind: plugins.WorkIngestion, Organization: org, Plan: "benchmark-plan"}, nil, 1)
	if err != nil {
		b.Fatal(err)
	}

	const size = 32
	submissions := postgres.SubmissionStore{Pool: pool}
	receipts := postgres.ReceiptStore{Pool: pool}
	versions := make([]string, size)
	var fixture int
	b.Run("PreparedPublication", func(b *testing.B) {
		benchmarkStageRTT(b, &trace, func(_ int) (func(), func()) {
			fixture++
			batch, closeBatch := service.BeginIngestionBatch(ctx)
			ids := make([]string, size)
			for i := range ids {
				key := fmt.Sprintf("%d-%d", fixture, i)
				receipt, err := submissions.Accept(ctx, corpus.Scope{Organization: org}, content.Command{
					Key: key, Source: content.Source{CorpusID: c.ID, Namespace: "bench", RecordKey: key},
					Content: content.Text{Kind: "text", Text: "A ferry crosses the harbor."},
				})
				if err != nil {
					b.Fatal(err)
				}
				ids[i] = receipt.ID
			}
			return func() {
					for _, id := range ids {
						if err := service.Run(batch, org, id); err != nil {
							b.Fatal(err)
						}
					}
				}, func() {
					closeBatch()
					if len(index.acceptanceTimes) != size {
						b.Fatalf("published %d projections, want %d", len(index.acceptanceTimes), size)
					}
					index.acceptanceTimes = nil
					for i, id := range ids {
						receipt, err := receipts.Receipt(ctx, org, id)
						if err != nil || receipt.State != "resolved" || receipt.VersionID == "" {
							b.Fatalf("receipt %s: %+v, %v", id, receipt, err)
						}
						versions[i] = receipt.VersionID
					}
				}
		})
	})
	if versions[0] == "" {
		b.Skip("progress fixtures require PreparedPublication to run")
	}
	for _, state := range []struct {
		name, reset, check string
		run                func(string) error
	}{
		{"EnrichmentProgress", "UPDATE record_versions SET enrichment_state='queued' WHERE organization=$1 AND id=ANY($2)",
			"SELECT count(*) FROM record_versions WHERE organization=$1 AND id=ANY($2) AND baseline_ready AND enrichment_state='running'",
			func(id string) error { return embeddings.EnrichmentProgress(ctx, org, id, "running", "") }},
		{"BaselineProgress", "UPDATE record_versions SET baseline_ready=false,processing='queued' WHERE organization=$1 AND id=ANY($2)",
			"SELECT count(*) FROM record_versions WHERE organization=$1 AND id=ANY($2) AND NOT baseline_ready AND processing='running'",
			func(id string) error { return router.BaselineProgress(ctx, org, id, "running", "", false) }},
	} {
		b.Run(state.name, func(b *testing.B) {
			benchmarkStageRTT(b, &trace, func(int) (func(), func()) {
				if _, err := pool.Exec(ctx, state.reset, org, versions); err != nil {
					b.Fatal(err)
				}
				return func() {
						for _, id := range versions {
							if err := state.run(id); err != nil {
								b.Fatal(err)
							}
						}
					}, func() {
						var running int
						err := pool.QueryRow(ctx, state.check, org, versions).Scan(&running)
						if err != nil || running != size {
							b.Fatalf("running = %d, want %d: %v", running, size, err)
						}
					}
			})
		})
	}
}

func benchmarkStageRTT(b *testing.B, trace *stageRTTTrace, setup func(int) (run, check func())) {
	b.Helper()
	b.StopTimer()
	samples := make([]time.Duration, 0, b.N)
	var exchanges int
	for round := 0; round <= b.N; round++ {
		run, check := setup(round)
		trace.exchanges = 0
		if round > 0 {
			b.StartTimer()
		}
		start := time.Now()
		run()
		elapsed := time.Since(start)
		b.StopTimer()
		check()
		if round > 0 {
			samples = append(samples, elapsed)
			exchanges += trace.exchanges
		}
	}
	slices.Sort(samples)
	b.ReportMetric(float64(samples[(len(samples)-1)/2])/float64(time.Millisecond), "ms/p50")
	b.ReportMetric(float64(samples[(len(samples)*95+99)/100-1])/float64(time.Millisecond), "ms/p95")
	b.ReportMetric(float64(exchanges)/float64(b.N), "pg-exchanges/batch")
}

type stageRTTTrace struct{ exchanges int }

func (t *stageRTTTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	t.exchanges++
	time.Sleep(time.Millisecond)
	return ctx
}

func (*stageRTTTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (t *stageRTTTrace) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	t.exchanges++
	time.Sleep(time.Millisecond)
	return ctx
}

func (*stageRTTTrace) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData) {}
func (*stageRTTTrace) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData)     {}
