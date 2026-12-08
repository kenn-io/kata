package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"time"

	"go.kenn.io/kata/internal/activity"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/components"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/docbank"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/federationsigning"
	"go.kenn.io/kata/internal/githubsync"
	"go.kenn.io/kata/internal/hooks"
	"go.kenn.io/kata/internal/issuesync"
	"go.kenn.io/kata/internal/mcpevents"
	"go.kenn.io/kata/internal/rootbridge"
	"go.kenn.io/kata/internal/telemetry"
	"go.kenn.io/kata/internal/vector"
	kitdaemon "go.kenn.io/kit/daemon"
	"go.uber.org/fx"
)

func provideDaemonConnectors(launch daemonLaunch, life *daemonLifetime) (*rootbridge.Registry, error) {
	return rootbridge.NewRegistry(life.ctx, launch.startup.Config.Connectors, nil)
}

// daemonSyncOutcome reports each sync attempt to telemetry.
type daemonSyncOutcome func(provider string, id int64, err error)

func provideDaemonSyncOutcome(reporter telemetry.Client) daemonSyncOutcome {
	return daemon.NewSyncOutcomeObserver(reporter)
}

func provideDaemonFederationCredentials() config.FederationCredentialStore {
	return config.DefaultFederationCredentialStore()
}

// provideDaemonHost tells the shared components how this daemon runs them: it
// stops when idle, reads its timezone from live settings, reports sync
// outcomes to telemetry, and takes its intervals from the environment.
func provideDaemonHost(
	base daemonBase, settings *daemonSettings, outcome daemonSyncOutcome, embeddings daemonEmbeddings,
) components.Host {
	return components.Host{
		Logger:             slog.New(slog.NewTextHandler(base.Log.Writer(), nil)),
		WorkerError:        func(worker string, err error) { base.Log.Printf("%s: %v", worker, err) },
		DrainAdmission:     base.Idle.drain,
		Timezone:           settings.Timezone,
		SyncOutcome:        outcome,
		FederationSynced:   embeddings.wake,
		FederationInterval: federationRunnerInterval(),
		GitHubSyncInterval: githubSyncRunnerInterval(),
		SyncRunners:        daemonSyncRunners(),
	}
}

// daemonSyncRunners reads the runner constructors when the daemon is built,
// so a test that replaces one sees its replacement used.
func daemonSyncRunners() components.SyncRunners {
	return components.SyncRunners{
		GitHub:   newGitHubSyncDaemonRunner,
		Notion:   newNotionSyncDaemonRunner,
		Plane:    newPlaneSyncDaemonRunner,
		Linear:   newLinearSyncDaemonRunner,
		Twenty:   newTwentySyncDaemonRunner,
		Todoist:  newTodoistSyncDaemonRunner,
		TickTick: newTickTickSyncDaemonRunner,
	}
}

// runDaemonWorkers launches the shared workers under the daemon's worker
// group. A worker that fails is logged and the daemon keeps running.
func runDaemonWorkers(base daemonBase, group components.Workers) {
	ctx := base.Life.ctx
	for _, worker := range group.All {
		base.Workers.Go(worker.Name, func() {
			if err := worker.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
				base.Log.Printf("%s: %v", worker.Name, err)
			}
		})
	}
}

// daemonFederationConfig reports how the daemon's configured hubs and project
// mappings match what the store holds.
type daemonFederationConfig struct {
	health func() api.FederationConfigHealth
	// projectStatus reports a configured project that is not reconciled yet.
	projectStatus func(string) (api.FederationConfigReconciliationStatus, bool)
}

func provideDaemonFederationConfig(
	base daemonBase, publisher daemon.EventPublisher, wakes *federation.WakeQueue,
) daemonFederationConfig {
	health, projectStatus := startFederationConfigReconciler(
		base.Life.ctx, base.Workers, base.Idle.drain, base.Launch.startup.Config, base.Store, wakes.WakeAll,
		func(event db.Event, fork activity.Admission) {
			publisher.EventFrom(event.ProjectID, event, fork)
		}, publisher.Reset, base.Log,
	)
	return daemonFederationConfig{health: health, projectStatus: projectStatus}
}

// daemonIntegrations are the external trackers this daemon synchronizes with,
// each with the fetcher its configuration selects.
type daemonIntegrations struct {
	fx.Out

	GitHub   components.GitHubSync
	Notion   components.NotionSync
	Plane    components.PlaneSync
	Linear   components.LinearSync
	Twenty   components.TwentySync
	Todoist  components.TodoistSync
	TickTick components.TickTickSync
}

func provideDaemonIntegrations(launch daemonLaunch, outcome daemonSyncOutcome) daemonIntegrations {
	dcfg := launch.startup.Config
	progress := func() *issuesync.ProgressTracker {
		tracker := issuesync.NewProgressTracker()
		tracker.OnResult = outcome
		return tracker
	}
	gitHubProgress := githubsync.NewProgressTracker()
	gitHubProgress.OnResult = outcome
	return daemonIntegrations{
		GitHub:   components.NewIntegration(dcfg.GitHubSync, newConfiguredGitHubSyncFetcher(dcfg.GitHubSync), gitHubProgress),
		Notion:   components.NewIntegration(dcfg.NotionSync, newConfiguredNotionSyncFetcher(dcfg.NotionSync), progress()),
		Plane:    components.NewIntegration(dcfg.PlaneSync, newConfiguredPlaneSyncFetcher(dcfg.PlaneSync), progress()),
		Linear:   components.NewIntegration(dcfg.LinearSync, newConfiguredLinearSyncFetcher(dcfg.LinearSync), progress()),
		Twenty:   components.NewIntegration(dcfg.TwentySync, newConfiguredTwentySyncFetcher(dcfg.TwentySync), progress()),
		Todoist:  components.NewIntegration(dcfg.TodoistSync, newConfiguredTodoistSyncFetcher(dcfg.TodoistSync), progress()),
		TickTick: components.NewIntegration(dcfg.TickTickSync, newConfiguredTickTickSyncFetcher(dcfg.TickTickSync), progress()),
	}
}

// daemonExternalRoots is the bridge to connector-owned issue roots.
type daemonExternalRoots struct {
	service    *rootbridge.Service
	reconciler *rootbridge.Reconciler
	wake       func(int64)
}

func provideDaemonExternalRoots(
	base daemonBase, registry *rootbridge.Registry, broadcaster *daemon.EventBroadcaster,
	disp *hooks.Dispatcher, settings *daemonSettings,
) daemonExternalRoots {
	ctx, store, daemonLog := base.Life.ctx, base.Store, base.Log
	reconciler := rootbridge.NewReconciler(store, registry, rootbridge.ReconcilerConfig{
		RetryAt:         rootbridge.ExternalRootRetryAt(nil),
		DefaultTimezone: settings.Timezone,
	})
	eventSinkFrom := func(event db.Event, fork activity.Admission) {
		broadcaster.Broadcast(daemon.StreamMsg{Kind: "event", Event: &event, ProjectID: event.ProjectID})
		hooks.EnqueueFrom(disp, event, fork)
	}
	eventSink := func(event db.Event) { eventSinkFrom(event, nil) }
	service := rootbridge.NewServiceWithEventSinkAndDefaultTimezone(
		store,
		registry,
		func(ctx context.Context, bindingID int64, claimToken string) ([]db.Event, error) {
			result, err := reconciler.Run(ctx, bindingID, rootbridge.RunOptions{
				ClaimToken: claimToken,
				EventSink:  eventSink,
			})
			return result.Events, err
		},
		eventSink,
		settings.Timezone,
	)
	runner := &rootbridge.Runner{
		Store: store, Reconciler: reconciler,
		EventSinkFrom:  eventSinkFrom,
		DrainAdmission: base.Idle.drain,
		ErrorSink: func(err error) {
			daemonLog.Printf("external roots: %s", db.SafeExternalRootError(err.Error()))
		},
	}
	base.Workers.Go("external-roots", func() {
		if err := runExternalRootRunner(ctx, runner); err != nil && !errors.Is(err, context.Canceled) {
			daemonLog.Printf("external roots: %s", db.SafeExternalRootError(err.Error()))
		}
	})
	startExternalRootEventWake(ctx, base.Workers, store, broadcaster, runner.Wake)
	return daemonExternalRoots{service: service, reconciler: reconciler, wake: runner.Wake}
}

func provideDaemonLocalEmbeddingsSetup(base daemonBase, embeddings daemonEmbeddings, record kitdaemon.RuntimeRecord) *localEmbeddingsSetup {
	ctx := base.Life.ctx
	setup := &localEmbeddingsSetup{
		embeddings: embeddings.config, embedder: embeddings.embedder, idle: base.Idle.admission,
		start: func(work func(context.Context)) bool {
			return base.Workers.Go("local-embeddings-setup", func() { work(ctx) })
		},
	}
	if restart := base.Launch.restart; restart != nil {
		setup.restart = func() error {
			var output bytes.Buffer
			// The helper acquires the start lock before replacing this daemon.
			return kitdaemon.StartDetached(context.WithoutCancel(ctx), kitdaemon.StartDetachedOptions{
				Executable: restart.executable,
				Args:       []string{"daemon", "restart", "--generation", restartGeneration(record)},
				Env:        os.Environ(), Stdout: &output, Stderr: &output,
				AfterStart: func(cmd *exec.Cmd) { restart.helperPID.Store(int64(cmd.Process.Pid)) },
				Exited: func(err error) {
					restart.helperPID.Store(0)
					if err == nil {
						return
					}
					setup.restartExited(fmt.Errorf("restart failed: %w: %s", err, strings.TrimSpace(output.String())))
				},
			})
		}
	}
	if pg, ok := base.Store.(*pgstore.Store); ok {
		setup.vectorReady = func(ctx context.Context) error {
			idx, err := vector.OpenPostgres(ctx, pg.DB)
			if err != nil {
				return fmt.Errorf("install pgvector in this daemon's database, then try again: %w", err)
			}
			return idx.Close()
		}
	}
	return setup
}

// daemonMCPEvents says why the MCP Events service is nil: disabledReason is
// empty when Events is off and set when it could not start.
type daemonMCPEvents struct {
	disabledReason string
}

func provideDaemonMCPEvents(base daemonBase, broadcaster *daemon.EventBroadcaster) (daemonMCPEvents, *mcpevents.Service) {
	startup := base.Launch.startup
	service, reason := newDaemonMCPEvents(
		base.Life.ctx, startup.Config, startup.Namespace.DBHash, base.Store, broadcaster, base.Log,
	)
	return daemonMCPEvents{disabledReason: reason}, service
}

type daemonServerParams struct {
	fx.In
	Lifecycle     fx.Lifecycle
	Base          daemonBase
	RootSigning   *daemon.RootSigning
	Hooks         *hooks.Dispatcher
	Telemetry     telemetry.Client
	Web           daemonWeb
	MCP           daemonMCP
	Signing       *federationsigning.Verifier
	Shared        components.ServerParams
	Embeddings    daemonEmbeddings
	Settings      *daemonSettings
	Federation    daemonFederationConfig
	Connectors    *rootbridge.Registry
	ExternalRoots daemonExternalRoots
	LocalSetup    *localEmbeddingsSetup
	MCPEvents     daemonMCPEvents
	MCPEventsSvc  *mcpevents.Service
}

func provideDaemonServer(in daemonServerParams) (*daemon.Server, error) {
	launch, store := in.Base.Launch, in.Base.Store
	dcfg := launch.startup.Config
	closeThrottleWindow, err := dcfg.Close.Throttle.ThrottleWindow()
	if err != nil {
		return nil, err
	}
	cronWarnings, err := daemon.CronExecutionWarnings(in.Base.Life.ctx, store, dcfg.Cron)
	if err != nil {
		slog.Warn("check cron execution overrides", "error", err)
	}
	for _, warning := range cronWarnings {
		slog.Warn(warning)
	}
	endpoint := launch.startup.Endpoint
	cfg := components.ServerConfig(in.Shared)
	cfg.CronExecution = dcfg.Cron
	cfg.LocalEmbeddings = in.LocalSetup
	cfg.DaemonSettings = in.Settings
	cfg.AgentsView = launch.startup.AgentsView
	cfg.MCPHandler = in.MCP.handler
	cfg.FederationSigning = in.Signing
	cfg.FederationSigningRequired = dcfg.Federation.Signing.Required
	cfg.RootSigning = in.RootSigning
	cfg.LiveDefaultTimezone = in.Settings.Timezone
	cfg.StartedAt = time.Now().UTC()
	cfg.Endpoint = &endpoint
	cfg.Hooks = in.Hooks
	cfg.MCPEvents = in.MCPEventsSvc
	cfg.MCPEventsDisabledReason = in.MCPEvents.disabledReason
	cfg.FederationCatalog = append([]config.CatalogDaemonConfig(nil), dcfg.Daemons...)
	cfg.WebDaemons = append([]config.CatalogDaemonConfig(nil), dcfg.Daemons...)
	cfg.WebSyncHubs = dcfg.WebSyncHubs()
	cfg.ActiveWebDaemon = dcfg.ActiveDaemon
	cfg.ExternalRootRegistry = in.Connectors
	cfg.ExternalRootService = in.ExternalRoots.service
	cfg.ExternalRootReconciler = in.ExternalRoots.reconciler
	cfg.ExternalRootWake = in.ExternalRoots.wake
	cfg.CloseThrottle = daemon.CloseThrottlePolicy{
		SiblingBurstEnabled: dcfg.Close.Throttle.ThrottleEnabled(),
		SiblingBurstWindow:  closeThrottleWindow,
	}
	cfg.Auth = dcfg.Auth
	cfg.WebSessions = in.Web.sessions
	cfg.Telemetry = in.Telemetry
	cfg.WebHandler = in.Web.handler
	cfg.InsecureReadonly = launch.insecureReadonly
	cfg.Embedder = in.Embeddings.embedder
	cfg.Docbank = docbank.New(dcfg.Docbank)
	cfg.DocbankFolder = dcfg.Docbank.Folder
	cfg.VectorIndex = in.Embeddings.index
	cfg.FederationConfigHealth = in.Federation.health
	cfg.FederationConfigProjectStatus = in.Federation.projectStatus
	cfg.IdleAdmission = in.Base.Idle.admission
	cfg.IdleShutdownHealth = in.Base.Idle.health
	srv := daemon.NewServer(cfg)
	closeOnStop(in.Lifecycle, srv.Close)
	return srv, nil
}
