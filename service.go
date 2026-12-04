// Package kata exposes Kata as a listener-free application service.
//
// A Service owns its configured storage handle and core background workers.
// Callers mount Handler in their own HTTP server, run background work with Run,
// and release owned resources with Close. The package does not open a network
// listener, install signal handlers, or manage its caller's process lifecycle.
package kata

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/githubsync"
	"go.kenn.io/kata/internal/lifecycle"
	"go.kenn.io/kata/internal/linearsync"
	"go.kenn.io/kata/internal/mcpevents"
	"go.kenn.io/kata/internal/notionsync"
	"go.kenn.io/kata/internal/planesync"
	"go.kenn.io/kata/internal/tickticksync"
	"go.kenn.io/kata/internal/todoistsync"
	"go.kenn.io/kata/internal/twentysync"
	"go.uber.org/fx"
)

// PostgresSchemaMode controls how a PostgreSQL-backed service treats its
// configured schema at startup.
type PostgresSchemaMode string

const (
	// PostgresSchemaBootstrap installs missing Kata migrations before serving.
	PostgresSchemaBootstrap PostgresSchemaMode = "bootstrap"
	// PostgresSchemaValidate requires an already-installed, compatible schema
	// and performs no schema installation.
	PostgresSchemaValidate PostgresSchemaMode = "validate"
)

// EmbeddingProfile selects which HTTP administration surfaces a mounted
// service exposes. The zero value preserves standalone-compatible operations
// supported by the public embedding configuration. Federation endpoint rebind
// remains daemon-only because mounted services do not expose a daemon catalog
// or exact credential-replacement contract.
type EmbeddingProfile string

// Embedding profiles supported by Config.Profile.
const (
	EmbeddingProfileStandalone EmbeddingProfile = ""
	// EmbeddingProfileRestricted is for applications that own project,
	// credential, federation, and external-integration administration. It keeps
	// task and federation transport behavior while failing closed on native
	// administration routes.
	EmbeddingProfileRestricted EmbeddingProfile = "restricted"
)

// PostgresConfig selects an isolated PostgreSQL schema, startup policy, and
// optional connection pool caps. Zero fields use Kata's standalone defaults.
type PostgresConfig struct {
	Schema                 string
	SchemaMode             PostgresSchemaMode
	SchemaOwner            string
	AllowInsecureTransport bool
	// MaxOpenConns caps the primary PostgreSQL pool. Zero uses the default
	// (25). Serving services reserve primary connections for the serving lease
	// and federation runner lease, so non-zero values must be at least 3, or
	// at least 4 when Config.Embeddings is enabled for the semantic-search
	// reconciler lease.
	MaxOpenConns int
	// MaxIdleConns caps idle connections in the primary pool. Zero uses
	// min(5, effective MaxOpenConns). Values greater than the effective
	// MaxOpenConns are rejected.
	MaxIdleConns int
	// FederationLockMaxOpenConns caps the federation advisory-lock coordinator
	// pool and its matching slot capacity. Zero uses the default (25).
	FederationLockMaxOpenConns int
	// IdempotencyMaxOpenConns caps the idempotency coordinator pool. Zero uses
	// the default (4).
	IdempotencyMaxOpenConns int
}

// AuthConfig defines Kata-owned authentication for a mounted Service. Select
// exactly one of Token, TrustCallerAuthentication, or Config.Access.
type AuthConfig struct {
	// Token protects Kata's ordinary HTTP surface. Federation transport and
	// claim actions retain their own scoped credential checks.
	Token string
	// TrustCallerAuthentication disables Kata's bearer check because the
	// caller guarantees that Handler is mounted behind its own authentication
	// boundary. Never mount that handler directly on an untrusted listener.
	TrustCallerAuthentication bool
}

// GitHubSyncConfig supplies credentials used by GitHub issue synchronization.
// TokenEnv names an environment variable containing a token; token values are
// never stored in Config. Empty fields use Kata's standalone defaults.
type GitHubSyncConfig struct {
	TokenEnv  string
	TokenHost string
	Apps      []GitHubAppConfig
}

// PlaneSyncConfig selects the daemon-owned Plane origins and token selector.
// The API key is resolved from the environment and never stored in bindings.
type PlaneSyncConfig struct{ APIOrigin, WebOrigin, TokenEnv string }

// LinearSyncConfig selects a daemon-owned credential and its authorization type.
type LinearSyncConfig struct{ TokenEnv, AuthType string }

// TwentySyncConfig selects the daemon-owned Twenty origins and token selector.
// The API key is resolved from the environment and never stored in bindings.
type TwentySyncConfig struct{ APIOrigin, WebOrigin, TokenEnv string }

// TodoistSyncConfig selects the daemon-owned API token environment variable.
type TodoistSyncConfig struct{ APIOrigin, TokenEnv string }

// TickTickSyncConfig selects the daemon-owned TickTick token environment variable.
// Credentials are never accepted from binding config.
type TickTickSyncConfig struct{ TokenEnv string }

// NotionSyncConfig selects the daemon-owned Notion token environment variable.
// Empty TokenEnv uses KATA_NOTION_TOKEN; credentials are resolved only for runs.
type NotionSyncConfig struct {
	TokenEnv string
}

// GitHubAppConfig identifies one GitHub App installation credential.
type GitHubAppConfig struct {
	Host           string
	Owner          string
	AppID          int64
	InstallationID int64
	PrivateKeyPath string
}

// EmbeddingsConfig selects the embedding provider for semantic search. Its fields follow the standalone daemon's embedding configuration.
type EmbeddingsConfig = config.EmbeddingsConfig

// DocbankConfig selects the vault used by issue attachments.
type DocbankConfig = config.DocbankConfig

// ErrMCPEventsKeyMissing is what MCPEventsKeyProvider.Load returns when no
// key exists yet. Any other error means the key exists but cannot be used, and
// Kata then leaves MCP Events disabled rather than replacing it.
var ErrMCPEventsKeyMissing = errors.New("kata: MCP Events key is missing")

// MCPEventsKeyProvider supplies the 32-byte key that seals MCP Events webhook
// secrets and authenticates cursors. Every Service that shares one database
// must return identical key material.
type MCPEventsKeyProvider interface {
	// Load returns the key, or ErrMCPEventsKeyMissing when none exists. It
	// never creates a key.
	Load(ctx context.Context) ([]byte, error)
	// Create returns the existing key, or publishes a new one if none exists.
	// Concurrent callers must converge on one key.
	Create(ctx context.Context) ([]byte, error)
}

// MCPEventsConfig enables daemon-owned MCP Events delivery in the Service.
type MCPEventsConfig struct {
	// Enabled starts Events delivery in Run and serves the /api/v1/mcp-events
	// routes. Events is off by default.
	Enabled bool
	// Key supplies the Events key. Enabled with a nil Key leaves Events
	// disabled with a status reason; every other worker still runs.
	Key MCPEventsKeyProvider
	// MaxTTL caps finite subscription grants. Zero selects 30 days; any other
	// value below 60 seconds is rejected.
	MaxTTL time.Duration
	// RefuseNoExpiry gives a subscriber's no-expiry request a MaxTTL grant
	// instead of one that never expires.
	RefuseNoExpiry bool
}

type mcpEventsKeyAdapter struct{ provider MCPEventsKeyProvider }

func (a mcpEventsKeyAdapter) Load(ctx context.Context) ([]byte, error) {
	key, err := a.provider.Load(ctx)
	if errors.Is(err, ErrMCPEventsKeyMissing) {
		return nil, mcpevents.ErrKeyMissing
	}
	return key, err
}

func (a mcpEventsKeyAdapter) Create(ctx context.Context) ([]byte, error) {
	return a.provider.Create(ctx)
}

// Config contains the process-neutral inputs needed to construct a Service.
type Config struct {
	// DSN accepts a SQLite path, sqlite:// URL, or PostgreSQL URL.
	DSN          string
	Postgres     PostgresConfig
	Auth         AuthConfig
	GitHubSync   GitHubSyncConfig
	NotionSync   NotionSyncConfig
	PlaneSync    PlaneSyncConfig
	LinearSync   LinearSyncConfig
	TwentySync   TwentySyncConfig
	TodoistSync  TodoistSyncConfig
	TickTickSync TickTickSyncConfig
	Docbank      DocbankConfig
	// CronExecution is explicit local policy; services never read config.toml.
	CronExecution CronExecutionConfig
	Embeddings    EmbeddingsConfig
	// EmbeddingProjectAllowed controls which project UIDs may use the embedding
	// provider. Nil allows all projects. Errors abort the current attempt.
	// Daemons sharing a PostgreSQL schema must return the same decision for each
	// project because they share the mirror, vector index, and reconciler lease.
	EmbeddingProjectAllowed func(context.Context, string) (bool, error)
	// WebHandler optionally serves public, data-free browser assets alongside
	// the API. Non-API paths bypass Kata's bearer check. Nil keeps the service
	// API-only. Import go.kenn.io/kata/webui to opt into the bundled application.
	WebHandler http.Handler
	// DefaultTimezone applies to civil schedules without issue timezone.
	// Empty means UTC.
	DefaultTimezone string
	// Access selects host-supplied in-process authentication and authorization.
	// It is mutually exclusive with Auth.
	Access AccessController
	// FederationAccess optionally adds host-owned authorization after Kata has
	// authenticated a project-scoped federation credential. It does not replace
	// Kata's credential authentication.
	FederationAccess FederationAccessController
	// WorkerTransactionFence revalidates host authority from inside every
	// background-worker writable storage transaction. It is required when
	// Access is set.
	WorkerTransactionFence TransactionFence
	// Profile optionally removes native administration routes that an embedding
	// host owns. The zero value keeps the complete standalone-compatible API.
	Profile EmbeddingProfile
	// FederationCredentials isolates secret material from other Service
	// instances. Nil selects a service-owned in-memory store.
	FederationCredentials FederationCredentialStore
	// MCPEvents optionally runs daemon-owned MCP Events delivery.
	MCPEvents MCPEventsConfig
	StartedAt time.Time
	Logger    *slog.Logger
}

type serviceDeps struct {
	notionSyncFetcher          notionsync.Fetcher
	notionSyncFetcherFactory   func(config.NotionSyncConfig) notionsync.Fetcher
	planeSyncFetcher           planesync.Fetcher
	twentySyncFetcher          twentysync.Fetcher
	planeSyncFetcherFactory    func(config.PlaneSyncConfig) planesync.Fetcher
	linearSyncFetcher          linearsync.Fetcher
	linearSyncFetcherFactory   func(config.LinearSyncConfig) linearsync.Fetcher
	twentySyncFetcherFactory   func(config.TwentySyncConfig) twentysync.Fetcher
	gitHubSyncFetcher          githubsync.Fetcher
	gitHubSyncFetcherFactory   func(config.GitHubSyncConfig) githubsync.Fetcher
	todoistSyncFetcher         todoistsync.Fetcher
	todoistSyncFetcherFactory  func(config.TodoistSyncConfig) todoistsync.Fetcher
	tickTickSyncFetcher        tickticksync.Fetcher
	tickTickSyncFetcherFactory func(config.TickTickSyncConfig) tickticksync.Fetcher
	// mcpEventsWebhook replaces the production webhook client in tests.
	mcpEventsWebhook *mcpevents.WebhookClient
}

// Service is a mountable Kata HTTP application and its owned lifecycle.
type Service struct {
	store                  db.Storage
	embeddingReconciler    *daemon.Reconciler
	server                 *daemon.Server
	broadcaster            *daemon.EventBroadcaster
	publish                daemon.EventPublisher
	federationWake         *federation.WakeQueue
	federationRetries      *federation.SyncRetries
	gitHubSync             gitHubIssueSync
	notionSync             notionIssueSync
	planeSync              planeIssueSync
	linearSync             linearIssueSync
	twentySync             twentyIssueSync
	todoistSync            todoistIssueSync
	tickTickSync           tickTickIssueSync
	federationCredentials  config.FederationCredentialStore
	logger                 *slog.Logger
	defaultTimezone        string
	hostAccessEnabled      bool
	workerTransactionFence TransactionFence
	mcpEvents              *mcpevents.Service
	// lifetimeCtx ends in-flight handlers and host calls; the service's fx
	// application cancels it first when Close stops it.
	lifetimeCtx context.Context
	handlers    sync.WaitGroup
	// app owns every resource above; stopping it is Close.
	app       *lifecycle.App
	closeOnce func() error

	mu     sync.Mutex
	run    *activeRun
	closed bool
}

// activeRun is the Run in progress. Close cancels it and waits for done,
// which Run closes once its workers are joined and its result is decided.
type activeRun struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// New opens the configured backend and constructs a listener-free service.
// The returned Service owns the backend handle and closes it from Close.
func New(ctx context.Context, cfg Config) (*Service, error) {
	return newService(ctx, cfg, serviceDeps{})
}

// newMCPEventsService builds the embedded Events service. Events failures
// never fail construction: a missing key provider, a missing, corrupt or
// mismatched key all leave the service disabled with a status reason, and
// only a service that could not be built at all is nil.
func newMCPEventsService(
	ctx context.Context,
	cfg MCPEventsConfig,
	server daemon.ServerConfig,
	broadcaster *daemon.EventBroadcaster,
	webhook *mcpevents.WebhookClient,
	logger *slog.Logger,
) *mcpevents.Service {
	if !cfg.Enabled {
		return nil
	}
	var keys mcpevents.KeyProvider
	if cfg.Key != nil {
		keys = mcpEventsKeyAdapter{provider: cfg.Key}
	}
	service, err := mcpevents.NewService(ctx, mcpevents.ServiceConfig{
		Store:          server.DB,
		Keys:           keys,
		Authority:      daemon.NewMCPEventsAuthority(server),
		Webhook:        webhook,
		MaxTTL:         cfg.MaxTTL,
		RefuseNoExpiry: cfg.RefuseNoExpiry,
		Broadcaster:    daemon.NewMCPEventsSubscriber(broadcaster),
	})
	if err != nil {
		logger.Error("kata MCP Events disabled", "err", err)
		return nil
	}
	if availability := service.Availability(); !availability.Enabled {
		logger.Warn("kata MCP Events disabled", "reason", availability.Reason)
	}
	return service
}

func resolveGitHubSyncConfig(cfg GitHubSyncConfig) (config.GitHubSyncConfig, error) {
	apps := make([]config.GitHubAppConfig, len(cfg.Apps))
	for i := range cfg.Apps {
		app := cfg.Apps[i]
		apps[i] = config.GitHubAppConfig{
			Host:           app.Host,
			Owner:          app.Owner,
			AppID:          app.AppID,
			InstallationID: app.InstallationID,
			PrivateKeyPath: app.PrivateKeyPath,
		}
	}
	return config.NormalizeGitHubSyncConfig(config.GitHubSyncConfig{
		TokenEnv: cfg.TokenEnv, TokenHost: cfg.TokenHost, Apps: apps,
	})
}

// Handler returns the HTTP application for mounting in a caller-owned server.
func (s *Service) Handler() http.Handler { return http.HandlerFunc(s.serveHTTP) }

// HandlerAt mounts the complete Kata HTTP application below one clean,
// absolute path. The returned handler owns only that path. Requests for the
// path without its trailing slash are redirected so relative browser assets
// and API requests stay beneath the mount.
func (s *Service) HandlerAt(mountPath string) (http.Handler, error) {
	if mountPath == "" || mountPath == "/" || !strings.HasPrefix(mountPath, "/") ||
		strings.HasSuffix(mountPath, "/") || path.Clean(mountPath) != mountPath ||
		strings.Contains(mountPath, `\`) {
		return nil, errors.New("kata: mount path must be a clean absolute path without a trailing slash")
	}
	if mountPath == "/api" || strings.HasPrefix(mountPath, "/api/") {
		return nil, errors.New("kata: mount path must not overlap the API namespace")
	}
	for _, r := range mountPath {
		if r < 0x20 || r == 0x7f {
			return nil, errors.New("kata: mount path must not contain control characters")
		}
	}

	application := s.Handler()
	mounted := http.StripPrefix(mountPath, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			request := r.Clone(r.Context())
			request.URL.Path = "/kata"
			request.URL.RawPath = ""
			application.ServeHTTP(w, request)
			return
		}
		application.ServeHTTP(w, r)
	}))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == mountPath {
			location := (&url.URL{
				Path: path.Base(mountPath) + "/", RawQuery: r.URL.RawQuery,
			}).String()
			w.Header().Set("Location", location)
			w.WriteHeader(http.StatusPermanentRedirect)
			return
		}
		if !strings.HasPrefix(r.URL.Path, mountPath+"/") {
			http.NotFound(w, r)
			return
		}
		mounted.ServeHTTP(w, r)
	}), nil
}

func (s *Service) serveHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		http.Error(w, "kata service is closed", http.StatusServiceUnavailable)
		return
	}
	s.handlers.Add(1)
	lifetimeCtx := s.lifetimeCtx
	s.mu.Unlock()
	defer s.handlers.Done()

	requestCtx, cancel := context.WithCancel(r.Context())
	stopLifetimeCancel := context.AfterFunc(lifetimeCtx, cancel)
	defer func() {
		stopLifetimeCancel()
		cancel()
	}()
	if principal, ok := principalFromContext(requestCtx); s.hostAccessEnabled && ok {
		requestCtx = daemon.WithPrincipal(requestCtx, daemon.Principal{
			Kind: daemon.PrincipalHost, Subject: principal.Subject, Actor: principal.Actor,
		})
	}
	s.server.Handler().ServeHTTP(w, r.WithContext(requestCtx))
}

func boolCount(values ...bool) int {
	count := 0
	for _, value := range values {
		if value {
			count++
		}
	}
	return count
}

type hostAccessControllerAdapter struct {
	controller AccessController
}

type hostFederationAccessControllerAdapter struct {
	controller FederationAccessController
}

func (a hostFederationAccessControllerAdapter) AuthorizeFederation(
	ctx context.Context,
	request daemon.HostFederationAccessRequest,
) (daemon.HostFederationAccessDecision, error) {
	if a.controller == nil {
		return daemon.HostFederationAccessDecision{}, nil
	}
	decision, err := a.controller.AuthorizeFederation(ctx, publicFederationRequest(request))
	if errors.Is(err, ErrAccessDenied) {
		return daemon.HostFederationAccessDecision{}, daemon.ErrHostAccessDenied
	}
	if errors.Is(err, ErrFederationAdmissionLimited) {
		return daemon.HostFederationAccessDecision{}, daemon.ErrHostFederationAdmissionLimited
	}
	if err != nil {
		return daemon.HostFederationAccessDecision{}, err
	}
	var transactionFence db.TransactionFence
	if decision.TransactionFence != nil {
		transactionFence = func(ctx context.Context, transaction db.Transaction) error {
			err := decision.TransactionFence(ctx, transaction)
			if errors.Is(err, ErrAccessDenied) {
				return errors.Join(daemon.ErrHostAccessDenied, err)
			}
			return err
		}
	}
	return daemon.HostFederationAccessDecision{TransactionFence: transactionFence}, nil
}

func publicFederationRequest(request daemon.HostFederationAccessRequest) FederationAccessRequest {
	return FederationAccessRequest{
		Enrollment: publicFederationEnrollment(request.Enrollment, request.EnrollmentProjectUID),
		Project:    publicProject(request.Project),
		Capability: FederationCapability(request.Capability),
		Operation: FederationOperation{
			ID: request.Operation.ID, Mutation: request.Operation.Mutation,
		},
	}
}

func (a hostAccessControllerAdapter) Authorize(
	ctx context.Context,
	request daemon.HostAccessRequest,
) (daemon.HostAccessDecision, error) {
	if a.controller == nil {
		return daemon.HostAccessDecision{}, nil
	}
	decision, err := a.controller.Authorize(ctx, AccessRequest{
		Principal: Principal{Subject: request.Subject, Actor: request.Actor},
		Operation: Operation{
			ID: request.Operation.ID, Method: request.Operation.Method, Path: request.Operation.Path,
			PathParams: request.Operation.PathParams,
			Policy: OperationPolicy{
				Kind:       OperationKind(request.Operation.Policy.Kind),
				Capability: Capability(request.Operation.Policy.Capability),
				Mutation:   request.Operation.Policy.Mutation,
				LongLived:  request.Operation.Policy.LongLived,
			},
			ProjectIDs:  append([]int64(nil), request.Operation.ProjectIDs...),
			ProjectUIDs: append([]string(nil), request.Operation.ProjectUIDs...),
			AllProjects: request.Operation.AllProjects,
		},
	})
	if errors.Is(err, ErrAccessDenied) {
		return daemon.HostAccessDecision{}, daemon.ErrHostAccessDenied
	}
	if err != nil {
		return daemon.HostAccessDecision{}, err
	}
	var revalidate func(context.Context) error
	if decision.Lease != nil {
		revalidate = func(ctx context.Context) error {
			err := decision.Lease.Revalidate(ctx)
			if errors.Is(err, ErrAccessDenied) {
				return errors.Join(daemon.ErrHostAccessDenied, err)
			}
			return err
		}
	}
	var transactionFence db.TransactionFence
	if decision.TransactionFence != nil {
		transactionFence = func(ctx context.Context, transaction db.Transaction) error {
			err := decision.TransactionFence(ctx, transaction)
			if errors.Is(err, ErrAccessDenied) {
				return errors.Join(daemon.ErrHostAccessDenied, err)
			}
			return err
		}
	}
	return daemon.HostAccessDecision{
		Revalidate: revalidate, TransactionFence: transactionFence,
	}, nil
}

// Run executes Kata's federation, GitHub, Notion, Plane, and Linear synchronization, timed-claim,
// due-notification, and assignment-expiry workers, and MCP Events delivery
// when Config.MCPEvents can deliver, until ctx is canceled or
// Close is called. Run does not start a listener and may be called only once
// at a time. To run only semantic indexing, use RunSemanticIndex.
func (s *Service) Run(ctx context.Context) error {
	return s.runWorkers(ctx, allWorkers)
}

// RunSemanticIndex runs only the reconciler configured by Config.Embeddings.
// It shares Run's single-run rule and worker transaction fence requirement.
// If embeddings are disabled or pgvector is missing, it waits until ctx is
// canceled or Close is called. Its return follows the same contract as Run.
func (s *Service) RunSemanticIndex(ctx context.Context) error {
	return s.runWorkers(ctx, semanticIndexOnly)
}

type workerSelection bool

const (
	semanticIndexOnly workerSelection = false
	allWorkers        workerSelection = true
)

func (s *Service) runWorkers(ctx context.Context, selection workerSelection) error {
	if ctx == nil {
		return errors.New("kata: run context is required")
	}
	if s.hostAccessEnabled && s.workerTransactionFence == nil {
		return errors.New("kata: worker transaction fence is required with host access")
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return errors.New("kata: service is closed")
	}
	if s.run != nil {
		s.mu.Unlock()
		return errors.New("kata: service is already running")
	}
	runCtx, cancel := context.WithCancel(ctx)
	fence := &fenceRecorder{cancel: cancel}
	if s.workerTransactionFence != nil {
		runCtx = db.WithTransactionFence(runCtx, func(
			fenceCtx context.Context,
			transaction db.Transaction,
		) error {
			return s.workerTransactionFence(fenceCtx, transaction)
		})
		runCtx = db.WithTransactionRollbackObserver(runCtx, func(err error) { _ = fence.record(err) })
	}
	run := &activeRun{cancel: cancel, done: make(chan struct{})}
	s.run = run
	s.mu.Unlock()

	defer func() {
		cancel()
		s.mu.Lock()
		s.run = nil
		close(run.done)
		s.mu.Unlock()
	}()

	var workers []namedWorker
	if selection == allWorkers {
		workers = s.serviceWorkers()
	}
	if s.embeddingReconciler != nil {
		workers = append(workers, namedWorker{name: "embeddings", run: s.embeddingReconciler.Run})
	}
	workerErrs := make(chan error, len(workers))
	app, err := lifecycle.New(ctx, nil, fx.Invoke(func(lc fx.Lifecycle, shutdown fx.Shutdowner) {
		s.attachRun(runCtx, lc, shutdown, fence, workers, workerErrs)
	}))
	if err != nil {
		return err
	}
	// Starting only launches the goroutines. A ctx that has already ended
	// stops them through runCtx, like any later cancellation.
	if err := app.Start(context.WithoutCancel(ctx)); err != nil {
		return err
	}

	var stop runStop
	workerResults := make([]error, 0, len(workers))
	select {
	case <-runCtx.Done():
		stop = runStop{reason: stopContextDone, err: runCtx.Err()}
	case <-app.Done():
		// A worker sends its result before it requests shutdown.
		err := <-workerErrs
		stop = runStop{reason: stopWorkerExit, err: err}
		workerResults = append(workerResults, err)
	}
	// Sampled here, next to the stop it qualifies: a Close that lands later
	// must not retroactively change what an already-recorded error means.
	callerStop := ctx.Err()
	if callerStop == nil && s.isClosed() {
		callerStop = context.Canceled
	}
	// Stopping begins the fence's unwind and joins every goroutine; workers
	// have no deadline to stop, as before.
	stopErr := app.Stop(context.WithoutCancel(ctx))
	for len(workerResults) < len(workers) {
		workerResults = append(workerResults, <-workerErrs)
	}
	// A fence rejection cancels the run, so the select above sees it as
	// stopContextDone. The recorder holds the real reason.
	if fenceErr := fence.first(); fenceErr != nil {
		stop = runStop{reason: stopFenceFailure, err: fenceErr}
	}
	result := runResult(stop, workerResults, callerStop)
	if stopErr != nil {
		return errors.Join(result, stopErr)
	}
	return result
}

// attachRun registers one Run's goroutines with that run's fx application.
// Any worker that returns requests shutdown, which ends the run. Stopping runs
// the hooks newest first: begin the fence's unwind, which cancels runCtx; join
// every goroutine; then drop the embedding subscription.
func (s *Service) attachRun(
	runCtx context.Context,
	lc fx.Lifecycle,
	shutdown fx.Shutdowner,
	fence *fenceRecorder,
	workers []namedWorker,
	workerErrs chan<- error,
) {
	group := lifecycle.NewWorkers()
	group.Hold()
	forwardFederationWakes := daemon.SubscribeFederationWakes(s.broadcaster, s.store, s.federationWake.WakeProject, s.federationWake.WakeAll)
	group.Go("federation-wake", func() { forwardFederationWakes(runCtx) })
	embeddingSub := s.broadcaster.Subscribe(daemon.SubFilter{})
	lc.Append(fx.StopHook(embeddingSub.Unsub))
	group.Go("embedding-wake", func() { s.forwardEmbeddingWakes(runCtx, embeddingSub.Ch) })
	for _, worker := range workers {
		group.Go(worker.name, func() {
			err := worker.run(runCtx)
			workerErrs <- worker.result(err, runCtx.Err())
			// The run's shutdowner never fails.
			_ = shutdown.Shutdown()
		})
	}
	group.Attach(lc)
	lc.Append(fx.StopHook(fence.beginUnwind))
}

// forwardEmbeddingWakes wakes the reconciler for every event until ctx ends
// or the subscription closes.
func (s *Service) forwardEmbeddingWakes(ctx context.Context, events <-chan daemon.StreamMsg) {
	for {
		select {
		case <-ctx.Done():
			return
		case msg, ok := <-events:
			if !ok {
				return
			}
			if msg.Kind == daemon.StreamKindEvent && s.embeddingReconciler != nil {
				s.embeddingReconciler.Wake()
			}
		}
	}
}

func (s *Service) serviceWorkers() []namedWorker {
	runner := &federation.Runner{
		DB:          s.store,
		Credentials: s.federationCredentials,
		Interval:    30 * time.Second,
		Wake:        s.federationWake,
		Retries:     s.federationRetries,
		OnError: func(err error) {
			s.logger.Error("kata federation worker", "err", err)
		},
		OnPulledEvents: func(projectID int64, events []db.Event) {
			s.publishWorkerEvents(projectID, events)
		},
	}
	gitHubSyncRunner := githubsync.NewRunner(githubsync.RunnerConfig{
		Progress: s.gitHubSync.progress,
		Store:    s.store,
		Fetcher:  s.gitHubSync.fetcher,
		Logger:   s.logger,
		Interval: 5 * time.Minute,
		Wake:     s.gitHubSync.wake,
		EventSink: func(_ context.Context, projectID int64, events []db.Event) error {
			s.publishWorkerEvents(projectID, events)
			return nil
		},
	})
	notionSyncRunner := notionsync.NewRunner(notionsync.RunnerConfig{
		Progress: s.notionSync.progress,
		Store:    s.store,
		Fetcher:  s.notionSync.fetcher,
		Logger:   s.logger,
		Interval: 30 * time.Second,
		Wake:     s.notionSync.wake,
		EventSink: func(_ context.Context, projectID int64, events []db.Event) error {
			s.publishWorkerEvents(projectID, events)
			return nil
		},
	})
	planeSyncRunner := planesync.NewRunner(planesync.RunnerConfig{
		Progress: s.planeSync.progress,
		Store:    s.store,
		Fetcher:  s.planeSync.fetcher,
		Logger:   s.logger,
		Interval: 30 * time.Second,
		Wake:     s.planeSync.wake,
		EventSink: func(_ context.Context, projectID int64, events []db.Event) error {
			s.publishWorkerEvents(projectID, events)
			return nil
		},
	})
	linearSyncRunner := linearsync.NewRunner(linearsync.RunnerConfig{
		Progress: s.linearSync.progress,
		Store:    s.store,
		Fetcher:  s.linearSync.fetcher,
		Logger:   s.logger,
		Interval: 30 * time.Second,
		Wake:     s.linearSync.wake,
		EventSink: func(_ context.Context, projectID int64, events []db.Event) error {
			s.publishWorkerEvents(projectID, events)
			return nil
		},
	})
	twentySyncRunner := twentysync.NewRunner(twentysync.RunnerConfig{
		Progress: s.twentySync.progress,
		Store:    s.store,
		Fetcher:  s.twentySync.fetcher,
		Logger:   s.logger,
		Interval: 30 * time.Second,
		Wake:     s.twentySync.wake,
		EventSink: func(_ context.Context, projectID int64, events []db.Event) error {
			s.publishWorkerEvents(projectID, events)
			return nil
		},
	})
	todoistSyncRunner := todoistsync.NewRunner(todoistsync.RunnerConfig{
		Progress: s.todoistSync.progress,
		Store:    s.store,
		Fetcher:  s.todoistSync.fetcher,
		Logger:   s.logger,
		Interval: 30 * time.Second,
		Wake:     s.todoistSync.wake,
		EventSink: func(_ context.Context, projectID int64, events []db.Event) error {
			s.publishWorkerEvents(projectID, events)
			return nil
		},
	})
	tickTickSyncRunner := tickticksync.NewRunner(tickticksync.RunnerConfig{
		Progress: s.tickTickSync.progress,
		Store:    s.store,
		Fetcher:  s.tickTickSync.fetcher,
		Logger:   s.logger,
		Interval: 30 * time.Second,
		Wake:     s.tickTickSync.wake,
		EventSink: func(_ context.Context, projectID int64, events []db.Event) error {
			s.publishWorkerEvents(projectID, events)
			return nil
		},
	})
	sweeper := daemon.NewTimedClaimSweeper(s.store, s.publish)
	sweeper.OnError = func(err error) {
		s.logger.Error("kata timed-claim worker", "err", err)
	}
	dueNotificationSweeper := daemon.NewDueNotificationSweeper(s.store, s.publish, s.defaultTimezone)
	dueNotificationSweeper.OnError = func(err error) {
		s.logger.Error("kata due-notification worker", "err", err)
	}
	assignmentSweeper := daemon.NewAssignmentSweeper(s.store, s.publish)
	assignmentSweeper.OnError = func(err error) {
		s.logger.Error("kata assignment-expiry worker", "err", err)
	}
	workers := []namedWorker{
		{name: "federation", run: runner.Run},
		{name: "github-sync", run: gitHubSyncRunner.Run},
		{name: "notion-sync", run: notionSyncRunner.Run},
		{name: "plane-sync", run: planeSyncRunner.Run},
		{name: "linear-sync", run: linearSyncRunner.Run},
		{name: "twenty-sync", run: twentySyncRunner.Run},
		{name: "todoist-sync", run: todoistSyncRunner.Run},
		{name: "ticktick-sync", run: tickTickSyncRunner.Run},
		{name: "timed-claim", run: sweeper.Run},
		{name: "due-notification", run: dueNotificationSweeper.Run},
		{name: "assignment-expiry", run: assignmentSweeper.Run},
	}
	// A disabled Events service has nothing to run, and a worker that returns
	// early would end Run, so it joins the list only when it can deliver.
	if s.mcpEvents != nil && s.mcpEvents.Availability().Enabled {
		workers = append(workers, namedWorker{name: "mcp-events", run: s.mcpEvents.Run})
	}
	return workers
}

// publishWorkerEvents fans a background worker's events out to both event
// surfaces. Workers route through here so none can grow its own
// half-wired copy of the pairing again.
func (s *Service) publishWorkerEvents(projectID int64, events []db.Event) {
	s.publish.Events(projectID, events)
}

func signalWake(ch chan<- struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// fenceRecorder keeps the first finalized worker-transaction-fence rejection and
// cancels the run after rollback and host cleanup so the remaining workers stop.
// Once Run begins its own unwind,
// cancellation-only fence results caused by that cancel are ignored; genuine
// failures still take priority over the stop that began the unwind.
//
// Recording replaces the old report channel plus its non-blocking re-drain:
// every worker's exit is received after rollback finalization has returned, so
// reading first() once the drain is complete cannot race a record.
type fenceRecorder struct {
	mu        sync.Mutex
	cancel    context.CancelFunc
	err       error
	unwinding bool
}

func (f *fenceRecorder) record(err error) error {
	if err == nil {
		return nil
	}
	cancellationOnly := isCancellationOnly(err)
	f.mu.Lock()
	if f.err == nil && (!f.unwinding || !cancellationOnly) {
		f.err = err
	}
	f.mu.Unlock()
	f.cancel()
	return err
}

// beginUnwind marks Run's internal cancellation boundary before firing the
// cancel that can cause in-flight fence callbacks to return context.Canceled.
func (f *fenceRecorder) beginUnwind() {
	f.mu.Lock()
	f.unwinding = true
	f.mu.Unlock()
	f.cancel()
}

func (f *fenceRecorder) first() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.err
}

// namedWorker pairs a background worker's run function with the name Run uses
// to attribute its failure.
type namedWorker struct {
	name string
	run  func(context.Context) error
}

// result treats cancellation, automatic transaction rollback, and driver
// connection teardown from shutdown as a clean stop only after the run context
// stops. Other errors remain attributed to the worker.
func (w namedWorker) result(err, terminal error) error {
	if err == nil || (errors.Is(err, terminal) && isOnlyError(err, terminal, sql.ErrTxDone, driver.ErrBadConn)) {
		return nil
	}
	return fmt.Errorf("kata: %s worker: %w", w.name, err)
}

// isOnlyError reports whether err has at least one non-nil leaf and each leaf
// matches at least one target through errors.Is. Different leaves may match
// different targets; a match on a wrapper alone does not satisfy this contract.
func isOnlyError(err error, targets ...error) bool {
	if err == nil {
		return false
	}
	switch err := err.(type) {
	case interface{ Unwrap() []error }:
		found := false
		for _, cause := range err.Unwrap() {
			if cause == nil {
				continue
			}
			found = true
			if !isOnlyError(cause, targets...) {
				return false
			}
		}
		return found
	case interface{ Unwrap() error }:
		if cause := err.Unwrap(); cause != nil {
			return isOnlyError(cause, targets...)
		}
	}
	for _, target := range targets {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}

func isCancellationOnly(err error) bool {
	return isOnlyError(err, context.Canceled)
}

// stopReason is why Run began unwinding, recorded when it happens rather than
// inferred afterwards from state that has since moved on.
type stopReason int

const (
	stopContextDone stopReason = iota
	stopFenceFailure
	stopWorkerExit
)

// runStop is the recorded stop decision and the error that carried the news.
type runStop struct {
	reason stopReason
	err    error
}

// runResult turns the recorded stop into Run's return value. It is a function
// so the shutdown policy is stated once, in one place, instead of emerging
// from the order of four probes of state that has already moved on.
//
// Policy (design decision D1): genuine worker failures reach the caller even
// when shutdown was in flight. A fence error composed only of the caller's
// terminal error is clean; mixed failures still surface. workerResults have
// already been normalized by namedWorker.result.
func runResult(stop runStop, workerResults []error, callerStop error) error {
	switch stop.reason {
	case stopFenceFailure:
		if isOnlyError(stop.err, callerStop) {
			// The fence was rejected *by* the shutdown it is unwinding; the
			// workers still report their own outcomes below.
			break
		}
		return fmt.Errorf("kata: worker transaction fence: %w", stop.err)
	case stopContextDone, stopWorkerExit:
		// The caller learns what the workers reported.
	}
	return errors.Join(workerResults...)
}

func (s *Service) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

// Close stops active background work and releases every resource owned by the
// service. It is safe to call Close more than once; every call returns the
// first call's result.
func (s *Service) Close() error { return s.closeOnce() }

// stop refuses new handlers, host calls, and runs, then stops the service's fx
// application without a deadline: cancel the lifetime context, stop and wait
// for an active Run, wait for in-flight handlers, close the server, and close
// the store.
func (s *Service) stop() error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	// Close has no caller context, and nothing may cut the stop short.
	return s.app.Stop(context.Background())
}

// stopActiveRun cancels the Run in progress, if any, and waits until it has
// joined its workers and returned.
func (s *Service) stopActiveRun() {
	s.mu.Lock()
	run := s.run
	s.mu.Unlock()
	if run != nil {
		run.cancel()
		<-run.done
	}
}
