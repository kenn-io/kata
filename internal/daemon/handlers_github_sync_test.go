package daemon_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest/syncfixture"
	"go.kenn.io/kata/internal/githubsync"
	"go.kenn.io/kata/internal/issuesync"
)

func TestGitHubImportAlreadyRunning(t *testing.T) {
	for _, retry := range []bool{false, true} {
		name := "fresh"
		if retry {
			name = "retry"
		}
		t.Run(name, func(t *testing.T) {
			h := newGitHubSyncHandlerHarnessWithFakeRunner(t)
			h.runnerErr = fmt.Errorf("worker claimed binding: %w", db.ErrIssueSyncAlreadyRunning)
			if retry {
				project, err := h.store.CreateProject(t.Context(), "example-owner/example-repo")
				require.NoError(t, err)
				h.project = project
				binding := h.mustUpsertBinding(t, true)
				started := time.Now().UTC().Add(-time.Minute).Truncate(time.Millisecond)
				_, claimed, err := h.store.ClaimIssueSyncBinding(t.Context(), binding.ID, "github", started, started.Add(-time.Hour))
				require.NoError(t, err)
				require.True(t, claimed)
				_, err = h.store.RecordIssueSyncError(t.Context(), db.IssueSyncErrorParams{BindingID: binding.ID, StartedAt: started, At: started.Add(time.Second), Error: "example failure"})
				require.NoError(t, err)
			}
			resp, body := postJSON(t, h.server, "/api/v1/ui/github-import", map[string]any{"repository": "example-owner/example-repo", "actor": "user-a"})
			require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
			require.Equal(t, 1, h.runnerRunCount())
		})
	}
}

func TestGitHubImportAmbiguityExplainsBrowserLimitation(t *testing.T) {
	h := newGitHubSyncHandlerHarnessWithFakeRunner(t)
	project, err := h.store.CreateProject(t.Context(), "example-owner/example-repo")
	require.NoError(t, err)
	for i, key := range []string{"github:R_one", "github:R_two"} {
		_, err = h.store.UpsertIssueSyncBinding(t.Context(), db.UpsertIssueSyncBindingParams{ProjectID: project.ID, Provider: "github", SourceKey: key, RemoteID: strings.TrimPrefix(key, "github:"), DisplayName: key, Config: mustDaemonGitHubSyncConfig(t, "github.com", "example-owner", "example-repo", 12345), IntervalSeconds: 300, AddSource: i > 0})
		require.NoError(t, err)
	}
	resp, body := postJSON(t, h.server, "/api/v1/ui/github-import", map[string]any{"repository": "example-owner/example-repo", "actor": "user-a"})
	envelope := assertAPIError(t, resp.StatusCode, body, http.StatusConflict, "issue_sync_source_ambiguous")
	require.Contains(t, envelope.Error.Message, "CLI or HTTP API")
	require.NotContains(t, envelope.Error.Message, "upgrade")
	// The verified repository identifies an existing failed binding among siblings.
	h.fetcher.repo.NodeID = "R_one"
	first, err := h.store.IssueSyncBindingBySource(t.Context(), project.ID, "github", "github:R_one")
	require.NoError(t, err)
	started := time.Now().UTC().Add(-time.Minute).Truncate(time.Millisecond)
	_, claimed, err := h.store.ClaimIssueSyncBinding(t.Context(), first.ID, "github", started, started.Add(-time.Hour))
	require.NoError(t, err)
	require.True(t, claimed)
	_, err = h.store.RecordIssueSyncError(t.Context(), db.IssueSyncErrorParams{BindingID: first.ID, StartedAt: started, At: started.Add(time.Second), Error: "synthetic failure"})
	require.NoError(t, err)
	h.runnerResult.Binding = first
	resp, body = postJSON(t, h.server, "/api/v1/ui/github-import", map[string]any{"repository": "example-owner/example-repo", "actor": "user-a"})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	require.Equal(t, []int64{first.ID}, h.runnerBindingIDs())
	// Node IDs alone do not identify a repository across GitHub hosts.
	_, err = h.store.UpsertIssueSyncBinding(t.Context(), db.UpsertIssueSyncBindingParams{
		ProjectID: project.ID, Provider: "github", SourceKey: first.SourceKey, RemoteID: first.RemoteID,
		DisplayName: first.DisplayName, Config: mustDaemonGitHubSyncConfig(t, "enterprise.example", "example-owner", "example-repo", 12345), IntervalSeconds: 300,
	})
	require.NoError(t, err)
	resp, body = postJSON(t, h.server, "/api/v1/ui/github-import", map[string]any{"repository": "example-owner/example-repo", "actor": "user-a"})
	assertAPIError(t, resp.StatusCode, body, http.StatusConflict, "issue_sync_source_ambiguous")
	require.Equal(t, []int64{first.ID}, h.runnerBindingIDs())
}

func TestGitHubImportReenablesQualifiedPublicSource(t *testing.T) {
	h := newGitHubSyncHandlerHarnessWithFakeRunner(t)
	project, err := h.store.CreateProject(t.Context(), "example-owner/example-repo")
	require.NoError(t, err)
	h.fetcher.repo.NodeID = "R_one"
	params := db.UpsertIssueSyncBindingParams{
		ProjectID: project.ID, Provider: "github", SourceKey: "github:R_one", RemoteID: "R_one",
		DisplayName: "example", Config: mustDaemonGitHubSyncConfig(t, "enterprise.example", "example-owner", "example-repo", 12345), IntervalSeconds: 300,
	}
	legacy, err := h.store.UpsertIssueSyncBinding(t.Context(), params)
	require.NoError(t, err)
	params.SourceKey, params.AddSource = "github:github.com:R_one", true
	params.Config = mustDaemonGitHubSyncConfig(t, "github.com", "example-owner", "example-repo", 12345)
	public, err := h.store.UpsertIssueSyncBinding(t.Context(), params)
	require.NoError(t, err)
	_, err = h.store.DisableIssueSyncBindingByID(t.Context(), public.ID)
	require.NoError(t, err)
	resp, body := postJSON(t, h.server, "/api/v1/ui/github-import", map[string]any{"repository": "example-owner/example-repo", "actor": "user-a"})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	got, err := h.store.IssueSyncBindingByID(t.Context(), public.ID)
	require.NoError(t, err)
	require.True(t, got.Enabled)
	got, err = h.store.IssueSyncBindingByID(t.Context(), legacy.ID)
	require.NoError(t, err)
	require.Equal(t, legacy, got)
}

func TestGitHubImportRejectsSoleLegacyOtherHost(t *testing.T) {
	h := newGitHubSyncHandlerHarnessWithFakeRunner(t)
	project, err := h.store.CreateProject(t.Context(), "example-owner/example-repo")
	require.NoError(t, err)
	h.fetcher.repo.NodeID = "R_one"
	_, err = h.store.UpsertIssueSyncBinding(t.Context(), db.UpsertIssueSyncBindingParams{
		ProjectID: project.ID, Provider: "github", SourceKey: "github:R_one", RemoteID: "R_one",
		DisplayName: "example", Config: mustDaemonGitHubSyncConfig(t, "enterprise.example", "example-owner", "example-repo", 12345), IntervalSeconds: 300,
	})
	require.NoError(t, err)
	resp, body := postJSON(t, h.server, "/api/v1/ui/github-import", map[string]any{"repository": "example-owner/example-repo", "actor": "user-a"})
	require.Equal(t, http.StatusConflict, resp.StatusCode, string(body))
	require.Empty(t, h.runnerBindingIDs())
}

func TestGitHubImportInitialSyncDoesNotWakeWorker(t *testing.T) {
	h := newGitHubSyncHandlerHarness(t)
	wakes := 0
	var claimErr error
	server := startTestServer(t, daemon.ServerConfig{DB: h.store, GitHubSyncFetcher: h.fetcher, GitHubSyncWake: func() {
		wakes++
		project, err := h.store.ProjectByName(t.Context(), "example-owner/example-repo")
		if err != nil {
			claimErr = err
			return
		}
		binding, err := syncfixture.SingleIssueSyncBinding(t.Context(), h.store, project.ID)
		if err != nil {
			claimErr = err
			return
		}
		now := time.Now().UTC()
		_, _, claimErr = h.store.ClaimIssueSyncBinding(t.Context(), binding.ID, "github", now, now.Add(-time.Hour))
	}})
	resp, body := postJSON(t, server, "/api/v1/ui/github-import", map[string]any{"repository": "example-owner/example-repo", "actor": "user-a"})
	require.NoError(t, claimErr)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	require.Zero(t, wakes)
	require.Equal(t, 1, h.fetcher.issueCalls)
}

func TestGitHubImportWebLocal(t *testing.T) {
	h := newGitHubSyncHandlerHarness(t)
	const origin = "http://127.0.0.1:27123"
	manager, err := daemon.NewWebSessionManager(daemon.WebSessionManagerConfig{Origin: origin, InstanceID: "githubimport", Writable: true, Updates: "sse", DB: h.store})
	require.NoError(t, err)
	issued, err := manager.IssueSession(daemon.Principal{Kind: daemon.PrincipalWebLocal}, "/kata")
	require.NoError(t, err)
	server := daemon.NewServer(daemon.ServerConfig{DB: h.store, WebSessions: manager, GitHubSyncFetcher: h.fetcher, GitHubSyncWake: h.wake})
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	handler, err := server.HandlerFor(daemon.ListenerPolicy{Kind: daemon.ListenerBrowser, Origin: origin, RequireBrowserSession: true, AllowLocalSession: true})
	require.NoError(t, err)
	request := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, origin+"/api/v1/ui/github-import", strings.NewReader(body))
		req.RemoteAddr = "127.0.0.1:40123"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", origin)
		req.Header.Set("X-Kata-Web-Session", issued.Session)
		req.Header.Set("X-Kata-CSRF", issued.CSRF)
		req.AddCookie(manager.Cookie(issued.Cookie))
		req = req.WithContext(context.WithValue(req.Context(), http.LocalAddrContextKey, net.Addr(&net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 27123})))
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		return response
	}
	response := request(`{"repository":"invalid","actor":"user-a"}`)
	require.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
	h.fetcher.repositoryErr = errors.New("no GitHub credentials; run gh auth login")
	response = request(`{"repository":"example-owner/example-repo","actor":"user-a"}`)
	require.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
	_, err = h.store.ProjectByName(t.Context(), "example-owner/example-repo")
	require.ErrorIs(t, err, db.ErrNotFound)
	h.fetcher.repositoryErr = errors.New("GitHub repository not found")
	response = request(`{"repository":"example-owner/example-repo","actor":"user-a"}`)
	require.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
	_, err = h.store.ProjectByName(t.Context(), "example-owner/example-repo")
	require.ErrorIs(t, err, db.ErrNotFound)
	h.fetcher.repositoryErr = nil
	h.fetcher.issuesErr = errors.New("example issue fetch failure")
	response = request(`{"repository":"example-owner/example-repo","actor":"user-a"}`)
	require.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), "example issue fetch failure")
	h.fetcher.issuesErr = nil
	response = request(`{"repository":"example-owner/example-repo","actor":"user-a"}`)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	project, err := h.store.ProjectByName(t.Context(), "example-owner/example-repo")
	require.NoError(t, err)
	binding, err := syncfixture.SingleIssueSyncBinding(t.Context(), h.store, project.ID)
	require.NoError(t, err)
	require.Equal(t, 300, binding.IntervalSeconds)
	mode, err := db.IssueStatusMode(binding.Config)
	require.NoError(t, err)
	require.Equal(t, "one-way", mode)
	require.Zero(t, h.wakeCount())
	status, err := syncfixture.SingleIssueSyncStatus(t.Context(), h.store, project.ID)
	require.NoError(t, err)
	require.NotNil(t, status.LastSuccessAt)
	require.Equal(t, 2, h.fetcher.issueCalls)
	response = request(`{"repository":"example-owner/example-repo","actor":"user-a"}`)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Zero(t, h.wakeCount())
	require.Equal(t, 2, h.fetcher.issueCalls)
	binding, err = syncfixture.SingleIssueSyncBinding(t.Context(), h.store, project.ID)
	require.NoError(t, err)
	_, err = syncfixture.DisableSingleIssueSyncBinding(t.Context(), h.store, project.ID)
	require.NoError(t, err)
	response = request(`{"repository":"example-owner/example-repo","actor":"user-a"}`)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	reenabled, err := syncfixture.SingleIssueSyncBinding(t.Context(), h.store, project.ID)
	require.NoError(t, err)
	require.True(t, reenabled.Enabled)
	require.Equal(t, 1, h.wakeCount())
	require.Equal(t, binding.IntervalSeconds, reenabled.IntervalSeconds)
	require.Equal(t, binding.LastCursorAt, reenabled.LastCursorAt)
	config, err := githubsync.DecodeConfig(reenabled.Config)
	require.NoError(t, err)
	config.StatusSync = "two-way"
	twoWayConfig, err := githubsync.EncodeConfig(config)
	require.NoError(t, err)
	twoWay, err := h.store.UpsertIssueSyncBinding(t.Context(), db.UpsertIssueSyncBindingParams{
		ProjectID: project.ID, Provider: reenabled.Provider, SourceKey: reenabled.SourceKey, RemoteID: reenabled.RemoteID,
		DisplayName: reenabled.DisplayName, Config: twoWayConfig, IntervalSeconds: reenabled.IntervalSeconds,
	})
	require.NoError(t, err)
	wakes := h.wakeCount()
	response = request(`{"repository":"example-owner/example-repo","actor":"user-a"}`)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	unchanged, err := syncfixture.SingleIssueSyncBinding(t.Context(), h.store, project.ID)
	require.NoError(t, err)
	require.Equal(t, twoWay, unchanged)
	require.Equal(t, wakes, h.wakeCount())
	_, err = syncfixture.DisableSingleIssueSyncBinding(t.Context(), h.store, project.ID)
	require.NoError(t, err)
	response = request(`{"repository":"example-owner/example-repo","actor":"user-a"}`)
	require.Equal(t, http.StatusConflict, response.Code, response.Body.String())
	disabled, err := syncfixture.SingleIssueSyncBinding(t.Context(), h.store, project.ID)
	require.NoError(t, err)
	require.False(t, disabled.Enabled)
	twoWay, err = h.store.UpsertIssueSyncBinding(t.Context(), db.UpsertIssueSyncBindingParams{
		ProjectID: project.ID, Provider: twoWay.Provider, SourceKey: twoWay.SourceKey, RemoteID: twoWay.RemoteID,
		DisplayName: twoWay.DisplayName, Config: twoWay.Config, IntervalSeconds: twoWay.IntervalSeconds,
	})
	require.NoError(t, err)
	require.True(t, twoWay.Enabled)
	h.fetcher.repo.NodeID = "R_other"
	response = request(`{"repository":"example-owner/example-repo","actor":"user-a"}`)
	require.Equal(t, http.StatusConflict, response.Code, response.Body.String())
}

func TestGitHubSyncHandlers_EnableValidatesStoresStableSourceAndWakesRunner(t *testing.T) {
	h := newGitHubSyncHandlerHarness(t)
	h.fetcher.repo = githubsync.Repository{
		NodeID:   "R_exampleNode",
		ID:       12345,
		FullName: "example-owner/example-repo-renamed",
	}
	sub := h.broadcaster.Subscribe(daemon.SubFilter{ProjectID: h.project.ID})
	defer sub.Unsub()

	resp, body := postJSON(t, h.server, githubSyncEndpoint(h.project.ID, "enable"), map[string]any{
		"config": map[string]any{
			"owner": "example-owner",
			"repo":  "example-repo",
		},
		"interval_seconds": 120,
	})
	require.Equalf(t, http.StatusOK, resp.StatusCode, "enable: %s", string(body))

	var out issueSyncResponseBody
	decodeJSON(t, body, &out)
	require.NotNil(t, out.Binding)
	assert.Equal(t, h.project.ID, out.Binding.ProjectID)
	assert.Equal(t, "github", out.Binding.Provider)
	assert.Equal(t, "R_exampleNode", out.Binding.RemoteID)
	assert.Equal(t, "example-owner/example-repo-renamed", out.Binding.DisplayName)
	assert.Equal(t, "github:R_exampleNode", out.Binding.SourceKey)
	assert.Equal(t, map[string]any{
		"host":         "github.com",
		"owner":        "example-owner",
		"repo":         "example-repo-renamed",
		"repo_id":      float64(12345),
		"title_prefix": true,
	}, out.Binding.Config)
	assert.True(t, out.Binding.Enabled)
	assert.Equal(t, 120, out.Binding.IntervalSeconds)
	assert.Equal(t, "enabled", out.Status.State)
	assert.True(t, out.Status.Enabled)
	assert.Equal(t, out.Binding.ID, out.Status.BindingID)
	assert.Equal(t, 1, h.fetcher.repositoryCalls)
	assert.Equal(t, []fakeRepositoryCall{{
		host:  "github.com",
		owner: "example-owner",
		repo:  "example-repo",
	}}, h.fetcher.repositoryCallLog)
	assert.Equal(t, 1, h.wakeCount())

	stored, err := syncfixture.SingleIssueSyncBinding(t.Context(), h.store, h.project.ID)
	require.NoError(t, err)
	assert.Equal(t, out.Binding.SourceKey, stored.SourceKey)
	assert.Equal(t, "github", stored.Provider)
	assert.Equal(t, out.Binding.RemoteID, stored.RemoteID)
	assert.Equal(t, out.Binding.DisplayName, stored.DisplayName)
	assert.JSONEq(t, `{"host":"github.com","owner":"example-owner","repo":"example-repo-renamed","repo_id":12345,"title_prefix":true}`, string(stored.Config))
	assertNoReceive(t, sub.Ch, 50*time.Millisecond, "enable should not broadcast normal events") //nolint:kennlint // deadlinetest: bounded absence checks that enable should not broadcast normal events
	assert.Empty(t, h.hooks.snapshot(), "enable should not enqueue hook events")
}

func TestIssueSyncHandlers_EnableGitHubUsesProviderNeutralContract(t *testing.T) {
	h := newGitHubSyncHandlerHarness(t)
	h.fetcher.repo = githubsync.Repository{
		NodeID:   "R_exampleNode",
		ID:       12345,
		FullName: "example-owner/example-repo-renamed",
	}

	resp, body := postJSON(t, h.server, issueSyncEndpoint(h.project.ID, "github", "enable"), map[string]any{
		"config": map[string]any{
			"owner": "example-owner",
			"repo":  "example-repo",
		},
		"interval_seconds": 120,
	})
	require.Equalf(t, http.StatusOK, resp.StatusCode, "enable: %s", string(body))

	var out issueSyncResponseBody
	decodeJSON(t, body, &out)
	require.NotNil(t, out.Binding)
	assert.Equal(t, h.project.ID, out.Binding.ProjectID)
	assert.Equal(t, "github", out.Binding.Provider)
	assert.Equal(t, "github:R_exampleNode", out.Binding.SourceKey)
	assert.Equal(t, "R_exampleNode", out.Binding.RemoteID)
	assert.Equal(t, "example-owner/example-repo-renamed", out.Binding.DisplayName)
	assert.Equal(t, map[string]any{
		"host":         "github.com",
		"owner":        "example-owner",
		"repo":         "example-repo-renamed",
		"repo_id":      float64(12345),
		"title_prefix": true,
	}, out.Binding.Config)
	assert.True(t, out.Binding.Enabled)
	assert.Equal(t, 120, out.Binding.IntervalSeconds)
	assert.Equal(t, "enabled", out.Status.State)
	assert.True(t, out.Status.Enabled)
	assert.Equal(t, out.Binding.ID, out.Status.BindingID)
	assert.NotContains(t, string(body), "repo_node_id")
}

func TestGitHubSyncHandlers_EnableValidationErrors(t *testing.T) {
	t.Run("requires owner before fetching", func(t *testing.T) {
		h := newGitHubSyncHandlerHarness(t)
		resp, body := postJSON(t, h.server, githubSyncEndpoint(h.project.ID, "enable"), map[string]any{
			"config": map[string]any{"repo": "example-repo"},
		})
		assertAPIError(t, resp.StatusCode, body, http.StatusBadRequest, "validation")
		assert.Equal(t, 0, h.fetcher.repositoryCalls)
		assert.Equal(t, 0, h.wakeCount())
	})

	t.Run("maps fetcher failure to redacted validation error", func(t *testing.T) {
		h := newGitHubSyncHandlerHarness(t)
		h.fetcher.repositoryErr = errors.New("GitHub API failed: token [redacted] cannot access repository")

		resp, body := postJSON(t, h.server, githubSyncEndpoint(h.project.ID, "enable"), map[string]any{
			"config": map[string]any{
				"owner": "example-owner",
				"repo":  "example-repo",
			},
		})
		assertAPIError(t, resp.StatusCode, body, http.StatusBadRequest, "validation")
		assert.Contains(t, string(body), "[redacted]")
		assert.NotContains(t, string(body), "ghp_")
		assert.Equal(t, 1, h.fetcher.repositoryCalls)
		assert.Equal(t, 0, h.wakeCount())
	})
}

func TestGitHubSyncHandlers_EnableAllowsFederationHub(t *testing.T) {
	h := newGitHubSyncHandlerHarness(t)
	_, err := h.store.EnableProjectFederation(t.Context(), h.project.ID, "tester")
	require.NoError(t, err)

	resp, body := postJSON(t, h.server, githubSyncEndpoint(h.project.ID, "enable"), map[string]any{
		"config": map[string]any{
			"owner": "example-owner",
			"repo":  "example-repo",
		},
	})
	require.Equalf(t, http.StatusOK, resp.StatusCode, "enable: %s", string(body))

	var out issueSyncResponseBody
	decodeJSON(t, body, &out)
	require.NotNil(t, out.Binding)
	assert.Equal(t, "github", out.Binding.Provider)
	assert.True(t, out.Binding.Enabled)
	assert.Equal(t, "enabled", out.Status.State)
	assert.Equal(t, 1, h.fetcher.repositoryCalls, "enable validates repository before storing")
	assert.Equal(t, 1, h.wakeCount())
}

func TestGitHubSyncHandlers_EnableRejectsFederationSpoke(t *testing.T) {
	h := newGitHubSyncHandlerHarness(t)
	_, err := h.store.UpsertFederationBinding(t.Context(), db.FederationBinding{
		ProjectID:            h.project.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:7373",
		HubProjectID:         42,
		HubProjectUID:        h.project.UID,
		ReplayHorizonEventID: 1,
		Enabled:              true,
	})
	require.NoError(t, err)

	resp, body := postJSON(t, h.server, githubSyncEndpoint(h.project.ID, "enable"), map[string]any{
		"config": map[string]any{
			"owner": "example-owner",
			"repo":  "example-repo",
		},
	})
	assertAPIError(t, resp.StatusCode, body, http.StatusConflict, "issue_sync_federation_conflict")
	assert.Contains(t, string(body), "federation spoke")
	assert.Contains(t, string(body), "hub project")
	assert.Contains(t, string(body), "project is a federation spoke; enable GitHub sync on the hub project so federation can replicate GitHub issues to spokes")
	assert.Equal(t, 1, h.fetcher.repositoryCalls, "enable validates repository before storing")
	assert.Equal(t, 0, h.wakeCount())
}

func TestGitHubSyncHandlers_DisableDisablesWithoutDeleting(t *testing.T) {
	h := newGitHubSyncHandlerHarness(t)
	binding := h.mustUpsertBinding(t, true)

	resp, body := postJSON(t, h.server, githubSyncEndpoint(h.project.ID, "disable"), map[string]any{})
	require.Equalf(t, http.StatusOK, resp.StatusCode, "disable: %s", string(body))

	var out issueSyncResponseBody
	decodeJSON(t, body, &out)
	require.NotNil(t, out.Binding)
	assert.Equal(t, binding.ID, out.Binding.ID)
	assert.False(t, out.Binding.Enabled)
	assert.Equal(t, "disabled", out.Status.State)
	assert.False(t, out.Status.Enabled)

	stored, err := syncfixture.SingleIssueSyncBinding(t.Context(), h.store, h.project.ID)
	require.NoError(t, err)
	assert.Equal(t, binding.ID, stored.ID)
	assert.False(t, stored.Enabled)
}

func TestGitHubSyncHandlers_StatusReturnsDisabledAndMissingStates(t *testing.T) {
	t.Run("disabled binding remains readable", func(t *testing.T) {
		h := newGitHubSyncHandlerHarness(t)
		binding := h.mustUpsertBinding(t, true)
		_, err := syncfixture.DisableSingleIssueSyncBinding(t.Context(), h.store, h.project.ID)
		require.NoError(t, err)

		resp, body := getStatusBody(t, h.server, githubSyncEndpoint(h.project.ID, "status"))
		require.Equalf(t, http.StatusOK, resp.StatusCode, "status: %s", string(body))

		var out issueSyncResponseBody
		decodeJSON(t, body, &out)
		require.NotNil(t, out.Binding)
		assert.Equal(t, binding.ID, out.Binding.ID)
		assert.False(t, out.Binding.Enabled)
		assert.Equal(t, "disabled", out.Status.State)
		assert.False(t, out.Status.Enabled)
	})

	t.Run("missing binding reports not enabled", func(t *testing.T) {
		h := newGitHubSyncHandlerHarness(t)

		resp, body := getStatusBody(t, h.server, githubSyncEndpoint(h.project.ID, "status"))
		require.Equalf(t, http.StatusOK, resp.StatusCode, "status: %s", string(body))

		var out issueSyncResponseBody
		decodeJSON(t, body, &out)
		assert.Nil(t, out.Binding)
		assert.Equal(t, h.project.ID, out.Status.ProjectID)
		assert.Equal(t, int64(0), out.Status.BindingID)
		assert.Equal(t, "not_enabled", out.Status.State)
		assert.False(t, out.Status.Enabled)
	})
}

func TestGitHubSyncHandlers_OnceRunsSyncAndBroadcastsImportEvents(t *testing.T) {
	h := newGitHubSyncHandlerHarness(t)
	h.fetcher.repo = githubsync.Repository{
		NodeID:   "R_exampleNode",
		ID:       12345,
		FullName: "example-owner/example-repo",
	}
	createdAt := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	updatedAt := createdAt.Add(time.Minute)
	h.fetcher.issues = []githubsync.Issue{{
		ID:        1001,
		NodeID:    "I_exampleIssue",
		Number:    7,
		Comments:  1,
		HTMLURL:   "https://github.com/example-owner/example-repo/issues/7",
		Title:     "Imported issue",
		Body:      "issue body",
		State:     "open",
		User:      &githubsync.User{Login: "example-author"},
		CreatedAt: &createdAt,
		UpdatedAt: &updatedAt,
	}}
	h.fetcher.comments = map[int][]githubsync.Comment{
		7: {{
			ID:        2001,
			NodeID:    "IC_exampleComment",
			Body:      "comment body",
			User:      &githubsync.User{Login: "example-commenter"},
			CreatedAt: &updatedAt,
		}},
	}
	h.mustUpsertBinding(t, true)
	sub := h.broadcaster.Subscribe(daemon.SubFilter{ProjectID: h.project.ID})
	defer sub.Unsub()

	resp, body := postJSON(t, h.server, githubSyncEndpoint(h.project.ID, "once"), map[string]any{})
	require.Equalf(t, http.StatusOK, resp.StatusCode, "once: %s", string(body))

	var out runIssueSyncOnceResponseBody
	decodeJSON(t, body, &out)
	require.NotNil(t, out.Binding)
	assert.Equal(t, "enabled", out.Status.State)
	assert.Equal(t, 1, out.Import.Created)
	assert.Equal(t, 1, out.Import.Comments)
	assert.Equal(t, 1, h.fetcher.issueCalls)
	assert.Equal(t, 1, h.fetcher.commentCalls)

	first := receiveMsg(t, sub.Ch, time.Second, "issue import broadcast")
	second := receiveMsg(t, sub.Ch, time.Second, "comment import broadcast")
	assert.Equal(t, []string{"issue.created", "issue.commented"}, []string{first.Event.Type, second.Event.Type})
	assert.Equal(t, []string{"github-sync", "github-sync"}, []string{first.Event.Actor, second.Event.Actor})

	hookEvents := h.hooks.snapshot()
	require.Len(t, hookEvents, 2)
	assert.Equal(t, []string{"issue.created", "issue.commented"}, []string{hookEvents[0].Type, hookEvents[1].Type})
	assert.Equal(t, []string{"github-sync", "github-sync"}, []string{hookEvents[0].Actor, hookEvents[1].Actor})
}

func TestGitHubSyncHandlers_OnceReturnsImportResultForBlockedStatusWarnings(t *testing.T) {
	for _, tt := range []struct {
		name       string
		runErr     error
		wantStatus int
	}{
		{
			name:       "blocked status warning preserves partial success",
			runErr:     &issuesync.StatusError{Message: "status read blocked", Blocked: true},
			wantStatus: http.StatusOK,
		},
		{
			name:       "ambiguous status failure remains fatal",
			runErr:     &issuesync.StatusError{Message: "status write outcome is ambiguous", Blocked: true, Ambiguous: true},
			wantStatus: http.StatusInternalServerError,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newGitHubSyncHandlerHarnessWithFakeRunner(t)
			binding := h.mustUpsertBinding(t, true)
			h.runnerResult = githubsync.RunResult{
				Binding: binding,
				Status: db.IssueSyncStatus{
					BindingID: binding.ID,
					ProjectID: binding.ProjectID,
					LastError: "status read blocked",
				},
				Import: db.ImportBatchResult{Created: 2, Updated: 1, Unchanged: 3, Comments: 4},
			}
			h.runnerErr = tt.runErr

			resp, body := postJSON(t, h.server, githubSyncEndpoint(h.project.ID, "once"), map[string]any{})
			require.Equalf(t, tt.wantStatus, resp.StatusCode, "once: %s", string(body))
			if tt.wantStatus != http.StatusOK {
				return
			}

			var out runIssueSyncOnceResponseBody
			decodeJSON(t, body, &out)
			assert.Equal(t, 2, out.Import.Created)
			assert.Equal(t, 1, out.Import.Updated)
			assert.Equal(t, 3, out.Import.Unchanged)
			assert.Equal(t, 4, out.Import.Comments)
			assert.Equal(t, "status read blocked", out.Status.LastError)
		})
	}
}

func TestGitHubSyncHandlers_OnceFallbackUsesHTTPFetcher(t *testing.T) {
	var captured config.GitHubSyncConfig
	tokenEnv := "EXAMPLE_" + "GITHUB_TOKEN"
	h := newGitHubSyncHandlerHarnessWithOpts(t, gitHubSyncHarnessOpts{
		fakeRunner:  true,
		omitFetcher: true,
		syncConfig:  config.GitHubSyncConfig{TokenEnv: tokenEnv},
		fetcherFactory: func(cfg config.GitHubSyncConfig) githubsync.Fetcher {
			captured = cfg
			return githubsync.NewHTTPFetcher(githubsync.HTTPFetcherConfig{})
		},
	})
	h.mustUpsertBinding(t, true)

	resp, _ := postJSON(t, h.server, githubSyncEndpoint(h.project.ID, "once"), map[string]any{})

	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	assert.Equal(t, 1, h.runnerRunCount())
	assert.Equal(t, tokenEnv, captured.TokenEnv)
	require.IsType(t, &githubsync.HTTPFetcher{}, h.runnerFetcher)
}

func TestGitHubSyncHandlers_OnceRejectsMissingAndDisabledBindings(t *testing.T) {
	t.Run("missing binding", func(t *testing.T) {
		h := newGitHubSyncHandlerHarnessWithFakeRunner(t)

		resp, body := postJSON(t, h.server, githubSyncEndpoint(h.project.ID, "once"), map[string]any{})
		assertAPIError(t, resp.StatusCode, body, http.StatusBadRequest, "validation")
		assert.Equal(t, 0, h.runnerRunCount())
	})

	t.Run("disabled binding", func(t *testing.T) {
		h := newGitHubSyncHandlerHarnessWithFakeRunner(t)
		h.mustUpsertBinding(t, false)

		resp, body := postJSON(t, h.server, githubSyncEndpoint(h.project.ID, "once"), map[string]any{})
		assertAPIError(t, resp.StatusCode, body, http.StatusBadRequest, "validation")
		assert.Equal(t, 0, h.runnerRunCount())
	})
}

// TestGitHubSyncHandlers_MutationsRejectUnattributedTrustedProxy locks the
// write-attribution guard on the three mutating routes: on a trusted listener
// that omits the actor header the principal is PrincipalTrustedProxyAbsent, so
// enable/disable/once must fail with 400 actor_header_required before touching
// the fetcher, the wake channel, or the runner.
func TestGitHubSyncHandlers_MutationsRejectUnattributedTrustedProxy(t *testing.T) {
	t.Run("enable", func(t *testing.T) {
		h := newGitHubSyncHandlerHarnessWithOpts(t, gitHubSyncHarnessOpts{trustedActorHeader: "X-Kata-Actor"})
		resp, body := postJSON(t, h.server, githubSyncEndpoint(h.project.ID, "enable"), map[string]any{
			"config": map[string]any{
				"owner": "example-owner",
				"repo":  "example-repo",
			},
		})
		assertAPIError(t, resp.StatusCode, body, http.StatusBadRequest, "actor_header_required")
		assert.Equal(t, 0, h.fetcher.repositoryCalls)
		assert.Equal(t, 0, h.wakeCount())
	})

	t.Run("disable", func(t *testing.T) {
		h := newGitHubSyncHandlerHarnessWithOpts(t, gitHubSyncHarnessOpts{trustedActorHeader: "X-Kata-Actor"})
		binding := h.mustUpsertBinding(t, true)

		resp, body := postJSON(t, h.server, githubSyncEndpoint(h.project.ID, "disable"), map[string]any{})
		assertAPIError(t, resp.StatusCode, body, http.StatusBadRequest, "actor_header_required")

		stored, err := syncfixture.SingleIssueSyncBinding(t.Context(), h.store, h.project.ID)
		require.NoError(t, err)
		assert.Equal(t, binding.ID, stored.ID)
		assert.True(t, stored.Enabled, "rejected disable must not flip the binding")
	})

	t.Run("once", func(t *testing.T) {
		h := newGitHubSyncHandlerHarnessWithOpts(t, gitHubSyncHarnessOpts{
			fakeRunner:         true,
			trustedActorHeader: "X-Kata-Actor",
		})
		h.mustUpsertBinding(t, true)

		resp, body := postJSON(t, h.server, githubSyncEndpoint(h.project.ID, "once"), map[string]any{})
		assertAPIError(t, resp.StatusCode, body, http.StatusBadRequest, "actor_header_required")
		assert.Equal(t, 0, h.runnerRunCount())
	})
}

type gitHubSyncHandlerHarness struct {
	server        *httptest.Server
	store         db.Storage
	project       db.Project
	fetcher       *fakeGitHubSyncFetcher
	broadcaster   *daemon.EventBroadcaster
	hooks         *recordingSink
	mu            sync.Mutex
	wakes         int
	runnerRuns    int
	runnerFetcher githubsync.Fetcher
	runnerResult  githubsync.RunResult
	runnerErr     error
	runnerIDs     []int64
}

type gitHubSyncHarnessOpts struct {
	progress   *githubsync.ProgressTracker
	fakeRunner bool
	// trustedActorHeader, when set, runs the server in trusted-proxy mode on
	// an allowlisted loopback listener so tests can exercise the
	// write-attribution guard by omitting the actor header.
	trustedActorHeader string
	omitFetcher        bool
	syncConfig         config.GitHubSyncConfig
	fetcherFactory     func(config.GitHubSyncConfig) githubsync.Fetcher
}

func newGitHubSyncHandlerHarness(t *testing.T) *gitHubSyncHandlerHarness {
	t.Helper()
	return newGitHubSyncHandlerHarnessWithOpts(t, gitHubSyncHarnessOpts{})
}

func newGitHubSyncHandlerHarnessWithFakeRunner(t *testing.T) *gitHubSyncHandlerHarness {
	t.Helper()
	return newGitHubSyncHandlerHarnessWithOpts(t, gitHubSyncHarnessOpts{fakeRunner: true})
}

func newGitHubSyncHandlerHarnessWithOpts(t *testing.T, opts gitHubSyncHarnessOpts) *gitHubSyncHandlerHarness {
	t.Helper()
	d := openTestDB(t)
	project, err := d.db.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	h := &gitHubSyncHandlerHarness{
		store:       d.db,
		project:     project,
		fetcher:     &fakeGitHubSyncFetcher{},
		broadcaster: daemon.NewEventBroadcaster(),
		hooks:       &recordingSink{},
	}
	h.fetcher.repo = githubsync.Repository{
		NodeID:   "R_exampleNode",
		ID:       12345,
		FullName: "example-owner/example-repo",
	}
	cfg := daemon.ServerConfig{
		GitHubSyncProgress:       opts.progress,
		DB:                       d.db,
		StartedAt:                d.now,
		Broadcaster:              h.broadcaster,
		Hooks:                    h.hooks,
		GitHubSyncWake:           h.wake,
		GitHubSyncConfig:         opts.syncConfig,
		GitHubSyncFetcherFactory: opts.fetcherFactory,
		GitHubSyncRunnerFactory: func(cfg daemon.GitHubSyncRunnerConfig) daemon.GitHubSyncRunner {
			h.mu.Lock()
			h.runnerFetcher = cfg.Fetcher
			h.mu.Unlock()
			if opts.fakeRunner {
				return fakeGitHubSyncRunner{h: h}
			}
			return daemon.NewDefaultGitHubSyncRunner(cfg)
		},
	}
	if !opts.omitFetcher {
		cfg.GitHubSyncFetcher = h.fetcher
	}
	if opts.trustedActorHeader != "" {
		h.server = startGitHubSyncTrustedProxyServer(t, cfg, opts.trustedActorHeader)
	} else {
		h.server = startTestServer(t, cfg)
	}
	return h
}

// startGitHubSyncTrustedProxyServer pre-binds a loopback listener and names it
// in the trusted-proxy allowlist so the server treats requests on it as
// trusted-proxy traffic. Requests that omit the actor header land in
// PrincipalTrustedProxyAbsent, which the write-attribution guard must reject.
func startGitHubSyncTrustedProxyServer(t *testing.T, cfg daemon.ServerConfig, headerName string) *httptest.Server {
	t.Helper()
	l, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	cfg.Auth = config.AuthConfig{
		Proxy: config.ProxyConfig{
			TrustedActorHeader:    headerName,
			TrustedProxyListeners: []string{l.Addr().String()},
		},
	}
	srv := daemon.NewServer(cfg)
	t.Cleanup(func() { _ = srv.Close() })
	ts := httptest.NewUnstartedServer(srv.Handler())
	require.NoError(t, ts.Listener.Close())
	ts.Listener = l
	ts.Start()
	t.Cleanup(ts.Close)
	return ts
}

func (h *gitHubSyncHandlerHarness) wake() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.wakes++
}

func (h *gitHubSyncHandlerHarness) wakeCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.wakes
}

func (h *gitHubSyncHandlerHarness) runnerBindingIDs() []int64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]int64(nil), h.runnerIDs...)
}

func (h *gitHubSyncHandlerHarness) runnerRunCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.runnerRuns
}

func (h *gitHubSyncHandlerHarness) mustUpsertBinding(t *testing.T, enabled bool) db.IssueSyncBinding {
	t.Helper()
	binding, err := h.store.UpsertIssueSyncBinding(t.Context(), db.UpsertIssueSyncBindingParams{
		ProjectID:       h.project.ID,
		Provider:        "github",
		SourceKey:       "github:R_exampleNode",
		RemoteID:        "R_exampleNode",
		DisplayName:     "example-owner/example-repo",
		Config:          mustDaemonGitHubSyncConfig(t, "github.com", "example-owner", "example-repo", 12345),
		IntervalSeconds: 300,
	})
	require.NoError(t, err)
	if !enabled {
		binding, err = syncfixture.DisableSingleIssueSyncBinding(t.Context(), h.store, h.project.ID)
		require.NoError(t, err)
	}
	return binding
}

func mustDaemonGitHubSyncConfig(t testing.TB, host, owner, repo string, repoID int64) []byte {
	t.Helper()
	config, err := githubsync.EncodeConfig(githubsync.Config{
		Host:   host,
		Owner:  owner,
		Repo:   repo,
		RepoID: repoID,
	})
	require.NoError(t, err)
	return config
}

func githubSyncEndpoint(projectID int64, action string) string {
	return issueSyncEndpoint(projectID, "github", action)
}

func issueSyncEndpoint(projectID int64, provider, action string) string {
	return fmt.Sprintf("/api/v1/projects/%d/issue-sync/%s/%s", projectID, provider, action)
}

func decodeJSON(t *testing.T, body []byte, target any) {
	t.Helper()
	require.NoError(t, json.Unmarshal(body, target), string(body))
}

type issueSyncResponseBody struct {
	Binding *issueSyncBindingOut `json:"binding"`
	Status  issueSyncStatusOut   `json:"status"`
}

type issueSyncBindingOut struct {
	ID              int64          `json:"id"`
	ProjectID       int64          `json:"project_id"`
	Provider        string         `json:"provider"`
	SourceKey       string         `json:"source_key"`
	RemoteID        string         `json:"remote_id"`
	DisplayName     string         `json:"display_name"`
	Config          map[string]any `json:"config"`
	Enabled         bool           `json:"enabled"`
	IntervalSeconds int            `json:"interval_seconds"`
}

type issueSyncStatusOut struct {
	Progress *struct {
		Phase string `json:"phase"`
	} `json:"progress"`
	BindingID int64  `json:"binding_id"`
	ProjectID int64  `json:"project_id"`
	Enabled   bool   `json:"enabled"`
	State     string `json:"state"`
	LastError string `json:"last_error"`
}

type runIssueSyncOnceResponseBody struct {
	Binding       *issueSyncBindingOut `json:"binding"`
	Status        issueSyncStatusOut   `json:"status"`
	StatusUpdated int                  `json:"status_updated"`
	Import        struct {
		Created   int `json:"created"`
		Updated   int `json:"updated"`
		Unchanged int `json:"unchanged"`
		Comments  int `json:"comments"`
	} `json:"import"`
}

type fakeRepositoryCall struct {
	host  string
	owner string
	repo  string
}

type fakeGitHubSyncFetcher struct {
	issuesBlocked     chan struct{}
	issuesRelease     chan struct{}
	repo              githubsync.Repository
	repositoryErr     error
	issuesErr         error
	issues            []githubsync.Issue
	comments          map[int][]githubsync.Comment
	repositoryCalls   int
	issueCalls        int
	commentCalls      int
	repositoryCallLog []fakeRepositoryCall
}

func (f *fakeGitHubSyncFetcher) Repository(_ context.Context, host, owner, repo string) (githubsync.Repository, error) {
	f.repositoryCalls++
	f.repositoryCallLog = append(f.repositoryCallLog, fakeRepositoryCall{host: host, owner: owner, repo: repo})
	if f.repositoryErr != nil {
		return githubsync.Repository{}, f.repositoryErr
	}
	return f.repo, nil
}

func (f *fakeGitHubSyncFetcher) Issues(_ context.Context, _ githubsync.Binding, _ *time.Time) ([]githubsync.Issue, error) {
	f.issueCalls++
	if f.issuesBlocked != nil {
		close(f.issuesBlocked)
		<-f.issuesRelease
	}
	return f.issues, f.issuesErr
}

func (f *fakeGitHubSyncFetcher) Comments(_ context.Context, _ githubsync.Binding, issueNumber int) ([]githubsync.Comment, error) {
	f.commentCalls++
	return f.comments[issueNumber], nil
}

func (f *fakeGitHubSyncFetcher) RepositoryComments(_ context.Context, _ githubsync.Binding, _ *time.Time) (map[int][]githubsync.Comment, bool, error) {
	f.commentCalls++
	return f.comments, true, nil
}

func (f *fakeGitHubSyncFetcher) ParentData(_ context.Context, _ githubsync.Binding, _ githubsync.ParentRequest) (githubsync.ParentData, error) {
	return githubsync.ParentData{}, nil
}

type fakeGitHubSyncRunner struct {
	h *gitHubSyncHandlerHarness
}

func (r fakeGitHubSyncRunner) RunOnce(_ context.Context, bindingID int64) (githubsync.RunResult, error) {
	r.h.mu.Lock()
	defer r.h.mu.Unlock()
	r.h.runnerRuns++
	r.h.runnerIDs = append(r.h.runnerIDs, bindingID)
	if r.h.runnerErr == nil && r.h.runnerResult.Binding.ID == 0 {
		return githubsync.RunResult{}, errors.New("fake runner should not run")
	}
	return r.h.runnerResult, r.h.runnerErr
}

func TestGitHubSyncSinceValidatesBeforeNetwork(t *testing.T) {
	for _, value := range []any{"bad", 42, true, []string{"2026-01-01"}} {
		h := newGitHubSyncHandlerHarness(t)
		resp, body := postJSON(t, h.server, githubSyncEndpoint(h.project.ID, "enable"), map[string]any{"config": map[string]any{"owner": "example-owner", "repo": "example-repo", "since": value}})
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode, string(body))
		assert.Zero(t, h.fetcher.repositoryCalls)
	}
	h := newGitHubSyncHandlerHarness(t)
	resp, body := postJSON(t, h.server, githubSyncEndpoint(h.project.ID, "enable"), map[string]any{"config": map[string]any{"owner": "example-owner", "repo": "example-repo", "since": "2026-01-01"}})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	binding, err := syncfixture.SingleIssueSyncBinding(t.Context(), h.store, h.project.ID)
	require.NoError(t, err)
	assert.Contains(t, string(binding.Config), `"since":"2026-01-01T00:00:00Z"`)
}

func TestGitHubSyncSincePreservesOmittedAndClearsExplicitValues(t *testing.T) {
	for _, tt := range []struct {
		name   string
		config map[string]any
		want   string
	}{
		{"omitted", map[string]any{"owner": "example-owner", "repo": "example-repo"}, "2026-01-01T00:00:00Z"},
		{"empty", map[string]any{"owner": "example-owner", "repo": "example-repo", "since": ""}, ""},
		{"null", map[string]any{"owner": "example-owner", "repo": "example-repo", "since": nil}, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newGitHubSyncHandlerHarness(t)
			endpoint := githubSyncEndpoint(h.project.ID, "enable")
			resp, body := postJSON(t, h.server, endpoint, map[string]any{"config": map[string]any{"owner": "example-owner", "repo": "example-repo", "since": "2026-01-01"}})
			require.Equal(t, http.StatusOK, resp.StatusCode, string(body))

			resp, body = postJSON(t, h.server, endpoint, map[string]any{"config": tt.config, "interval": "10m"})
			require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
			binding, err := syncfixture.SingleIssueSyncBinding(t.Context(), h.store, h.project.ID)
			require.NoError(t, err)
			cfg, err := githubsync.DecodeConfig(binding.Config)
			require.NoError(t, err)
			assert.Equal(t, tt.want, cfg.Since)
		})
	}
}

func TestGitHubSyncProgressStatusFencesDurableClaim(t *testing.T) {
	tracker := githubsync.NewProgressTracker()
	h := newGitHubSyncHandlerHarnessWithOpts(t, gitHubSyncHarnessOpts{progress: tracker})
	binding := h.mustUpsertBinding(t, true)
	at := time.Now().UTC().Truncate(time.Millisecond)
	_, claimed, err := h.store.ClaimIssueSyncBinding(t.Context(), binding.ID, "github", at, at.Add(-time.Hour))
	require.NoError(t, err)
	require.True(t, claimed)
	tracker.Begin(binding.ID, at)
	tracker.Update(binding.ID, at, "comments", 2, 10, at)
	_, body := getStatusBody(t, h.server, githubSyncEndpoint(h.project.ID, "status"))
	var out struct {
		Status struct {
			State    string
			Progress *struct {
				Phase     string
				Completed int
				Total     int
			}
		}
	}
	decodeJSON(t, body, &out)
	assert.Equal(t, "running", out.Status.State)
	require.NotNil(t, out.Status.Progress)
	assert.Equal(t, "comments", out.Status.Progress.Phase)
	assert.Equal(t, 2, out.Status.Progress.Completed)
	assert.Equal(t, 10, out.Status.Progress.Total)
	tracker.Begin(binding.ID, at.Add(time.Second))
	_, body = getStatusBody(t, h.server, githubSyncEndpoint(h.project.ID, "status"))
	decodeJSON(t, body, &out)
	// Unmarshal into a fresh object, since absent fields retain old values.
	out.Status.Progress = nil
	decodeJSON(t, body, &out)
	assert.Equal(t, "running", out.Status.State)
	assert.Nil(t, out.Status.Progress)
	_, err = syncfixture.DisableSingleIssueSyncBinding(t.Context(), h.store, h.project.ID)
	require.NoError(t, err)
	_, body = getStatusBody(t, h.server, githubSyncEndpoint(h.project.ID, "status"))
	decodeJSON(t, body, &out)
	assert.Equal(t, "disabled", out.Status.State)
	assert.Nil(t, out.Status.Progress)
}

func TestGitHubSyncProgressVisibleWhileOnceIsFetching(t *testing.T) {
	tracker := githubsync.NewProgressTracker()
	h := newGitHubSyncHandlerHarnessWithOpts(t, gitHubSyncHarnessOpts{progress: tracker})
	binding := h.mustUpsertBinding(t, true)
	h.fetcher.issuesBlocked = make(chan struct{})
	h.fetcher.issuesRelease = make(chan struct{})
	done := make(chan int, 1)
	go func() {
		resp, _ := postJSON(t, h.server, githubSyncEndpoint(h.project.ID, "once"), map[string]any{})
		done <- resp.StatusCode
	}()
	select {
	case <-h.fetcher.issuesBlocked:
	case <-time.After(5 * time.Second):
		t.Fatal("once did not reach issue fetch")
	}
	_, body := getStatusBody(t, h.server, githubSyncEndpoint(h.project.ID, "status"))
	var out struct {
		Status struct {
			State    string
			Progress *struct{ Phase string }
		}
	}
	decodeJSON(t, body, &out)
	assert.Equal(t, "running", out.Status.State)
	require.NotNil(t, out.Status.Progress)
	assert.Equal(t, "issues", out.Status.Progress.Phase)
	close(h.fetcher.issuesRelease)
	assert.Equal(t, http.StatusOK, <-done)
	status, err := syncfixture.SingleIssueSyncStatus(t.Context(), h.store, h.project.ID)
	require.NoError(t, err)
	assert.Nil(t, status.SyncStartedAt)
	assert.Nil(t, tracker.Snapshot(binding.ID, time.Now()))
	_, body = getStatusBody(t, h.server, githubSyncEndpoint(h.project.ID, "status"))
	out.Status.Progress = nil
	decodeJSON(t, body, &out)
	assert.Equal(t, "enabled", out.Status.State)
	assert.Nil(t, out.Status.Progress)
}

func TestGitHubSyncIntervalPresenceCompatibility(t *testing.T) {
	for _, tc := range []struct {
		name    string
		fields  map[string]any
		seconds int
	}{
		{"omitted", nil, 300}, {"zero", map[string]any{"interval_seconds": 0}, 300},
		{"negative", map[string]any{"interval_seconds": -1}, 300},
		{"both forms retain duration precedence", map[string]any{"interval_seconds": 120, "interval": "1m"}, 60},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newGitHubSyncHandlerHarness(t)
			body := map[string]any{"config": map[string]any{"owner": "example-owner", "repo": "example-repo"}}
			maps.Copy(body, tc.fields)
			resp, raw := postJSON(t, h.server, githubSyncEndpoint(h.project.ID, "enable"), body)
			require.Equal(t, 200, resp.StatusCode, string(raw))
			var out issueSyncResponseBody
			decodeJSON(t, raw, &out)
			require.Equal(t, tc.seconds, out.Binding.IntervalSeconds)
		})
	}
}

func TestGitHubImportAddsGitHubBesideAnotherProvider(t *testing.T) {
	h := newGitHubSyncHandlerHarness(t)
	project, err := h.store.CreateProject(t.Context(), "example-owner/example-repo")
	require.NoError(t, err)
	other, err := h.store.UpsertIssueSyncBinding(t.Context(), db.UpsertIssueSyncBindingParams{
		ProjectID: project.ID, Provider: "todoist", SourceKey: "todoist:example/project", RemoteID: "project",
		DisplayName: "Example", Config: []byte(`{}`), IntervalSeconds: 60,
	})
	require.NoError(t, err)
	resp, body := postJSON(t, h.server, "/api/v1/ui/github-import", map[string]any{"repository": "example-owner/example-repo", "actor": "user-a"})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	github, err := h.store.IssueSyncBindingsByProjectProvider(t.Context(), project.ID, "github")
	require.NoError(t, err)
	require.Len(t, github, 1)
	kept, err := h.store.IssueSyncBindingByID(t.Context(), other.ID)
	require.NoError(t, err)
	require.Equal(t, other, kept)
}
