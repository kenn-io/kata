package main

import (
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/githubsync"
	"go.kenn.io/kata/internal/testenv"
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

func newIssueSyncRequestProxy(t *testing.T, env *testenv.Env, health string, log *issueSyncRequestLog) string {
	t.Helper()
	return interceptingProxy(t, env, func(w http.ResponseWriter, r *http.Request) bool {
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
			return true
		}
		return false
	})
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
			base := newIssueSyncRequestProxy(t, f.env, `{"api_schema_version":"0.79.0"}`, &log)
			_, _, err := runCLIAgainst(t, base, f.dir, args...)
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

func runSourceCommands(t *testing.T, base, dir string, commands ...[]string) {
	t.Helper()
	for _, args := range commands {
		_, _, err := runCLIAgainst(t, base, dir, args...)
		require.NoError(t, err, args)
	}
}

func TestIssueSyncSourceFlagsSendQueryOnlyWhenSet(t *testing.T) {
	f := newGitHubSyncCLIFixture(t)
	runCLI(t, f.env, f.dir, "sync", "github", "enable", "--repo", "example-owner/example-repo")

	var unflagged issueSyncRequestLog
	base := newIssueSyncRequestProxy(t, f.env, "", &unflagged)
	runSourceCommands(t, base, f.dir,
		[]string{"sync", "github", "status"},
		[]string{"sync", "github", "once"},
		[]string{"sync", "github", "enable", "--repo", "example-owner/example-repo"},
		[]string{"sync", "github", "disable"},
	)
	assert.Zero(t, unflagged.probes, "commands without source flags skip the version probe")
	require.Len(t, unflagged.queries, 4)
	for _, query := range unflagged.queries {
		assert.Empty(t, query)
	}

	var flagged issueSyncRequestLog
	base = newIssueSyncRequestProxy(t, f.env, "", &flagged)
	runSourceCommands(t, base, f.dir,
		[]string{"sync", "github", "enable", "--repo", "example-owner/example-repo", "--source-key", "github:R_exampleNode"},
		[]string{"sync", "github", "status", "--source-key", "github:R_exampleNode"},
		[]string{"sync", "github", "once", "--source-key", "github:R_exampleNode"},
		[]string{"sync", "github", "disable", "--source-key", "github:R_exampleNode"},
	)
	require.Len(t, flagged.queries, 4)
	for _, query := range flagged.queries {
		assert.Equal(t, url.Values{"source_key": {"github:R_exampleNode"}}, query)
	}

	var added issueSyncRequestLog
	base = newIssueSyncRequestProxy(t, f.env, "", &added)
	f.fetcher.repo = githubsync.Repository{NodeID: "R_other", ID: 3, FullName: "example-owner/other"}
	_, _, err := runCLIAgainst(t, base, f.dir, "sync", "github", "enable", "--repo", "example-owner/other", "--add-source")
	require.NoError(t, err)
	require.Len(t, added.queries, 1)
	assert.Equal(t, url.Values{"add_source": {"true"}}, added.queries[0])
}

func TestGitHubEnableSelectedEnterpriseSourceWithoutHost(t *testing.T) {
	t.Setenv("KATA_GITHUB_SYNC_ALLOWED_HOSTS", "enterprise.example")
	f := newGitHubSyncCLIFixture(t)
	f.fetcher.repo = githubsync.Repository{NodeID: "R_enterprise", ID: 1, FullName: "example-owner/api"}
	runCLI(t, f.env, f.dir, "sync", "github", "enable", "--repo", "example-owner/api", "--host", "enterprise.example")
	runCLI(t, f.env, f.dir, "sync", "github", "enable", "--source-key", "github:enterprise.example:R_enterprise", "--repo", "example-owner/api")
	assert.Equal(t, githubSyncFetcherCall{host: "enterprise.example", owner: "example-owner", repo: "api"}, f.fetcher.calls[len(f.fetcher.calls)-1])
}
