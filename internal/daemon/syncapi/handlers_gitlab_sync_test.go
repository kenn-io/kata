package syncapi_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/gitlabsync"
	"go.kenn.io/kata/internal/issuesync"
)

// lifecycleGitLabFetcher resolves known paths to fixed numeric projects and
// serves one issue. It records every binding scope it is asked to open.
type lifecycleGitLabFetcher struct {
	mu       sync.Mutex
	projects map[string]gitlabsync.Project
	opened   []gitlabsync.Binding
	issues   []gitlabsync.Issue
}

type lifecycleGitLabSession struct {
	f       *lifecycleGitLabFetcher
	binding gitlabsync.Binding
}

func (f *lifecycleGitLabFetcher) ForBinding(_ context.Context, b gitlabsync.Binding) (gitlabsync.Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.opened = append(f.opened, b)
	return &lifecycleGitLabSession{f: f, binding: b}, nil
}

func (s *lifecycleGitLabSession) Project(context.Context) (gitlabsync.Project, error) {
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	for path, p := range s.f.projects {
		if (s.binding.ProjectID > 0 && p.ID == s.binding.ProjectID) || (s.binding.ProjectID == 0 && strings.EqualFold(path, s.binding.ProjectPath)) {
			return p, nil
		}
	}
	return gitlabsync.Project{}, context.DeadlineExceeded
}
func (s *lifecycleGitLabSession) Issues(context.Context, *time.Time) ([]gitlabsync.Issue, error) {
	return s.f.issues, nil
}
func (s *lifecycleGitLabSession) Notes(context.Context, int) ([]gitlabsync.Note, error) {
	return nil, nil
}
func (s *lifecycleGitLabSession) Parents(context.Context, string, []int) (gitlabsync.ParentData, error) {
	return gitlabsync.ParentData{Scan: gitlabsync.ParentScanUnsupported}, nil
}

func (s *lifecycleGitLabSession) ReadStatus(context.Context, gitlabsync.Config, int64, int) (issuesync.StatusObservation, error) {
	return issuesync.StatusObservation{}, &issuesync.StatusError{Message: "fixture has no status", Blocked: true}
}
func (s *lifecycleGitLabSession) ReadStatuses(context.Context, gitlabsync.Config, []gitlabsync.StatusTarget) map[int64]gitlabsync.StatusResult {
	return nil
}
func (s *lifecycleGitLabSession) WriteStatus(context.Context, gitlabsync.Config, int64, int, string, func() error) (issuesync.StatusObservation, error) {
	return issuesync.StatusObservation{}, &issuesync.StatusError{Message: "fixture has no status", Blocked: true}
}
func (s *lifecycleGitLabSession) Locators(context.Context, gitlabsync.Config, int) ([]gitlabsync.StatusTarget, int, error) {
	return nil, 0, nil
}

func TestGitLabSyncLifecycle(t *testing.T) {
	d := daemontest.OpenTestDB(t)
	ctx := t.Context()
	p, err := d.Db.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	at := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	f := &lifecycleGitLabFetcher{
		projects: map[string]gitlabsync.Project{
			"example-group/sub-group/example-project": {ID: 4242, PathWithNamespace: "example-group/sub-group/example-project"},
			"example-group/other-project":             {ID: 77, PathWithNamespace: "example-group/other-project"},
		},
		issues: []gitlabsync.Issue{{ID: 900001, IID: 1, ProjectID: 4242, Title: "Example issue", State: "opened", WebURL: "https://gitlab.com/example-group/sub-group/example-project/-/issues/1", CreatedAt: &at, UpdatedAt: &at}},
	}
	var wakes, otherWakes atomic.Int32
	server := daemontest.StartTestServer(t, httpd.Config{DB: d.Db, StartedAt: d.Now, GitLabSyncFetcher: f, GitLabSyncWake: func() { wakes.Add(1) }, GitHubSyncWake: func() { otherWakes.Add(1) }})
	enable := func(body map[string]any, want int) (issueSyncResponseBody, string) {
		t.Helper()
		resp, raw := daemontest.PostJSON(t, server, issueSyncEndpoint(p.ID, "gitlab", "enable"), body)
		require.Equal(t, want, resp.StatusCode, string(raw))
		var out issueSyncResponseBody
		if want == 200 {
			decodeJSON(t, raw, &out)
		}
		return out, string(raw)
	}

	for message, body := range map[string]map[string]any{
		"project_path is required":       {"config": map[string]any{}},
		"unknown GitLab sync config key": {"config": map[string]any{"project_path": "example-group/x", "token": "glpat-x"}},
		"not trusted":                    {"config": map[string]any{"project_path": "example-group/x", "host": "gitlab.example"}},
		"namespace/project path":         {"config": map[string]any{"project_path": "example-project"}},
		"title_prefix must be a boolean": {"config": map[string]any{"project_path": "example-group/x", "title_prefix": "no"}},
		"since must be YYYY-MM-DD":       {"config": map[string]any{"project_path": "example-group/x", "since": "yesterday"}},
		"status_sync":                    {"status_sync": "both", "config": map[string]any{"project_path": "example-group/x"}},
	} {
		_, raw := enable(body, 400)
		require.Contains(t, raw, message)
	}
	require.Empty(t, f.opened, "invalid requests never resolve credentials")

	out, _ := enable(map[string]any{"interval": "10m", "config": map[string]any{"project_path": "Example-Group/sub-group/example-project", "since": "2026-10-01"}}, 200)
	require.Equal(t, "gitlab:gitlab.com:4242", out.Binding.SourceKey)
	require.Equal(t, "4242", out.Binding.RemoteID)
	require.Equal(t, "example-group/sub-group/example-project", out.Binding.DisplayName)
	require.Equal(t, 600, out.Binding.IntervalSeconds)
	require.Equal(t, true, out.Binding.Config["title_prefix"])
	require.Equal(t, "2026-10-01T00:00:00Z", out.Binding.Config["since"])
	require.Equal(t, "one-way", out.Binding.Config["status_sync"])
	require.Equal(t, int32(1), wakes.Load())
	require.Zero(t, otherWakes.Load())

	// Re-enable keeps saved options and reads the saved numeric identity.
	out, _ = enable(map[string]any{"status_sync": "two-way", "config": map[string]any{"title_prefix": false}}, 200)
	require.Equal(t, "two-way", out.Binding.Config["status_sync"])
	require.Equal(t, false, out.Binding.Config["title_prefix"])
	require.Equal(t, "2026-10-01T00:00:00Z", out.Binding.Config["since"])
	require.Equal(t, 600, out.Binding.IntervalSeconds)
	require.Equal(t, gitlabsync.Binding{Host: "gitlab.com", ProjectPath: "example-group/sub-group/example-project", ProjectID: 4242}, f.opened[len(f.opened)-1])
	out, _ = enable(map[string]any{"config": map[string]any{"since": nil}}, 200)
	require.NotContains(t, out.Binding.Config, "since")

	_, raw := enable(map[string]any{"config": map[string]any{"project_path": "example-group/other-project"}}, 400)
	require.Contains(t, raw, "source identity is immutable")

	resp, rawOnce := daemontest.PostJSON(t, server, issueSyncEndpoint(p.ID, "gitlab", "once"), map[string]any{})
	require.Equal(t, 200, resp.StatusCode, string(rawOnce))
	var once runIssueSyncOnceResponseBody
	decodeJSON(t, rawOnce, &once)
	require.Equal(t, 1, once.Import.Created)
	status := daemontest.GetBody(t, server, issueSyncEndpoint(p.ID, "gitlab", "status"))
	require.Contains(t, status, `"provider":"gitlab"`)
	require.Contains(t, status, `"status_sync":"two-way"`)

	resp, rawDisable := daemontest.PostJSON(t, server, issueSyncEndpoint(p.ID, "gitlab", "disable"), map[string]any{})
	require.Equal(t, 200, resp.StatusCode, string(rawDisable))
	resp, rawOnce = daemontest.PostJSON(t, server, issueSyncEndpoint(p.ID, "gitlab", "once"), map[string]any{})
	require.Equal(t, 400, resp.StatusCode)
	require.Contains(t, string(rawOnce), "disabled")
}

func TestGitLabSyncStatusReadsAfterLongNonEnglishError(t *testing.T) {
	gitlab := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/issues") {
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"message":"GitLab: `+strings.Repeat("アクセス権限がありません。", 20)+`"}`)
			return
		}
		_, _ = io.WriteString(w, `{"id":4242,"path_with_namespace":"example-group/example-project"}`)
	}))
	t.Cleanup(gitlab.Close)
	u, err := url.Parse(gitlab.URL)
	require.NoError(t, err)
	t.Setenv(gitlabsync.AllowedHostsEnv, u.Host)
	t.Setenv("EXAMPLE_GITLAB_TOKEN", "example-token")
	credentials := gitlabsync.NewCredentialResolver(config.GitLabSyncConfig{TokenEnv: "EXAMPLE_GITLAB_TOKEN", TokenHost: u.Host}, nil) //nolint:gosec // G101: env var name and host selector, not credentials.
	fetcher := gitlabsync.NewHTTPFetcher(gitlabsync.HTTPFetcherConfig{Client: gitlab.Client(), Credentials: credentials})

	d := daemontest.OpenTestDB(t)
	p, err := d.Db.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	server := daemontest.StartTestServer(t, httpd.Config{DB: d.Db, StartedAt: d.Now, GitLabSyncFetcher: fetcher, GitLabSyncWake: func() {}})
	resp, raw := daemontest.PostJSON(t, server, issueSyncEndpoint(p.ID, "gitlab", "enable"),
		map[string]any{"config": map[string]any{"host": u.Host, "project_path": "example-group/example-project"}})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	resp, raw = daemontest.PostJSON(t, server, issueSyncEndpoint(p.ID, "gitlab", "once"), map[string]any{})
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	assert.Contains(t, string(raw), "アクセス権限…")
	var out issueSyncResponseBody
	decodeJSON(t, []byte(daemontest.GetBody(t, server, issueSyncEndpoint(p.ID, "gitlab", "status"))), &out)
	assert.Contains(t, out.Status.LastError, "HTTP 403")
	assert.True(t, strings.HasSuffix(out.Status.LastError, "アクセス権限…"), out.Status.LastError)
}
