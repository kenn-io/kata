package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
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
