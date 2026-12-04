package kata

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	clientpkg "go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/db/storeopen"
	"go.kenn.io/kata/internal/docbank"
	"go.kenn.io/kata/internal/embedding"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/githubsync"
	"go.kenn.io/kata/internal/hooks"
	"go.kenn.io/kata/internal/issuesync"
	"go.kenn.io/kata/internal/lifecycle"
	"go.kenn.io/kata/internal/linearsync"
	"go.kenn.io/kata/internal/mcpevents"
	"go.kenn.io/kata/internal/notionsync"
	"go.kenn.io/kata/internal/planesync"
	"go.kenn.io/kata/internal/tickticksync"
	"go.kenn.io/kata/internal/todoistsync"
	"go.kenn.io/kata/internal/twentysync"
	"go.kenn.io/kata/internal/vector"
	"go.kenn.io/kit/embedlocal"
	"go.uber.org/fx"
)

// newService builds the Service as an fx application. Every component that
// owns a resource registers its release as a stop hook where it acquires it,
// so Close and a failed construction release them in reverse dependency
// order: the store closes after everything that uses it.
//
// fx constructors take no context, so the ones that do I/O close over ctx.
func newService(ctx context.Context, cfg Config, deps serviceDeps) (*Service, error) {
	var service *Service
	app, err := lifecycle.New(ctx, nil,
		fx.Supply(cfg),
		fx.Provide(
			newServiceSettings,
			newServiceFederationCredentials,
			func(settings serviceSettings) (*embedding.Client, error) {
				return newServiceEmbedder(ctx, settings)
			},
			func(lc fx.Lifecycle, settings serviceSettings) (db.Storage, error) {
				return openServiceStore(ctx, lc, settings)
			},
			func(settings serviceSettings, store db.Storage) (serviceVectorIndex, error) {
				return openServiceVectorIndex(ctx, settings, store)
			},
			daemon.NewEventBroadcaster,
			hooks.NewNoop,
			daemon.NewEventPublisher,
			federation.NewWakeQueue,
			federation.NewSyncRetries,
			newServiceReconciler,
			newServiceHostAccess,
			newServiceServerConfig,
			func(settings serviceSettings, server daemon.ServerConfig, broadcaster *daemon.EventBroadcaster) *mcpevents.Service {
				return newMCPEventsService(ctx, settings.cfg.MCPEvents, server, broadcaster, deps.mcpEventsWebhook, settings.logger)
			},
			newServiceServer,
			newServiceComponent,
		),
		deps.issueSyncs(),
		// Opening storage can install a schema, so a misconfigured embedding
		// provider must fail before storage is touched.
		fx.Invoke(func(*embedding.Client) {}),
		fx.Populate(&service),
	)
	if err != nil {
		return nil, err
	}
	if service == nil {
		// fx.Populate fills service whenever the graph builds.
		return nil, errors.New("kata: service graph built no service")
	}
	// Start only arms the stop hooks; no component does work on start, so the
	// caller's cancellation cannot fail a service that is already built.
	if err := app.Start(context.WithoutCancel(ctx)); err != nil {
		return nil, err
	}
	service.app = app
	return service, nil
}

// serviceSettings is Config after validation and normalization.
type serviceSettings struct {
	cfg          Config
	docbank      config.DocbankConfig
	gitHubSync   config.GitHubSyncConfig
	notionSync   config.NotionSyncConfig
	planeSync    config.PlaneSyncConfig
	linearSync   config.LinearSyncConfig
	twentySync   config.TwentySyncConfig
	todoistSync  config.TodoistSyncConfig
	tickTickSync config.TickTickSyncConfig
	startedAt    time.Time
	logger       *slog.Logger
}

func newServiceSettings(cfg Config) (serviceSettings, error) {
	if err := cfg.CronExecution.Validate(); err != nil {
		return serviceSettings{}, fmt.Errorf("kata: %w", err)
	}
	if strings.TrimSpace(cfg.DSN) == "" {
		return serviceSettings{}, errors.New("kata: storage DSN is required")
	}
	if cfg.Profile != EmbeddingProfileStandalone && cfg.Profile != EmbeddingProfileRestricted {
		return serviceSettings{}, fmt.Errorf("kata: unknown embedding profile %q", cfg.Profile)
	}
	cfg.DefaultTimezone = strings.TrimSpace(cfg.DefaultTimezone)
	if cfg.DefaultTimezone != "" {
		if _, err := time.LoadLocation(cfg.DefaultTimezone); err != nil {
			return serviceSettings{}, fmt.Errorf("kata: default timezone %q is not a valid IANA timezone: %w", cfg.DefaultTimezone, err)
		}
	}
	if err := config.ValidateEmbeddings(cfg.Embeddings); err != nil {
		return serviceSettings{}, fmt.Errorf("kata: embeddings: %w", err)
	}
	if cfg.Embeddings.Enabled() {
		backend, err := storeopen.BackendForDSN(cfg.DSN)
		if err != nil {
			return serviceSettings{}, fmt.Errorf("kata: open storage: %w", err)
		}
		if backend != storeopen.BackendPostgres {
			return serviceSettings{}, errors.New("kata: embeddings require Postgres")
		}
		// Serving lease, federation runner lease, and semantic-search
		// reconciler lease each hold one primary connection, leaving at least
		// one connection for ordinary queries.
		const minEmbeddingsServingMaxOpenConns = 4
		if cfg.Postgres.MaxOpenConns > 0 && cfg.Postgres.MaxOpenConns < minEmbeddingsServingMaxOpenConns {
			return serviceSettings{}, fmt.Errorf(
				"kata: invalid postgres max_open_conns %d: embeddings require at least %d connections",
				cfg.Postgres.MaxOpenConns, minEmbeddingsServingMaxOpenConns,
			)
		}
	}
	usesAccess := cfg.Access != nil
	usesToken := strings.TrimSpace(cfg.Auth.Token) != ""
	usesTrustedCaller := cfg.Auth.TrustCallerAuthentication
	if !usesAccess && !usesToken && !usesTrustedCaller {
		return serviceSettings{}, errors.New("kata: auth token is required unless caller authentication is explicitly trusted")
	}
	if boolCount(usesAccess, usesToken, usesTrustedCaller) != 1 {
		return serviceSettings{}, errors.New("kata: auth token, trusted caller authentication, and host access are mutually exclusive")
	}
	settings := serviceSettings{cfg: cfg, startedAt: cfg.StartedAt, logger: cfg.Logger}
	var err error
	if settings.docbank, err = config.NormalizeDocbankConfig(cfg.Docbank); err != nil {
		return serviceSettings{}, fmt.Errorf("kata: Docbank config: %w", err)
	}
	if maxTTL := cfg.MCPEvents.MaxTTL; maxTTL != 0 && maxTTL < config.MinMCPEventsMaxTTL {
		return serviceSettings{}, fmt.Errorf("kata: MCPEvents.MaxTTL must be zero or at least %s: %s", config.MinMCPEventsMaxTTL, maxTTL)
	}
	if settings.gitHubSync, err = resolveGitHubSyncConfig(cfg.GitHubSync); err != nil {
		return serviceSettings{}, fmt.Errorf("kata: GitHub sync config: %w", err)
	}
	if settings.notionSync, err = config.NormalizeNotionSyncConfig(config.NotionSyncConfig{TokenEnv: cfg.NotionSync.TokenEnv}); err != nil {
		return serviceSettings{}, fmt.Errorf("kata: Notion sync config: %w", err)
	}
	if settings.planeSync, err = config.NormalizePlaneSyncConfig(config.PlaneSyncConfig{APIOrigin: cfg.PlaneSync.APIOrigin, WebOrigin: cfg.PlaneSync.WebOrigin, TokenEnv: cfg.PlaneSync.TokenEnv}); err != nil {
		return serviceSettings{}, fmt.Errorf("kata: Plane sync config: %w", err)
	}
	if settings.linearSync, err = config.NormalizeLinearSyncConfig(config.LinearSyncConfig{TokenEnv: cfg.LinearSync.TokenEnv, AuthType: cfg.LinearSync.AuthType}); err != nil {
		return serviceSettings{}, fmt.Errorf("kata: Linear sync config: %w", err)
	}
	if settings.twentySync, err = config.NormalizeTwentySyncConfig(config.TwentySyncConfig{APIOrigin: cfg.TwentySync.APIOrigin, WebOrigin: cfg.TwentySync.WebOrigin, TokenEnv: cfg.TwentySync.TokenEnv}); err != nil {
		return serviceSettings{}, fmt.Errorf("kata: Twenty sync config: %w", err)
	}
	if settings.todoistSync, err = config.NormalizeTodoistSyncConfig(config.TodoistSyncConfig{APIOrigin: cfg.TodoistSync.APIOrigin, TokenEnv: cfg.TodoistSync.TokenEnv}); err != nil {
		return serviceSettings{}, fmt.Errorf("kata: Todoist sync config: %w", err)
	}
	if settings.tickTickSync, err = config.NormalizeTickTickSyncConfig(config.TickTickSyncConfig{TokenEnv: cfg.TickTickSync.TokenEnv}); err != nil {
		return serviceSettings{}, fmt.Errorf("kata: TickTick sync config: %w", err)
	}
	if settings.startedAt.IsZero() {
		settings.startedAt = time.Now().UTC()
	}
	if settings.logger == nil {
		settings.logger = slog.Default()
	}
	return settings, nil
}

func newServiceFederationCredentials(settings serviceSettings) config.FederationCredentialStore {
	credentials := settings.cfg.FederationCredentials
	if credentials == nil {
		credentials = newMemoryFederationCredentialStore()
	}
	return serviceCredentialStoreAdapter{store: credentials}
}

// newServiceEmbedder returns the embedding client, or nil when embeddings are
// disabled.
func newServiceEmbedder(ctx context.Context, settings serviceSettings) (*embedding.Client, error) {
	embeddings := settings.cfg.Embeddings
	if !embeddings.Enabled() {
		return nil, nil //nolint:nilnil // a nil client means embeddings are disabled
	}
	ec := embedding.ClientConfig(embeddings)
	if embeddings.UsesLocal() {
		ec.Endpoint = func(ctx context.Context) (string, error) {
			return embedding.ResolveLocal(ctx, embedlocal.Endpoint, embedlocal.Install, nil)
		}
	}
	embedder, err := embedding.New(ec)
	if err != nil {
		return nil, fmt.Errorf("kata: embedding client: %w", err)
	}
	if err := embedding.ValidateBatching(ctx, embeddings, embedder); err != nil {
		return nil, fmt.Errorf("kata: embedding batching: %w", err)
	}
	return embedder, nil
}

func openServiceStore(ctx context.Context, lc fx.Lifecycle, settings serviceSettings) (db.Storage, error) {
	openCfg := storeopen.DefaultConfig()
	pgCfg := settings.cfg.Postgres
	openCfg.Postgres = pgstore.ConfigFromValues(
		pgCfg.Schema,
		string(pgCfg.SchemaMode),
		pgCfg.SchemaOwner,
		pgCfg.AllowInsecureTransport,
	)
	openCfg.Postgres.MaxOpenConns = pgCfg.MaxOpenConns
	openCfg.Postgres.MaxIdleConns = pgCfg.MaxIdleConns
	openCfg.Postgres.FederationLockMaxOpenConns = pgCfg.FederationLockMaxOpenConns
	openCfg.Postgres.IdempotencyMaxOpenConns = pgCfg.IdempotencyMaxOpenConns
	store, err := storeopen.OpenWithConfig(ctx, settings.cfg.DSN, openCfg, db.Serving())
	if err != nil {
		return nil, fmt.Errorf("kata: open storage: %w", err)
	}
	lc.Append(fx.StopHook(store.Close))
	return store, nil
}

// serviceVectorIndex is the semantic-search index, or the reason it is
// unavailable. Both are zero when embeddings are disabled.
type serviceVectorIndex struct {
	index       *vector.Index
	unavailable string
}

func openServiceVectorIndex(ctx context.Context, settings serviceSettings, store db.Storage) (serviceVectorIndex, error) {
	if !settings.cfg.Embeddings.Enabled() {
		return serviceVectorIndex{}, nil
	}
	pg := store.(*pgstore.Store)
	index, err := vector.OpenPostgres(ctx, pg.DB)
	if errors.Is(err, vector.ErrPgvectorMissing) {
		return serviceVectorIndex{unavailable: err.Error()}, nil
	}
	if err != nil {
		return serviceVectorIndex{}, fmt.Errorf("kata: embedding index: %w", err)
	}
	return serviceVectorIndex{index: index}, nil
}

type serviceReconcilerParams struct {
	fx.In

	Settings    serviceSettings
	Store       db.Storage
	Index       serviceVectorIndex
	Embedder    *embedding.Client
	Publisher   daemon.EventPublisher
	Credentials config.FederationCredentialStore
}

// newServiceReconciler returns the semantic-search reconciler, or nil when
// embeddings are disabled or the index is unavailable.
func newServiceReconciler(p serviceReconcilerParams) *daemon.Reconciler {
	if p.Index.index == nil || p.Embedder == nil {
		return nil
	}
	return daemon.NewConfiguredEmbeddingReconciler(p.Store, p.Index.index, p.Embedder, p.Settings.cfg.Embeddings, p.Publisher, nil, p.Credentials, federation.EmbeddingProducerConnected, federation.EmbeddingProducerAuthorized, p.Settings.cfg.EmbeddingProjectAllowed)
}

// issueSync is one external issue integration's normalized configuration,
// fetcher, progress tracker, and wake channel.
type issueSync[C, F, P any] struct {
	config   C
	fetcher  F
	progress P
	wake     chan struct{}
}

type (
	gitHubIssueSync   = issueSync[config.GitHubSyncConfig, githubsync.Fetcher, *githubsync.ProgressTracker]
	notionIssueSync   = issueSync[config.NotionSyncConfig, notionsync.Fetcher, *issuesync.ProgressTracker]
	planeIssueSync    = issueSync[config.PlaneSyncConfig, planesync.Fetcher, *issuesync.ProgressTracker]
	linearIssueSync   = issueSync[config.LinearSyncConfig, linearsync.Fetcher, *issuesync.ProgressTracker]
	twentyIssueSync   = issueSync[config.TwentySyncConfig, twentysync.Fetcher, *issuesync.ProgressTracker]
	todoistIssueSync  = issueSync[config.TodoistSyncConfig, todoistsync.Fetcher, *issuesync.ProgressTracker]
	tickTickIssueSync = issueSync[config.TickTickSyncConfig, tickticksync.Fetcher, *issuesync.ProgressTracker]
)

// newIssueSync uses fetcher when set, otherwise factory, otherwise the
// production client from standard.
func newIssueSync[C, F, P any](cfg C, fetcher F, factory, standard func(C) F, progress P) issueSync[C, F, P] {
	if any(fetcher) == nil {
		if factory == nil {
			factory = standard
		}
		fetcher = factory(cfg)
	}
	return issueSync[C, F, P]{config: cfg, fetcher: fetcher, progress: progress, wake: make(chan struct{}, 1)}
}

func (s issueSync[C, F, P]) signal() { signalWake(s.wake) }

func (d serviceDeps) issueSyncs() fx.Option {
	return fx.Provide(
		func(settings serviceSettings) gitHubIssueSync {
			return newIssueSync(settings.gitHubSync, d.gitHubSyncFetcher, d.gitHubSyncFetcherFactory,
				func(cfg config.GitHubSyncConfig) githubsync.Fetcher {
					return githubsync.NewHTTPFetcher(githubsync.HTTPFetcherConfig{
						CredentialResolver: githubsync.NewCredentialResolver(cfg, nil),
					})
				}, githubsync.NewProgressTracker())
		},
		func(settings serviceSettings) notionIssueSync {
			return newIssueSync(settings.notionSync, d.notionSyncFetcher, d.notionSyncFetcherFactory,
				func(cfg config.NotionSyncConfig) notionsync.Fetcher {
					return notionsync.NewClient(notionsync.ClientConfig{TokenEnv: cfg.TokenEnv})
				}, issuesync.NewProgressTracker())
		},
		func(settings serviceSettings) planeIssueSync {
			return newIssueSync(settings.planeSync, d.planeSyncFetcher, d.planeSyncFetcherFactory,
				func(cfg config.PlaneSyncConfig) planesync.Fetcher {
					return planesync.NewClient(planesync.ClientConfig{Daemon: cfg})
				}, issuesync.NewProgressTracker())
		},
		func(settings serviceSettings) linearIssueSync {
			return newIssueSync(settings.linearSync, d.linearSyncFetcher, d.linearSyncFetcherFactory,
				func(cfg config.LinearSyncConfig) linearsync.Fetcher {
					return linearsync.NewClient(linearsync.ClientConfig{Daemon: cfg})
				}, issuesync.NewProgressTracker())
		},
		func(settings serviceSettings) twentyIssueSync {
			return newIssueSync(settings.twentySync, d.twentySyncFetcher, d.twentySyncFetcherFactory,
				func(cfg config.TwentySyncConfig) twentysync.Fetcher {
					return twentysync.NewClient(twentysync.ClientConfig{Daemon: cfg})
				}, issuesync.NewProgressTracker())
		},
		func(settings serviceSettings) todoistIssueSync {
			return newIssueSync(settings.todoistSync, d.todoistSyncFetcher, d.todoistSyncFetcherFactory,
				func(cfg config.TodoistSyncConfig) todoistsync.Fetcher {
					return todoistsync.NewClient(todoistsync.ClientConfig{Daemon: cfg})
				}, issuesync.NewProgressTracker())
		},
		func(settings serviceSettings) tickTickIssueSync {
			return newIssueSync(settings.tickTickSync, d.tickTickSyncFetcher, d.tickTickSyncFetcherFactory,
				func(cfg config.TickTickSyncConfig) tickticksync.Fetcher {
					return tickticksync.NewClient(tickticksync.ClientConfig{TokenEnv: cfg.TokenEnv})
				}, issuesync.NewProgressTracker())
		},
	)
}

// issueSyncs carries the seven integrations into a constructor.
type issueSyncs struct {
	fx.In

	GitHub   gitHubIssueSync
	Notion   notionIssueSync
	Plane    planeIssueSync
	Linear   linearIssueSync
	Twenty   twentyIssueSync
	Todoist  todoistIssueSync
	TickTick tickTickIssueSync
}

// serviceHostAccess adapts the host's access controllers to the daemon's.
// Each field is nil when the host did not supply its controller.
type serviceHostAccess struct {
	controller          daemon.HostAccessController
	federation          daemon.HostFederationAccessController
	federationReference func(context.Context, db.Transaction, daemon.HostFederationAccessRequest, daemon.HostFederationAccessRequest) error
}

func newServiceHostAccess(settings serviceSettings) serviceHostAccess {
	var access serviceHostAccess
	if settings.cfg.Access != nil {
		access.controller = hostAccessControllerAdapter{controller: settings.cfg.Access}
	}
	if settings.cfg.FederationAccess != nil {
		access.federation = hostFederationAccessControllerAdapter{
			controller: settings.cfg.FederationAccess,
		}
	}
	if controller, ok := settings.cfg.FederationAccess.(FederationReferenceAccessController); ok {
		access.federationReference = func(ctx context.Context, tx db.Transaction, route, peer daemon.HostFederationAccessRequest) error {
			err := controller.AuthorizeFederationReference(ctx, tx, publicFederationRequest(route), publicFederationRequest(peer))
			if errors.Is(err, ErrAccessDenied) {
				return errors.Join(daemon.ErrHostAccessDenied, err)
			}
			return err
		}
	}
	return access
}

type serviceServerConfigParams struct {
	fx.In

	Settings          serviceSettings
	Store             db.Storage
	Embedder          *embedding.Client
	Index             serviceVectorIndex
	Broadcaster       *daemon.EventBroadcaster
	Publisher         daemon.EventPublisher
	Hooks             hooks.Sink
	Credentials       config.FederationCredentialStore
	FederationWake    *federation.WakeQueue
	FederationRetries *federation.SyncRetries
	Reconciler        *daemon.Reconciler
	Access            serviceHostAccess
	Syncs             issueSyncs
}

func newServiceServerConfig(p serviceServerConfigParams) daemon.ServerConfig {
	settings, cfg, store := p.Settings, p.Settings.cfg, p.Store
	publisher, credentials, syncs := p.Publisher, p.Credentials, p.Syncs
	serverConfig := daemon.ServerConfig{
		DB:       store,
		Embedder: p.Embedder, VectorIndex: p.Index.index, EmbeddingUnavailableReason: p.Index.unavailable,
		Docbank:               docbank.New(settings.docbank),
		DocbankFolder:         settings.docbank.Folder,
		WebHandler:            cfg.WebHandler,
		DefaultTimezone:       cfg.DefaultTimezone,
		CronExecution:         cfg.CronExecution,
		StartedAt:             settings.startedAt,
		Broadcaster:           p.Broadcaster,
		FederationWake:        p.FederationWake.WakeAll,
		FederationWakeProject: p.FederationWake.WakeProject,
		FederationSyncOnce: func(ctx context.Context, binding db.FederationBinding, credential config.FederationCredential) error {
			return federation.SyncFederationOnceWithPulledEvents(ctx, store, binding, credential, clientpkg.Opts{}, publisher.Events, credentials)
		},
		FederationPullOnce: func(ctx context.Context, binding db.FederationBinding, credential config.FederationCredential) error {
			return federation.SyncFederationPullOnlyOnceWithPulledEvents(ctx, store, binding, credential, clientpkg.Opts{}, publisher.Events, credentials)
		},
		FederationCredentials:        credentials,
		FederationPushPending:        federation.DirectSpokePushPending(store, publisher.Events, credentials),
		FederationHubClient:          federation.CredentialHTTPClient,
		FederationSyncRetry:          p.FederationRetries.FederationSyncRetry,
		DisableFederationRebind:      true,
		EmbeddingProjectAllowed:      cfg.EmbeddingProjectAllowed,
		GitHubSyncFetcher:            syncs.GitHub.fetcher,
		GitHubSyncProgress:           syncs.GitHub.progress,
		GitHubSyncConfig:             syncs.GitHub.config,
		GitHubSyncWake:               syncs.GitHub.signal,
		NotionSyncFetcher:            syncs.Notion.fetcher,
		NotionSyncProgress:           syncs.Notion.progress,
		NotionSyncConfig:             syncs.Notion.config,
		NotionSyncWake:               syncs.Notion.signal,
		TickTickSyncFetcher:          syncs.TickTick.fetcher,
		TickTickSyncProgress:         syncs.TickTick.progress,
		TickTickSyncConfig:           syncs.TickTick.config,
		TickTickSyncWake:             syncs.TickTick.signal,
		PlaneSyncFetcher:             syncs.Plane.fetcher,
		TwentySyncFetcher:            syncs.Twenty.fetcher,
		PlaneSyncProgress:            syncs.Plane.progress,
		TwentySyncProgress:           syncs.Twenty.progress,
		PlaneSyncConfig:              syncs.Plane.config,
		TwentySyncConfig:             syncs.Twenty.config,
		PlaneSyncWake:                syncs.Plane.signal,
		LinearSyncFetcher:            syncs.Linear.fetcher,
		LinearSyncProgress:           syncs.Linear.progress,
		LinearSyncConfig:             syncs.Linear.config,
		LinearSyncWake:               syncs.Linear.signal,
		TwentySyncWake:               syncs.Twenty.signal,
		TodoistSyncConfig:            syncs.Todoist.config,
		TodoistSyncFetcher:           syncs.Todoist.fetcher,
		TodoistSyncWake:              syncs.Todoist.signal,
		TodoistSyncProgress:          syncs.Todoist.progress,
		Hooks:                        p.Hooks,
		Auth:                         config.AuthConfig{Token: cfg.Auth.Token},
		HostAccess:                   p.Access.controller,
		TrustCallerAuthentication:    cfg.Auth.TrustCallerAuthentication,
		HostFederationAccess:         p.Access.federation,
		AuthorizeFederationReference: p.Access.federationReference,
		EmbeddingProfile:             daemon.EmbeddingProfile(cfg.Profile),
		Logger:                       settings.logger,
	}
	if p.Reconciler != nil {
		serverConfig.ReconcilerHealth = p.Reconciler.Health
		serverConfig.EmbeddingWake = p.Reconciler.RetryNow
	}
	return serverConfig
}

func newServiceServer(
	lc fx.Lifecycle,
	settings serviceSettings,
	serverConfig daemon.ServerConfig,
	events *mcpevents.Service,
) *daemon.Server {
	serverConfig.MCPEvents = events
	if settings.cfg.MCPEvents.Enabled && events == nil {
		serverConfig.MCPEventsDisabledReason = mcpevents.ReasonStartFailed
	}
	server := daemon.NewServer(serverConfig)
	lc.Append(fx.StopHook(server.Close))
	return server
}

type serviceParams struct {
	fx.In

	Settings          serviceSettings
	Store             db.Storage
	Reconciler        *daemon.Reconciler
	Server            *daemon.Server
	Broadcaster       *daemon.EventBroadcaster
	Publisher         daemon.EventPublisher
	FederationWake    *federation.WakeQueue
	FederationRetries *federation.SyncRetries
	Credentials       config.FederationCredentialStore
	MCPEvents         *mcpevents.Service
	Syncs             issueSyncs
}

// newServiceComponent assembles the Service. Its stop hooks run before the
// server and store close, newest first: cancel the lifetime context that ends
// in-flight handlers, stop an active Run and wait for it, then wait for the
// handlers to return.
func newServiceComponent(lc fx.Lifecycle, p serviceParams) *Service {
	// The service outlives New's ctx; its last stop hook cancels this root.
	lifetimeCtx, lifetimeCancel := context.WithCancel(context.Background())
	s := &Service{
		store:                  p.Store,
		embeddingReconciler:    p.Reconciler,
		server:                 p.Server,
		broadcaster:            p.Broadcaster,
		publish:                p.Publisher,
		federationWake:         p.FederationWake,
		federationRetries:      p.FederationRetries,
		gitHubSync:             p.Syncs.GitHub,
		notionSync:             p.Syncs.Notion,
		planeSync:              p.Syncs.Plane,
		linearSync:             p.Syncs.Linear,
		twentySync:             p.Syncs.Twenty,
		todoistSync:            p.Syncs.Todoist,
		tickTickSync:           p.Syncs.TickTick,
		federationCredentials:  p.Credentials,
		logger:                 p.Settings.logger,
		defaultTimezone:        p.Settings.cfg.DefaultTimezone,
		hostAccessEnabled:      p.Settings.cfg.Access != nil,
		workerTransactionFence: p.Settings.cfg.WorkerTransactionFence,
		mcpEvents:              p.MCPEvents,
		lifetimeCtx:            lifetimeCtx,
	}
	s.closeOnce = sync.OnceValue(s.stop)
	lc.Append(fx.StopHook(s.handlers.Wait))
	lc.Append(fx.StopHook(s.stopActiveRun))
	lc.Append(fx.StopHook(lifetimeCancel))
	return s
}
