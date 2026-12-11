package app

import (
	"context"

	"github.com/The-Vibe-Company/quivr/internal/adapters/pluginhttp"
	"github.com/The-Vibe-Company/quivr/internal/adapters/postgres"
	"github.com/The-Vibe-Company/quivr/internal/adapters/weaviate"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/lifecycle"
	"github.com/The-Vibe-Company/quivr/internal/observability"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/The-Vibe-Company/quivr/internal/routing"
	"github.com/The-Vibe-Company/quivr/internal/uploads"
)

// engine wires the shared services. API-only caches and worker activities
// are constructed separately by the role that uses them.
type engine struct {
	settings  *startupConfig
	resources *engineResources
	loops     *lifecycle.Group
	plan      *pipeline
	queues    postgres.QueueSnapshots
	recorder  *observability.Recorder

	materialization postgres.MaterializationStore
	normalizations  postgres.NormalizationStore
	baseline        postgres.ProjectionStore
	operations      postgres.OperationStore
	corpora         postgres.Store
	contents        content.Service
	uploads         uploads.Service
	ingestor        pluginhttp.LiveIngestor
	projection      retrieval.MetadataProjection
	routing         routing.Service
}

func newEngine(s *startupConfig, r *engineResources, loops *lifecycle.Group, plan *pipeline, queues postgres.QueueSnapshots) *engine {
	pool, blobs, cfg := r.pool, r.blobs, s.cfg
	materialization := postgres.MaterializationStore{Pool: pool, Blobs: blobs}
	normalizations := postgres.NormalizationStore{Pool: pool, Blobs: blobs, RetainImportAuditDetail: cfg.RetainImportAuditDetail}
	baseline := postgres.ProjectionStore{Pool: pool}
	uploadStore := postgres.UploadStore{Pool: pool}
	// Both roles flush rollups. Only the worker deletes expired ones.
	rollups := postgres.ObservabilityStore{Pool: pool}
	recorder := observability.NewRecorder(rollups, cfg.Observability, s.command == "worker")
	records := postgres.RecordStore{Pool: pool}
	var hydrationBlobCache *content.HydrationBlobCache
	if s.command == "api" {
		hydrationBlobCache = content.NewHydrationBlobCache(s.hydrationBlobCacheBytes)
	}
	versions := postgres.VersionStore{Pool: pool}

	contents := content.Service{
		Submissions: postgres.SubmissionStore{Pool: pool, RetainImportAuditDetail: cfg.RetainImportAuditDetail},
		Receipts:    postgres.ReceiptStore{Pool: pool}, RecordStore: records, Versions: versions,
		Materialization: materialization,
		Catalog:         content.RoutedCatalog{RecordCatalog: records, Index: r.projection, Fence: records},
		Stats:           postgres.CorpusStatsStore{Pool: pool}, Facets: records, Relations: records,
		Blobs: blobs, BlobCache: hydrationBlobCache, BlobSource: uploadStore, Streams: blobs,
		Baseline: baseline, Embeddings: postgres.EmbeddingStore{Pool: pool},
		Extensions: s.live, Routes: s.live, Normalizations: normalizations, Supersession: normalizations,
		Parts: versions, Received: recorder.Received,
	}
	return &engine{
		settings: s, resources: r, loops: loops, plan: plan, queues: queues, recorder: recorder,
		materialization: materialization, normalizations: normalizations, baseline: baseline,
		operations: postgres.OperationStore{Pool: pool, RebuildCollection: weaviate.InitialCollection},
		corpora:    postgres.Store{Pool: pool, Projection: r.projection, TenantCollection: weaviate.InitialCollection},
		contents:   contents,
		uploads:    uploads.Service{Store: uploadStore, Transfer: blobs},
		ingestor:   pluginhttp.LiveIngestor{Live: s.live, Owners: plan.store, BlobSource: uploadStore, Signer: blobs, Media: versions},
		projection: retrieval.MetadataProjection{Projection: r.projection, Metadata: records},
		routing:    routing.Service{Store: postgres.RoutingStore{Pool: pool, Registry: plan.registry}},
	}
}

// Each role finishes preparing its services against the startup plan
// before following changes made through other processes.
func (e *engine) followPlan() {
	e.loops.Go(func(ctx context.Context) { e.plan.follower.Run(ctx, e.settings.planPoll) })
}
