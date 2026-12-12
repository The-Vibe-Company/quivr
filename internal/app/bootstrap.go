package app

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"

	"github.com/The-Vibe-Company/quivr/internal/adapters/postgres"
	"github.com/The-Vibe-Company/quivr/internal/buildinfo"
	"github.com/The-Vibe-Company/quivr/internal/lifecycle"
	"github.com/The-Vibe-Company/quivr/internal/telemetry"
)

// runEngine owns telemetry and lifecycle events even when startup fails
// before opening the external clients.
func (cfg *Config) runEngine(command string, contract bool) error {
	if len(cfg.M365) > 0 && string(cfg.M365) != "null" {
		return badConfig(configInvalid, "m365", "m365 moved to the connector.m365_mail plugin's configuration; pin plugins/m365-mail with login_endpoint and graph_endpoint (https://docs.quivr.thevibecompany.co/guides/connect-a-source#microsoft-365-mail)")
	}
	grace, err := cfg.configureProcess(command)
	if err != nil {
		return err
	}
	s := &startupConfig{cfg: cfg, command: command, grace: grace}
	cfg.defaultTelemetryAttributes(command)
	s.adminSeparated, s.shareProbeAdmin, err = cfg.validateAdminListener()
	if err != nil {
		return err
	}
	telemetryRuntime, err := telemetry.Init(context.Background(), cfg.Telemetry)
	if err != nil {
		return invalidConfig("telemetry", "invalid telemetry settings", err)
	}

	events := newProcessEvents(slog.Default(), cfg.processSummary(grace))
	graceExpired := false
	defer func() {
		deadline, cancel := shutdownDeadline(events.shutdownStart(), grace)
		defer cancel()
		defer events.stop(deadline, graceExpired)
		if telemetryRuntime.Shutdown(deadline) != nil {
			slog.Warn("telemetry shutdown failed", "event", "quivr.telemetry.shutdown_failed")
		}
	}()
	slog.Debug("debug logging enabled", "event", "quivr.debug")
	if err := s.resolve(); err != nil {
		return err
	}
	blobs, err := cfg.newObjectStore()
	if err != nil {
		return err
	}
	signals, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()
	loops := lifecycle.New()
	ctx := loops.Context()
	stopDrain := context.AfterFunc(signals, func() { events.drain(loops) })
	defer stopDrain()

	var servers []*http.Server
	flush := func(context.Context) {}
	resources := &engineResources{blobs: blobs}
	defer func() {
		events.drain(loops)
		deadline, cancel := shutdownDeadline(events.shutdownStart(), grace)
		defer cancel()
		drainProcess(deadline, loops, servers, flush)
		resources.close(deadline)
		graceExpired = deadline.Err() != nil
	}()
	if err := resources.open(ctx, s); err != nil {
		return err
	}
	if command == "migrate" {
		return resources.migrate(ctx, cfg, contract, events)
	}
	resources.warm(loops)
	if err := resources.checkDatabase(ctx, s.schemaStartup); err != nil {
		if ctx.Err() != nil {
			return nil // stopped while waiting
		}
		return err
	}

	queues := postgres.QueueSnapshots{Pool: resources.pool, RefreshInterval: s.queueRefreshInterval}
	indexes, err := resources.startMaintenance(loops, queues, cfg.CorpusStats)
	if err != nil {
		return err
	}
	plan, err := s.loadPipeline(ctx, resources.pool)
	if err != nil {
		return err
	}
	engine := newEngine(s, resources, loops, plan, queues)
	loops.Go(func(ctx context.Context) { prunePushAnswers(ctx, postgres.ConnectorStore{Pool: resources.pool}) })
	flush = startRecorder(ctx, engine.recorder)
	probes := engine.probes(indexes)
	if command == "api" {
		servers, err = engine.startAPI(probes)
	} else {
		servers, err = engine.startWorker(probes)
	}
	if err != nil {
		return err
	}
	return probes.serve(servers, events)
}

func (cfg *Config) defaultTelemetryAttributes(command string) {
	if cfg.Telemetry.ResourceAttributes == nil {
		cfg.Telemetry.ResourceAttributes = map[string]string{}
	}
	for key, value := range map[string]string{
		"service.name":                "quivr." + command,
		"service.version":             buildinfo.Version,
		"service.instance.id":         cfg.Instance,
		"deployment.environment.name": cfg.Environment,
	} {
		if _, ok := cfg.Telemetry.ResourceAttributes[key]; !ok && value != "" {
			cfg.Telemetry.ResourceAttributes[key] = value
		}
	}
}
