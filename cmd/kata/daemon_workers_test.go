package main

import (
	"context"
	"log/slog"

	"go.kenn.io/kata/internal/activity"
	"go.kenn.io/kata/internal/components"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/githubsync"
	"go.kenn.io/kata/internal/issuesync"
	"go.kenn.io/kata/internal/lifecycle"
	"go.kenn.io/kata/internal/linearsync"
	"go.kenn.io/kata/internal/notionsync"
	"go.kenn.io/kata/internal/planesync"
	"go.kenn.io/kata/internal/tickticksync"
	"go.kenn.io/kata/internal/todoistsync"
	"go.kenn.io/kata/internal/twentysync"
)

// daemonWorkerParams is what the daemon hands a shared worker, without the
// telemetry and live settings these tests do not exercise.
func daemonWorkerParams(store db.Storage, publisher daemon.EventPublisher, drain activity.WaitableAdmission) components.WorkerParams {
	return components.WorkerParams{Store: store, Publisher: publisher, Host: components.Host{
		Logger:             slog.New(slog.DiscardHandler),
		DrainAdmission:     drain,
		GitHubSyncInterval: githubSyncRunnerInterval(),
		SyncRunners:        daemonSyncRunners(),
	}}
}

// startWorker runs worker under workers, as runDaemonWorkers does.
func startWorker(ctx context.Context, workers *lifecycle.Workers, worker components.Worker) {
	workers.Go(worker.Name, func() { _ = worker.Run(ctx) })
}

// Each start*SyncRunner runs one integration's worker the way the daemon does
// and returns its wake.

func startGitHubSyncRunner(
	ctx context.Context, workers *lifecycle.Workers, drain activity.WaitableAdmission, store db.Storage,
	fetcher githubsync.Fetcher, publisher daemon.EventPublisher, progress *githubsync.ProgressTracker,
) func() {
	sync := components.NewIntegration(config.GitHubSyncConfig{}, fetcher, progress)
	startWorker(ctx, workers, components.NewGitHubSyncWorker(daemonWorkerParams(store, publisher, drain), sync))
	return sync.Wake
}

func startNotionSyncRunner(
	ctx context.Context, workers *lifecycle.Workers, drain activity.WaitableAdmission, store db.Storage,
	fetcher notionsync.Fetcher, publisher daemon.EventPublisher, progress *issuesync.ProgressTracker,
) func() {
	sync := components.NewIntegration(config.NotionSyncConfig{}, fetcher, progress)
	startWorker(ctx, workers, components.NewNotionSyncWorker(daemonWorkerParams(store, publisher, drain), sync))
	return sync.Wake
}

func startPlaneSyncRunner(
	ctx context.Context, workers *lifecycle.Workers, drain activity.WaitableAdmission, store db.Storage,
	fetcher planesync.Fetcher, publisher daemon.EventPublisher, progress *issuesync.ProgressTracker,
) func() {
	sync := components.NewIntegration(config.PlaneSyncConfig{}, fetcher, progress)
	startWorker(ctx, workers, components.NewPlaneSyncWorker(daemonWorkerParams(store, publisher, drain), sync))
	return sync.Wake
}

func startLinearSyncRunner(
	ctx context.Context, workers *lifecycle.Workers, drain activity.WaitableAdmission, store db.Storage,
	fetcher linearsync.Fetcher, publisher daemon.EventPublisher, progress *issuesync.ProgressTracker,
) func() {
	sync := components.NewIntegration(config.LinearSyncConfig{}, fetcher, progress)
	startWorker(ctx, workers, components.NewLinearSyncWorker(daemonWorkerParams(store, publisher, drain), sync))
	return sync.Wake
}

func startTwentySyncRunner(
	ctx context.Context, workers *lifecycle.Workers, drain activity.WaitableAdmission, store db.Storage,
	fetcher twentysync.Fetcher, publisher daemon.EventPublisher, progress *issuesync.ProgressTracker,
) func() {
	sync := components.NewIntegration(config.TwentySyncConfig{}, fetcher, progress)
	startWorker(ctx, workers, components.NewTwentySyncWorker(daemonWorkerParams(store, publisher, drain), sync))
	return sync.Wake
}

func startTodoistSyncRunner(
	ctx context.Context, workers *lifecycle.Workers, drain activity.WaitableAdmission, store db.Storage,
	fetcher todoistsync.Fetcher, publisher daemon.EventPublisher, progress *issuesync.ProgressTracker,
) func() {
	sync := components.NewIntegration(config.TodoistSyncConfig{}, fetcher, progress)
	startWorker(ctx, workers, components.NewTodoistSyncWorker(daemonWorkerParams(store, publisher, drain), sync))
	return sync.Wake
}

func startTickTickSyncRunner(
	ctx context.Context, workers *lifecycle.Workers, drain activity.WaitableAdmission, store db.Storage,
	fetcher tickticksync.Fetcher, publisher daemon.EventPublisher, progress *issuesync.ProgressTracker,
) func() {
	sync := components.NewIntegration(config.TickTickSyncConfig{}, fetcher, progress)
	startWorker(ctx, workers, components.NewTickTickSyncWorker(daemonWorkerParams(store, publisher, drain), sync))
	return sync.Wake
}
