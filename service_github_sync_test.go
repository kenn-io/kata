package kata

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	internalconfig "go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest/syncfixture"
	"go.kenn.io/kata/internal/githubsync"
)

func TestServiceGitHubSyncConfigDrivesHandlersAndRunner(t *testing.T) {
	t.Setenv("KATA_GITHUB_SYNC_ALLOWED_HOSTS", "github.example")
	fetcher := &serviceGitHubFetcher{
		repositoryCalls: make(chan githubsync.Binding, 2),
	}
	var resolved internalconfig.GitHubSyncConfig
	service, err := newService(t.Context(), Config{
		DSN:  filepath.Join(t.TempDir(), "service.db"),
		Auth: AuthConfig{TrustCallerAuthentication: true},
		GitHubSync: GitHubSyncConfig{ //nolint:gosec // TokenEnv is an environment variable name, not a credential.
			TokenEnv:  " EXAMPLE_GITHUB_TOKEN ",
			TokenHost: " GitHub.Example ",
			Apps: []GitHubAppConfig{{
				Host: " GitHub.Example ", Owner: " example-owner ",
				AppID: 123, InstallationID: 456, PrivateKeyPath: " /keys/example.pem ",
			}},
		},
	}, serviceDeps{
		gitHubSyncFetcherFactory: func(cfg internalconfig.GitHubSyncConfig) githubsync.Fetcher {
			resolved = cfg
			return fetcher
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, service.Close()) })
	assert.Equal(t, internalconfig.GitHubSyncConfig{ //nolint:gosec // TokenEnv is an environment variable name, not a credential.
		TokenEnv: "EXAMPLE_GITHUB_TOKEN", TokenHost: "github.example",
		Apps: []internalconfig.GitHubAppConfig{{
			Host: "github.example", Owner: "example-owner", AppID: 123,
			InstallationID: 456, PrivateKeyPath: "/keys/example.pem",
		}},
	}, resolved)

	project, err := service.store.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	server := httptest.NewServer(service.Handler())
	t.Cleanup(server.Close)
	body, err := json.Marshal(map[string]any{
		"config": map[string]any{
			"host": "github.example", "owner": "example-owner", "repo": "example-repo",
		},
	})
	require.NoError(t, err)
	req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/api/v1/projects/"+fmt.Sprint(project.ID)+"/issue-sync/github/enable", bytes.NewReader(body))
	require.NoError(t, reqErr)
	req.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = response.Body.Close() }()
	require.Equal(t, http.StatusOK, response.StatusCode)

	select {
	case call := <-fetcher.repositoryCalls:
		assert.Equal(t, githubsync.Binding{
			Host: "github.example", Owner: "example-owner", Repo: "example-repo",
		}, call)
	case <-time.After(2 * time.Second):
		require.Fail(t, "configured GitHub fetcher was not used by the HTTP handler")
	}

	runCtx, cancelRun := context.WithCancel(t.Context())
	runDone := make(chan error, 1)
	go func() { runDone <- service.Run(runCtx) }()
	select {
	case call := <-fetcher.repositoryCalls:
		assert.Equal(t, githubsync.Binding{
			Host: "github.example", Owner: "example-owner", Repo: "example-repo",
		}, call)
	case <-time.After(2 * time.Second):
		require.Fail(t, "configured GitHub fetcher was not used by the background runner")
	}
	cancelRun()
	require.NoError(t, <-runDone)
}

func TestServiceRunProcessesEnabledGitHubSyncBinding(t *testing.T) {
	fetcher := &serviceGitHubFetcher{
		repositoryCalls: make(chan githubsync.Binding, 1),
	}
	service, err := newService(t.Context(), Config{
		DSN:  filepath.Join(t.TempDir(), "service.db"),
		Auth: AuthConfig{TrustCallerAuthentication: true},
	}, serviceDeps{gitHubSyncFetcher: fetcher})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, service.Close()) })

	project, err := service.store.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	titlePrefix := true
	bindingConfig, err := githubsync.EncodeConfig(githubsync.Config{
		Host: "github.com", Owner: "example-owner", Repo: "example-repo",
		RepoID: 12345, TitlePrefix: &titlePrefix,
	})
	require.NoError(t, err)
	_, err = service.store.UpsertIssueSyncBinding(t.Context(), db.UpsertIssueSyncBindingParams{
		ProjectID: project.ID, Provider: "github", SourceKey: "github:R_exampleNode",
		RemoteID: "R_exampleNode", DisplayName: "example-owner/example-repo",
		Config: bindingConfig, IntervalSeconds: 300,
	})
	require.NoError(t, err)

	runCtx, cancelRun := context.WithCancel(t.Context())
	runDone := make(chan error, 1)
	go func() { runDone <- service.Run(runCtx) }()

	select {
	case call := <-fetcher.repositoryCalls:
		assert.Equal(t, githubsync.Binding{
			Host: "github.com", Owner: "example-owner", Repo: "example-repo",
		}, call)
	case <-time.After(2 * time.Second):
		require.Fail(t, "GitHub sync worker did not process the enabled binding")
	}
	//nolint:kennlint // sleeptest: Run records sync status only in the store, over real I/O.
	require.Eventually(t, func() bool {
		status, statusErr := syncfixture.SingleIssueSyncStatus(t.Context(), service.store, project.ID)
		return statusErr == nil && status.LastSuccessAt != nil
	}, 2*time.Second, 10*time.Millisecond)

	cancelRun()
	select {
	case runErr := <-runDone:
		require.NoError(t, runErr)
	case <-time.After(2 * time.Second):
		require.Fail(t, "Run did not stop after cancellation")
	}
}

func TestServiceRunShowsGitHubSyncProgressForScheduledRun(t *testing.T) {
	ctx := t.Context()
	fetcher := &serviceGitHubProgressFetcher{
		issuesStarted: make(chan struct{}),
		releaseIssues: make(chan struct{}),
	}
	service, err := newService(ctx, Config{
		DSN:  filepath.Join(t.TempDir(), "service.db"),
		Auth: AuthConfig{TrustCallerAuthentication: true},
	}, serviceDeps{gitHubSyncFetcher: fetcher})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, service.Close()) })

	project, err := service.store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	bindingConfig, err := githubsync.EncodeConfig(githubsync.Config{
		Host: "github.com", Owner: "example-owner", Repo: "example-repo", RepoID: 12345,
	})
	require.NoError(t, err)
	_, err = service.store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{
		ProjectID: project.ID, Provider: "github", SourceKey: "github:R_exampleNode",
		RemoteID: "R_exampleNode", DisplayName: "example-owner/example-repo",
		Config: bindingConfig, IntervalSeconds: 300,
	})
	require.NoError(t, err)

	runCtx, cancelRun := context.WithCancel(ctx)
	runDone := make(chan error, 1)
	go func() { runDone <- service.Run(runCtx) }()
	t.Cleanup(func() {
		fetcher.release()
		cancelRun()
		select {
		case runErr := <-runDone:
			require.NoError(t, runErr)
		case <-time.After(5 * time.Second):
			require.FailNow(t, "Run did not stop after cancellation")
		}
	})

	server := httptest.NewServer(service.Handler())
	t.Cleanup(server.Close)
	select {
	case <-fetcher.issuesStarted:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "scheduled GitHub sync did not reach issue fetch")
	}

	req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("%s/api/v1/projects/%d/issue-sync/github/status", server.URL, project.ID), nil)
	require.NoError(t, reqErr)
	response, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = response.Body.Close() }()
	require.Equal(t, http.StatusOK, response.StatusCode)
	var out struct {
		Status struct {
			State    string `json:"state"`
			Progress *struct {
				Phase string `json:"phase"`
			} `json:"progress"`
		} `json:"status"`
	}
	require.NoError(t, json.NewDecoder(response.Body).Decode(&out))
	assert.Equal(t, "running", out.Status.State)
	require.NotNil(t, out.Status.Progress)
	assert.Equal(t, "issues", out.Status.Progress.Phase)
}

type serviceGitHubFetcher struct {
	repositoryCalls chan githubsync.Binding
}

func (f *serviceGitHubFetcher) Repository(_ context.Context, host, owner, repo string) (githubsync.Repository, error) {
	f.repositoryCalls <- githubsync.Binding{Host: host, Owner: owner, Repo: repo}
	return githubsync.Repository{NodeID: "R_exampleNode", ID: 12345, FullName: "example-owner/example-repo"}, nil
}

func (*serviceGitHubFetcher) Issues(context.Context, githubsync.Binding, *time.Time) ([]githubsync.Issue, error) {
	return nil, nil
}

func (*serviceGitHubFetcher) Comments(context.Context, githubsync.Binding, int) ([]githubsync.Comment, error) {
	return nil, nil
}

func (*serviceGitHubFetcher) RepositoryComments(context.Context, githubsync.Binding, *time.Time) (map[int][]githubsync.Comment, bool, error) {
	return nil, true, nil
}

func (*serviceGitHubFetcher) ParentData(context.Context, githubsync.Binding, githubsync.ParentRequest) (githubsync.ParentData, error) {
	return githubsync.ParentData{Scan: githubsync.ParentScanUnsupported}, nil
}

type serviceGitHubProgressFetcher struct {
	issuesStarted chan struct{}
	releaseIssues chan struct{}
	startedOnce   sync.Once
	releaseOnce   sync.Once
}

func (*serviceGitHubProgressFetcher) Repository(context.Context, string, string, string) (githubsync.Repository, error) {
	return githubsync.Repository{NodeID: "R_exampleNode", ID: 12345, FullName: "example-owner/example-repo"}, nil
}

func (f *serviceGitHubProgressFetcher) Issues(ctx context.Context, _ githubsync.Binding, _ *time.Time) ([]githubsync.Issue, error) {
	f.startedOnce.Do(func() { close(f.issuesStarted) })
	select {
	case <-f.releaseIssues:
		return nil, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (*serviceGitHubProgressFetcher) Comments(context.Context, githubsync.Binding, int) ([]githubsync.Comment, error) {
	return nil, nil
}

func (*serviceGitHubProgressFetcher) RepositoryComments(context.Context, githubsync.Binding, *time.Time) (map[int][]githubsync.Comment, bool, error) {
	return nil, true, nil
}

func (*serviceGitHubProgressFetcher) ParentData(context.Context, githubsync.Binding, githubsync.ParentRequest) (githubsync.ParentData, error) {
	return githubsync.ParentData{Scan: githubsync.ParentScanUnsupported}, nil
}

func (f *serviceGitHubProgressFetcher) release() {
	f.releaseOnce.Do(func() { close(f.releaseIssues) })
}
