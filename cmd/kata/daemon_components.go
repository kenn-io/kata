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
	"go.kenn.io/kata/internal/client"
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
	"go.kenn.io/kata/internal/linearsync"
	"go.kenn.io/kata/internal/mcpevents"
	"go.kenn.io/kata/internal/notionsync"
	"go.kenn.io/kata/internal/planesync"
	"go.kenn.io/kata/internal/rootbridge"
	"go.kenn.io/kata/internal/telemetry"
	"go.kenn.io/kata/internal/tickticksync"
	"go.kenn.io/kata/internal/todoistsync"
	"go.kenn.io/kata/internal/twentysync"
	"go.kenn.io/kata/internal/vector"
	kitdaemon "go.kenn.io/kit/daemon"
	"go.uber.org/fx"
)

func provideDaemonConnectors(launch daemonLaunch, life *daemonLifetime) (*rootbridge.Registry, error) {
	return rootbridge.NewRegistry(life.ctx, launch.startup.Config.Connectors, nil)
}

// daemonFederation is the hub synchronization this daemon runs.
type daemonFederation struct {
	retries      *federation.SyncRetries
	wakes        *federation.WakeQueue
	configHealth func() api.FederationConfigHealth
	// syncOutcome reports each provider's sync result to telemetry.
	syncOutcome func(provider string, id int64, err error)
}

func provideDaemonFederation(
	base daemonBase, publisher daemon.EventPublisher, reporter telemetry.Client, embeddings daemonEmbeddings,
) daemonFederation {
	ctx := base.Life.ctx
	federated := daemonFederation{
		retries:     federation.NewSyncRetries(),
		syncOutcome: daemon.NewSyncOutcomeObserver(reporter),
	}
	federated.wakes = startFederationRunner(
		ctx, base.Workers, base.Idle.drain, base.Store, publisher, base.Log, federated.retries, federated.syncOutcome, embeddings.wake,
	)
	federated.configHealth = startFederationConfigReconciler(
		ctx, base.Workers, base.Idle.drain, base.Launch.startup.Config, base.Store, federated.wakes.WakeAll,
		func(event db.Event, fork activity.Admission) {
			publisher.EventFrom(event.ProjectID, event, fork)
		}, publisher.Reset, base.Log,
	)
	return federated
}

// daemonIssueSync holds, for each external tracker, the fetcher the sync
// handlers call, the progress they report, and the wake for its runner.
type daemonIssueSync struct {
	gitHubFetcher  githubsync.Fetcher
	gitHubProgress *githubsync.ProgressTracker
	gitHubWake     func()

	notionFetcher  notionsync.Fetcher
	notionProgress *issuesync.ProgressTracker
	notionWake     func()

	planeFetcher  planesync.Fetcher
	planeProgress *issuesync.ProgressTracker
	planeWake     func()

	linearFetcher  linearsync.Fetcher
	linearProgress *issuesync.ProgressTracker
	linearWake     func()

	twentyFetcher  twentysync.Fetcher
	twentyProgress *issuesync.ProgressTracker
	twentyWake     func()

	todoistFetcher  todoistsync.Fetcher
	todoistProgress *issuesync.ProgressTracker
	todoistWake     func()

	tickTickFetcher  tickticksync.Fetcher
	tickTickProgress *issuesync.ProgressTracker
	tickTickWake     func()
}

func provideDaemonIssueSync(base daemonBase, publisher daemon.EventPublisher, federated daemonFederation) daemonIssueSync {
	ctx, workers, drain, store, daemonLog := base.Life.ctx, base.Workers, base.Idle.drain, base.Store, base.Log
	dcfg := base.Launch.startup.Config
	progress := func() *issuesync.ProgressTracker {
		tracker := issuesync.NewProgressTracker()
		tracker.OnResult = federated.syncOutcome
		return tracker
	}
	sync := daemonIssueSync{
		gitHubFetcher:    newConfiguredGitHubSyncFetcher(dcfg.GitHubSync),
		gitHubProgress:   githubsync.NewProgressTracker(),
		notionFetcher:    newConfiguredNotionSyncFetcher(dcfg.NotionSync),
		notionProgress:   progress(),
		planeFetcher:     newConfiguredPlaneSyncFetcher(dcfg.PlaneSync),
		planeProgress:    progress(),
		linearFetcher:    newConfiguredLinearSyncFetcher(dcfg.LinearSync),
		linearProgress:   progress(),
		twentyFetcher:    newConfiguredTwentySyncFetcher(dcfg.TwentySync),
		twentyProgress:   progress(),
		todoistFetcher:   newConfiguredTodoistSyncFetcher(dcfg.TodoistSync),
		todoistProgress:  progress(),
		tickTickFetcher:  newConfiguredTickTickSyncFetcher(dcfg.TickTickSync),
		tickTickProgress: progress(),
	}
	sync.gitHubProgress.OnResult = federated.syncOutcome
	sync.gitHubWake = startGitHubSyncRunner(ctx, workers, drain, store, sync.gitHubFetcher, publisher, daemonLog, sync.gitHubProgress)
	sync.notionWake = startNotionSyncRunner(ctx, workers, drain, store, sync.notionFetcher, publisher, daemonLog, sync.notionProgress)
	sync.planeWake = startPlaneSyncRunner(ctx, workers, drain, store, sync.planeFetcher, publisher, daemonLog, sync.planeProgress)
	sync.linearWake = startLinearSyncRunner(ctx, workers, drain, store, sync.linearFetcher, publisher, daemonLog, sync.linearProgress)
	sync.twentyWake = startTwentySyncRunner(ctx, workers, drain, store, sync.twentyFetcher, publisher, daemonLog, sync.twentyProgress)
	sync.todoistWake = startTodoistSyncRunner(ctx, workers, drain, store, sync.todoistFetcher, publisher, daemonLog, sync.todoistProgress)
	sync.tickTickWake = startTickTickSyncRunner(ctx, workers, drain, store, sync.tickTickFetcher, publisher, daemonLog, sync.tickTickProgress)
	return sync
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
		embeddings: embeddings.config, idle: base.Idle.admission,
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

// daemonMCPEvents is the MCP Events service. service is nil when Events is
// off or could not start; disabledReason says which.
type daemonMCPEvents struct {
	service        *mcpevents.Service
	disabledReason string
}

func provideDaemonMCPEvents(base daemonBase, broadcaster *daemon.EventBroadcaster) daemonMCPEvents {
	startup := base.Launch.startup
	service, reason := startDaemonMCPEvents(
		base.Life.ctx, base.Workers, startup.Config, startup.Namespace.DBHash, base.Store, broadcaster, base.Log,
	)
	return daemonMCPEvents{service: service, disabledReason: reason}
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
	Broadcaster   *daemon.EventBroadcaster
	Publisher     daemon.EventPublisher
	Embeddings    daemonEmbeddings
	Settings      *daemonSettings
	Federation    daemonFederation
	IssueSync     daemonIssueSync
	Connectors    *rootbridge.Registry
	ExternalRoots daemonExternalRoots
	LocalSetup    *localEmbeddingsSetup
	MCPEvents     daemonMCPEvents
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
	sync, publisher := in.IssueSync, in.Publisher
	srv := daemon.NewServer(daemon.ServerConfig{
		CronExecution:             dcfg.Cron,
		LocalEmbeddings:           in.LocalSetup,
		DaemonSettings:            in.Settings,
		MCPHandler:                in.MCP.handler,
		FederationSigning:         in.Signing,
		FederationSigningRequired: dcfg.Federation.Signing.Required,
		DB:                        store,
		RootSigning:               in.RootSigning,
		LiveDefaultTimezone:       in.Settings.Timezone,
		StartedAt:                 time.Now().UTC(),
		Endpoint:                  &endpoint,
		Hooks:                     in.Hooks,
		Broadcaster:               in.Broadcaster,
		MCPEvents:                 in.MCPEvents.service,
		MCPEventsDisabledReason:   in.MCPEvents.disabledReason,
		FederationWake:            in.Federation.wakes.WakeAll,
		FederationWakeProject:     in.Federation.wakes.WakeProject,
		FederationSyncOnce: func(ctx context.Context, binding db.FederationBinding, credential config.FederationCredential) error {
			return federation.SyncFederationOnceWithPulledEvents(ctx, store, binding, credential, client.Opts{}, publisher.Events)
		},
		FederationPullOnce: func(ctx context.Context, binding db.FederationBinding, credential config.FederationCredential) error {
			return federation.SyncFederationPullOnlyOnceWithPulledEvents(ctx, store, binding, credential, client.Opts{}, publisher.Events)
		},
		EmbeddingWake:          in.Embeddings.wake,
		FederationCatalog:      append([]config.CatalogDaemonConfig(nil), dcfg.Daemons...),
		WebDaemons:             append([]config.CatalogDaemonConfig(nil), dcfg.Daemons...),
		WebSyncHubs:            dcfg.WebSyncHubs(),
		ActiveWebDaemon:        dcfg.ActiveDaemon,
		GitHubSyncFetcher:      sync.gitHubFetcher,
		GitHubSyncConfig:       dcfg.GitHubSync,
		GitHubSyncWake:         sync.gitHubWake,
		GitHubSyncProgress:     sync.gitHubProgress,
		NotionSyncFetcher:      sync.notionFetcher,
		NotionSyncConfig:       dcfg.NotionSync,
		NotionSyncWake:         sync.notionWake,
		NotionSyncProgress:     sync.notionProgress,
		TickTickSyncFetcher:    sync.tickTickFetcher,
		TickTickSyncConfig:     dcfg.TickTickSync,
		TickTickSyncWake:       sync.tickTickWake,
		TickTickSyncProgress:   sync.tickTickProgress,
		PlaneSyncFetcher:       sync.planeFetcher,
		PlaneSyncConfig:        dcfg.PlaneSync,
		PlaneSyncWake:          sync.planeWake,
		PlaneSyncProgress:      sync.planeProgress,
		LinearSyncFetcher:      sync.linearFetcher,
		LinearSyncConfig:       dcfg.LinearSync,
		LinearSyncWake:         sync.linearWake,
		LinearSyncProgress:     sync.linearProgress,
		TwentySyncFetcher:      sync.twentyFetcher,
		TwentySyncConfig:       dcfg.TwentySync,
		TwentySyncWake:         sync.twentyWake,
		TwentySyncProgress:     sync.twentyProgress,
		TodoistSyncFetcher:     sync.todoistFetcher,
		TodoistSyncConfig:      dcfg.TodoistSync,
		TodoistSyncWake:        sync.todoistWake,
		TodoistSyncProgress:    sync.todoistProgress,
		ExternalRootRegistry:   in.Connectors,
		ExternalRootService:    in.ExternalRoots.service,
		ExternalRootReconciler: in.ExternalRoots.reconciler,
		ExternalRootWake:       in.ExternalRoots.wake,
		FederationPushPending:  federation.DirectSpokePushPending(store, publisher.Events),
		FederationHubClient:    federation.CredentialHTTPClient,
		CloseThrottle: daemon.CloseThrottlePolicy{
			SiblingBurstEnabled: dcfg.Close.Throttle.ThrottleEnabled(),
			SiblingBurstWindow:  closeThrottleWindow,
		},
		Auth:                   dcfg.Auth,
		WebSessions:            in.Web.sessions,
		Telemetry:              in.Telemetry,
		WebHandler:             in.Web.handler,
		InsecureReadonly:       launch.insecureReadonly,
		Embedder:               in.Embeddings.embedder,
		Docbank:                docbank.New(dcfg.Docbank),
		DocbankFolder:          dcfg.Docbank.Folder,
		VectorIndex:            in.Embeddings.index,
		ReconcilerHealth:       in.Embeddings.health,
		FederationConfigHealth: in.Federation.configHealth,
		FederationSyncRetry:    in.Federation.retries.FederationSyncRetry,
		IdleAdmission:          in.Base.Idle.admission,
		IdleShutdownHealth:     in.Base.Idle.health,
	})
	closeOnStop(in.Lifecycle, srv.Close)
	return srv, nil
}
