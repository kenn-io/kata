package commands

import (
	"bytes"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/db"
)

func TestDelete_NoForceIsValidationError(t *testing.T) {
	f := clitest.NewFixture(t)
	short := clitest.CreateIssueViaHTTP(t, f.Env, f.Dir, "to be deleted")

	err := f.Execute("delete", short)
	ce := clitest.RequireCLIError(t, err, cli.ExitValidation)
	assert.Contains(t, ce.Message, "--force")
}

func TestDelete_ForceWithConfirmSoftDeletes(t *testing.T) {
	f := clitest.NewFixture(t)
	short := clitest.CreateIssueViaHTTP(t, f.Env, f.Dir, "to be deleted")

	require.NoError(t, f.Execute("delete", short, "--force", "--confirm", "DELETE kata#"+short))
	assert.Contains(t, f.Buf.String(), "deleted")
}

func TestDelete_ReasonIsRecordedOnTheDeleteEvent(t *testing.T) {
	f := clitest.NewFixture(t)
	issue := clitest.CreateIssueViaHTTPFull(t, f.Env, f.Dir, "to be deleted")

	require.NoError(t, f.Execute("delete", issue.ShortID, "--force", "--confirm", "DELETE kata#"+issue.ShortID,
		"--reason", "duplicate of the import task"))

	events, err := f.Env.DB.EventsAfter(t.Context(), db.EventsAfterParams{
		IssueUID: issue.UID, Types: []string{"issue.soft_deleted"}, Limit: 10,
	})
	require.NoError(t, err)
	require.Len(t, events, 1)
	var payload struct {
		Reason string `json:"reason"`
	}
	require.NoError(t, json.Unmarshal([]byte(events[0].Payload), &payload))
	assert.Equal(t, "duplicate of the import task", payload.Reason)
}

func TestDelete_ReasonRejectsOldDaemon(t *testing.T) {
	env, dir, _ := clitest.SetupCLIWorkspace(t)
	short := clitest.CreateIssueViaHTTP(t, env, dir, "to be deleted")
	target, err := url.Parse(env.URL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	var deletes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/health" {
			_, _ = w.Write([]byte(`{"ok":true,"api_schema_version":"0.72.0"}`))
			return
		}
		if strings.HasSuffix(r.URL.Path, "/actions/delete") {
			deletes.Add(1)
		}
		proxy.ServeHTTP(w, r)
	}))
	defer server.Close()
	old := *env
	old.URL = server.URL

	_, err = clitest.RunCLICapture(t, &old, dir, "delete", short, "--force", "--confirm", "DELETE kata#"+short,
		"--reason", "duplicate of the import task")
	require.ErrorContains(t, err, "requires daemon API 0.73.0")
	assert.Zero(t, deletes.Load())
}

func TestDelete_AgentOutput(t *testing.T) {
	env, dir, _ := clitest.SetupCLIWorkspace(t)
	short := clitest.CreateIssueViaHTTP(t, env, dir, "to be deleted")

	out := clitest.RunCLI(t, env, dir, "--agent", "delete", short, "--force", "--confirm", "DELETE kata#"+short)

	assert.Regexp(t, `(?m)^OK delete \S+`, out)
	assert.Contains(t, out, "Status: deleted")
	assert.NotContains(t, out, "Status: open")
	assert.Contains(t, out, "Undo: kata restore kata#"+short+" --agent")
}

func TestDelete_AgentUndoUsesQualifiedRef(t *testing.T) {
	clitest.ResetFlags(t)
	cli.Flags.Mode = cli.OutputAgent
	var buf bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&buf)
	body := []byte(`{"issue":{"short_id":"abc4","qualified_id":"other#abc4","title":"to be deleted","status":"open"},"changed":true}`)

	require.NoError(t, printDestructive(cmd, "other#abc4", "other", "delete", body))

	out := buf.String()
	assert.Contains(t, out, "Undo: kata restore other#abc4 --agent")
	assert.NotContains(t, out, "Undo: kata restore abc4 --agent")
}

func TestDelete_AgentUndoQuotesQualifiedRefForShell(t *testing.T) {
	clitest.ResetFlags(t)
	cli.Flags.Mode = cli.OutputAgent
	var buf bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&buf)
	body := []byte(`{"issue":{"short_id":"abc4","qualified_id":"Kata Tracker#abc4","title":"to be deleted","status":"open"},"changed":true}`)

	require.NoError(t, printDestructive(cmd, "Kata Tracker#abc4", "Kata Tracker", "delete", body))

	out := buf.String()
	assert.Contains(t, out, "Undo: kata restore 'Kata Tracker#abc4' --agent")
	assert.NotContains(t, out, "Undo: kata restore Kata Tracker#abc4 --agent")
}

func TestDelete_ConfirmMismatchIsExit6(t *testing.T) {
	f := clitest.NewFixture(t)
	short := clitest.CreateIssueViaHTTP(t, f.Env, f.Dir, "to be deleted")

	err := f.Execute("delete", short, "--force", "--confirm", "DELETE wrong")
	ce := clitest.RequireCLIError(t, err, cli.ExitConfirm)
	assert.True(t, strings.Contains(ce.Code, "confirm_mismatch"))
}

// TestDelete_NoTTYNoConfirmIsConfirmRequired pins the ResolveConfirm branch
// where stdin isn't a TTY and --confirm wasn't passed.
func TestDelete_NoTTYNoConfirmIsConfirmRequired(t *testing.T) {
	clitest.StubIsTTY(t, false)
	f := clitest.NewFixture(t)
	short := clitest.CreateIssueViaHTTP(t, f.Env, f.Dir, "to be deleted")

	err := f.Execute("delete", short, "--force")
	ce := clitest.RequireCLIError(t, err, cli.ExitConfirm)
	assert.Equal(t, "confirm_required", ce.Code)
}
