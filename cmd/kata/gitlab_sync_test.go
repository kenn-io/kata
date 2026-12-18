package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/testenv"
)

func cliGitLabResponse() map[string]any {
	r := cliNotionResponse()
	b := r["binding"].(map[string]any)
	b["provider"] = "gitlab"
	b["source_key"] = "gitlab:gitlab.example:4242"
	b["remote_id"] = "4242"
	b["display_name"] = "example-group/sub-group/example-project"
	b["config"] = map[string]any{"host": "gitlab.example", "project_path": "example-group/sub-group/example-project", "project_id": 4242, "since": "2026-09-01T00:00:00Z", "status_sync": "one-way", "title_prefix": false}
	r["status"].(map[string]any)["provider"] = "gitlab"
	return r
}

func TestGitLabSyncCommands(t *testing.T) {
	var paths []string
	env, dir := notionCLIHTTP(t, func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		if strings.HasSuffix(r.URL.Path, "/enable") {
			require.Contains(t, r.URL.Path, "/issue-sync/gitlab/enable")
			var body map[string]any
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			require.Equal(t, "10m", body["interval"])
			require.Equal(t, map[string]any{"host": "gitlab.example", "project_path": "example-group/sub-group/example-project", "since": "2026-09-01T00:00:00Z", "title_prefix": false}, body["config"])
		}
		require.NoError(t, json.NewEncoder(w).Encode(cliGitLabResponse()))
	})
	require.Contains(t, runCLI(t, env, dir, "sync", "gitlab", "enable", "--host", "GitLab.Example", "--repo", "/example-group/sub-group/example-project.git", "--since", "2026-09-01", "--interval", "10m", "--title-prefix=false"), "GitLab sync enabled")
	require.Contains(t, runCLI(t, env, dir, "--agent", "sync", "gitlab", "once"), "OK gitlab-sync action=once")
	status := runCLI(t, env, dir, "sync", "gitlab", "status")
	for _, want := range []string{"GitLab", "GitLab project: example-group/sub-group/example-project", "Project ID: 4242", "Host: gitlab.example", "Since: 2026-09-01T00:00:00Z", "Title prefix: false"} {
		require.Contains(t, status, want)
	}
	require.Contains(t, runCLI(t, env, dir, "sync", "gitlab", "disable"), "GitLab sync disabled")
	require.Len(t, paths, 4)
}

func TestGitLabInvalidOptionsStayLocal(t *testing.T) {
	for _, args := range [][]string{{"--repo", "example-project"}, {"--repo", "group/../project"}, {"--since", "yesterday"}, {"--interval", "0"}, {"--status-sync", "everything"}} {
		env, dir := notionCLIHTTP(t, func(http.ResponseWriter, *http.Request) { t.Fatal("invalid option reached daemon") })
		_, _, err := runCLIWithErr(t, env, dir, append([]string{"sync", "gitlab", "enable"}, args...)...)
		require.Error(t, err, args)
	}
}

// After GitLab renames a project, polling refreshes the saved path while the
// workspace keeps its old git alias. Re-enable without --repo must keep the
// saved binding instead of submitting a stale or ambiguous alias.
// gitlabCLIHTTP is notionCLIHTTP plus an interceptable project read, so tests
// control the project's git aliases.
func gitlabCLIHTTP(t *testing.T, handler http.HandlerFunc) (*testenv.Env, string) {
	t.Helper()
	env := testenv.New(t)
	dir, _ := initLocalBoundWorkspace(t, env, "spoke-project")
	target, err := url.Parse(env.URL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	projectRead := regexp.MustCompile(`^/api/v1/projects/[0-9]+$`)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/issue-sync/") || (r.Method == http.MethodGet && projectRead.MatchString(r.URL.Path)) {
			handler(w, r)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	return &testenv.Env{URL: server.URL}, dir
}

func TestGitLabReEnableKeepsSavedBindingDespiteStaleAliases(t *testing.T) {
	stale := `{"id":1,"project_id":1,"alias_identity":"gitlab.com/example-group/old-name","alias_kind":"git"}`
	fork := `{"id":2,"project_id":1,"alias_identity":"gitlab.com/example-group/fork","alias_kind":"git"}`
	for name, aliases := range map[string]string{"stale": stale, "ambiguous": stale + "," + fork} {
		t.Run(name, func(t *testing.T) {
			var enabled map[string]any
			env, dir := gitlabCLIHTTP(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/issue-sync/gitlab/status"):
					require.NoError(t, json.NewEncoder(w).Encode(cliGitLabResponse()))
				case r.Method == http.MethodGet && !strings.Contains(r.URL.Path, "/issue-sync/"):
					_, _ = w.Write([]byte(`{"project":{"id":1,"name":"spoke-project"},"aliases":[` + aliases + `]}`))
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/issue-sync/gitlab/enable"):
					var body map[string]any
					require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
					enabled = body
					require.NoError(t, json.NewEncoder(w).Encode(cliGitLabResponse()))
				default:
					require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"issue_status_sync": true}))
				}
			})
			require.Contains(t, runCLI(t, env, dir, "sync", "gitlab", "enable", "--status-sync=one-way"), "GitLab sync enabled")
			require.NotNil(t, enabled)
			require.Equal(t, "one-way", enabled["status_sync"])
			require.Empty(t, enabled["config"], "the daemon keeps the saved project and numeric identity")
		})
	}
}

// A first enable still infers the single GitLab alias.
func TestGitLabFirstEnableInfersAlias(t *testing.T) {
	var enabled map[string]any
	env, dir := gitlabCLIHTTP(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/issue-sync/gitlab/status"):
			_, _ = w.Write([]byte(`{"status":{"provider":"gitlab","state":"not_enabled"}}`))
		case r.Method == http.MethodGet && !strings.Contains(r.URL.Path, "/issue-sync/"):
			_, _ = w.Write([]byte(`{"project":{"id":1,"name":"spoke-project"},"aliases":[{"id":1,"project_id":1,"alias_identity":"gitlab.com/example-group/example-project","alias_kind":"git"}]}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/issue-sync/gitlab/enable"):
			var body map[string]any
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			enabled = body
			require.NoError(t, json.NewEncoder(w).Encode(cliGitLabResponse()))
		}
	})
	require.Contains(t, runCLI(t, env, dir, "sync", "gitlab", "enable"), "GitLab sync enabled")
	require.Equal(t, map[string]any{"host": "gitlab.com", "project_path": "example-group/example-project"}, enabled["config"])
}

func TestGitLabEnableSelectedSourceSkipsAliasLookup(t *testing.T) {
	var enabled map[string]any
	env, dir := gitlabCLIHTTP(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/issue-sync/gitlab/enable") {
			require.Equal(t, "gitlab:gitlab.example:4242", r.URL.Query().Get("source_key"))
			require.NoError(t, json.NewDecoder(r.Body).Decode(&enabled))
			require.NoError(t, json.NewEncoder(w).Encode(cliGitLabResponse()))
			return
		}
		t.Errorf("selected source unexpectedly read aliases or status: %s %s", r.Method, r.URL.Path)
	})
	runCLI(t, env, dir, "sync", "gitlab", "enable", "--source-key", "gitlab:gitlab.example:4242")
	require.Empty(t, enabled["config"])
}
