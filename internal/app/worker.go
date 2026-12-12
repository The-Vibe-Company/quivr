package app

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/adapters/pluginhttp"
	"github.com/The-Vibe-Company/quivr/internal/adapters/postgres"
	"github.com/The-Vibe-Company/quivr/internal/adapters/tei"
	"github.com/The-Vibe-Company/quivr/internal/adapters/weaviate"
	"github.com/The-Vibe-Company/quivr/internal/backfill"
	"github.com/The-Vibe-Company/quivr/internal/changes"
	"github.com/The-Vibe-Company/quivr/internal/connectors"
	"github.com/The-Vibe-Company/quivr/internal/history"
	"github.com/The-Vibe-Company/quivr/internal/lifecycle"
	"github.com/The-Vibe-Company/quivr/internal/monitoring"
	"github.com/The-Vibe-Company/quivr/internal/normalization"
	orchestration "github.com/The-Vibe-Company/quivr/internal/orchestration/temporal"
	"github.com/The-Vibe-Company/quivr/internal/processing"
	"github.com/The-Vibe-Company/quivr/internal/quarantine"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/The-Vibe-Company/quivr/internal/telemetry"
	"github.com/The-Vibe-Company/quivr/internal/uploads"
	"github.com/The-Vibe-Company/quivr/internal/workqueue"
)

func (e *engine) startWorker(probes *processProbes) ([]*http.Server, error) {
	s, pool := e.settings, e.resources.pool
	// Every worker loop shares one tracker, so concurrent document attempts
	// share their lease statements.
	tracker := postgres.NewQueueTracker(pool, 0)
	processingMetrics := telemetry.NewProcessing()
	start, err := e.prepareWorker(tracker, processingObserver{metrics: processingMetrics, store: e.materialization, steps: e.recorder})
	if err != nil {
		return nil, err
	}
	planID, pinned := s.live.Plan(), s.live.Set()
	e.followPlan()
	deliveryStore := postgres.DeliveryStore{Pool: pool}
	evaluationMetrics := &monitoring.EvaluationMetrics{}
	pruneMetrics := &telemetry.ChangePrune{}
	purgeMetrics := retrieval.NewPurgeMetrics()
	// One limiter bounds bulk documents across all activities in this process.
	limiter := workqueue.BulkLimiterFor(s.worker.BulkLimiter)
	deliveryMetrics := &monitoring.DeliveryMetrics{Extra: func(w io.Writer) {
		processingMetrics.Write(w)
		if s.worker.Serves(workqueue.Bulk) {
			bulkLimiterMetrics(w, limiter.Stats())
		}
		pruneMetrics.Write(w)
		purgeMetrics.Write(w)
		evaluationMetrics.Write(w)
		e.recorder.WriteMetrics(w)
	}}
	probe := probes.server(s.cfg.ProbeListen, deliveryMetrics.Handler(deliveryStore.DeliveryBacklog), e.queues)
	slog.Info("plugins pinned", "plan", planID, "plugins", pinned.Describe(), "evaluators", len(e.plan.evaluators.Load().Served))
	if s.worker.Serves(workqueue.Live) {
		e.startMonitoring(tracker, deliveryStore, deliveryMetrics, evaluationMetrics)
	}
	e.startWorkerMaintenance(pruneMetrics, purgeMetrics)
	if s.worker.Serves(workqueue.Bulk) {
		bounds := limiter.Stats()
		slog.Info("bulk limiter configured", "event", "quivr.worker.bulk_limiter", "min", bounds.Min, "initial", bounds.Limit, "max", bounds.Max)
	}
	e.loops.Go(func(ctx context.Context) {
		runWorker(workqueue.WithBulkLimiter(ctx, limiter), start, probes.worker)
	})
	return []*http.Server{probe}, nil
}

type startRuntime func(context.Context) (*orchestration.Runtime, error)

// Build the activities once. A transient Temporal failure retries only the
// runtime startup, with the same stores, observers and limits.
func (e *engine) prepareWorker(tracker workqueue.Tracker, observer processing.Observer) (startRuntime, error) {
	s, cfg := e.settings, e.settings.cfg
	pool, blobs := e.resources.pool, e.resources.blobs
	normalizer := normalization.Service{Content: e.contents, Store: e.normalizations, Signer: blobs, Pin: s.live, Plugin: pluginhttp.Normalizer{}}
	deriver := &processing.PluginDeriver{Content: e.contents, Plugin: e.ingestor}
	indexer := retrieval.Indexer{Routing: e.baseline, Projection: e.projection, Content: e.contents}
	processor := processing.Service{
		Content: e.contents, Retrieval: indexer, Enrichment: indexer, Normalizer: normalizer,
		Routing: e.baseline, LegacySpace: tei.Space().ID, Plugin: deriver,
		Evaluation: &processing.Evaluator{
			Store: postgres.IngestionEvaluationStore{Pool: pool}, Serving: postgres.ServingProjectionStore{Pool: pool},
			Content: e.contents, Plugin: deriver, Projection: e.projection,
		},
	}
	if cfg.LexicalEnrichment.Enabled {
		lexicalEnricher, lexicalOptions, err := cfg.LexicalEnrichment.build(e.ingestor)
		if err != nil {
			return nil, err
		}
		processor.LexicalEnricher = lexicalEnricher
		processor.LexicalOptions = lexicalOptions
	}
	rebuilder := retrieval.Rebuilder{
		Concurrency: s.rebuildConcurrency, Store: postgres.RebuildStore{Pool: pool, Projection: e.resources.projection},
		Cancellation: e.operations, Content: e.contents, Projection: e.projection, Routing: e.baseline, Plugin: deriver,
	}
	backfiller := &backfill.Backfiller{
		Store: postgres.BackfillStore{Pool: pool}, Cancellation: e.operations, Content: e.contents,
		Plugin: deriver, Projection: e.projection, Pinned: planIngestion{store: e.plan.store, live: s.live},
		Steps: e.recorder, Settings: s.backfillSettings,
	}
	// Copy the processor before installing the observer. Reprocessing an
	// old Version must not inflate acceptance-to-searchable durations.
	reprocessor := &quarantine.Reprocessor{
		Store: postgres.QuarantineStore{Pool: pool, Blobs: blobs}, Cancellation: e.operations,
		Normalizer: normalizer, Publisher: e.contents, Processor: processor,
		Settings: quarantine.Settings{Rate: s.backfillSettings.Rate, Poll: s.backfillSettings.Poll},
	}
	processor.Observer = observer
	dispatch := struct {
		orchestration.ReceiptDispatchStore
		orchestration.OperationDispatchStore
	}{e.materialization, e.operations}
	acquisition := e.acquisition()
	pins := workPins{store: e.plan.store, live: s.live, budget: s.pinnedAttempts}
	options := orchestration.RuntimeOptions{Routing: &e.routing, ShutdownGrace: s.grace, Queues: s.worker, Tracker: tracker}
	return func(ctx context.Context) (*orchestration.Runtime, error) {
		return orchestration.Start(ctx, cfg.TemporalAddress, processor, rebuilder, dispatch, acquisition, backfiller,
			reprocessor, pins, cfg.IngestionEvaluationConcurrency, s.tls.temporal, options)
	}, nil
}

func (e *engine) acquisition() *orchestration.Connectors {
	s, pool := e.settings, e.resources.pool
	store := postgres.ConnectorStore{Pool: pool}
	kinds := &planKinds{live: s.live, current: s.registry, kindsOf: pluginhttp.Connectors}
	return &orchestration.Connectors{
		Scheduler: store,
		Acquirer: connectors.Acquirer{
			PublicURL: s.cfg.PublicURL, Store: store, Registry: s.registry, Sealer: s.sealer,
			Ingest: e.contents, Blobs: e.uploads, Queues: e.queues, Kinds: kinds.at,
			DirectBlobs: &uploads.VerifiedWriter{Store: postgres.UploadStore{Pool: pool}, Objects: e.resources.blobs},
			Receipts:    postgres.ReceiptStore{Pool: pool},
		},
	}
}

func runWorker(ctx context.Context, start startRuntime, runtime *atomic.Pointer[orchestration.Runtime]) {
	for ctx.Err() == nil {
		rt, err := start(ctx)
		if err == nil {
			runtime.Store(rt)
			<-ctx.Done()
			rt.Close(lifecycle.WorkContext(ctx))
			return
		}
		slog.Warn("worker dependencies unavailable; retrying")
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

// Evaluation and webhook delivery lease work in PostgreSQL independently
// of Temporal availability. Only the live queue serves these loops.
func (e *engine) startMonitoring(tracker workqueue.Tracker, deliveryStore postgres.DeliveryStore, deliveryMetrics *monitoring.DeliveryMetrics, evaluationMetrics *monitoring.EvaluationMetrics) {
	s, cfg := e.settings, e.settings.cfg
	evaluation := postgres.EvaluationStore{Pool: e.resources.pool, Blobs: e.resources.blobs}
	monitor := monitoring.Engine{
		Store: evaluation, Versions: versionParts{content: e.contents, metadata: evaluation, vectors: e.baseline},
		Evaluators: e.plan.evaluators, Workers: 4, Lease: time.Minute, Metrics: evaluationMetrics, Matched: e.recorder.Matched,
	}
	e.loops.Go(func(ctx context.Context) { monitor.Run(workqueue.WithTracker(ctx, tracker)) })
	delivery := monitoring.Deliverer{
		Store: deliveryStore, Destinations: cfg.Destinations, Workers: 2, Lease: time.Minute,
		Timeout: s.deliveryTimeout, Retry: s.retryPolicy, Metrics: deliveryMetrics, AllowPrivateAddresses: cfg.Delivery.AllowPrivateDestinations,
	}
	e.loops.Go(delivery.Run)
}

func (e *engine) startWorkerMaintenance(pruneMetrics *telemetry.ChangePrune, purgeMetrics *retrieval.PurgeMetrics) {
	s, pool := e.settings, e.resources.pool
	pruner := changes.Pruner{
		Audit: postgres.AuditStore{Pool: pool}, AuditRetentionMonths: s.auditMonths, Store: postgres.ChangeStore{Pool: pool},
		Retention: s.prune.Retention, Interval: s.prune.Interval, Organizations: s.prune.Organizations, Metrics: pruneMetrics,
	}
	e.loops.Go(pruner.Run)
	e.loops.Go(func(ctx context.Context) {
		history.Run(ctx, postgres.HistoryStore{Pool: pool}, s.historyPolicy)
	})
	sweeper := processing.IngestionPageSweeper{Store: e.baseline, Content: e.contents, Batch: 100}
	e.loops.Go(sweeper.Run)
	e.loops.Go(e.corpora.RunTenantActivity)
	purger := retrieval.Purger{
		Store: postgres.PurgeStore{Pool: pool, TenantCollection: weaviate.InitialCollection}, Projection: e.resources.projection,
		Grace: s.purgeGrace, RequestTimeout: s.purgeTimeout, Interval: time.Second, Batch: 4, CoverageBatch: 128, Metrics: purgeMetrics,
	}
	e.loops.Go(purger.Run)
}
