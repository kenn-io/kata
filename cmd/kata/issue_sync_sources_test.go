package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/githubsync"
)

func TestIssueSyncSourceFlagsAddSelectAndShowSourceKey(t *testing.T) {
	f := newGitHubSyncCLIFixture(t)
	f.fetcher.repo = githubsync.Repository{NodeID: "R_api", ID: 1, FullName: "example-owner/api"}
	runCLI(t, f.env, f.dir, "sync", "github", "enable", "--repo", "example-owner/api")
	f.fetcher.repo = githubsync.Repository{NodeID: "R_web", ID: 2, FullName: "example-owner/web"}

	_, _, err := runCLIWithErr(t, f.env, f.dir, "sync", "github", "enable", "--repo", "example-owner/web")
	ce := requireCLIError(t, err, ExitValidation)
	assert.Contains(t, ce.Message, "--add-source")

	out := runCLI(t, f.env, f.dir, "sync", "github", "enable", "--repo", "example-owner/web", "--add-source")
	assert.Contains(t, out, "Source key: github:R_web")

	_, stderr, err := runCLIWithErr(t, f.env, f.dir, "sync", "github", "status")
	require.Error(t, err)
	assert.Contains(t, stderr, "github:R_api (example-owner/api)")
	assert.Contains(t, stderr, "github:R_web (example-owner/web)")

	out = runCLI(t, f.env, f.dir, "sync", "github", "status", "--source-key", "github:R_web")
	assert.Contains(t, out, "Source key: github:R_web")
	assert.Contains(t, out, "example-owner/web")
	out = runCLI(t, f.env, f.dir, "--agent", "sync", "github", "status", "--source-key", "github:R_api")
	assert.Contains(t, out, "source_key=github:R_api")

	runCLI(t, f.env, f.dir, "sync", "github", "disable", "--source-key", "github:R_web")
	web, err := f.env.DB.IssueSyncBindingsByProjectProvider(t.Context(), f.projectID, "github")
	require.NoError(t, err)
	require.Len(t, web, 2)
	for _, binding := range web {
		assert.Equal(t, binding.SourceKey == "github:R_api", binding.Enabled, binding.SourceKey)
	}

	out = runCLI(t, f.env, f.dir, "--agent", "sync", "notion", "status")
	assert.Contains(t, out, "state=not_enabled", "a provider with no source keeps its status")
}

func TestIssueSyncSourceFlagsRejectEmptySourceKey(t *testing.T) {
	f := newGitHubSyncCLIFixture(t)
	_, _, err := runCLIWithErr(t, f.env, f.dir, "sync", "github", "status", "--source-key", " ")
	ce := requireCLIError(t, err, ExitValidation)
	assert.Contains(t, ce.Message, "--source-key")
}

func TestIssueSyncSourceFlagsRejectRepeatedSourceKey(t *testing.T) {
	f := newGitHubSyncCLIFixture(t)
	_, _, err := runCLIWithErr(t, f.env, f.dir, "sync", "github", "status", "--source-key", "github:R_api", "--source-key", "github:R_web")
	ce := requireCLIError(t, err, ExitValidation)
	assert.Contains(t, ce.Message, "--source-key")
}

func TestGitHubAddSourceRequiresExplicitRepo(t *testing.T) {
	f := newGitHubSyncCLIFixture(t)
	_, err := f.env.DB.AttachAlias(t.Context(), f.projectID, "github.com/example-owner/api", "git")
	require.NoError(t, err)
	_, _, err = runCLIWithErr(t, f.env, f.dir, "sync", "github", "enable", "--add-source")
	ce := requireCLIError(t, err, ExitValidation)
	assert.Contains(t, ce.Message, "--add-source requires --repo")
}

func TestGitHubEnableSelectedSourceIgnoresWorkspaceAlias(t *testing.T) {
	f := newGitHubSyncCLIFixture(t)
	_, err := f.env.DB.AttachAlias(t.Context(), f.projectID, "github.com/example-owner/api", "git")
	require.NoError(t, err)
	f.fetcher.repo = githubsync.Repository{NodeID: "R_api", ID: 1, FullName: "example-owner/api"}
	runCLI(t, f.env, f.dir, "sync", "github", "enable", "--repo", "example-owner/api")
	f.fetcher.repo = githubsync.Repository{NodeID: "R_web", ID: 2, FullName: "example-owner/web"}
	runCLI(t, f.env, f.dir, "sync", "github", "enable", "--repo", "example-owner/web", "--add-source")
	runCLI(t, f.env, f.dir, "sync", "github", "disable", "--source-key", "github:R_web")
	runCLI(t, f.env, f.dir, "sync", "github", "enable", "--source-key", "github:R_web", "--interval", "10m")
	assert.Equal(t, githubSyncFetcherCall{host: "github.com", owner: "example-owner", repo: "web"}, f.fetcher.calls[len(f.fetcher.calls)-1])
	bindings, err := f.env.DB.IssueSyncBindingsByProjectProvider(t.Context(), f.projectID, "github")
	require.NoError(t, err)
	require.Len(t, bindings, 2)
	for _, b := range bindings {
		if b.SourceKey == "github:R_web" {
			assert.True(t, b.Enabled)
			assert.Equal(t, 600, b.IntervalSeconds)
		}
	}
}

// issueSyncRequestLog records the issue-sync requests and health probes that
// reach a daemon, answering health with the given body when it is non-empty.
type issueSyncRequestLog struct {
	mu      sync.Mutex
	probes  int
	queries []url.Values
}

func newIssueSyncRequestProxy(t *testing.T, target, health string, log *issueSyncRequestLog) string {
	t.Helper()
	upstream, err := url.Parse(target)
	require.NoError(t, err)
	proxy := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(upstream) }}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.mu.Lock()
		if r.URL.Path == "/api/v1/health" {
			log.probes++
		}
		if strings.Contains(r.URL.Path, "/issue-sync/") {
			log.queries = append(log.queries, r.URL.Query())
		}
		log.mu.Unlock()
		if r.URL.Path == "/api/v1/health" && health != "" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(health))
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	return server.URL
}

func runCLIAt(t *testing.T, base, dir string, args ...string) error {
	t.Helper()
	resetFlags(t)
	cmd := newRootCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(append([]string{"--workspace", dir}, args...))
	cmd.SetContext(contextWithBaseURL(t.Context(), base))
	return cmd.Execute()
}

func TestIssueSyncSourceFlagsRefuseOlderDaemon(t *testing.T) {
	f := newGitHubSyncCLIFixture(t)
	runCLI(t, f.env, f.dir, "sync", "github", "enable", "--repo", "example-owner/example-repo")
	for _, args := range [][]string{
		{"sync", "github", "status", "--source-key", "github:R_exampleNode"},
		{"sync", "github", "disable", "--source-key", "github:R_exampleNode"},
		{"sync", "github", "once", "--source-key", "github:R_exampleNode"},
		{"sync", "github", "publish", "abc4", "--source-key", "github:R_exampleNode"},
		{"sync", "github", "enable", "--repo", "example-owner/example-repo", "--source-key", "github:R_exampleNode"},
		{"sync", "github", "enable", "--repo", "example-owner/other", "--add-source"},
		{"sync", "notion", "status", "--source-key", "notion:example"},
	} {
		t.Run(strings.Join(args[1:], " "), func(t *testing.T) {
			var log issueSyncRequestLog
			base := newIssueSyncRequestProxy(t, f.env.URL, `{"api_schema_version":"0.79.0"}`, &log)
			err := runCLIAt(t, base, f.dir, args...)
			ce := requireCLIError(t, err, ExitValidation)
			assert.Equal(t, "daemon_api_too_old", ce.Code)
			if args[len(args)-1] != "--add-source" {
				assert.Contains(t, ce.Message, "--source-key")
				assert.NotContains(t, ce.Message, "--add-source")
			} else {
				assert.Contains(t, ce.Message, "--add-source")
				assert.NotContains(t, ce.Message, "--source-key")
			}
			assert.Equal(t, 1, log.probes)
			assert.Empty(t, log.queries, "no sync request reaches an older daemon")
		})
	}
}

func TestIssueSyncSourceFlagsSendQueryOnlyWhenSet(t *testing.T) {
	f := newGitHubSyncCLIFixture(t)
	runCLI(t, f.env, f.dir, "sync", "github", "enable", "--repo", "example-owner/example-repo")

	var unflagged issueSyncRequestLog
	base := newIssueSyncRequestProxy(t, f.env.URL, "", &unflagged)
	for _, args := range [][]string{
		{"sync", "github", "status"},
		{"sync", "github", "once"},
		{"sync", "github", "enable", "--repo", "example-owner/example-repo"},
		{"sync", "github", "disable"},
	} {
		require.NoError(t, runCLIAt(t, base, f.dir, args...), args)
	}
	assert.Zero(t, unflagged.probes, "commands without source flags skip the version probe")
	require.Len(t, unflagged.queries, 4)
	for _, query := range unflagged.queries {
		assert.Empty(t, query)
	}

	var flagged issueSyncRequestLog
	base = newIssueSyncRequestProxy(t, f.env.URL, "", &flagged)
	for _, args := range [][]string{
		{"sync", "github", "enable", "--repo", "example-owner/example-repo", "--source-key", "github:R_exampleNode"},
		{"sync", "github", "status", "--source-key", "github:R_exampleNode"},
		{"sync", "github", "once", "--source-key", "github:R_exampleNode"},
		{"sync", "github", "disable", "--source-key", "github:R_exampleNode"},
	} {
		require.NoError(t, runCLIAt(t, base, f.dir, args...), args)
	}
	require.Len(t, flagged.queries, 4)
	for _, query := range flagged.queries {
		assert.Equal(t, url.Values{"source_key": {"github:R_exampleNode"}}, query)
	}

	var added issueSyncRequestLog
	base = newIssueSyncRequestProxy(t, f.env.URL, "", &added)
	f.fetcher.repo = githubsync.Repository{NodeID: "R_other", ID: 3, FullName: "example-owner/other"}
	require.NoError(t, runCLIAt(t, base, f.dir, "sync", "github", "enable", "--repo", "example-owner/other", "--add-source"))
	require.Len(t, added.queries, 1)
	assert.Equal(t, url.Values{"add_source": {"true"}}, added.queries[0])
}
