package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"os"
	"strings"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/adapters/azureblob"
	"github.com/The-Vibe-Company/quivr/internal/adapters/postgres"
	s3store "github.com/The-Vibe-Company/quivr/internal/adapters/s3"
	"github.com/The-Vibe-Company/quivr/internal/adapters/weaviate"
	"github.com/The-Vibe-Company/quivr/internal/connectors"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/monitoring"
	"github.com/The-Vibe-Company/quivr/internal/observability"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/The-Vibe-Company/quivr/internal/telemetry"
	"github.com/The-Vibe-Company/quivr/internal/workqueue"
)

type Config struct {
	HistoryRetention HistoryRetentionConfig      `json:"history_retention"`
	Postgres         PostgresConfig              `json:"postgres"`
	Worker           workqueue.Config            `json:"worker"`
	QueueObservation workqueue.ObservationConfig `json:"queue_observation"`
	CorpusStats      postgres.CorpusStatsConfig  `json:"corpus_stats"`
	TLS              TLSConfig                   `json:"tls"`
	Telemetry        telemetry.Config            `json:"telemetry"`
	// TEIURL encodes queries for generations built before the core.ingest
	// plugin (THE-777), which serve the legacy E5 space until rebuilt.
	TEIURL                  string                  `json:"tei_url"`
	WeaviateURL             string                  `json:"weaviate_url"`
	WeaviateGRPCAddress     string                  `json:"weaviate_grpc_address"`
	WeaviateAPIKey          string                  `json:"weaviate_api_key"`
	TemporalAddress         string                  `json:"temporal_address"`
	StorageBackend          string                  `json:"storage_backend"`
	AzureBlob               azureblob.Config        `json:"azure_blob"`
	S3                      s3store.Config          `json:"s3"`
	LogLevel                string                  `json:"log_level"`
	Instance                string                  `json:"instance"`
	Environment             string                  `json:"environment"`
	ShutdownGrace           string                  `json:"shutdown_grace"`
	LogDirectory            string                  `json:"log_directory"`
	DatabaseURL             string                  `json:"database_url"`
	Listen                  string                  `json:"listen"`
	ProbeListen             string                  `json:"probe_listen"`
	AdminListen             string                  `json:"admin_listen"`
	CursorKey               string                  `json:"cursor_key"`
	RetainImportAuditDetail bool                    `json:"retain_import_audit_detail"`
	AuditReadAccess         bool                    `json:"audit_read_access"`
	AuditRetentionMonths    int                     `json:"audit_retention_months"`
	ChangeRetention         string                  `json:"change_retention"`
	Keys                    map[string]corpus.Scope `json:"keys"`
	AdminKeys               map[string]corpus.Scope `json:"admin_keys"`
	// Destinations are deployment-configured webhook receivers. Real
	// deployments reference their signing secret through secret_env.
	Destinations map[string]monitoring.Destination `json:"destinations"`
	// Delivery overrides the webhook retry policy (worker only).
	Delivery DeliveryConfig `json:"delivery"`
	// CredentialKey encrypts Deposited Credentials at rest (32+ bytes). It is
	// optional: without it credential deposits and rotations are refused.
	CredentialKey string `json:"credential_key"`
	// ConnectorMinInterval is the polling-interval floor (Go duration, default 30s).
	ConnectorMinInterval string                `json:"connector_min_interval"`
	ConnectorPush        connectors.PushConfig `json:"connector_push"`
	// PublicURL is the base URL where sources reach this deployment's API
	// (https://quivr.example.com). Instances of a kind that declares the push
	// mode get their webhook address from it; without it they only poll.
	PublicURL string `json:"public_url"`
	// M365 is refused: the m365_mail kind moved to the connector.m365_mail
	// plugin, whose pin configuration carries its endpoints.
	M365 json.RawMessage `json:"m365"`
	// Plugin pins one external plugin; it is shorthand for a one-item
	// Plugins list and may be combined with it (it comes first).
	Plugin *plugins.PinConfig `json:"plugin"`
	// Plugins pins external plugins together: normalizers are routed by Blob
	// media type, subscription evaluators by plugin id and version, connector
	// kinds by name (a kind with two providers is a
	// conflict; a connector plugin needs https unless it is on loopback). API and
	// worker refuse to start on an invalid pin or a conflict between pins; an
	// unreachable plugin never prevents startup.
	Plugins []plugins.PinConfig `json:"plugins"`
	// Ingestion routes accepted source media types to pinned ingestion owners.
	Ingestion plugins.IngestionRouting `json:"ingestion"`
	// IngestionEvaluationConcurrency bounds optional activity slots per worker.
	// Zero selects four; one restores serial evaluation. Served slots are separate.
	IngestionEvaluationConcurrency int `json:"ingestion_evaluation_concurrency"`
	// Retrieval maps deployment short names to installed plugin/profile names.
	Retrieval RetrievalConfig `json:"retrieval"`
	// VectorIndex sets how the search index stores vector spaces.
	VectorIndex VectorIndexConfig `json:"vector_index"`

	// ChangePrune tunes the worker's change-journal prune (THE-697).
	ChangePrune ChangePruneConfig `json:"change_prune"`
	// PluginPlanPoll is how often api and worker check whether the active
	// Pipeline Plan changed, to follow it without restart (Go duration,
	// default 2s).
	PluginPlanPoll string `json:"plugin_plan_poll"`
	// ChangeStreamPoll is how often an open change stream reads the journal
	// again (Go duration, default 250ms).
	ChangeStreamPoll string `json:"change_stream_poll"`
	// PinnedPluginAttempts bounds unavailable plugins of older plans for
	// operations, and incompatible owners or invocation deadlines for live imports.
	// Live import reachability outages keep retrying (worker only; default 10).
	PinnedPluginAttempts int `json:"pinned_plugin_attempts"`
	// ProjectionPurgeGrace delays the physical purge of dead projection
	// objects (Go duration, default 1h; worker only).
	ProjectionPurgeGrace string `json:"projection_purge_grace"`
	// ProjectionPurgeTimeout bounds each index cleanup request, worker only.
	ProjectionPurgeTimeout string `json:"projection_purge_timeout"`
	// MigrationWait is how long the worker waits at startup for migrations
	// the api has not applied yet before it exits (Go duration, default 5m;
	// 0s exits at once; worker only).
	MigrationWait string `json:"migration_wait"`
	// Observability configures the plugin call, search and step counters
	// (THE-795): record_query_text (default false) also counts searches by
	// their normalized text, which then stays in PostgreSQL for 7 days, and
	// flush_interval (default 5s) is how often each process writes its
	// counts, so how much a crash can lose.
	Observability observability.Config `json:"observability"`
	// Backfill sets how backfills run (Spec 5): rate (Versions per second,
	// default 2) and poll (how often a paused backfill checks for resume,
	// default 5s) in the worker, and max_cost_without_confirmation (US
	// dollars, default 0) in the api: a dry run estimated above it needs
	// confirm_cost.
	Backfill BackfillConfig `json:"backfill"`
	// Rebuild bounds parallel Version coverage inside each rebuild activity.
	Rebuild RebuildConfig `json:"rebuild"`
	// LexicalEnrichment configures opt-in async Phase-2 lexical enrichment
	// during Stage-2 enrichment (disabled by default).
	LexicalEnrichment LexicalEnrichmentConfig `json:"lexical_enrichment"`
}

// RetrievalConfig names the search profiles selected by this deployment.
type RetrievalConfig struct {
	Profiles map[string]string `json:"profiles"`
	// ProfileFallback controls engine-level fallback to the deployment default
	// profile when a composing profile fails or runs out of rerank budget
	// (default true when omitted).
	ProfileFallback *bool `json:"profile_fallback,omitempty"`
	// CoverageRefresh paces background snapshots (Go duration, default 10s).
	// It also caps the API search-path CoverageCache TTL (bounded at 5s) when
	// set below 5s.
	CoverageRefresh string `json:"coverage_refresh"`
	// HydrationBlobCacheBytes bounds the API's in-memory content-addressed text
	// blob LRU cache in bytes (default 64 MiB; 0 disables; at most 16 GiB).
	HydrationBlobCacheBytes *int64 `json:"hydration_blob_cache_bytes,omitempty"`
	// ModalityCentering configures opt-in GR-CLIP first-order modality-gap
	// centering for multi-corpus semantic search sharing one vector space.
	ModalityCentering ModalityCenteringConfig `json:"modality_centering"`
}

// ModalityCenteringConfig configures opt-in GR-CLIP first-order modality-gap
// centering (default mode: "off", beta: 1.0, sample: 4096).
type ModalityCenteringConfig struct {
	Mode   string   `json:"mode,omitempty"`
	Beta   *float64 `json:"beta,omitempty"`
	Sample *int     `json:"sample,omitempty"`
}

func (c RetrievalConfig) modalityCentering() (weaviate.ModalityCenteringConfig, error) {
	mc := c.ModalityCentering
	out := weaviate.ModalityCenteringConfig{
		Mode:   weaviate.ModalityCenteringOff,
		Beta:   weaviate.DefaultModalityCenteringBeta,
		Sample: weaviate.DefaultModalityCenteringSample,
	}
	switch mc.Mode {
	case "", string(weaviate.ModalityCenteringOff):
		out.Mode = weaviate.ModalityCenteringOff
	case string(weaviate.ModalityCenteringFirstOrder):
		out.Mode = weaviate.ModalityCenteringFirstOrder
	default:
		return weaviate.ModalityCenteringConfig{}, badConfig(configInvalid, "retrieval.modality_centering.mode", `retrieval.modality_centering.mode must be "off" or "first_order"`)
	}
	if mc.Beta != nil {
		v := *mc.Beta
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > weaviate.MaxModalityCenteringBeta {
			return weaviate.ModalityCenteringConfig{}, badConfig(configInvalid, "retrieval.modality_centering.beta", "retrieval.modality_centering.beta must be a finite number between 0 and 2")
		}
		out.Beta = v
	}
	if mc.Sample != nil {
		n := *mc.Sample
		if n < 1 || n > weaviate.MaxModalityCenteringSample {
			return weaviate.ModalityCenteringConfig{}, badConfig(configInvalid, "retrieval.modality_centering.sample", "retrieval.modality_centering.sample must be an integer between 1 and 65536")
		}
		out.Sample = n
	}
	return out, nil
}

func (cfg Config) purgeTimeout() (time.Duration, error) {
	timeout := retrieval.DefaultPurgeTimeout
	if cfg.ProjectionPurgeTimeout != "" {
		var err error
		timeout, err = time.ParseDuration(cfg.ProjectionPurgeTimeout)
		if err != nil || timeout <= 0 || timeout > retrieval.MaximumPurgeTimeout {
			return 0, badConfig(configInvalid, "projection_purge_timeout", "projection_purge_timeout must be a positive duration no greater than 120s")
		}
	}
	return timeout, nil
}

const maxCoverageCacheTTL = 5 * time.Second

func coverageCacheTTL(refresh time.Duration) time.Duration {
	return min(refresh, maxCoverageCacheTTL)
}

func (c RetrievalConfig) coverageRefresh() (time.Duration, error) {
	if c.CoverageRefresh == "" {
		return 10 * time.Second, nil
	}
	refresh, err := time.ParseDuration(c.CoverageRefresh)
	if err != nil || refresh <= 0 {
		return 0, badConfig(configInvalid, "retrieval.coverage_refresh", "retrieval.coverage_refresh must be a positive duration")
	}
	return refresh, nil
}

// connectorSealer builds the Deposited Credential sealer. credential_key is
// optional; a configured key shorter than 32 bytes is a startup error.
func (cfg Config) connectorSealer(logger *slog.Logger) (connectors.Sealer, error) {
	if cfg.CredentialKey == "" {
		logger.Info("credential deposits disabled", "reason", "credential_key not configured")
		return connectors.NewKeylessSealer(cfg.CursorKey)
	}
	return connectors.NewSealer(cfg.CredentialKey)
}

// ConfigEnv names the environment variable holding the path of the JSON
// configuration file every engine command reads.
const ConfigEnv = "QUIVR_CONFIG"

// Command is one engine process `quivr <name>` runs from the configuration
// file. The table is the source of the generated CLI reference.
type Command struct {
	Name    string
	Summary string
}

// Commands lists the engine commands in help order.
var Commands = []Command{
	{Name: "api", Summary: "Serve the public HTTP API until interrupted."},
	{Name: "worker", Summary: "Run the background work that processes content, pulls connectors and delivers events, until interrupted."},
	{Name: "journal", Summary: "Inspect change publication and explicitly switch its deployment-wide mode."},
	{Name: "storage", Summary: "Check PostgreSQL schema readiness or compact historical Version metadata."},
	{Name: "migrate", Summary: "Prepare PostgreSQL, object storage and the search projections, then exit. Rerun it to finish a step whose dependency was not ready."},
}

// engineUsage is the engine usage line, built from Commands.
func engineUsage() string {
	names := make([]string, len(Commands))
	for i, c := range Commands {
		names[i] = c.Name
	}
	return "usage: quivr " + strings.Join(names, "|")
}

func isCommand(name string) bool {
	for _, c := range Commands {
		if c.Name == name {
			return true
		}
	}
	return false
}

// Run dispatches one engine command after checking its flags and loading
// only the credentials that command needs.
func Run(command string, args ...string) error {
	contract := command == "migrate" && len(args) == 1 && args[0] == "--contract"
	if !isCommand(command) || (len(args) != 0 && !contract && command != "storage" && command != "journal") {
		return errors.New(engineUsage())
	}
	var cfg Config
	if err := cfg.load(command); err != nil {
		return err
	}
	switch command {
	case "journal":
		return runJournal(cfg, args, os.Stdout)
	case "storage":
		return runStorage(cfg, args, os.Stdout)
	default:
		return cfg.runEngine(command, contract)
	}
}

func (cfg *Config) load(command string) error {
	b, err := os.ReadFile(os.Getenv(ConfigEnv))
	if err != nil {
		if os.Getenv(ConfigEnv) == "" {
			return badConfig(configMissing, ConfigEnv, "QUIVR_CONFIG must name a configuration file")
		}
		return badConfig(configInvalid, ConfigEnv, "read QUIVR_CONFIG file failed")
	}
	decoder := json.NewDecoder(bytes.NewReader(b))
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(cfg); err != nil {
		field := ConfigEnv
		// encoding/json builds Field from declared struct fields, never map
		// keys or supplied values. Other decode errors identify the whole file.
		var typeError *json.UnmarshalTypeError
		if errors.As(err, &typeError) && typeError.Field != "" {
			field = typeError.Field
		}
		return invalidConfig(field, "invalid configuration JSON", err)
	}
	if err = decoder.Decode(new(any)); err != io.EOF {
		return badConfig(configInvalid, ConfigEnv, "invalid configuration JSON: expected a single object")
	}
	return cfg.loadSecrets(command == "storage" || command == "journal")
}
