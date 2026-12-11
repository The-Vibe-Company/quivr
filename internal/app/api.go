package app

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/adapters/pluginhttp"
	"github.com/The-Vibe-Company/quivr/internal/adapters/postgres"
	"github.com/The-Vibe-Company/quivr/internal/adapters/tei"
	"github.com/The-Vibe-Company/quivr/internal/backfill"
	"github.com/The-Vibe-Company/quivr/internal/changes"
	"github.com/The-Vibe-Company/quivr/internal/connectors"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/lifecycle"
	"github.com/The-Vibe-Company/quivr/internal/monitoring"
	"github.com/The-Vibe-Company/quivr/internal/observability"
	"github.com/The-Vibe-Company/quivr/internal/operations"
	"github.com/The-Vibe-Company/quivr/internal/quarantine"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/The-Vibe-Company/quivr/internal/transport/httpapi"
)

func (e *engine) startAPI(probes *processProbes) ([]*http.Server, error) {
	s, cfg := e.settings, e.settings.cfg
	// Status and search share coverage counts and one background refresh.
	snapshots := retrieval.NewSpaceSnapshots(lifecycle.WorkContext(e.loops.Context()), postgres.SpaceStore{Pool: e.resources.pool}, s.coverageRefresh)
	search := e.search(snapshots)
	e.followPlan()
	metrics := apiMetrics(probes.commands, e.materialization.IngestionBacklog, func(w io.Writer) {
		e.recorder.WriteMetrics(w)
		e.contents.BlobCache.WriteMetrics(w)
		search.QueryVectors.WriteMetrics(w)
	})
	probe := probes.server(cfg.ProbeListen, metrics, e.queues)
	// The API checks registered plugins in process. Interrupted checks
	// run again after their lease expires.
	e.loops.Go(func(ctx context.Context) { e.plan.registry.RunChecks(ctx, 5*time.Second, 2*time.Minute) })
	options := e.apiOptions(search, snapshots, probes)
	if !s.adminSeparated {
		handler, err := httpapi.New(e.corpora, e.contents, search, e.uploads, cfg.Keys, []byte(cfg.CursorKey), options...)
		if err != nil {
			return nil, fmt.Errorf("compile public request schema: %w", err)
		}
		return []*http.Server{probe, apiServer(cfg.Listen, handler)}, nil
	}

	public, admin, err := httpapi.NewSplit(e.corpora, e.contents, search, e.uploads, cfg.Keys, cfg.AdminKeys, []byte(cfg.CursorKey), options...)
	if err != nil {
		return nil, fmt.Errorf("compile public request schema: %w", err)
	}
	if s.shareProbeAdmin {
		combined := httpapi.CombineProbeAndAdmin(probe.Handler, admin)
		return []*http.Server{apiServer(cfg.ProbeListen, combined), apiServer(cfg.Listen, public)}, nil
	}
	return []*http.Server{probe, apiServer(cfg.Listen, public), apiServer(cfg.AdminListen, admin)}, nil
}

func apiServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr: addr, Handler: handler,
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second,
		WriteTimeout: 30 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16384,
	}
}

// Complete search before copying it into the API, monitoring and previews.
func (e *engine) search(snapshots *retrieval.SpaceSnapshots) retrieval.Service {
	s, cfg := e.settings, e.settings.cfg
	return retrieval.Service{
		Embedder: tei.Encoder{Endpoint: cfg.TEIURL}, Spaces: e.ingestor,
		ProfilesRouter:         pluginhttp.LiveRetriever{Live: s.live, Aliases: cfg.Retrieval.Profiles},
		DisableProfileFallback: cfg.Retrieval.ProfileFallback != nil && !*cfg.Retrieval.ProfileFallback,
		Routing:                e.baseline, Registry: snapshots, Projection: e.projection,
		Hydrator: e.contents.Hydrator(), QueryBlobs: e.contents.BlobSource,
		Thumbnails: e.resources.blobs, ThumbnailBytes: e.resources.blobs,
		QueryVectors: retrieval.NewQueryVectorCache(),
		Coverage:     &retrieval.CoverageCache{TTL: coverageCacheTTL(s.coverageRefresh)},
	}
}

func (e *engine) apiOptions(search retrieval.Service, snapshots *retrieval.SpaceSnapshots, probes *processProbes) []httpapi.Option {
	s, cfg := e.settings, e.settings.cfg
	pool, blobs := e.resources.pool, e.resources.blobs
	monitor := postgres.MonitoringStore{Pool: pool}
	previews := postgres.EvaluationStore{Pool: pool, Blobs: blobs}
	backfills := postgres.BackfillStore{Pool: pool}
	connectorStore := postgres.ConnectorStore{Pool: pool}
	rollups := postgres.ObservabilityStore{Pool: pool}
	return []httpapi.Option{
		httpapi.WithVisibility(e.resources.grants),
		httpapi.WithChanges(changes.Service{Journal: postgres.ChangeStore{Pool: pool}, Key: []byte(cfg.CursorKey), Retention: s.retention}, s.streamPoll),
		httpapi.WithMonitoring(monitoring.Service{
			QueryEncoder: savedQueryEncoder{search: search, evaluators: e.plan.evaluators},
			Store:        monitor, Corpora: e.baseline, Destinations: cfg.Destinations, Profiles: search,
			MatchStore: postgres.MatchStore{Pool: pool}, Evaluators: e.plan.evaluators,
			Moves: monitor, Evaluations: monitor, Recent: previews,
			Versions: versionParts{content: e.contents, metadata: previews, vectors: e.baseline},
		}),
		httpapi.WithOperations(operations.Service{Store: e.operations}),
		httpapi.WithQueues(e.queues),
		httpapi.WithLifecycle(e.loops),
		httpapi.WithMCP(cfg.PublicURL),
		httpapi.WithAudit(postgres.AuditStore{Pool: pool}),
		httpapi.WithReadAudit(cfg.AuditReadAccess),
		httpapi.WithConnectors(connectors.Service{
			Store: connectorStore, Tokens: connectorStore, Registry: s.registry, Sealer: s.sealer,
			MinInterval: s.minInterval, PublicURL: cfg.PublicURL,
		}),
		httpapi.WithCommands(probes.commands),
		httpapi.WithLoadMetrics(probes.load),
		httpapi.WithVectorSpaces(snapshots.StatusVectorSpaces),
		httpapi.WithPlugins(e.plan.registry),
		httpapi.WithRoutingOperations(e.routing),
		httpapi.WithBackfills(backfill.Service{
			Store: backfills, Registry: postgres.SpaceStore{Pool: pool},
			Plans:      planIngestion{store: e.plan.store, live: s.live},
			Throughput: backfillThroughput{reader: observability.Reader{Store: rollups}}, Settings: s.backfillSettings,
		}, backfill.Promotions{Store: backfills}),
		httpapi.WithQuarantine(quarantine.Service{Store: postgres.QuarantineStore{Pool: pool, Blobs: blobs}}),
		httpapi.WithActivity(content.Activities{Store: postgres.ActivityStore{Pool: pool}}),
		httpapi.WithObservability(e.recorder, observability.Reader{Store: rollups, RecordQueryText: cfg.Observability.RecordQueryText}),
		httpapi.WithTrustedPushProxies(s.pushConfig.TrustedProxyCIDRs),
		httpapi.WithRelay(connectors.Relay{
			Store: connectorStore, Tokens: connectors.Service{Tokens: connectorStore},
			Registry: s.registry, Sealer: s.sealer, Ingest: e.contents,
			Protection: connectorStore, PushConfig: s.pushConfig, Replays: connectorStore,
		}),
	}
}
