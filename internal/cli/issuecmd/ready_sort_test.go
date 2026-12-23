package issuecmd

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
)

// The daemon sorts before it limits. The command must send both and print the
// rows in the order it got, or --limit would drop the most urgent work.
func TestReadyLeavesSortAndLimitToTheDaemon(t *testing.T) {
	priority := func(p int64) func(*api.IssueOut) { return func(i *api.IssueOut) { i.Priority = &p } }
	rows := []api.IssueOut{
		fakeIssue("ccc3", "low", priority(3)), fakeIssue("aaa1", "urgent", priority(0)), fakeIssue("bbb2", "unset"),
	}
	readyScopes(t, rows, func(t *testing.T, d *clitest.FakeDaemon, prefix string, args ...string) {
		out := d.Output(append([]string{"--agent"}, append(args, "--sort", "priority", "--limit", "2")...)...)
		assert.Equal(t, "OK ready count=3\n"+
			"- issue="+prefix+"ccc3 priority=3 title=low\n"+
			"- issue="+prefix+"aaa1 priority=0 title=urgent\n"+
			"- issue="+prefix+"bbb2 title=unset\n", out)
		path := fakeProjectPath + "/ready"
		if prefix != "" {
			path = "/api/v1/ready"
		}
		assert.Equal(t, url.Values{"sort": {"priority"}, "limit": {"2"}}, d.Request(http.MethodGet, path).Query)
	})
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
