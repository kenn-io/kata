package commands

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/daemon/sweep"
	"go.kenn.io/kata/internal/db"
)

// Contract: one ask can park its issue and report the stored date.
func TestNotifyFollowUpSharedScheduleAndOutput(t *testing.T) {
	env, dir, pid, ref := clitest.SetupWorkspaceWithIssue(t, "Await an answer")
	out := clitest.RunCLIAs(t, env, dir, "coordinator", "--agent", "notify", ref,
		"--to", "alex-outside", "--message", "Please decide", "--follow-up", "2099-11-10")
	require.Contains(t, out, "scheduled_on=2099-11-10")
	out = clitest.RunCLIAs(t, env, dir, "coordinator", "notify", ref,
		"--to", "alex-outside", "--message", "Please decide", "--follow-up", "2099-11-10")
	require.Contains(t, out, "scheduled_on=2099-11-10")
	out = clitest.RunCLIAs(t, env, dir, "coordinator", "--json", "notify", ref,
		"--to", "alex-outside", "--message", "Please decide", "--follow-up", "2099-11-10")
	var result struct {
		Changed bool `json:"changed"`
		Issue   struct {
			Metadata struct {
				ScheduledOn string `json:"scheduled_on"`
			} `json:"metadata"`
		} `json:"issue"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &result))
	require.False(t, result.Changed)
	require.Equal(t, "2099-11-10", result.Issue.Metadata.ScheduledOn)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(out), &fields))
	require.NotContains(t, fields, "scheduled_on")
	clitest.RunCLI(t, env, dir, "notify", ref, "--to", "alex-outside", "--clear")
	issue := fetchMetaIssueViaHTTP(t, env, pid, ref)
	metadata := notificationMetadata(t, issue.Issue.Metadata)
	require.Equal(t, `"2099-11-10"`, metadata["scheduled_on"])
	require.NotContains(t, metadata, notificationMetadataKey("alex-outside"))
	// Existing calls keep their output shape even when the issue has a date.
	out = clitest.RunCLI(t, env, dir, "--agent", "notify", ref, "--to", "alex-outside", "--message", "Again")
	require.NotContains(t, out, "scheduled_on=")
}

func TestNotifyFollowUpRejectsInvalidDatesWithoutReplacingAsk(t *testing.T) {
	env, dir, pid, ref := clitest.SetupWorkspaceWithIssue(t, "Reject incomplete asks")
	clitest.RunCLI(t, env, dir, "notify", ref, "--to", "alex", "--message", "Original", "--follow-up", "2099-11-10")
	before := fetchMetaIssueViaHTTP(t, env, pid, ref)
	for _, value := range []string{"", "-", "monday"} {
		_, err := clitest.RunCLICapture(t, env, dir, "notify", ref, "--to", "alex", "--message", "Replace", "--follow-up", value)
		_ = clitest.RequireCLIError(t, err, cli.ExitValidation)
		after := fetchMetaIssueViaHTTP(t, env, pid, ref)
		require.Equal(t, before.Issue, after.Issue)
	}
	_, err := clitest.RunCLICapture(t, env, dir, "notify", ref, "--to", "alex", "--clear", "--follow-up", "2099-11-11")
	_ = clitest.RequireCLIError(t, err, cli.ExitValidation)
	_, err = clitest.RunCLICapture(t, env, dir, "notify", ref, "--broadcast", "--message", "All", "--follow-up", "2099-11-11")
	_ = clitest.RequireCLIError(t, err, cli.ExitValidation)
	require.Contains(t, clitest.RunCLI(t, env, dir, "inbox", "--for", "alex"), "Original")
}

func TestNotifyFollowUpQuiet(t *testing.T) {
	env, dir, pid, ref := clitest.SetupWorkspaceWithIssue(t, "Await review")
	out := clitest.RunCLIAs(t, env, dir, "coordinator", "--agent", "--quiet", "notify", ref,
		"--to", "reader", "--message", "Inspect", "--follow-up", "2099-11-11")
	require.Empty(t, strings.TrimSpace(out))
	stored := fetchMetaIssueViaHTTP(t, env, pid, ref)
	require.Equal(t, `"2099-11-11"`, notificationMetadata(t, stored.Issue.Metadata)["scheduled_on"])
}

// Reaching the shared date reminds the current owner, or the author when unowned.
func TestNotifyFollowUpDueReminder(t *testing.T) {
	for _, owned := range []bool{false, true} {
		t.Run(fmt.Sprint(owned), func(t *testing.T) {
			env, dir, pid, ref := clitest.SetupWorkspaceWithIssue(t, "Await external response")
			issue, err := env.DB.IssueByShortID(t.Context(), pid, ref, db.IncludeDeletedNo)
			require.NoError(t, err)
			recipient := issue.Author
			if owned {
				_, _, _, err = env.DB.UpdateOwner(t.Context(), issue.ID, new("waiting-owner"), "coordinator")
				require.NoError(t, err)
				recipient = "waiting-owner"
			}
			clitest.RunCLIAs(t, env, dir, "sender", "notify", ref, "--to", "alex-outside", "--message", "Please respond", "--follow-up", "2099-11-10T09:30")
			sweeper := sweep.NewDueNotificationSweeper(env.DB, httpd.NewEventPublisher(env.Broadcaster, nil), "UTC")
			require.NoError(t, sweeper.RunOnce(t.Context(), time.Date(2099, 11, 10, 9, 29, 0, 0, time.UTC)))
			require.Empty(t, strings.TrimSpace(clitest.RunCLI(t, env, dir, "inbox", "--for", recipient, "--context")))
			require.NoError(t, sweeper.RunOnce(t.Context(), time.Date(2099, 11, 10, 9, 30, 0, 0, time.UTC)))
			require.Contains(t, clitest.RunCLI(t, env, dir, "inbox", "--for", recipient), "Scheduled date reached: 2099-11-10T09:30")
			require.Contains(t, clitest.RunCLI(t, env, dir, "inbox", "--for", "alex-outside"), "Please respond")
		})
	}
}

func TestNotifyFollowUpKeepsRecurrence(t *testing.T) {
	env, dir, pid, ref := clitest.SetupWorkspaceWithIssue(t, "Weekly review")
	clitest.RunCLI(t, env, dir, "schedule", ref, "2099-11-02", "--repeat", "FREQ=WEEKLY", "--timezone", "UTC")
	before, err := env.DB.ListRecurrencesByProject(t.Context(), pid)
	require.NoError(t, err)
	require.Len(t, before, 1)
	original, err := env.DB.IssueByShortID(t.Context(), pid, ref, db.IncludeDeletedNo)
	require.NoError(t, err)
	clitest.RunCLI(t, env, dir, "notify", ref, "--to", "alex", "--message", "Please decide", "--follow-up", "2099-11-04")
	after, err := env.DB.ListRecurrencesByProject(t.Context(), pid)
	require.NoError(t, err)
	require.Equal(t, before, after)
	updated, err := env.DB.IssueByID(t.Context(), original.ID)
	require.NoError(t, err)
	require.Equal(t, original.RecurrenceID, updated.RecurrenceID)
	require.Equal(t, original.OccurrenceKey, updated.OccurrenceKey)
	clitest.RunCLI(t, env, dir, "close", ref, "--done", "--message", "Completed the weekly review and recorded the decision.", "--evidence", "test:review outcome checked")
	issues, err := env.DB.ListIssues(t.Context(), db.ListIssuesParams{ProjectID: pid})
	require.NoError(t, err)
	require.Len(t, issues, 2)
	for _, issue := range issues {
		if issue.ID != updated.ID {
			require.Equal(t, `"2099-11-09"`, notificationMetadata(t, []byte(issue.Metadata))["scheduled_on"])
		}
	}
}

// Older daemons must reject follow-up before any notification mutation.
func TestNotifyFollowUpOldDaemonRejectsWithoutFallback(t *testing.T) {
	env, dir, _, ref := clitest.SetupWorkspaceWithIssue(t, "Old daemon compatibility")
	target, err := url.Parse(env.URL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	var mutations atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && (strings.HasSuffix(r.URL.Path, "/notifications") || strings.HasSuffix(r.URL.Path, "/metadata")) {
			mutations.Add(1)
		}
		if r.URL.Path == "/api/v1/health" {
			// 0.116.0 is the release immediately before APIVersionNotifyFollowUp.
			_, _ = w.Write([]byte(`{"ok":true,"api_schema_version":"0.116.0"}`))
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	clitest.ResetFlags(t)
	cmd := clitest.NewRootCmd()
	cmd.SetContext(clitest.ContextWithBaseURL(t.Context(), server.URL))
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"--workspace", dir, "notify", ref, "--to", "alex", "--message", "Ask", "--follow-up", "2099-11-10"})
	err = cmd.Execute()
	cli := clitest.RequireCLIError(t, err, cli.ExitValidation)
	require.Equal(t, "daemon_api_too_old", cli.Code)
	require.Contains(t, err.Error(), "notify --follow-up requires daemon API 0.120.0")
	require.Zero(t, mutations.Load())
}
