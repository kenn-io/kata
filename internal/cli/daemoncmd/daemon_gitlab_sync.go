package daemoncmd

import (
	"context"
	"log"
	"log/slog"
	"time"

	"go.kenn.io/kata/internal/activity"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/gitlabsync"
	"go.kenn.io/kata/internal/issuesync"
)

var newGitLabSyncDaemonRunner = func(c gitlabsync.RunnerConfig) issueSyncDaemonRunner { return gitlabsync.NewRunner(c) }

func newConfiguredGitLabSyncFetcher(c config.GitLabSyncConfig) gitlabsync.Fetcher {
	return gitlabsync.NewHTTPFetcher(gitlabsync.HTTPFetcherConfig{Credentials: gitlabsync.NewCredentialResolver(c, nil)})
}

func startGitLabSyncRunner(
	ctx context.Context,
	workers *daemonWorkerGroup,
	drainAdmission activity.WaitableAdmission,
	store db.Storage,
	fetcher gitlabsync.Fetcher,
	publisher httpd.EventPublisher,
	daemonLog *log.Logger,
	progress *issuesync.ProgressTracker,
) func() {
	if fetcher == nil {
		fetcher = newConfiguredGitLabSyncFetcher(config.GitLabSyncConfig{})
	}
	return startIssueSyncRunner(ctx, workers, daemonLog, "gitlab", func(wake <-chan struct{}, logger *slog.Logger) issueSyncDaemonRunner {
		return newGitLabSyncDaemonRunner(gitlabsync.RunnerConfig{
			Store:          store,
			Fetcher:        fetcher,
			Progress:       progress,
			Logger:         logger,
			Interval:       30 * time.Second,
			Wake:           wake,
			DrainAdmission: drainAdmission,
			EventSinkFrom: func(_ context.Context, projectID int64, events []db.Event, fork activity.Admission) error {
				publisher.EventsFrom(projectID, events, fork)
				return nil
			},
		})
	})
}
