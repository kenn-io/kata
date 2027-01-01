package endtoend

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
)

func TestList_DefaultsToOpenIssuesInProject(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	other, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	realdaemon.CreateIssue(t, env, pid, "alpha")
	realdaemon.CreateIssue(t, env, pid, "beta")
	realdaemon.CreateIssue(t, env, other.ID, "gamma elsewhere")
	finished := realdaemon.CreateIssue(t, env, pid, "delta finished")
	realdaemon.RunCLI(t, env, dir, "close", finished, "--done", "--message", "completed the work for this closed issue fixture", "--commit", "abc1234")

	out := realdaemon.RunCLI(t, env, dir, "list")
	assert.Contains(t, out, "alpha")
	assert.Contains(t, out, "beta")
	assert.NotContains(t, out, "gamma elsewhere")
	assert.NotContains(t, out, "delta finished")
}

func TestList_RejectsNegativeLimit(t *testing.T) {
	_, err := realdaemon.RunCmdOutput(t, nil, "list", "--limit", "-1")
	_ = clitest.RequireCLIError(t, err, cli.ExitValidation)
}

// The retry retains the scope, output mode, limit, and membership filters.
// Executing it from an unbound directory finds the counted issue.
// The quoted comma filter excludes one nonexistent label. Splitting it would
// exclude the counted issue's "wont" label. The workspace's apostrophe must
// survive this platform's shell.
func TestList_EmptyStatusHintRetryKeepsFilters(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	hidden := realdaemon.CreateIssue(t, env, pid, "hidden match")
	realdaemon.RunCLI(t, env, dir, "label", "add", hidden, "bug")
	realdaemon.RunCLI(t, env, dir, "label", "add", hidden, "ui")
	realdaemon.RunCLI(t, env, dir, "label", "add", hidden, "wont")
	realdaemon.RunCLI(t, env, dir, "meta", "set", hidden, "work.branch", "needs review")
	for _, title := range []string{"unrelated open", "unrelated closed"} {
		ref := realdaemon.CreateIssue(t, env, pid, title)
		realdaemon.RunCLI(t, env, dir, "label", "add", ref, "bug")
		if title == "unrelated closed" {
			realdaemon.RunCLI(t, env, dir, "close", ref, "--done", "--message", "completed the work for this closed issue fixture", "--commit", "abc1234")
		}
	}
	workspace := filepath.Join(t.TempDir(), "reader's workspace")
	require.NoError(t, os.Mkdir(workspace, 0o700))
	t.Chdir(t.TempDir())
	ctx := clitest.ContextWithBaseURL(t.Context(), env.URL)

	out, stderr, err := clitest.ExecuteRootCapture(t, ctx, "list", "--project", "kata", "--workspace", workspace, "--json", "--quiet", "--as", "example-agent",
		"--status", "closed", "--label", "bug", "--label", "ui", "--no-label", "wont-fix", "--meta", "work.branch=needs review", "--limit", "1")
	require.NoError(t, err, stderr)
	assert.Empty(t, stderr)
	var got struct {
		Hints []cli.Hint `json:"hints"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	require.Len(t, got.Hints, 1)
	next := "kata list --status all --project kata --workspace '" + strings.ReplaceAll(workspace, "'", `'\''`) + "' --json --quiet --limit 1 --label bug --label ui --no-label wont-fix --meta 'work.branch=needs review'"
	if runtime.GOOS == "windows" {
		next = "& 'kata' 'list' '--status' 'all' '--project' 'kata' '--workspace' '" + strings.ReplaceAll(workspace, "'", "''") + "' '--json' '--quiet' '--limit' '1' '--label' 'bug' '--label' 'ui' '--no-label' 'wont-fix' '--meta' 'work.branch=needs review'"
	}
	assert.Equal(t, cli.Hint{Code: "excluded_open", Message: "no closed issues match the filters; 1 open match; see " + next, Next: next}, got.Hints[0])

	out, stderr, err = clitest.ExecuteRootCapture(t, ctx, clitest.RetryShellArgs(t, got.Hints[0].Next)...)
	require.NoError(t, err, stderr)
	assert.Contains(t, out, "hidden match")
	assert.NotContains(t, out, "unrelated")
}

// Kata refuses --all with --workspace, so the retry must not pin a folder that
// selects its daemon by URL. It works from that folder.
func TestList_AllHintFromServerURLWorkspaceRuns(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	realdaemon.CreateIssue(t, env, pid, "hidden match")
	realdaemon.SelectProjectResolutionRemote(t, env, dir, env.URL, "workspace")
	t.Chdir(dir)
	out, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), "list", "--all", "--status", "closed", "--json")
	require.NoError(t, err, stderr)
	var got struct {
		Hints []cli.Hint `json:"hints"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	require.Len(t, got.Hints, 1)
	out, stderr, err = clitest.ExecuteRootCapture(t, t.Context(), clitest.RetryShellArgs(t, got.Hints[0].Next)...)
	require.NoError(t, err, stderr)
	assert.Contains(t, out, "hidden match")
}
