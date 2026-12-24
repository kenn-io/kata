package endtoend

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/db"
)

func TestSearch_ReturnsMatchedIssues(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	realdaemon.CreateIssue(t, env, pid, "fix login crash on Safari")
	realdaemon.CreateIssue(t, env, pid, "unrelated issue")

	out := realdaemon.RunCLI(t, env, dir, "search", "login Safari")
	assert.Contains(t, out, "fix login crash on Safari")
	assert.NotContains(t, out, "unrelated issue")
}

// TestSearch_ModeFlagsMutuallyExclusive pins that --lexical/--hybrid/--semantic
// cannot be combined; each conflicting pair is a validation error.
func TestSearch_ModeFlagsMutuallyExclusive(t *testing.T) {
	pairs := [][]string{
		{"--lexical", "--hybrid"},
		{"--lexical", "--semantic"},
		{"--hybrid", "--semantic"},
	}
	for _, p := range pairs {
		args := append([]string{"search", "x"}, p...)
		_, err := realdaemon.RunCmdOutput(t, nil, args...)
		_ = clitest.RequireCLIError(t, err, cli.ExitValidation)
	}
}

// TestSearch_RejectsNonPositiveLimit covers hammer-test #5: --limit
// 0/-1 used to be silently treated as "no limit" because
// the request only set the param when limit > 0. Now mirrors
// list/ready/events/daemon-logs validation.
func TestSearch_RejectsNonPositiveLimit(t *testing.T) {
	for _, lim := range []string{"0", "-1"} {
		_, err := realdaemon.RunCmdOutput(t, nil, "search", "x", "--limit", lim)
		_ = clitest.RequireCLIError(t, err, cli.ExitValidation)
	}
}

func TestSearchAll(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	first := realdaemon.CreateIssue(t, env, pid, "history one")
	other, err := env.DB.CreateProject(t.Context(), "other-project")
	require.NoError(t, err)
	second := realdaemon.CreateIssue(t, env, other.ID, "history two")
	t.Chdir(t.TempDir())
	ctx := clitest.ContextWithBaseURL(t.Context(), env.URL)
	out, stderr, err := clitest.ExecuteRootCapture(t, ctx, "search", "history", "--lexical", "--all", "--limit", "1", "--agent")
	require.NoError(t, err, stderr)
	assert.Contains(t, out, "issue=kata#"+first)
	out, stderr, err = clitest.ExecuteRootCapture(t, ctx, "search", "history", "--lexical", "--all", "--limit", "1")
	require.NoError(t, err, stderr)
	assert.Contains(t, out, "kata#"+first)
	_, command, ok := strings.Cut(stderr, "search results are incomplete; continue with ")
	require.True(t, ok, stderr)
	command, _, _ = strings.Cut(command, "\n")
	out, stderr, err = clitest.ExecuteRootCapture(t, ctx, clitest.RetryShellArgs(t, command)...)
	require.NoError(t, err, stderr)
	assert.Contains(t, out, "other-project#"+second)

	out, stderr, err = clitest.ExecuteRootCapture(t, ctx, "search", "history", "--lexical", "--all", "--json")
	require.NoError(t, err, stderr)
	var page struct {
		Results []struct {
			QualifiedID string   `json:"qualified_id"`
			ProjectName string   `json:"project_name"`
			Issue       db.Issue `json:"issue"`
		} `json:"results"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &page))
	require.Len(t, page.Results, 2)
	assert.Equal(t, "other-project#"+second, page.Results[1].QualifiedID)
	assert.Equal(t, other.Name, page.Results[1].ProjectName)
	assert.Equal(t, other.UID, page.Results[1].Issue.ProjectUID)

	realdaemon.RunCLI(t, env, dir, "close", first, "--done", "--message", "finished the example work for this fixture", "--commit", "deadbeef")
	require.NoError(t, os.WriteFile(filepath.Join(env.Home, "config.toml"), []byte("[search]\ndefault_status = 'open'\n"), 0o600))
	_, stderr, err = clitest.ExecuteRootCapture(t, ctx, "search", "history one", "--lexical", "--all")
	require.NoError(t, err)
	_, command, ok = strings.Cut(stderr, "see ")
	require.True(t, ok, stderr)
	command, _, _ = strings.Cut(command, "\n")
	assert.Contains(t, strings.Join(clitest.RetryShellArgs(t, command), " "), "--status all")
	assert.Contains(t, stderr, "--all")
}

func TestSearchAllValidation(t *testing.T) {
	ctx := t.Context()
	for _, args := range [][]string{
		{}, {"--lexical", "--project", "kata"}, {"--lexical", "--workspace", t.TempDir()},
		{"--lexical", "--project="}, {"--lexical", "--project=  "}, {"--lexical", "--workspace="},
	} {
		_, _, err := clitest.ExecuteRootCapture(t, ctx, append([]string{"search", "history", "--all"}, args...)...)
		if len(args) > 1 {
			require.ErrorContains(t, err, "--all is mutually exclusive")
		} else {
			require.ErrorContains(t, err, "--all requires --lexical")
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/health", r.URL.Path)
		_, _ = io.WriteString(w, `{"ok":true,"api_schema_version":"0.156.0"}`)
	}))
	t.Cleanup(server.Close)
	_, _, err := clitest.ExecuteRootCapture(t, clitest.ContextWithBaseURL(t.Context(), server.URL), "search", "history", "--all", "--lexical")
	require.ErrorContains(t, err, "requires daemon API 0.157.0 or newer")
}
