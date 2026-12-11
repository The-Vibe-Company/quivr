package app

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/adapters/pluginhttp"
	"github.com/The-Vibe-Company/quivr/internal/adapters/postgres"
	"github.com/The-Vibe-Company/quivr/internal/lifecycle"
	"github.com/The-Vibe-Company/quivr/internal/observability"
)

// startMaintenance installs the database loops shared by the API and worker.
// Initialize the journal bridge before either process can serve requests.
func (r *engineResources) startMaintenance(loops *lifecycle.Group, queues postgres.QueueSnapshots, stats postgres.CorpusStatsConfig) (*IndexMaintenance, error) {
	pool := r.pool
	indexes := &IndexMaintenance{Pool: pool}
	loops.Go(indexes.Run)
	publication := postgres.JournalStore{Pool: pool}
	if err := publication.Initialize(loops.Context()); err != nil {
		return nil, fmt.Errorf("journal bridge: %w", err)
	}
	loops.Go(publication.Run)
	// Only enabled processes schedule bootstrap. An idle task checks for new
	// corpora every 30 seconds after its initial scan.
	if bootstrap := stats.BootstrapTask(postgres.CorpusStatsStore{Pool: pool}); bootstrap != nil {
		loops.Go(bootstrap)
	}
	loops.Go(func(ctx context.Context) { maintainQueues(ctx, queues) })
	loops.Go(func(ctx context.Context) { refreshQueues(ctx, queues) })
	return indexes, nil
}

func maintainQueues(ctx context.Context, queues postgres.QueueSnapshots) {
	facets := postgres.PurgeStore{Pool: queues.Pool}
	for {
		if err := facets.PruneFacetValues(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("facet dictionary cleanup unavailable")
		}
		maintenance, cancel := context.WithTimeout(ctx, 10*time.Second)
		more, err := queues.Maintain(maintenance)
		cancel()
		if err != nil && ctx.Err() == nil {
			slog.Warn("queue observation maintenance unavailable")
		}
		delay := time.Second
		if more && err == nil {
			delay = 0
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func refreshQueues(ctx context.Context, queues postgres.QueueSnapshots) {
	delay := queues.RefreshInterval
	failed := false
	for {
		refresh, cancel := context.WithTimeout(ctx, 30*time.Second)
		err := queues.Refresh(refresh)
		cancel()
		if err != nil && ctx.Err() == nil {
			if !failed {
				slog.Warn("queue backlog refresh unavailable")
			}
			failed = true
			delay = min(delay*2, max(queues.RefreshInterval, 15*time.Second))
		} else {
			failed = false
			delay = queues.RefreshInterval
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func prunePushAnswers(ctx context.Context, connectorStore postgres.ConnectorStore) {
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			pruneCtx, cancel := context.WithTimeout(lifecycle.WorkContext(ctx), 5*time.Second)
			if err := connectorStore.PrunePushAnswers(pruneCtx); err != nil && ctx.Err() == nil {
				slog.Warn("connector push replay cleanup failed")
			}
			cancel()
		}
	}
}

// Recording outlives admission and the background loops. drainProcess calls
// the returned function after those producers finish, on the same deadline.
func startRecorder(ctx context.Context, recorder *observability.Recorder) func(context.Context) {
	pluginhttp.Observe(func(c pluginhttp.Call) {
		recorder.PluginCall(observability.PluginCall{Organization: c.Organization, Plugin: c.PluginID, Version: c.Version, Operation: c.Operation, Duration: c.Duration, ErrorCode: c.ErrorCode})
	})
	recorderCtx, stopRecorder := context.WithCancel(lifecycle.WorkContext(ctx))
	recorderDone := make(chan struct{})
	go func() { defer close(recorderDone); recorder.Run(recorderCtx) }()
	return func(deadline context.Context) {
		stopRecorder()
		select {
		case <-recorderDone:
		case <-deadline.Done():
		}
	}
}
