package endtoend

import (
	"context"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/testenv"
)

func TestEvents_OneShotJSONResetRequiredHintAndFollowup(t *testing.T) {
	env := testenv.New(t)
	dir, _ := realdaemon.InitLocalBoundWorkspace(t, env, "spoke-project")
	workspace := filepath.Join(t.TempDir(), "reader's workspace")
	require.NoError(t, os.Mkdir(workspace, 0o700))
	ctx := clitest.ContextWithBaseURL(t.Context(), env.URL)

	doomed := realdaemon.CreateIssueViaHTTP(t, env, dir, "doomed")
	realdaemon.CreateIssueViaHTTP(t, env, dir, "survivor")
	_, stderr, err := clitest.ExecuteRootCapture(t, ctx, "--workspace", dir, "purge", doomed, "--force", "--confirm", "PURGE spoke-project#"+doomed)
	require.NoError(t, err, stderr)
	resetID, err := env.DB.PurgeResetCheck(t.Context(), 0, 0)
	require.NoError(t, err)
	require.Positive(t, resetID)

	out, stderr, err := clitest.ExecuteRootCapture(t, ctx, "events", "--project", "spoke-project", "--workspace", workspace, "--as", "example-agent", "--after", "0", "--limit", "50", "--json", "--quiet")
	require.NoError(t, err, stderr)
	assert.Empty(t, stderr)

	var got struct {
		KataAPIVersion int        `json:"kata_api_version"`
		ResetRequired  bool       `json:"reset_required"`
		ResetAfterID   int64      `json:"reset_after_id"`
		NextAfterID    int64      `json:"next_after_id"`
		Events         []any      `json:"events"`
		Hints          []cli.Hint `json:"hints"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	assert.Equal(t, 1, got.KataAPIVersion)
	assert.True(t, got.ResetRequired)
	assert.Equal(t, resetID, got.ResetAfterID)
	assert.Equal(t, resetID, got.NextAfterID)
	assert.Empty(t, got.Events)
	require.Len(t, got.Hints, 1)

	wantNext := "kata events --after " + strconv.FormatInt(resetID, 10) + " --project spoke-project --workspace '" + strings.ReplaceAll(workspace, "'", `'\''`) + "' --json --quiet --limit 50"
	if runtime.GOOS == "windows" {
		wantNext = "& 'kata' 'events' '--after' '" + strconv.FormatInt(resetID, 10) + "' '--project' 'spoke-project' '--workspace' '" + strings.ReplaceAll(workspace, "'", "''") + "' '--json' '--quiet' '--limit' '50'"
	}
	assert.Equal(t, cli.Hint{
		Code:    "reset_required",
		Message: "reload current state, then resume with " + wantNext,
		Next:    wantNext,
	}, got.Hints[0])

	// Running the emitted next command advances past the purge marker and picks up new events.
	afterPurge := realdaemon.CreateIssueViaHTTP(t, env, dir, "after purge")
	followOut, followStderr, err := clitest.ExecuteRootCapture(t, ctx, clitest.RetryShellArgs(t, got.Hints[0].Next)...)
	require.NoError(t, err, followStderr)
	assert.Empty(t, followStderr)
	var follow struct {
		ResetRequired bool       `json:"reset_required"`
		Hints         []cli.Hint `json:"hints"`
		Events        []struct {
			Type         string  `json:"type"`
			IssueShortID *string `json:"issue_short_id"`
		} `json:"events"`
	}
	require.NoError(t, json.Unmarshal([]byte(followOut), &follow))
	assert.False(t, follow.ResetRequired)
	assert.Empty(t, follow.Hints)
	require.Len(t, follow.Events, 1)
	assert.Equal(t, "issue.created", follow.Events[0].Type)
	require.NotNil(t, follow.Events[0].IssueShortID)
	assert.Equal(t, afterPurge, *follow.Events[0].IssueShortID)
}

func TestEvents_NegativeAfterRejected(t *testing.T) {
	_, err := realdaemon.RunCmdOutput(t, nil, "events", "--all", "--after=-1")
	ce := clitest.RequireCLIError(t, err, cli.ExitUsage)
	assert.Contains(t, ce.Message, "non-negative")
}

func TestEvents_NegativeLastEventIDRejected(t *testing.T) {
	_, err := realdaemon.RunCmdOutput(t, nil, "events", "--all", "--tail", "--last-event-id=-1")
	ce := clitest.RequireCLIError(t, err, cli.ExitUsage)
	assert.Contains(t, ce.Message, "non-negative")
}

// TestEvents_TailRejectsOneShotFlags covers hammer-test finding #6:
// --tail with --limit or --after used to be silently accepted, even
// though those flags are documented as one-shot mode. --limit 1
// still streamed indefinitely. Now both reject as KindUsage.
func TestEvents_TailRejectsOneShotFlags(t *testing.T) {
	for _, args := range [][]string{
		{"events", "--tail", "--limit", "1"},
		{"events", "--tail", "--after", "5"},
	} {
		_, err := realdaemon.RunCmdOutput(t, nil, args...)
		ce := clitest.RequireCLIError(t, err, cli.ExitUsage)
		assert.Equalf(t, cli.KindUsage, ce.Kind, "args %v: wrong kind", args)
	}
}

// TestEvents_OneShotRejectsTailFlag mirrors the symmetric case:
// --last-event-id is documented as --tail-only, so passing it without
// --tail should reject loudly instead of being silently ignored.
func TestEvents_OneShotRejectsTailFlag(t *testing.T) {
	_, err := realdaemon.RunCmdOutput(t, nil, "events", "--last-event-id", "5")
	_ = clitest.RequireCLIError(t, err, cli.ExitUsage)
}

// TestEvents_OneShotRejectsNonPositiveLimit: parallel to list/ready,
// --limit 0/-1 in one-shot mode rejects with KindValidation. Search
// has the same check after hammer-test #5.
func TestEvents_OneShotRejectsNonPositiveLimit(t *testing.T) {
	for _, lim := range []string{"0", "-1"} {
		_, err := realdaemon.RunCmdOutput(t, nil, "events", "--limit", lim)
		_ = clitest.RequireCLIError(t, err, cli.ExitValidation)
	}
}

func TestEvents_TailLastEventIDAheadOfHeadResetsAndDeliversNewEvents(t *testing.T) {
	t.Run("agent", func(t *testing.T) {
		env := testenv.New(t)
		dir := clitest.InitBoundWorkspace(t, env.URL, "https://github.com/example/kata.git")
		head, err := env.DB.MaxEventID(t.Context())
		require.NoError(t, err)
		require.Positive(t, head)

		ctx, cancel := context.WithTimeout(clitest.ContextWithBaseURL(t.Context(), env.URL), 5*time.Second)
		defer cancel()
		a := clitest.StartAsyncCLI(t, ctx, "--workspace", dir, "--agent", "events", "--tail", "--last-event-id", clitest.Itoa(head+1000))
		defer a.Stop()

		wantReset := "OK events reset_required=true reset_after_id=" + clitest.Itoa(head)
		out := a.AwaitOutput(func(s string) bool {
			return strings.Contains(s, wantReset+"\n")
		}, 2*time.Second)
		assert.Contains(t, out, wantReset)

		probe := realdaemon.CreateIssueViaHTTP(t, env, dir, "probe")
		out = a.AwaitOutput(func(s string) bool {
			return strings.Contains(s, "issue="+probe)
		}, 2*time.Second)
		assert.Contains(t, out, "OK event id="+clitest.Itoa(head+1)+" type=issue.created issue="+probe)
	})

	t.Run("json_empty_daemon", func(t *testing.T) {
		env := testenv.New(t)

		ctx, cancel := context.WithTimeout(clitest.ContextWithBaseURL(t.Context(), env.URL), 5*time.Second)
		defer cancel()
		a := clitest.StartAsyncCLI(t, ctx, "events", "--all", "--tail", "--json", "--last-event-id", "1000")
		defer a.Stop()

		out := a.AwaitOutput(func(s string) bool {
			return strings.Contains(s, `"reset_required":true,"reset_after_id":0`)
		}, 2*time.Second)
		assert.Contains(t, out, `"reset_required":true,"reset_after_id":0`)

		dir := clitest.InitBoundWorkspace(t, env.URL, "https://github.com/example/kata.git")
		probe := realdaemon.CreateIssueViaHTTP(t, env, dir, "probe")
		out = a.AwaitOutput(func(s string) bool {
			return strings.Contains(s, `"issue_short_id":"`+probe+`"`)
		}, 2*time.Second)
		assert.Contains(t, out, `"type":"issue.created"`)
		assert.Contains(t, out, `"issue_short_id":"`+probe+`"`)
	})
}
