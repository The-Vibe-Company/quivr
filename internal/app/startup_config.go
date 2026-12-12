package app

import (
	"log/slog"
	"net/url"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/adapters/pluginhttp"
	"github.com/The-Vibe-Company/quivr/internal/adapters/weaviate"
	"github.com/The-Vibe-Company/quivr/internal/backfill"
	"github.com/The-Vibe-Company/quivr/internal/changes"
	"github.com/The-Vibe-Company/quivr/internal/connectors"
	"github.com/The-Vibe-Company/quivr/internal/history"
	"github.com/The-Vibe-Company/quivr/internal/monitoring"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/The-Vibe-Company/quivr/internal/transport/httpapi"
	"github.com/The-Vibe-Company/quivr/internal/workqueue"
)

// startupConfig holds the validated, typed settings used by the engine.
// Validation runs before opening dependencies for every serving role.
type startupConfig struct {
	cfg                             *Config
	command                         string
	grace                           time.Duration
	adminSeparated, shareProbeAdmin bool
	worker                          workqueue.Config
	queueRefreshInterval            time.Duration
	tls                             dependencyTLS
	schemaStartup                   schemaWait

	pins           *plugins.PinSet
	live           *plugins.Live
	registry       *connectors.Registry
	sealer         connectors.Sealer
	minInterval    time.Duration
	pushConfig     connectors.PushConfig
	planPoll       time.Duration
	pinnedAttempts int

	rebuildConcurrency      int
	coverageRefresh         time.Duration
	hydrationBlobCacheBytes int64
	modalityCentering       weaviate.ModalityCenteringConfig
	backfillSettings        backfill.Settings

	retryPolicy              monitoring.RetryPolicy
	deliveryTimeout          time.Duration
	auditMonths              int
	retention, streamPoll    time.Duration
	prune                    changePrune
	historyPolicy            history.Policy
	purgeTimeout, purgeGrace time.Duration
}

func (s *startupConfig) resolve() error {
	cfg := s.cfg
	var err error
	s.worker, err = cfg.Worker.Resolve()
	if err != nil {
		return invalidConfig("worker", "invalid worker queues or slots", err)
	}
	s.queueRefreshInterval, err = cfg.QueueObservation.Resolve()
	if err != nil {
		return invalidConfig("queue_observation", "invalid queue refresh interval", err)
	}
	if err = cfg.VectorIndex.Validate(); err != nil {
		return invalidConfig("vector_index", "invalid vector index settings", err)
	}
	s.tls, err = cfg.validateTLS()
	if err != nil {
		return err
	}
	if err := s.resolvePlugins(); err != nil {
		return err
	}
	if err := s.resolveProcessing(); err != nil {
		return err
	}
	if err := s.resolveDelivery(); err != nil {
		return err
	}
	if err := s.resolveRetention(); err != nil {
		return err
	}
	return s.validateDependencies()
}

func (s *startupConfig) resolvePlugins() error {
	cfg := s.cfg
	var err error
	// Refusals use the configured stdout logger.
	s.pins, err = cfg.loadPins(s.command)
	if err != nil {
		return err
	}
	// Use the configured plugins until the database supplies the active plan.
	s.live, err = plugins.NewLive("", s.pins)
	if err != nil {
		return err
	}
	if err := cfg.validateCredentials(); err != nil {
		return err
	}
	if err := validateEngineSigning(s.pins, time.Now()); err != nil {
		return err
	}
	return s.resolveConnectors()
}

func (cfg *Config) validateCredentials() error {
	switch {
	case cfg.DatabaseURL == "":
		return badConfig(configMissing, "database_url", "database_url is required")
	case cfg.CursorKey == "":
		return badConfig(configMissing, "cursor_key", "cursor_key is required")
	case len(cfg.CursorKey) < 32:
		return badConfig(configInvalid, "cursor_key", "cursor_key must have at least 32 bytes")
	}
	return cfg.validateAccessKeys()
}

func (s *startupConfig) resolveConnectors() error {
	cfg := s.cfg
	var err error
	logger := slog.Default()
	if s.command == "migrate" {
		// Only api and worker handle credentials; migrate stays silent about them.
		logger = slog.New(slog.DiscardHandler)
	}
	s.sealer, err = cfg.connectorSealer(logger)
	if err != nil {
		return invalidConfig("credential_key", "credential_key must have at least 32 bytes", err)
	}
	s.minInterval, err = positiveDuration("connector_min_interval", cfg.ConnectorMinInterval, connectors.DefaultMinInterval)
	if err != nil {
		return err
	}
	s.pushConfig, err = cfg.ConnectorPush.Resolve()
	if err != nil {
		return invalidConfig("connector_push", "invalid connector_push settings", err)
	}
	s.registry, err = connectors.NewRegistry(pluginhttp.Connectors(s.pins)...)
	if err != nil {
		return err
	}
	s.planPoll, err = positiveDuration("plugin_plan_poll", cfg.PluginPlanPoll, 2*time.Second)
	return err
}

func (s *startupConfig) resolveProcessing() error {
	cfg := s.cfg
	var err error
	s.rebuildConcurrency, err = cfg.Rebuild.concurrency()
	if err != nil {
		return err
	}
	s.coverageRefresh, err = cfg.Retrieval.coverageRefresh()
	if err != nil {
		return err
	}
	s.hydrationBlobCacheBytes, err = cfg.Retrieval.hydrationBlobCacheBytes()
	if err != nil {
		return err
	}
	s.modalityCentering, err = cfg.Retrieval.modalityCentering()
	if err != nil {
		return err
	}
	s.backfillSettings, err = cfg.Backfill.settings()
	if err != nil {
		return err
	}
	if err := cfg.LexicalEnrichment.validate(s.command == "worker"); err != nil {
		return err
	}
	if cfg.IngestionEvaluationConcurrency < 0 || cfg.IngestionEvaluationConcurrency > 32 {
		return badConfig(configInvalid, "ingestion_evaluation_concurrency", "ingestion_evaluation_concurrency must be between 1 and 32 (or 0 for the default 4)")
	}
	s.pinnedAttempts = 10
	switch {
	case cfg.PinnedPluginAttempts < 0:
		return badConfig(configInvalid, "pinned_plugin_attempts", "pinned_plugin_attempts must be a positive number")
	case cfg.PinnedPluginAttempts > 0:
		s.pinnedAttempts = cfg.PinnedPluginAttempts
	}
	return nil
}

func (s *startupConfig) resolveDelivery() error {
	cfg := s.cfg
	if err := validPublicURL(cfg.PublicURL); err != nil {
		return err
	}
	if err := validateDestinations(cfg.Destinations, cfg.Delivery.AllowPrivateDestinations); err != nil {
		return err
	}
	var err error
	s.retryPolicy, s.deliveryTimeout, err = cfg.Delivery.parse()
	return err
}

func (s *startupConfig) resolveRetention() error {
	cfg := s.cfg
	var err error
	s.auditMonths, err = auditRetentionMonths(cfg.AuditRetentionMonths)
	if err != nil {
		return err
	}
	s.retention, err = positiveDuration("change_retention", cfg.ChangeRetention, changes.DefaultRetention)
	if err != nil {
		return err
	}
	s.streamPoll, err = positiveDuration("change_stream_poll", cfg.ChangeStreamPoll, httpapi.DefaultStreamPoll)
	if err != nil {
		return err
	}
	s.prune, err = cfg.ChangePrune.parse(s.retention)
	if err != nil {
		return err
	}
	s.historyPolicy, err = cfg.HistoryRetention.parse()
	if err != nil {
		return err
	}
	if cfg.Delivery.AllowPrivateDestinations {
		slog.Warn("delivery.allow_private_destinations is enabled: webhooks may reach internal networks; this increases SSRF exposure")
	}
	if cfg.ChangePrune.AllowShortRetention {
		slog.Warn("change_prune.allow_short_retention is enabled: pruning may remove change events before API cursors expire; this can cause data loss for consumers", "retention", s.prune.Retention, "change_retention", s.retention)
	}
	s.purgeTimeout, err = cfg.purgeTimeout()
	if err != nil {
		return err
	}
	s.purgeGrace, err = positiveDuration("projection_purge_grace", cfg.ProjectionPurgeGrace, retrieval.DefaultPurgeGrace)
	return err
}

func positiveDuration(field, value string, fallback time.Duration) (time.Duration, error) {
	if value == "" {
		return fallback, nil
	}
	d, err := time.ParseDuration(value)
	if err != nil || d <= 0 {
		return 0, badConfig(configInvalid, field, field+" must be a positive duration")
	}
	return d, nil
}

func (s *startupConfig) validateDependencies() error {
	cfg := s.cfg
	s.schemaStartup = schemaWait{First: 250 * time.Millisecond, Max: 5 * time.Second}
	if s.command == "worker" {
		s.schemaStartup.Limit = defaultMigrationWait
		if cfg.MigrationWait != "" {
			var err error
			if s.schemaStartup.Limit, err = time.ParseDuration(cfg.MigrationWait); err != nil || s.schemaStartup.Limit < 0 {
				return badConfig(configInvalid, "migration_wait", "migration_wait must be a Go duration, 0s or more")
			}
		}
	}
	if _, ok := cfg.Observability.Interval(); !ok {
		return badConfig(configInvalid, "observability.flush_interval", "observability.flush_interval must be a positive Go duration")
	}
	// The engine segments and embeds nothing itself (THE-777): api and worker
	// need a pinned ingestion plugin, normally the first-party core.ingest.
	if s.command != "migrate" && s.pins.Ingestion() == nil {
		return badConfig(configMissing, "plugins", "no ingestion plugin pinned: pin plugins/core-ingest (core.ingest) or another ingestion plugin in `plugins` (plugins/core-ingest/README.md)")
	}
	// Nor does it rank search results itself (THE-779): the api needs a
	// pinned retrieval plugin, normally the first-party core.retrieve.
	if s.command == "api" && len(s.pins.Retrievals()) == 0 {
		return badConfig(configMissing, "plugins", "no retrieval plugin pinned: pin plugins/core-retrieve (core.retrieve) or another retrieval plugin in `plugins` (plugins/core-retrieve/README.md)")
	}
	for _, required := range []struct{ field, value string }{
		{"weaviate_url", cfg.WeaviateURL}, {"temporal_address", cfg.TemporalAddress},
	} {
		if required.value == "" {
			return badConfig(configMissing, required.field, "required setting is missing")
		}
	}
	return nil
}

// validPublicURL accepts an empty public_url or an absolute http(s) URL
// without query or fragment.
func validPublicURL(raw string) error {
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return badConfig(configInvalid, "public_url", "public_url must be an absolute http(s) URL without credentials, query or fragment, such as https://quivr.example.com")
	}
	return nil
}
