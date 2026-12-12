package app

import (
	"context"
	"errors"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/adapters/postgres"
	"github.com/The-Vibe-Company/quivr/internal/lifecycle"
	orchestration "github.com/The-Vibe-Company/quivr/internal/orchestration/temporal"
	"github.com/The-Vibe-Company/quivr/internal/telemetry"
	"github.com/The-Vibe-Company/quivr/internal/transport/httpapi"
)

// processProbes uses the same readiness checks for the HTTP endpoint and
// the one-shot ready event. The worker publishes its runtime after startup.
type processProbes struct {
	loops     *lifecycle.Group
	resources *engineResources
	indexes   *IndexMaintenance
	sidecars  *sidecarReadiness
	warming   <-chan struct{}
	worker    *atomic.Pointer[orchestration.Runtime]
	load      *telemetry.LoadMetrics
	commands  telemetry.Commands
}

func (e *engine) probes(indexes *IndexMaintenance) *processProbes {
	load := telemetry.NewLoadMetrics()
	load.RegisterRoutes("/healthz", "/readyz", "/metrics")
	p := &processProbes{
		loops: e.loops, resources: e.resources, indexes: indexes,
		sidecars: &sidecarReadiness{live: e.settings.live, configured: e.settings.pins},
		warming:  e.plan.warming,
		// All roles register the command series with OpenTelemetry.
		load: load, commands: telemetry.NewCommands(),
	}
	if e.settings.command == "worker" {
		p.worker = new(atomic.Pointer[orchestration.Runtime])
	}
	return p
}

func (p *processProbes) ready(ctx context.Context) error {
	if p.loops.Draining() {
		return errors.New("process draining")
	}
	if p.warming != nil && !warmed(p.warming) {
		return errWarming
	}
	if err := p.sidecars.ready(); err != nil {
		return err
	}
	if err := p.resources.schemaReady(ctx); err != nil {
		return err
	}
	if p.worker == nil {
		return nil
	}
	rt := p.worker.Load()
	if rt == nil {
		return errors.New("worker dependencies unavailable")
	}
	if _, err := rt.Client.CheckHealth(ctx, nil); err != nil {
		return err
	}
	if err := p.resources.blobs.Ready(ctx); err != nil {
		return err
	}
	return p.resources.projection.Ready(ctx)
}

// The first server owns the probes and stays up while the others drain.
func (p *processProbes) server(addr string, metrics http.Handler, queues postgres.QueueSnapshots) *http.Server {
	pool := p.resources.pool
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
	mux.Handle("GET /readyz", readinessProbe(p.loops, p.ready, p.indexes))
	mux.Handle("GET /metrics", processMetrics(queueMetrics(buildMetrics(metrics), queues), p.load,
		postgres.NewPoolMetrics(pool), postgres.NewTableMaintenanceMetrics(pool), p.resources.metrics))
	return &http.Server{Addr: addr, Handler: httpapi.AccessLog(mux, p.load), ReadHeaderTimeout: 5 * time.Second}
}

func (p *processProbes) serve(servers []*http.Server, events *processEvents) error {
	failures := make(chan error, len(servers))
	for _, server := range servers {
		listener, err := net.Listen("tcp", server.Addr)
		if err != nil {
			return errors.New("listen failed")
		}
		go func() { failures <- server.Serve(listener) }()
	}
	sidecarFailures := make(chan error, 1)
	p.loops.Go(func(ctx context.Context) { p.sidecars.run(ctx, sidecarFailures) })
	p.loops.Go(func(ctx context.Context) { p.announceReadiness(ctx, events) })
	select {
	case <-p.loops.Context().Done():
	case err := <-sidecarFailures:
		return err
	case err := <-failures:
		if !errors.Is(err, http.ErrServerClosed) {
			return errors.New("HTTP server stopped")
		}
	}
	return nil
}

func (p *processProbes) announceReadiness(ctx context.Context, events *processEvents) {
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for ctx.Err() == nil {
		check, cancel := context.WithTimeout(ctx, 2*time.Second)
		err := p.ready(check)
		cancel()
		if err == nil {
			events.ready(ctx, "process ready")
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
