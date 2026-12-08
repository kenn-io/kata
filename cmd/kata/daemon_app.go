package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"go.kenn.io/kata/internal/activity"
	"go.kenn.io/kata/internal/components"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/daemonruntime"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/storeopen"
	"go.kenn.io/kata/internal/embedding"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/federationsigning"
	"go.kenn.io/kata/internal/hooks"
	"go.kenn.io/kata/internal/telemetry"
	"go.kenn.io/kata/internal/vector"
	"go.kenn.io/kata/internal/version"
	kataweb "go.kenn.io/kata/internal/web"
	kitdaemon "go.kenn.io/kit/daemon"
	"go.kenn.io/kit/lifecycle"
	"go.uber.org/fx"
)

// The daemon is an fx application. Every component below is a constructor
// that takes what it uses, and each one that owns a resource registers the
// release next to the acquisition. fx then stops them in reverse dependency
// order, so a component is always released before what it was built from: the
// store closes after everything that reads it, the owner lock after the store.
//
// Startup has two phases. Building the components opens the listener, the
// store, and everything else that can fail, but starts no goroutine that uses
// them. Only when all of that has succeeded do the start hooks run: serve and
// publish readiness, then start the background workers.
//
// Shutdown runs under one deadline, daemonShutdownDrainTimeout. A handler or
// worker still running when it passes keeps every dependency it might be
// using open: fx stops running stop hooks once the deadline is gone.

// daemonFlags is what the command line asked for.
type daemonFlags struct {
	listen           string
	insecureReadonly bool
	noAutoToken      bool
	restart          *daemonRestart
	diagnostics      io.Writer
}

// daemonLaunch is what the startup preflight decided from the command line
// and the configuration. Every other component is built from it.
type daemonLaunch struct {
	startup          daemonStartupPreflight
	insecureReadonly bool
	restart          *daemonRestart
	diagnostics      io.Writer
}

// daemonLifetime is the context the daemon's workers and requests run under.
// The daemon cancels it when shutdown begins, before anything is joined.
type daemonLifetime struct {
	ctx    context.Context
	cancel context.CancelFunc
}

// daemonBase is what most daemon components are built from.
type daemonBase struct {
	fx.In
	Launch  daemonLaunch
	Life    *daemonLifetime
	Workers *lifecycle.Workers
	Store   db.Storage
	Idle    daemonIdle
	Log     *log.Logger
}

func runDaemonProcess(
	ctx context.Context, listen string, insecureReadonly, noAutoToken bool, restart *daemonRestart, diagnostics io.Writer,
) error {
	lifetime, cancel := context.WithCancel(ctx)
	defer cancel()
	app, err := lifecycle.New(ctx, slog.Default(),
		fx.StopTimeout(daemonShutdownDrainTimeout),
		fx.Supply(
			daemonFlags{
				listen: listen, insecureReadonly: insecureReadonly, noAutoToken: noAutoToken,
				restart: restart, diagnostics: diagnostics,
			},
			&daemonLifetime{ctx: lifetime, cancel: cancel},
		),
		daemonComponents,
	)
	if err != nil {
		return err
	}
	return app.Run(ctx)
}

var daemonComponents = fx.Module("daemon",
	fx.Provide(
		provideDaemonLaunch,
		provideDaemonListener,
		provideDaemonStoreOwner,
		provideDaemonStore,
		provideDaemonRootSigning,
		provideDaemonEndpoints,
		provideDaemonIdle,
		provideDaemonHooks,
		provideDaemonTelemetry,
		provideDaemonWeb,
		provideDaemonMCP,
		provideDaemonRuntimeRecord,
		provideDaemonConnectors,
		provideDaemonSigningVerifier,
		provideDaemonWorkers,
		provideDaemonEvents,
		provideDaemonEmbeddings,
		provideDaemonSettings,
		provideDaemonSyncOutcome,
		provideDaemonFederationCredentials,
		provideDaemonHost,
		provideDaemonFederationConfig,
		provideDaemonIntegrations,
		provideDaemonExternalRoots,
		provideDaemonLocalEmbeddingsSetup,
		provideDaemonMCPEvents,
		provideDaemonServer,
		provideDaemonBindings,
	),
	// The parts the embedded Service runs too.
	components.Federation,
	components.SyncWorkers,
	components.IndexWorkers,
	// Each of these builds what it needs and then registers its workers and
	// hooks. serveDaemon is last: its start hook must follow every component,
	// and its stop hook must run before any of theirs.
	fx.Invoke(
		startDaemonTelemetry,
		watchDaemonSignals,
		runDaemonWorkers,
		serveDaemon,
	),
)

// provideDaemonLaunch runs the startup preflight: it reads and validates the
// configuration, and takes a socket-activated listener when one is
// configured. It stays one step because its checks change one configuration
// in a fixed order, and that order decides which error the user sees.
//
// A daemon that was handed its listener cannot restart in place, because the
// replacement would not inherit the listener.
func provideDaemonLaunch(asked daemonFlags, life *daemonLifetime, lc fx.Lifecycle) (daemonLaunch, error) {
	startup, err := preflightDaemonStartup(life.ctx, asked.listen, asked.insecureReadonly, asked.noAutoToken)
	if err != nil {
		return daemonLaunch{}, err
	}
	launch := daemonLaunch{
		startup: startup, insecureReadonly: asked.insecureReadonly, restart: asked.restart, diagnostics: asked.diagnostics,
	}
	if startup.Listener != nil {
		closeOnStop(lc, startup.Listener.Close)
		launch.restart = nil
	}
	return launch, nil
}

// checkDaemonStartup runs the startup preflight alone and releases what it
// took. It reports the error a daemon started with these flags would fail
// with before it opened its store.
func checkDaemonStartup(ctx context.Context, listen string, insecureReadonly, noAutoToken bool) error {
	return lifecycle.OneShot(ctx,
		func(context.Context, daemonLaunch) error { return nil },
		fx.Supply(
			daemonFlags{listen: listen, insecureReadonly: insecureReadonly, noAutoToken: noAutoToken},
			&daemonLifetime{ctx: ctx, cancel: func() {}},
		),
		fx.Provide(provideDaemonLaunch),
	)
}

// closeOnStop releases a resource when the daemon stops. A close error is
// dropped, as it always was: nothing can act on it by then, and it must not
// turn a clean stop into a failed one that blocks an in-place restart.
func closeOnStop(lc fx.Lifecycle, closeResource func() error) {
	lc.Append(fx.StopHook(func() { _ = closeResource() }))
}

// daemonPrimary is the daemon's own listener and the runtime directory that
// advertises it.
type daemonPrimary struct {
	listener     net.Listener
	runtimeStore kitdaemon.RuntimeStore
}

func provideDaemonListener(launch daemonLaunch, life *daemonLifetime, lc fx.Lifecycle) (daemonPrimary, error) {
	startup := launch.startup
	dcfg, ns := startup.Config, startup.Namespace
	if msg, ok := daemon.TrustPrivateNetworkWarning(startup.Listen, dcfg.Auth); ok {
		_, _ = fmt.Fprintln(launch.diagnostics, msg)
	}
	if msg, ok := daemon.UnauthenticatedPrivateNetworkWritesWarning(startup.Listen, dcfg.Auth); ok {
		_, _ = fmt.Fprintln(launch.diagnostics, msg)
	}
	if dcfg.SocketActivation != "" {
		if err := os.MkdirAll(ns.DataDir, 0o700); err != nil {
			return daemonPrimary{}, err
		}
	} else if err := ns.EnsureDirs(); err != nil {
		return daemonPrimary{}, err
	}

	// A foreground launch must reject an existing daemon before opening
	// storage: a cutover cannot replace a database still owned by its writer.
	runtimeStore := kitdaemon.RuntimeStore{Dir: ns.DataDir}
	records, err := runtimeStore.List()
	if err != nil {
		return daemonPrimary{}, err
	}
	for _, record := range records {
		if daemonruntime.RuntimeRecordBlocksStart(record) {
			return daemonPrimary{}, fmt.Errorf("daemon already running pid=%d; wait for it to exit before starting another daemon; runtime record: %s; remove that file if no kata daemon owns that PID", record.PID, record.SourcePath)
		}
	}
	listener := startup.Listener
	if listener == nil {
		endpoint := startup.Endpoint
		if endpoint.Network == kitdaemon.NetworkTCP && startup.Web.PublicOrigin == "" {
			if preferred := daemon.PreferredRestartAddress(endpoint.Address, startedForRestartPrimary); preferred != "" {
				preferredEndpoint := endpoint
				preferredEndpoint.Address = preferred
				listener, err = listenPrimaryDaemon(life.ctx, preferredEndpoint, kitdaemon.WithRuntimeStore(runtimeStore))
				if err != nil {
					slog.Warn("could not reuse daemon address after restart", "address", preferred, "error", err)
				}
			}
		}
		if listener == nil {
			listener, err = listenPrimaryDaemon(life.ctx, endpoint, kitdaemon.WithRuntimeStore(runtimeStore))
		}
		if err != nil {
			return daemonPrimary{}, err
		}
	}
	closeOnStop(lc, listener.Close)
	return daemonPrimary{listener: listener, runtimeStore: runtimeStore}, nil
}

// daemonStoreOwner is proof that this process holds the store's owner lock.
type daemonStoreOwner struct{}

// provideDaemonStoreOwner takes the owner lock after the listener is bound.
// A daemon in another PID namespace can share this store while its record
// does not block startup and its socket sits under a different runtime dir.
// The kernel file lock is visible across namespaces.
func provideDaemonStoreOwner(launch daemonLaunch, life *daemonLifetime, _ daemonPrimary, lc fx.Lifecycle) (daemonStoreOwner, error) {
	startup := launch.startup
	ownerLocks := daemonruntime.StoreOwnerLockPaths(startup.Namespace.DataDir, startup.DBPath)
	if err := daemonruntime.RefuseForeignStoreOwner(life.ctx, startup.Namespace.DataDir, ownerLocks); err != nil {
		return daemonStoreOwner{}, err
	}
	ownerCtx, ownerCancel := context.WithTimeout(life.ctx, daemonOwnerLockWait)
	release, err := daemonruntime.AcquireStoreOwnerLock(ownerCtx, ownerLocks)
	ownerCancel()
	if err != nil {
		if life.ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			return daemonStoreOwner{}, fmt.Errorf("another kata daemon owns this store, possibly in another PID namespace; stop it before starting another daemon (owner lock %s)", strings.Join(ownerLocks, ", "))
		}
		return daemonStoreOwner{}, fmt.Errorf("acquire store owner lock %s: %w", strings.Join(ownerLocks, ", "), err)
	}
	lc.Append(fx.StopHook(release))
	return daemonStoreOwner{}, nil
}

func provideDaemonStore(launch daemonLaunch, life *daemonLifetime, _ daemonStoreOwner, lc fx.Lifecycle) (db.Storage, error) {
	store, err := storeopen.OpenWithConfig(life.ctx, launch.startup.DBPath, launch.startup.StoreConfig, db.Serving())
	if err != nil {
		return nil, err
	}
	closeOnStop(lc, store.Close)
	return store, nil
}

func provideDaemonRootSigning(launch daemonLaunch, life *daemonLifetime, store db.Storage) (*daemon.RootSigning, error) {
	rootSigning, err := daemon.LoadRootSigning(life.ctx, store, filepath.Join(launch.startup.Namespace.DataDir, "federation-root.key"))
	if err != nil {
		return nil, fmt.Errorf("load root attribution signing key: %w", err)
	}
	health, err := rootSigning.Health(life.ctx, store)
	if err != nil {
		return nil, fmt.Errorf("check root attribution signing key: %w", err)
	}
	if health != nil {
		_, _ = fmt.Fprintln(launch.diagnostics, "kata daemon: "+daemon.RootSigningWarning(*health))
	}
	return rootSigning, nil
}

// daemonEndpoints are the addresses the daemon is reachable at.
type daemonEndpoints struct {
	runtime kitdaemon.Endpoint
	web     daemon.WebEndpoint
}

func provideDaemonEndpoints(launch daemonLaunch, primary daemonPrimary, lc fx.Lifecycle) (daemonEndpoints, error) {
	runtimeEndpoint := runtimeEndpointForListener(launch.startup.Endpoint, primary.listener)
	webEndpoint, err := daemon.ResolveWebEndpoint(daemon.WebEndpointOptions{
		NamespaceID: launch.startup.Namespace.DBHash,
		ReuseAddr:   startedForRestartWeb,
		GOOS:        runtime.GOOS,
		Daemon:      runtimeEndpoint,
		Config:      launch.startup.Web,
	})
	if err != nil {
		return daemonEndpoints{}, err
	}
	if webEndpoint.Listener != nil {
		closeOnStop(lc, webEndpoint.Listener.Close)
	}
	// A daemon restarted in place asks for the addresses it held, so the
	// replacement stays reachable where clients already look.
	if restart := launch.restart; restart != nil && launch.startup.Web.PublicOrigin == "" {
		if webEndpoint.Shared {
			if daemon.PreferredRestartAddress(launch.startup.Endpoint.Address, runtimeEndpoint.Address) != "" {
				restart.primaryAddr = runtimeEndpoint.Address
			}
		} else if !webEndpoint.OriginStable {
			restart.webAddr = webEndpoint.Endpoint.Address
		}
	}
	return daemonEndpoints{runtime: runtimeEndpoint, web: webEndpoint}, nil
}

// daemonIdle is the auto-start idle shutdown controller and the admissions it
// hands out. Every field is nil when the daemon does not shut down on idle.
type daemonIdle struct {
	controller *daemon.IdleController
	hookDrain  hooks.AcquireActivity
	drain      activity.WaitableAdmission
	health     func() daemon.IdleSnapshot
	admission  daemon.IdleForegroundAdmission
}

func provideDaemonIdle(launch daemonLaunch, endpoints daemonEndpoints, shutdown fx.Shutdowner) (daemonIdle, error) {
	controller, ineligible, err := newAutostartIdleController(
		*launch.startup.Config,
		os.Getenv(daemonruntime.AutoStartMarkerEnv) == "1",
		endpoints.runtime,
		endpoints.web,
		func(timeout time.Duration) {
			announceIdleShutdown(launch.diagnostics, timeout)
			_ = shutdown.Shutdown()
		},
	)
	if err != nil {
		return daemonIdle{}, err
	}
	if ineligible {
		_, _ = fmt.Fprintln(launch.diagnostics,
			"kata daemon: auto-start idle shutdown disabled because the daemon is not owner-local")
	}
	if controller == nil {
		return daemonIdle{}, nil
	}
	return daemonIdle{
		controller: controller,
		hookDrain:  controller.DrainAdmission(),
		drain:      controller.WaitableDrainAdmission(),
		health:     controller.Snapshot,
		admission:  controller,
	}, nil
}

func provideDaemonHooks(launch daemonLaunch, store db.Storage, idle daemonIdle, lc fx.Lifecycle) (*hooks.Dispatcher, *log.Logger, error) {
	startup := launch.startup
	disp, daemonLog, err := setupHooks(
		store, startup.Namespace.DBHash, startup.KataHome, startup.HookConfig, idle.hookDrain,
		withoutEnvironmentKey(os.Environ(), daemonruntime.AutoStartMarkerEnv), launch.diagnostics,
	)
	if err != nil {
		return nil, nil, err
	}
	// Handlers and workers enqueue hook jobs after they commit. They are all
	// joined before this hook runs, so sealing the queue here loses nothing.
	lc.Append(fx.StopHook(func(ctx context.Context) error {
		if err := disp.Shutdown(ctx); err != nil {
			return fmt.Errorf("kata daemon: hooks did not stop: %w", err)
		}
		return nil
	}))
	if startup.UsageConfig.Enabled() {
		origin, _ := url.Parse(startup.UsageConfig.URL)
		host := ""
		if origin != nil {
			host = origin.Host
		}
		daemonLog.Printf("AgentsView usage: on (%s)", host)
	} else {
		daemonLog.Printf("AgentsView usage: off")
	}
	if startup.Config.Auth.Source == "generated_file" {
		daemonLog.Printf("auth token persisted at %s", filepath.Join(startup.KataHome, "auth-token"))
	}
	return disp, daemonLog, nil
}

func provideDaemonTelemetry(life *daemonLifetime, store db.Storage, lc fx.Lifecycle) telemetry.Client {
	reporter := newDaemonTelemetryReporter(life.ctx, store)
	closeOnStop(lc, reporter.Close)
	return reporter
}

func startDaemonTelemetry(base daemonBase, reporter telemetry.Client) {
	ctx := base.Life.ctx
	if reporter.Enabled() {
		base.Workers.Go("telemetry-started", func() {
			captureDaemonStartedTelemetry(ctx, base.Store, reporter)
		})
	}
	startDaemonTelemetryHeartbeat(ctx, base.Workers, base.Store, reporter)
	startSetupFinished(ctx, base.Workers, base.Store, reporter)
}

// daemonWeb is the browser UI: its assets, its sessions, and how browsers
// authenticate to this daemon.
type daemonWeb struct {
	handler                  http.Handler
	sessions                 *daemon.WebSessionManager
	runtime                  daemon.WebRuntimeInfo
	allowLocalSession        bool
	allowTrustedProxySession bool
	authentication           string
}

func provideDaemonWeb(launch daemonLaunch, store db.Storage, endpoints daemonEndpoints) (daemonWeb, error) {
	dcfg := launch.startup.Config
	web := daemonWeb{
		allowLocalSession:        endpoints.web.AllowsLocalSession(dcfg.Auth),
		allowTrustedProxySession: endpoints.web.AllowsTrustedProxySession(dcfg.Auth),
	}
	updates := "sse"
	if launch.insecureReadonly {
		updates = "poll"
	}
	web.authentication = webAuthenticationMode(
		launch.insecureReadonly, web.allowLocalSession, web.allowTrustedProxySession, dcfg.Auth.Token,
	)
	capabilities := []string{web.authentication, updates}
	handler, releaseAssets, err := kataweb.NewEmbeddedHandlerWithReleaseStatus()
	if err != nil {
		return daemonWeb{}, fmt.Errorf("build embedded web handler: %w", err)
	}
	web.handler = handler
	if !releaseAssets {
		capabilities = append(capabilities, daemonruntime.WebCapabilityPlaceholderAssets)
	}
	web.runtime, err = daemon.NewWebRuntime(daemon.WebRuntimeOptions{
		Origin:       endpoints.web.Origin,
		OriginStable: endpoints.web.OriginStable,
		Capabilities: capabilities,
	})
	if err != nil {
		return daemonWeb{}, err
	}
	web.sessions, err = daemon.NewWebSessionManager(daemon.WebSessionManagerConfig{
		Origin:       endpoints.web.Origin,
		OriginStable: endpoints.web.OriginStable,
		InstanceID:   launch.startup.Namespace.DBHash,
		Writable:     !launch.insecureReadonly,
		Updates:      updates,
		Auth:         dcfg.Auth,
		DB:           store,
	})
	if err != nil {
		return daemonWeb{}, err
	}
	return web, nil
}

// daemonMCP is the /mcp mount. handler is nil when MCP is not enabled; a
// mount that could not be built answers every request as unavailable.
type daemonMCP struct {
	handler http.Handler
	status  string
}

func provideDaemonMCP(launch daemonLaunch, life *daemonLifetime, store db.Storage, endpoints daemonEndpoints, lc fx.Lifecycle) daemonMCP {
	dcfg := launch.startup.Config
	if !dcfg.MCP.Enabled {
		return daemonMCP{}
	}
	handler, stop, err := newDaemonMCPHandler(life.ctx, store, dcfg.MCP, launch.startup.MCPToken, endpoints.runtime, dcfg.Auth)
	if err != nil {
		return daemonMCP{handler: daemonMCPUnavailableHandler(err), status: "unavailable"}
	}
	lc.Append(fx.StopHook(stop))
	return daemonMCP{handler: handler, status: "serving"}
}

func provideDaemonRuntimeRecord(launch daemonLaunch, endpoints daemonEndpoints, web daemonWeb, mcp daemonMCP) kitdaemon.RuntimeRecord {
	dcfg := launch.startup.Config
	rec := kitdaemon.NewRuntimeRecord("kata", version.Version, endpoints.runtime)
	rec.Address = endpoints.runtime.ConfigAddress()
	rec.Metadata = map[string]string{"db_path": redactRuntimeDSN(launch.startup.DBPath)}
	if os.Getenv(daemonruntime.AutoStartMarkerEnv) == "1" {
		rec.Metadata[daemonruntime.RuntimeAutoStartKey] = "1"
	}
	for key, source := range dcfg.Sources {
		rec.Metadata["config_"+key+"_source"] = source
	}
	maps.Copy(rec.Metadata, web.runtime.Metadata())
	maps.Copy(rec.Metadata, launch.restart.metadata())
	if dcfg.SocketActivation != "" {
		rec.Metadata[daemonruntime.RuntimeSocketActivationKey] = dcfg.SocketActivation
	}
	if mcp.status != "" {
		rec.Metadata["mcp"] = mcp.status
	}
	return rec
}

func provideDaemonSigningVerifier(launch daemonLaunch, lc fx.Lifecycle) (*federationsigning.Verifier, error) {
	signing := launch.startup.Config.Federation.Signing
	if signing.ExternalURL == "" {
		return nil, nil
	}
	verifier, err := federationsigning.NewVerifier(signing.ExternalURL, signing.Keys, signing.ReplayStateFile)
	if err != nil {
		return nil, fmt.Errorf("initialize federation signing: %w", err)
	}
	closeOnStop(lc, verifier.Close)
	return verifier, nil
}

// provideDaemonWorkers holds every background worker until serveDaemon has
// published readiness, so that none competes with startup or runs on a start
// that failed.
func provideDaemonWorkers() *lifecycle.Workers {
	workers := lifecycle.NewWorkers()
	workers.Hold()
	return workers
}

func provideDaemonEvents(life *daemonLifetime, workers *lifecycle.Workers, disp *hooks.Dispatcher) (*daemon.EventBroadcaster, daemon.EventPublisher) {
	workers.Go("hook-pruner", func() { disp.SeedPruner(life.ctx) })
	broadcaster := daemon.NewEventBroadcaster()
	return broadcaster, daemon.NewEventPublisher(broadcaster, disp)
}

// daemonEmbeddings is semantic search as this daemon runs it. config is the
// embeddings configuration in effect, which is the saved one when the shared
// choice could not be used. The other fields are nil when embeddings are off.
type daemonEmbeddings struct {
	config   config.EmbeddingsConfig
	embedder *embedding.Client
	index    *vector.Index
	wake     func()
}

// provideDaemonEmbeddings opens the vector index for the embedding client the
// preflight validated and builds the reconciler that keeps it current. The
// reconciler is nil when embeddings are off.
func provideDaemonEmbeddings(base daemonBase, publisher daemon.EventPublisher, lc fx.Lifecycle) (daemonEmbeddings, *daemon.Reconciler, error) {
	startup := base.Launch.startup
	if startup.ChoiceErr != nil {
		base.Log.Printf("shared embeddings choice: %v", startup.ChoiceErr)
	}
	embeddings := daemonEmbeddings{config: startup.Config.Search.Embeddings}
	if startup.Embedder == nil {
		return embeddings, nil, nil
	}
	index, err := openEmbeddingVectorIndex(base.Life.ctx, base.Store, startup.VectorsPath)
	if err != nil {
		err = fmt.Errorf("embedding index: %w", err)
		if embeddings.config == startup.SavedEmbedding {
			return daemonEmbeddings{}, nil, err
		}
		base.Log.Printf("shared embeddings choice: %v", err)
		embeddings.config = startup.SavedEmbedding
		return embeddings, nil, nil
	}
	closeOnStop(lc, index.Close)
	reconciler := newDaemonEmbeddingReconciler(base.Store, index, startup.Embedder, embeddings.config, publisher, base.Idle.drain)
	embeddings.embedder, embeddings.index, embeddings.wake = startup.Embedder, index, reconciler.RetryNow
	return embeddings, reconciler, nil
}

// newDaemonEmbeddingReconciler builds the reconciler and queues its first
// pass, which backfills issues that have no embedding yet.
func newDaemonEmbeddingReconciler(
	store db.Storage, index *vector.Index, embedder *embedding.Client, ec config.EmbeddingsConfig,
	publisher daemon.EventPublisher, drain activity.WaitableAdmission,
) *daemon.Reconciler {
	reconciler := daemon.NewConfiguredEmbeddingReconciler(
		store, index, embedder, ec, publisher, drain, config.DefaultFederationCredentialStore(),
		federation.EmbeddingProducerConnected, federation.EmbeddingProducerAuthorized, nil,
	)
	reconciler.Wake()
	return reconciler
}

// stopOnPlatformCleanup detaches a platform signal source when the daemon
// stops.
func stopOnPlatformCleanup(lc fx.Lifecycle, cleanup daemonPlatformCleanup) {
	lc.Append(fx.StopHook(func(ctx context.Context) error {
		if cleanup(ctx) {
			return nil
		}
		return fmt.Errorf("kata daemon: platform cleanup did not stop: %w", context.Cause(ctx))
	}))
}

// watchDaemonSignals connects the platform's stop, reload, and restart
// requests to the daemon. installReloadSource and installRestartSource are
// platform-specific: signals on Unix, named events on Windows. See
// daemon_signaling_{unix,windows}.go.
func watchDaemonSignals(
	base daemonBase, shutdown fx.Shutdowner, disp *hooks.Dispatcher, embeddings daemonEmbeddings,
	record kitdaemon.RuntimeRecord, lc fx.Lifecycle,
) {
	startup, ctx := base.Launch.startup, base.Life.ctx
	ns := startup.Namespace
	stop := func() { _ = shutdown.Shutdown() }
	stopOnPlatformCleanup(lc, installStopWatcher(ns.DBHash, stop))

	reloads, reloadCleanup := installReloadSource(ctx, ns.DBHash)
	stopOnPlatformCleanup(lc, reloadCleanup)
	base.Workers.Go("reload", func() {
		runReloadLoop(ctx, reloads, startup.HookConfigPath, disp, base.Log, func() {
			if swapped, err := reloadAgentsView(ctx, startup.AgentsView, startup.Config.Auth.TrustPrivateNetwork); err != nil {
				base.Log.Printf("AgentsView credential reload failed: %v", err)
			} else if !swapped {
				base.Log.Printf("AgentsView target or enabled state changed; restart required")
			}
			if err := reloadEmbeddingCredentials(ctx, embeddings.config, startup.DBPath, embeddings.embedder, embeddings.wake); err != nil {
				base.Log.Printf("embedding credential reload failed: %v", err)
			}
		})
	})

	restart := base.Launch.restart
	if restart == nil {
		return
	}
	restarts, restartCleanup := installRestartSource(ctx, ns.DBHash)
	stopOnPlatformCleanup(lc, restartCleanup)
	base.Workers.Go("restart", func() {
		restart.watch(ctx, restarts, base.Idle.admission, func() error {
			return restart.accept(ctx, ns.DataDir, record)
		}, base.Log, stop)
	})
}

func provideDaemonSettings(base daemonBase, embeddings daemonEmbeddings) (*daemonSettings, error) {
	startup := base.Launch.startup
	storageID := startup.Namespace.DBHash
	backups := &daemonBackups{
		ctx: base.Life.ctx, workers: base.Workers, store: base.Store, storageID: storageID,
		logger: base.Log, idle: base.Idle.admission,
	}
	cfg := *startup.Config
	cfg.Search.Embeddings = embeddings.config
	settings := newDaemonSettings(cfg, storageID, backups.Apply)
	settings.backupError = backups.Error
	if err := backups.Start(startup.Config.Backup); err != nil {
		return nil, err
	}
	return settings, nil
}

// daemonBindings are the listeners the daemon serves and the request policy
// of each. ingressAddress is empty unless restricted federation ingress is on.
type daemonBindings struct {
	list           []daemon.ListenerBinding
	ingressAddress string
}

func provideDaemonBindings(
	launch daemonLaunch, life *daemonLifetime, primary daemonPrimary, endpoints daemonEndpoints, web daemonWeb, lc fx.Lifecycle,
) (daemonBindings, error) {
	dcfg := launch.startup.Config
	bindings := daemonBindings{list: []daemon.ListenerBinding{{
		Listener: primary.listener,
		Policy:   daemon.ListenerPolicy{Kind: daemon.ListenerSocket},
	}}}
	if endpoints.web.Shared {
		bindings.list[0].Policy = daemon.ListenerPolicy{
			Kind:                  daemon.ListenerSharedTCP,
			Origin:                endpoints.web.Origin,
			BackendAuthority:      endpoints.runtime.Address,
			AllowedHosts:          append([]string(nil), dcfg.Web.AllowedHosts...),
			RequireBrowserSession: true,
			AllowLocalSession:     web.allowLocalSession,
			WebAuthentication:     web.authentication,
		}
	} else {
		bindings.list = append(bindings.list, daemon.ListenerBinding{
			Listener: endpoints.web.Listener,
			Policy: daemon.ListenerPolicy{
				Kind:                  daemon.ListenerBrowser,
				Origin:                endpoints.web.Origin,
				RequireBrowserSession: true,
				AllowLocalSession:     web.allowLocalSession,
				WebAuthentication:     web.authentication,
			},
		})
	}
	if !dcfg.Federation.Ingress.Enabled {
		return bindings, nil
	}
	ingress, err := new(net.ListenConfig).Listen(life.ctx, "tcp", dcfg.Federation.Ingress.Listen)
	if err != nil {
		return daemonBindings{}, fmt.Errorf("listen for restricted federation: %w", err)
	}
	closeOnStop(lc, ingress.Close)
	bindings.ingressAddress = ingress.Addr().String()
	bindings.list = append(bindings.list, daemon.ListenerBinding{
		Listener: ingress,
		Policy:   daemon.ListenerPolicy{Kind: daemon.ListenerFederation},
	})
	return bindings, nil
}

// errDaemonStoppingBeforeReady means shutdown began before the daemon
// advertised itself, so it never does.
var errDaemonStoppingBeforeReady = errors.New("kata daemon: shutdown started before readiness")

type daemonServeParams struct {
	fx.In
	Lifecycle fx.Lifecycle
	Shutdown  fx.Shutdowner
	Base      daemonBase
	Primary   daemonPrimary
	Endpoints daemonEndpoints
	Hooks     *hooks.Dispatcher
	Server    *daemon.Server
	Bindings  daemonBindings
	Record    kitdaemon.RuntimeRecord
}

// daemonRun is the order the daemon starts and stops in, apart from what each
// step does.
type daemonRun struct {
	workers *lifecycle.Workers
	// shutdown asks the daemon to stop.
	shutdown func()
	// producers keeps accepting hook jobs from handlers and workers that
	// commit while they wind down.
	producers interface{ BeginProducerDrain() }
	// stopAdmission seals idle admission. Nil when the daemon does not shut
	// down on idle.
	stopAdmission func()
	// cancel ends the daemon lifetime: every worker and request context.
	cancel context.CancelFunc
	// serve starts serving and publishes readiness.
	serve func(context.Context) error
	// stopServing stops accepting requests and joins the handlers.
	stopServing func(context.Context) error
}

// register hands fx its hooks in the order it starts them: serve and publish
// readiness, start the background workers, and (stop only) begin the drain.
// fx stops them in the reverse order, so the drain begins first, and handlers
// and workers are joined before any component they use is stopped.
//
// The worker group recovers a worker that panics and leaves the rest running.
// The daemon stops when that happens, so it never serves without one of its
// workers, and reports the failure once the workers are joined.
func (r daemonRun) register(lc fx.Lifecycle) {
	lc.Append(fx.StopHook(r.workers.Err))
	lc.Append(fx.StartHook(r.serve))
	draining := make(chan struct{})
	r.workers.Go("worker-failures", func() {
		select {
		case <-r.workers.Failure():
			r.shutdown()
		case <-draining:
		}
	})
	r.workers.Attach(lc)
	lc.Append(fx.StopHook(func(ctx context.Context) error {
		close(draining)
		// Producers may commit work after cancellation. Keep their hook handoff
		// path open before sealing top-level idle admission.
		r.producers.BeginProducerDrain()
		if r.stopAdmission != nil {
			r.stopAdmission()
		}
		r.cancel()
		return r.stopServing(ctx)
	}))
}

func serveDaemon(in daemonServeParams) {
	launch, life, workers := in.Base.Launch, in.Base.Life, in.Base.Workers
	var serving *daemon.Serving
	var runtimeFile string
	run := daemonRun{
		workers: workers, producers: in.Hooks, cancel: life.cancel,
		// The daemon's shutdowner never fails.
		shutdown: func() { _ = in.Shutdown.Shutdown() },
	}
	if controller := in.Base.Idle.controller; controller != nil {
		run.stopAdmission = controller.Stop
	}
	run.serve = func(ctx context.Context) error {
		// Readiness is published between preparing and serving: a client that
		// got a response can rely on the runtime record being there.
		started, err := in.Server.Prepare(life.ctx, in.Bindings.list...)
		if err != nil {
			return err
		}
		serving = started
		if ctx.Err() != nil {
			return errDaemonStoppingBeforeReady
		}
		path, err := in.Primary.runtimeStore.Write(in.Record)
		if err != nil {
			return err
		}
		runtimeFile = path
		if in.Bindings.ingressAddress != "" {
			_, _ = fmt.Fprintf(launch.diagnostics, "federation ingress listening at %s\n", in.Bindings.ingressAddress)
		}
		if in.Base.Idle.controller != nil {
			in.Base.Idle.controller.Start()
		}
		startDaemonLivenessWatchdog(life.ctx, workers, in.Endpoints.runtime, path, launch.diagnostics)
		if launch.startup.Listen != "" {
			_, _ = fmt.Fprintf(launch.diagnostics, "kata daemon: listening on %s\n", in.Record.Endpoint().ConfigAddress())
		}
		started.Serve()
		// Losing one listener stops the daemon; it does not limp on with the rest.
		workers.Go("listeners", func() {
			<-started.Stopped()
			_ = in.Shutdown.Shutdown()
		})
		return nil
	}
	run.stopServing = func(ctx context.Context) error {
		if serving == nil {
			return nil
		}
		err := serving.Shutdown(ctx)
		if runtimeFile != "" {
			_ = os.Remove(runtimeFile)
		}
		if errors.Is(err, daemon.ErrHTTPHandlersUnjoined) {
			return fmt.Errorf("kata daemon: HTTP handlers did not stop within the shutdown deadline: %w", err)
		}
		return err
	}
	run.register(in.Lifecycle)
}

// daemonPlatformCleanup detaches a platform signal source. It reports false
// when ctx ended before the source's goroutine exited.
type daemonPlatformCleanup func(context.Context) bool
