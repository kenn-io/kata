package clitest

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/githubsync"
	"go.kenn.io/kata/internal/testenv"
)

// GitHubSyncCLIFixture is a workspace whose daemon syncs with a fake GitHub.
type GitHubSyncCLIFixture struct {
	Progress  *githubsync.ProgressTracker
	Env       *testenv.Env
	Dir       string
	ProjectID int64
	Fetcher   *FakeGitHubSyncCLIFetcher
	Runner    *FakeGitHubSyncCLIRunner
}

// NewGitHubSyncCLIFixture starts a daemon with a fake GitHub and binds a
// workspace to it.
func NewGitHubSyncCLIFixture(t *testing.T) GitHubSyncCLIFixture {
	t.Helper()
	fetcher := &FakeGitHubSyncCLIFetcher{
		repo: githubsync.Repository{
			NodeID:   "R_exampleNode",
			ID:       12345,
			FullName: "example-owner/example-repo",
		},
	}
	runner := &FakeGitHubSyncCLIRunner{}
	progress := githubsync.NewProgressTracker()
	env := testenv.New(t, func(cfg *httpd.Config) {
		cfg.GitHubSyncProgress = progress
		cfg.GitHubSyncFetcher = fetcher
		cfg.GitHubSyncRunnerFactory = func(httpd.GitHubSyncRunnerConfig) httpd.GitHubSyncRunner {
			return runner
		}
	})
	dir := InitBoundWorkspace(t, env.URL, "https://daemon.example/spoke-project.git")
	projectID := ResolvePIDViaHTTP(t, env.URL, dir)
	return GitHubSyncCLIFixture{Env: env, Dir: dir, ProjectID: projectID, Fetcher: fetcher, Runner: runner, Progress: progress}
}

// GitHubSyncFetcherCall records one repository lookup.
type GitHubSyncFetcherCall struct {
	Host  string
	Owner string
	Repo  string
}

// FakeGitHubSyncCLIFetcher answers repository lookups and records them. It
// never lists issues.
type FakeGitHubSyncCLIFetcher struct {
	repo  githubsync.Repository
	Calls []GitHubSyncFetcherCall
}

// Repository records the lookup and returns the fixture repository.
func (f *FakeGitHubSyncCLIFetcher) Repository(_ context.Context, host, owner, repo string) (githubsync.Repository, error) {
	f.Calls = append(f.Calls, GitHubSyncFetcherCall{Host: host, Owner: owner, Repo: repo})
	return f.repo, nil
}

// Issues always fails.
func (f *FakeGitHubSyncCLIFetcher) Issues(context.Context, githubsync.Binding, *time.Time) ([]githubsync.Issue, error) {
	return nil, errors.New("CLI tests should not fetch GitHub issues")
}

// Comments always fails.
func (f *FakeGitHubSyncCLIFetcher) Comments(context.Context, githubsync.Binding, int) ([]githubsync.Comment, error) {
	return nil, errors.New("CLI tests should not fetch GitHub comments")
}

// RepositoryComments always fails.
func (f *FakeGitHubSyncCLIFetcher) RepositoryComments(_ context.Context, _ githubsync.Binding, _ *time.Time) (map[int][]githubsync.Comment, bool, error) {
	return nil, false, errors.New("CLI tests should not fetch GitHub comments")
}

// ParentData returns no parents.
func (f *FakeGitHubSyncCLIFetcher) ParentData(context.Context, githubsync.Binding, githubsync.ParentRequest) (githubsync.ParentData, error) {
	return githubsync.ParentData{}, nil
}

// FakeGitHubSyncCLIRunner counts sync runs, and can delay them.
type FakeGitHubSyncCLIRunner struct {
	Runs  int64
	Delay time.Duration
}

// RunOnce counts a run after the configured delay.
func (r *FakeGitHubSyncCLIRunner) RunOnce(ctx context.Context, bindingID int64) (githubsync.RunResult, error) {
	r.Runs++
	if r.Delay > 0 {
		select {
		case <-time.After(r.Delay):
		case <-ctx.Done():
			return githubsync.RunResult{}, ctx.Err()
		}
	}
	now := time.Now().UTC()
	return githubsync.RunResult{
		Binding: db.IssueSyncBinding{
			ID:              bindingID,
			ProjectID:       1,
			Provider:        "github",
			SourceKey:       "github:R_exampleNode",
			RemoteID:        "R_exampleNode",
			DisplayName:     "example-owner/example-repo",
			Config:          MustCmdGitHubSyncConfig(nil, "github.com", "example-owner", "example-repo", 12345),
			Enabled:         true,
			IntervalSeconds: 300,
			CreatedAt:       now,
			UpdatedAt:       now,
		},
		Status: db.IssueSyncStatus{
			BindingID:     bindingID,
			ProjectID:     1,
			LastSuccessAt: &now,
			LastCreated:   2,
		},
		Import: db.ImportBatchResult{Source: "github", Created: 2, Unchanged: 3, Comments: 1},
	}, ctx.Err()
}

// MustCmdGitHubSyncConfig encodes a GitHub sync configuration for a stored
// binding.
func MustCmdGitHubSyncConfig(t testing.TB, host, owner, repo string, repoID int64) []byte {
	if t != nil {
		t.Helper()
	}
	config, err := githubsync.EncodeConfig(githubsync.Config{
		Host:   host,
		Owner:  owner,
		Repo:   repo,
		RepoID: repoID,
	})
	if t != nil {
		require.NoError(t, err)
	} else if err != nil {
		panic(err)
	}
	return config
}
