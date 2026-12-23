package issuecmd

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
)

func TestReady_SortPriorityBeforeLimit(t *testing.T) {
	env, dir, projectID := clitest.SetupCLIWorkspace(t)
	other, err := env.DB.CreateProject(t.Context(), "other-ready-project")
	require.NoError(t, err)
	setUpdated := func(projectID int64, shortID, day string) {
		t.Helper()
		_, err := env.DB.ExecContext(t.Context(), "UPDATE issues SET updated_at = $1 WHERE project_id = $2 AND short_id = $3",
			"2026-01-"+day+"T00:00:00Z", projectID, shortID)
		require.NoError(t, err)
	}
	p0 := createNextTestIssue(t, env, projectID, "old urgent", new(int64(0)))
	p3Older := createNextTestIssue(t, env, projectID, "first P3", new(int64(3)))
	p3Newer := createNextTestIssue(t, env, projectID, "second P3", new(int64(3)))
	unset := createNextTestIssue(t, env, projectID, "recent unset", nil)
	p1 := createNextTestIssue(t, env, other.ID, "another project's P1", new(int64(1)))
	setUpdated(projectID, p0, "01")
	setUpdated(projectID, p3Older, "02")
	setUpdated(projectID, p3Newer, "02")
	setUpdated(projectID, unset, "04")
	setUpdated(other.ID, p1, "03")

	for _, tc := range []struct {
		name string
		args []string
		want []string
	}{
		{"default", []string{"--workspace", dir, "--json", "ready", "--limit", "2"}, []string{unset, p3Newer}},
		{"project", []string{"--workspace", dir, "--json", "ready", "--sort", "priority", "--limit", "2"}, []string{p0, p3Newer}},
		{"project without limit", []string{"--workspace", dir, "--json", "ready", "--sort", "priority"}, []string{p0, p3Newer, p3Older, unset}},
		{"all projects", []string{"--json", "ready", "--all", "--sort", "priority", "--limit", "2"}, []string{p0, p1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := clitest.RunCmdOutput(t, env, tc.args...)
			require.NoError(t, err)
			var result struct {
				Issues []struct {
					ShortID string `json:"short_id"`
				} `json:"issues"`
			}
			require.NoError(t, json.Unmarshal([]byte(out), &result))
			got := make([]string, 0, len(result.Issues))
			for _, issue := range result.Issues {
				got = append(got, issue.ShortID)
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestReady_RejectsUnknownSort(t *testing.T) {
	for _, sort := range []string{"updated", ""} {
		_, _, err := clitest.ExecuteRootCapture(t, t.Context(), "ready", "--all", "--sort", sort)
		var cliErr *cli.Error
		require.ErrorAs(t, err, &cliErr)
		assert.Equal(t, cli.ExitUsage, cliErr.ExitCode)
		assert.Contains(t, cliErr.Error(), "unknown --sort")
	}
}

func TestReady_PrioritySortRejectsOldDaemonWithoutFallback(t *testing.T) {
	var readyCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/health":
			_, _ = w.Write([]byte(`{"ok":true,"api_schema_version":"0.40.0"}`))
		case "/api/v1/ready", "/api/v1/projects/1/ready":
			readyCalls.Add(1)
			assert.False(t, r.URL.Query().Has("sort"))
			assert.False(t, r.URL.Query().Has("limit"))
			_, _ = w.Write([]byte(`{"issues":[{"short_id":"low1","priority":3},{"short_id":"high","priority":0}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	for _, scope := range [][]string{{"--all"}, {"--project", "example-project"}} {
		args := append([]string{"ready", "--sort", "priority", "--limit", "2"}, scope...)
		stdout, _, err := clitest.ExecuteRootCapture(t, clitest.ContextWithBaseURL(t.Context(), server.URL), args...)
		var cliErr *cli.Error
		require.ErrorAs(t, err, &cliErr)
		assert.Equal(t, "daemon_api_too_old", cliErr.Code)
		assert.Contains(t, cliErr.Error(), "requires daemon API 0.41.0 or newer")
		assert.Empty(t, stdout)
	}
	assert.Zero(t, readyCalls.Load(), "explicit sorted ready must not query the old daemon's ready route")

	stdout, _, err := clitest.ExecuteRootCapture(t, clitest.ContextWithBaseURL(t.Context(), server.URL), "--json", "next", "--all")
	require.NoError(t, err)
	assert.JSONEq(t, `{"kata_api_version":1,"issue":{"short_id":"high","priority":0}}`, stdout)
	assert.EqualValues(t, 1, readyCalls.Load(), "next retains its existing full-queue fallback")
}
