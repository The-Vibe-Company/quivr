package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/adapters/pluginhttp"
	"github.com/The-Vibe-Company/quivr/internal/adapters/postgres"
	"github.com/The-Vibe-Company/quivr/internal/connectors"
	"github.com/The-Vibe-Company/quivr/internal/monitoring"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
	pluginregistry "github.com/The-Vibe-Company/quivr/internal/plugins/registry"
	"github.com/jackc/pgx/v5/pgxpool"
)

// pipeline keeps the plugin registry and follower on the same live plan.
// The registry is copied into services only after Activated is installed.
type pipeline struct {
	store      postgres.PluginStore
	registry   pluginregistry.Service
	follower   *planFollower
	evaluators *monitoring.LiveEvaluators
	warming    <-chan struct{}
}

func (s *startupConfig) loadPipeline(ctx context.Context, pool *pgxpool.Pool) (*pipeline, error) {
	cfg := s.cfg
	planStore := postgres.PluginStore{Pool: pool}
	pluginRegistry := pluginregistry.Service{
		Store:  planStore,
		Spaces: cfg.projectionSpaces,
		Wake:   make(chan struct{}, 1),
		Validate: func(set *plugins.PinSet) error {
			if err := s.validateProfiles(set); err != nil {
				return err
			}
			_, err := connectors.NewRegistry(pluginhttp.Connectors(set)...)
			return err
		},
	}
	resolved, err := s.installPlan(ctx, pluginRegistry)
	if err != nil {
		return nil, err
	}
	var warming <-chan struct{}
	if s.command == "api" {
		warming = warmQueryEncoders(ctx, resolved)
	}
	// Earlier versions of the subscription evaluators must remain available
	// to Subscription Versions pinned to them (THE-805).
	evaluators := &monitoring.LiveEvaluators{}
	installed, err := cfg.planEvaluators(ctx, pluginRegistry.Store, resolved, monitoring.PlanEvaluators{})
	if err != nil {
		return nil, fmt.Errorf("alert-rule versions of earlier plans: %w", err)
	}
	evaluators.Store(installed)

	follower := s.planFollower(planStore, evaluators)
	// Work pinned to an earlier plan resolves its plugins in that plan.
	s.live.Resolve = func(ctx context.Context, plan string) (*plugins.PinSet, error) {
		return resolvePlanByID(ctx, planStore, plan)
	}
	baseline := postgres.ProjectionStore{Pool: pool}
	spaces := postgres.SpaceStore{Pool: pool}
	// Reject spaces claimed by another owner or changed under the same
	// version. New Corpora start on the registered spaces.
	register, cancel := context.WithTimeout(ctx, 5*time.Second)
	err = spaces.RegisterSpaces(register, cfg.projectionSpaces(resolved))
	if err == nil {
		err = alignDefaultGeneration(register, baseline)
	}
	cancel()
	if err != nil {
		return nil, fmt.Errorf("vector space registry: %w", err)
	}
	// The API serving an activation follows the change immediately.
	pluginRegistry.Activated = func(ctx context.Context) {
		follower.Refresh(ctx)
		if err := alignDefaultGeneration(ctx, baseline); err != nil {
			slog.ErrorContext(ctx, "new Corpora stay on the previous vector spaces until the next start", "error", err)
		}
	}
	return &pipeline{store: planStore, registry: pluginRegistry, follower: follower, evaluators: evaluators, warming: warming}, nil
}

// Allow startup to report the missing plugin and where to configure it.
// Hot activations use the same profile rules with a shorter refusal.
func (s *startupConfig) installPlan(ctx context.Context, pluginRegistry pluginregistry.Service) (*plugins.PinSet, error) {
	planID, resolved, err := applyPluginConfiguration(ctx, pluginRegistry, s.pins)
	if err != nil {
		return nil, err
	}
	if resolved.Ingestion() == nil {
		return nil, errors.New("the active pipeline plan has no ingestion plugin: pin plugins/core-ingest (core.ingest) or another ingestion plugin in `plugins` (plugins/core-ingest/README.md)")
	}
	if s.command == "api" && len(resolved.Retrievals()) == 0 {
		return nil, errors.New("the active pipeline plan has no retrieval plugin: pin plugins/core-retrieve (core.retrieve) or another retrieval plugin in `plugins` (plugins/core-retrieve/README.md)")
	}
	if _, err = resolved.RetrievalProfiles(s.cfg.Retrieval.Profiles); err != nil {
		return nil, err
	}
	if err = s.registry.Replace(pluginhttp.Connectors(resolved)...); err != nil {
		return nil, fmt.Errorf("pipeline plan %s: %w", planID, err)
	}
	if err = s.live.Store(planID, resolved); err != nil {
		return nil, fmt.Errorf("pipeline plan %s: %w", planID, err)
	}
	return resolved, nil
}

// Load query encoders once in the API to protect the first search's budget.
func warmQueryEncoders(ctx context.Context, resolved *plugins.PinSet) <-chan struct{} {
	return warmQueries(ctx, func(ctx context.Context) error {
		for _, pin := range resolved.Ingestions() {
			if err := (pluginhttp.Ingestor{Pin: pin}).Warm(ctx); err != nil {
				return err
			}
		}
		return nil
	}, warmBound, warmRetry)
}

func (s *startupConfig) planFollower(planStore postgres.PluginStore, evaluators *monitoring.LiveEvaluators) *planFollower {
	return &planFollower{
		store: planStore, live: s.live,
		apply: func(set *plugins.PinSet) error {
			if err := s.validateProfiles(set); err != nil {
				return err
			}
			return s.registry.Replace(pluginhttp.Connectors(set)...)
		},
		followed: func(ctx context.Context, set *plugins.PinSet) {
			installed, err := s.cfg.planEvaluators(ctx, planStore, set, evaluators.Load())
			if err != nil {
				slog.ErrorContext(ctx, "alert-rule versions of earlier plans stay as this process last read them", "error", err)
			}
			evaluators.Store(installed)
		},
	}
}

// Validate both proposed activations and plans activated by another process.
func (s *startupConfig) validateProfiles(set *plugins.PinSet) error {
	if s.command == "api" && len(set.Retrievals()) == 0 {
		return errors.New("the active pipeline plan requires a retrieval plugin")
	}
	_, err := set.RetrievalProfiles(s.cfg.Retrieval.Profiles)
	return err
}
