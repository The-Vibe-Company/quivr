package app

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/adapters/postgres"
	"github.com/The-Vibe-Company/quivr/internal/adapters/weaviate"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/lifecycle"
	"github.com/The-Vibe-Company/quivr/internal/plugins/devhost"
	"github.com/The-Vibe-Company/quivr/internal/telemetry"
	"github.com/jackc/pgx/v5/pgxpool"
)

// engineResources owns the external clients shared by the process. Install
// close before opening the pool so partial startup unwinds in the same order.
type engineResources struct {
	pool       *pgxpool.Pool
	blobs      objectStore
	projection *weaviate.Store
	grants     *postgres.VisibilityStore
	metrics    *telemetry.DependencyMetrics

	stopCentering   func()
	closeProjection func()
}

func (r *engineResources) open(ctx context.Context, s *startupConfig) error {
	cfg := s.cfg
	r.metrics = telemetry.NewDependencyMetrics()
	poolRole := s.command
	if s.command == "worker" && len(s.worker.Queues) == 1 {
		poolRole += "-" + s.worker.Queues[0]
	}
	poolConfig, err := cfg.poolConfig(poolRole)
	if err != nil {
		return err
	}
	postgres.AttachDependencyMetrics(poolConfig, r.metrics)
	// Fit worker activity slots into this process's pool before workers start.
	requestedSlots := s.worker.Slots
	if s.worker, err = cfg.workerConfig(poolConfig); err != nil {
		return invalidConfig("worker", "invalid worker queues or slots", err)
	}
	if s.command == "worker" && s.worker.Slots != requestedSlots {
		slog.Warn("worker slots reduced to fit the database pool", "event", "quivr.worker.slots_bounded",
			"live", s.worker.Slots.Live, "bulk", s.worker.Slots.Bulk,
			"requested_live", requestedSlots.Live, "requested_bulk", requestedSlots.Bulk, "max_connections", poolConfig.MaxConns)
	}
	r.pool, err = pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		return badConfig(configInvalid, "database_url", "invalid database configuration")
	}
	r.blobs.SetMetrics(r.metrics)
	devhost.SetTransport(s.tls.plugins)
	return r.openProjection(s)
}

func (r *engineResources) openProjection(s *startupConfig) error {
	cfg := s.cfg
	projection, closeProjection, err := weaviate.NewWithTransport(cfg.WeaviateURL, cfg.WeaviateGRPCAddress, cfg.TLS.Weaviate, cfg.WeaviateAPIKey)
	if errors.Is(err, weaviate.ErrGRPCAddress) {
		return invalidConfig("weaviate_grpc_address", "invalid Weaviate gRPC address", err)
	}
	if err != nil {
		return err
	}

	r.projection, r.closeProjection = projection, closeProjection
	r.grants = &postgres.VisibilityStore{Pool: r.pool}
	projection.SetMetrics(r.metrics)
	projection.Visibility = r.grants
	projection.Modalities = &postgres.CorpusModalityStore{Pool: r.pool}
	projection.PurgeTimeout = s.purgeTimeout
	builtin := BuiltinSpace()
	projection.LegacySpace = builtin.ID
	defaultVectorIndex := cfg.VectorIndex.For(builtin.ID, builtin.Name)
	projection.DefaultIndex = &defaultVectorIndex
	projection.RuntimeIndex = cfg.VectorIndex.forKey
	projection.LockVectorSchema = vectorSchemaLock(r.pool)
	projection.GenerationShards = postgres.ProjectionStore{Pool: r.pool}.GenerationShardCount
	if s.command != "migrate" && s.modalityCentering.Mode != weaviate.ModalityCenteringOff {
		r.stopCentering = projection.SetModalityCentering(s.modalityCentering)
	}
	return nil
}

func (r *engineResources) close(deadline context.Context) {
	if closer, ok := r.blobs.(io.Closer); ok {
		_ = closer.Close()
	}
	if r.stopCentering != nil {
		r.stopCentering()
	}
	if r.closeProjection != nil {
		r.closeProjection()
	}
	if r.pool != nil {
		done := make(chan struct{})
		go func() { r.pool.Close(); close(done) }()
		select {
		case <-done:
		case <-deadline.Done():
		}
	}
}

// Warm optional object-store credentials without delaying schema checks.
func (r *engineResources) warm(loops *lifecycle.Group) {
	if warmer, ok := r.blobs.(interface{ Warm(context.Context) }); ok {
		loops.Go(func(ctx context.Context) {
			ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			warmer.Warm(ctx)
		})
	}
}

func (r *engineResources) schemaReady(ctx context.Context) error {
	return postgres.SchemaReady(ctx, r.pool)
}

func (r *engineResources) checkDatabase(ctx context.Context, wait schemaWait) error {
	preflight, cancel := context.WithTimeout(ctx, 5*time.Second)
	err := postgres.CheckPrerequisites(preflight, r.pool, false)
	cancel()
	if errors.Is(err, context.DeadlineExceeded) {
		return postgres.ErrPrerequisiteConnection
	}
	if err != nil {
		return err
	}
	// A worker started before migrations are applied waits for the schema.
	return awaitSchema(ctx, r.schemaReady, wait)
}

func (r *engineResources) migrate(ctx context.Context, cfg *Config, contract bool, events *processEvents) error {
	var prerequisite *postgres.PrerequisiteError
	if contract {
		contractCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		err := postgres.MigrateContracts(contractCtx, r.pool)
		cancel()
		if err != nil {
			if errors.Is(err, postgres.ErrMigrationBusy) || errors.As(err, &prerequisite) {
				return err
			}
			return errors.New("contract migration failed; check database connectivity and schema")
		}
	}
	// Required PostgreSQL setup runs first and needs no other dependency.
	if err := BootstrapDatabase(ctx, r.pool, cfg.projectionSpaces(cfg.migrationPins())); err != nil {
		if errors.Is(err, content.ErrSpaceOwner) || errors.Is(err, content.ErrSpaceChanged) || errors.Is(err, postgres.ErrIndexSetup) || errors.Is(err, postgres.ErrMigrationBusy) || errors.As(err, &prerequisite) {
			return err
		}
		return errors.New("migration failed; check database connectivity and schema")
	}
	// Storage and projection share the remaining dependency setup budget.
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := bootstrapDependency(ctx, r.blobs.Bootstrap); err != nil {
		return errors.New("object storage bootstrap deadline exceeded")
	}
	if err := bootstrapDependency(ctx, func(ctx context.Context) error {
		return r.projection.Bootstrap(ctx, weaviate.InitialCollection)
	}); err != nil {
		return errors.New("projection bootstrap deadline exceeded")
	}
	events.ready(ctx, "migrations complete")
	return nil
}

func bootstrapDependency(ctx context.Context, bootstrap func(context.Context) error) error {
	for {
		if err := bootstrap(ctx); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}
