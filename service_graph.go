package kata

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"go.kenn.io/kata/internal/components"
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
			newServiceReconciler,
			newServiceHostAccess,
			newServiceHost,
			newServiceServerConfig,
			func(settings serviceSettings, server daemon.ServerConfig, broadcaster *daemon.EventBroadcaster) *mcpevents.Service {
				return newMCPEventsService(ctx, settings.cfg.MCPEvents, server, broadcaster, deps.mcpEventsWebhook, settings.logger)
			},
			newServiceServer,
			newServiceComponent,
		),
		components.Federation,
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
		return nil, errors.Join(errors.New("kata: service graph built no service"), app.Stop(context.WithoutCancel(ctx)))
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

// newIssueSync uses fetcher when set, otherwise factory, otherwise the
// production client from standard.
func newIssueSync[C, F, P any](cfg C, fetcher F, factory, standard func(C) F, progress P) components.Integration[C, F, P] {
	if any(fetcher) == nil {
		if factory == nil {
			factory = standard
		}
		fetcher = factory(cfg)
	}
	return components.NewIntegration(cfg, fetcher, progress)
}

func (d serviceDeps) issueSyncs() fx.Option {
	return fx.Provide(
		func(settings serviceSettings) components.GitHubSync {
			return newIssueSync(settings.gitHubSync, d.gitHubSyncFetcher, d.gitHubSyncFetcherFactory,
				func(cfg config.GitHubSyncConfig) githubsync.Fetcher {
					return githubsync.NewHTTPFetcher(githubsync.HTTPFetcherConfig{
						CredentialResolver: githubsync.NewCredentialResolver(cfg, nil),
					})
				}, githubsync.NewProgressTracker())
		},
		func(settings serviceSettings) components.NotionSync {
			return newIssueSync(settings.notionSync, d.notionSyncFetcher, d.notionSyncFetcherFactory,
				func(cfg config.NotionSyncConfig) notionsync.Fetcher {
					return notionsync.NewClient(notionsync.ClientConfig{TokenEnv: cfg.TokenEnv})
				}, issuesync.NewProgressTracker())
		},
		func(settings serviceSettings) components.PlaneSync {
			return newIssueSync(settings.planeSync, d.planeSyncFetcher, d.planeSyncFetcherFactory,
				func(cfg config.PlaneSyncConfig) planesync.Fetcher {
					return planesync.NewClient(planesync.ClientConfig{Daemon: cfg})
				}, issuesync.NewProgressTracker())
		},
		func(settings serviceSettings) components.LinearSync {
			return newIssueSync(settings.linearSync, d.linearSyncFetcher, d.linearSyncFetcherFactory,
				func(cfg config.LinearSyncConfig) linearsync.Fetcher {
					return linearsync.NewClient(linearsync.ClientConfig{Daemon: cfg})
				}, issuesync.NewProgressTracker())
		},
		func(settings serviceSettings) components.TwentySync {
			return newIssueSync(settings.twentySync, d.twentySyncFetcher, d.twentySyncFetcherFactory,
				func(cfg config.TwentySyncConfig) twentysync.Fetcher {
					return twentysync.NewClient(twentysync.ClientConfig{Daemon: cfg})
				}, issuesync.NewProgressTracker())
		},
		func(settings serviceSettings) components.TodoistSync {
			return newIssueSync(settings.todoistSync, d.todoistSyncFetcher, d.todoistSyncFetcherFactory,
				func(cfg config.TodoistSyncConfig) todoistsync.Fetcher {
					return todoistsync.NewClient(todoistsync.ClientConfig{Daemon: cfg})
				}, issuesync.NewProgressTracker())
		},
		func(settings serviceSettings) components.TickTickSync {
			return newIssueSync(settings.tickTickSync, d.tickTickSyncFetcher, d.tickTickSyncFetcherFactory,
				func(cfg config.TickTickSyncConfig) tickticksync.Fetcher {
					return tickticksync.NewClient(tickticksync.ClientConfig{TokenEnv: cfg.TokenEnv})
				}, issuesync.NewProgressTracker())
		},
	)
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

// newServiceHost is what the shared components need to know about an embedded
// Service: it logs a worker's failed pass and never stops when idle.
func newServiceHost(settings serviceSettings) components.Host {
	logger, timezone := settings.logger, settings.cfg.DefaultTimezone
	return components.Host{
		Logger:   logger,
		Timezone: func() string { return timezone },
		WorkerError: func(worker string, err error) {
			logger.Error("kata "+worker+" worker", "err", err)
		},
	}
}

type serviceServerConfigParams struct {
	fx.In

	Shared   components.ServerParams
	Settings serviceSettings
	Embedder *embedding.Client
	Index    serviceVectorIndex
	Hooks    hooks.Sink
	Access   serviceHostAccess
}

func newServiceServerConfig(p serviceServerConfigParams) daemon.ServerConfig {
	settings, cfg := p.Settings, p.Settings.cfg
	serverConfig := components.ServerConfig(p.Shared)
	serverConfig.Embedder = p.Embedder
	serverConfig.VectorIndex = p.Index.index
	serverConfig.EmbeddingUnavailableReason = p.Index.unavailable
	serverConfig.Docbank = docbank.New(settings.docbank)
	serverConfig.DocbankFolder = settings.docbank.Folder
	serverConfig.WebHandler = cfg.WebHandler
	serverConfig.DefaultTimezone = cfg.DefaultTimezone
	serverConfig.CronExecution = cfg.CronExecution
	serverConfig.StartedAt = settings.startedAt
	serverConfig.DisableFederationRebind = true
	serverConfig.EmbeddingProjectAllowed = cfg.EmbeddingProjectAllowed
	serverConfig.Hooks = p.Hooks
	serverConfig.Auth = config.AuthConfig{Token: cfg.Auth.Token}
	serverConfig.HostAccess = p.Access.controller
	serverConfig.TrustCallerAuthentication = cfg.Auth.TrustCallerAuthentication
	serverConfig.HostFederationAccess = p.Access.federation
	serverConfig.AuthorizeFederationReference = p.Access.federationReference
	serverConfig.EmbeddingProfile = daemon.EmbeddingProfile(cfg.Profile)
	serverConfig.Logger = settings.logger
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

// serviceWorkerComponents is what each Run builds its workers from. The
// Service keeps them between runs and provides them to every run's graph.
type serviceWorkerComponents struct {
	fx.Out

	Store             db.Storage
	Broadcaster       *daemon.EventBroadcaster
	Publisher         daemon.EventPublisher
	Credentials       config.FederationCredentialStore
	FederationWake    *federation.WakeQueue
	FederationRetries *federation.SyncRetries
	Reconciler        *daemon.Reconciler
	MCPEvents         *mcpevents.Service
	Host              components.Host
	GitHub            components.GitHubSync
	Notion            components.NotionSync
	Plane             components.PlaneSync
	Linear            components.LinearSync
	Twenty            components.TwentySync
	Todoist           components.TodoistSync
	TickTick          components.TickTickSync
}

type serviceParams struct {
	fx.In

	Settings  serviceSettings
	Shared    components.ServerParams
	Server    *daemon.Server
	MCPEvents *mcpevents.Service
	Host      components.Host
}

// newServiceComponent assembles the Service. Its stop hooks run before the
// server and store close, newest first: cancel the lifetime context that ends
// in-flight handlers, stop an active Run and wait for it, then wait for the
// handlers to return.
func newServiceComponent(lc fx.Lifecycle, p serviceParams) *Service {
	// The service outlives New's ctx; its last stop hook cancels this root.
	lifetimeCtx, lifetimeCancel := context.WithCancel(context.Background())
	shared := p.Shared
	s := &Service{
		server: p.Server,
		workers: serviceWorkerComponents{
			Store:             shared.Store,
			Broadcaster:       shared.Broadcaster,
			Publisher:         shared.Publisher,
			Credentials:       shared.Credentials,
			FederationWake:    shared.FederationWake,
			FederationRetries: shared.FederationRetries,
			Reconciler:        shared.Reconciler,
			MCPEvents:         p.MCPEvents,
			Host:              p.Host,
			GitHub:            shared.Syncs.GitHub,
			Notion:            shared.Syncs.Notion,
			Plane:             shared.Syncs.Plane,
			Linear:            shared.Syncs.Linear,
			Twenty:            shared.Syncs.Twenty,
			Todoist:           shared.Syncs.Todoist,
			TickTick:          shared.Syncs.TickTick,
		},
		hostAccessEnabled:      p.Settings.cfg.Access != nil,
		workerTransactionFence: p.Settings.cfg.WorkerTransactionFence,
		lifetimeCtx:            lifetimeCtx,
	}
	s.closeOnce = sync.OnceValue(s.stop)
	lc.Append(fx.StopHook(s.handlers.Wait))
	lc.Append(fx.StopHook(s.stopActiveRun))
	lc.Append(fx.StopHook(lifetimeCancel))
	return s
}
