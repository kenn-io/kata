// Package components holds the parts of kata that the daemon and the embedded
// Service both run: the external tracker integrations, hub synchronization,
// the sweepers, and semantic indexing.
//
// Each part is an fx constructor. A host supplies the store, the event
// publisher, the federation credential store, the integrations, and a Host
// value for what differs between hosts. It receives the background workers
// through a value group and decides how to run them: the daemon logs a worker
// that fails and keeps going, the Service ends its Run and returns the failure.
//
// The package exists because internal/daemon cannot import
// internal/federation, whose tests import internal/daemon.
package components

import (
	"context"
	"log/slog"
	"time"

	"go.kenn.io/kata/internal/activity"
	"go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/githubsync"
	"go.kenn.io/kata/internal/issuesync"
	"go.kenn.io/kata/internal/linearsync"
	"go.kenn.io/kata/internal/notionsync"
	"go.kenn.io/kata/internal/planesync"
	"go.kenn.io/kata/internal/tickticksync"
	"go.kenn.io/kata/internal/todoistsync"
	"go.kenn.io/kata/internal/twentysync"
	"go.uber.org/fx"
)

// Worker is one background loop. Run returns when its context ends; an
// earlier return is a failure of the worker.
type Worker struct {
	Name string
	Run  func(context.Context) error
}

// Workers is every Worker the graph provides.
type Workers struct {
	fx.In

	All []Worker `group:"workers"`
}

// Runner is a scheduled loop, such as one integration's sync runner.
type Runner interface {
	Run(context.Context) error
}

// Host is what differs between the processes that run these components.
type Host struct {
	// Logger receives the integrations' structured logs.
	Logger *slog.Logger
	// WorkerError reports a failed pass of a worker that keeps running.
	WorkerError func(worker string, err error)
	// DrainAdmission admits a background pass on a daemon that stops when
	// idle. Nil admits every pass.
	DrainAdmission activity.WaitableAdmission
	// Timezone reads the default timezone in effect.
	Timezone func() string
	// SyncOutcome observes each sync attempt. Nil ignores them.
	SyncOutcome func(provider string, id int64, err error)
	// FederationSynced runs after each hub sync attempt. Nil does nothing.
	FederationSynced func()
	// FederationInterval and GitHubSyncInterval are zero for the defaults.
	FederationInterval time.Duration
	GitHubSyncInterval time.Duration
	// SyncRunners replaces how an integration's runner is built. A nil entry
	// builds the standard runner.
	SyncRunners SyncRunners
}

// SyncRunners builds each integration's scheduled runner.
type SyncRunners struct {
	GitHub   func(githubsync.RunnerConfig) Runner
	Notion   func(notionsync.RunnerConfig) Runner
	Plane    func(planesync.RunnerConfig) Runner
	Linear   func(linearsync.RunnerConfig) Runner
	Twenty   func(twentysync.RunnerConfig) Runner
	Todoist  func(todoistsync.RunnerConfig) Runner
	TickTick func(tickticksync.RunnerConfig) Runner
}

// Integration is one external tracker: its normalized configuration, the
// fetcher its handlers and runner call, the progress they report, and the wake
// for its runner.
type Integration[C, F, P any] struct {
	Config   C
	Fetcher  F
	Progress P
	wake     chan struct{}
}

// NewIntegration returns an integration whose runner can be woken.
func NewIntegration[C, F, P any](cfg C, fetcher F, progress P) Integration[C, F, P] {
	return Integration[C, F, P]{Config: cfg, Fetcher: fetcher, Progress: progress, wake: make(chan struct{}, 1)}
}

// Wake asks the runner for a pass before its next interval. Wakes that arrive
// before the runner takes one coalesce.
func (i Integration[C, F, P]) Wake() {
	select {
	case i.wake <- struct{}{}:
	default:
	}
}

// The integrations kata synchronizes with.
type (
	// GitHubSync is the GitHub integration.
	GitHubSync = Integration[config.GitHubSyncConfig, githubsync.Fetcher, *githubsync.ProgressTracker]
	// NotionSync is the Notion integration.
	NotionSync = Integration[config.NotionSyncConfig, notionsync.Fetcher, *issuesync.ProgressTracker]
	// PlaneSync is the Plane integration.
	PlaneSync = Integration[config.PlaneSyncConfig, planesync.Fetcher, *issuesync.ProgressTracker]
	// LinearSync is the Linear integration.
	LinearSync = Integration[config.LinearSyncConfig, linearsync.Fetcher, *issuesync.ProgressTracker]
	// TwentySync is the Twenty integration.
	TwentySync = Integration[config.TwentySyncConfig, twentysync.Fetcher, *issuesync.ProgressTracker]
	// TodoistSync is the Todoist integration.
	TodoistSync = Integration[config.TodoistSyncConfig, todoistsync.Fetcher, *issuesync.ProgressTracker]
	// TickTickSync is the TickTick integration.
	TickTickSync = Integration[config.TickTickSyncConfig, tickticksync.Fetcher, *issuesync.ProgressTracker]
)

// Integrations carries the seven integrations into a constructor.
type Integrations struct {
	fx.In

	GitHub   GitHubSync
	Notion   NotionSync
	Plane    PlaneSync
	Linear   LinearSync
	Twenty   TwentySync
	Todoist  TodoistSync
	TickTick TickTickSync
}

// Federation provides the hub synchronization state that outlives a run: the
// wake queue the handlers and the runner share, and the retry schedules a
// status reader shows.
var Federation = fx.Module("federation", fx.Provide(federation.NewWakeQueue, federation.NewSyncRetries))

// ServerParams is what the shared part of the server configuration is built
// from.
type ServerParams struct {
	fx.In

	Store             db.Storage
	Broadcaster       *daemon.EventBroadcaster
	Publisher         daemon.EventPublisher
	Credentials       config.FederationCredentialStore
	FederationWake    *federation.WakeQueue
	FederationRetries *federation.SyncRetries
	Reconciler        *daemon.Reconciler
	Syncs             Integrations
}

// ServerConfig returns the server configuration every host wires the same
// way. The host sets the rest.
func ServerConfig(p ServerParams) daemon.ServerConfig {
	store, publisher, credentials, syncs := p.Store, p.Publisher, p.Credentials, p.Syncs
	cfg := daemon.ServerConfig{
		DB:                    store,
		Broadcaster:           p.Broadcaster,
		FederationWake:        p.FederationWake.WakeAll,
		FederationWakeProject: p.FederationWake.WakeProject,
		FederationSyncOnce: func(ctx context.Context, binding db.FederationBinding, credential config.FederationCredential) error {
			return federation.SyncFederationOnceWithPulledEvents(ctx, store, binding, credential, client.Opts{}, publisher.Events, credentials)
		},
		FederationPullOnce: func(ctx context.Context, binding db.FederationBinding, credential config.FederationCredential) error {
			return federation.SyncFederationPullOnlyOnceWithPulledEvents(ctx, store, binding, credential, client.Opts{}, publisher.Events, credentials)
		},
		FederationCredentials: credentials,
		FederationPushPending: federation.DirectSpokePushPending(store, publisher.Events, credentials),
		FederationHubClient:   federation.CredentialHTTPClient,
		FederationSyncRetry:   p.FederationRetries.FederationSyncRetry,
		GitHubSyncFetcher:     syncs.GitHub.Fetcher,
		GitHubSyncProgress:    syncs.GitHub.Progress,
		GitHubSyncConfig:      syncs.GitHub.Config,
		GitHubSyncWake:        syncs.GitHub.Wake,
		NotionSyncFetcher:     syncs.Notion.Fetcher,
		NotionSyncProgress:    syncs.Notion.Progress,
		NotionSyncConfig:      syncs.Notion.Config,
		NotionSyncWake:        syncs.Notion.Wake,
		PlaneSyncFetcher:      syncs.Plane.Fetcher,
		PlaneSyncProgress:     syncs.Plane.Progress,
		PlaneSyncConfig:       syncs.Plane.Config,
		PlaneSyncWake:         syncs.Plane.Wake,
		LinearSyncFetcher:     syncs.Linear.Fetcher,
		LinearSyncProgress:    syncs.Linear.Progress,
		LinearSyncConfig:      syncs.Linear.Config,
		LinearSyncWake:        syncs.Linear.Wake,
		TwentySyncFetcher:     syncs.Twenty.Fetcher,
		TwentySyncProgress:    syncs.Twenty.Progress,
		TwentySyncConfig:      syncs.Twenty.Config,
		TwentySyncWake:        syncs.Twenty.Wake,
		TodoistSyncFetcher:    syncs.Todoist.Fetcher,
		TodoistSyncProgress:   syncs.Todoist.Progress,
		TodoistSyncConfig:     syncs.Todoist.Config,
		TodoistSyncWake:       syncs.Todoist.Wake,
		TickTickSyncFetcher:   syncs.TickTick.Fetcher,
		TickTickSyncProgress:  syncs.TickTick.Progress,
		TickTickSyncConfig:    syncs.TickTick.Config,
		TickTickSyncWake:      syncs.TickTick.Wake,
	}
	if p.Reconciler != nil {
		cfg.ReconcilerHealth = p.Reconciler.Health
		cfg.EmbeddingWake = p.Reconciler.RetryNow
	}
	return cfg
}
