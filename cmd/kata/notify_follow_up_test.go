package main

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
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
)

// Contract: one ask can park its issue, without changing other requests or its owner.
func TestNotifyFollowUpSharedScheduleAndOutput(t *testing.T) {
	env, dir, pid, ref := setupWorkspaceWithIssue(t, "Await an answer")
	runCLI(t, env, dir, "notify", ref, "--to", "other-person", "--message", "Keep this ask")
	before, err := env.DB.IssueByShortID(t.Context(), pid, ref, db.IncludeDeletedNo)
	require.NoError(t, err)
	other := notificationMetadata(t, []byte(before.Metadata))[notificationMetadataKey("other-person")]
	out := runCLIAs(t, env, dir, "coordinator", "--agent", "notify", ref,
		"--to", "alex-outside", "--message", "Please decide", "--follow-up", "2099-11-10")
	require.Contains(t, out, "scheduled_on=2099-11-10")
	out = runCLIAs(t, env, dir, "coordinator", "notify", ref,
		"--to", "alex-outside", "--message", "Please decide", "--follow-up", "2099-11-10")
	require.Contains(t, out, "scheduled_on=2099-11-10")
	out = runCLIAs(t, env, dir, "coordinator", "--json", "notify", ref,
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
	require.Contains(t, runCLI(t, env, dir, "inbox", "--for", "alex-outside"), "Please decide")
	require.NotContains(t, runCLI(t, env, dir, "ready", "--agent"), ref)
	runCLI(t, env, dir, "notify", ref, "--to", "alex-outside", "--clear")
	issue := fetchMetaIssueViaHTTP(t, env, pid, ref)
	metadata := notificationMetadata(t, issue.Issue.Metadata)
	require.Equal(t, `"2099-11-10"`, metadata["scheduled_on"])
	require.JSONEq(t, other, metadata[notificationMetadataKey("other-person")])
	after, err := env.DB.IssueByID(t.Context(), before.ID)
	require.NoError(t, err)
	require.Equal(t, before.Owner, after.Owner)
	require.NotContains(t, metadata, notificationMetadataKey("alex-outside"))
	// Existing calls keep their output shape even when the issue has a date.
	out = runCLI(t, env, dir, "--agent", "notify", ref, "--to", "alex-outside", "--message", "Again")
	require.NotContains(t, out, "scheduled_on=")
}

func TestNotifyFollowUpRejectsInvalidDatesWithoutReplacingAsk(t *testing.T) {
	env, dir, pid, ref := setupWorkspaceWithIssue(t, "Reject incomplete asks")
	runCLI(t, env, dir, "notify", ref, "--to", "alex", "--message", "Original", "--follow-up", "2099-11-10")
	before := fetchMetaIssueViaHTTP(t, env, pid, ref)
	for _, value := range []string{"", "-", "monday", "2099-02-30", "2099-11-10T09:00:00-07:00"} {
		_, err := runCLICapture(t, env, dir, "notify", ref, "--to", "alex", "--message", "Replace", "--follow-up", value)
		_ = requireCLIError(t, err, ExitValidation)
		after := fetchMetaIssueViaHTTP(t, env, pid, ref)
		require.Equal(t, before.Issue, after.Issue)
	}
	_, err := runCLICapture(t, env, dir, "notify", ref, "--to", "alex", "--clear", "--follow-up", "2099-11-11")
	_ = requireCLIError(t, err, ExitValidation)
	require.Contains(t, runCLI(t, env, dir, "inbox", "--for", "alex"), "Original")
}

func TestNotifyFollowUpWithReplyBroadcastAndQuiet(t *testing.T) {
	env, dir, pid, ref := setupWorkspaceWithIssue(t, "Await review")
	issue, err := env.DB.IssueByShortID(t.Context(), pid, ref, db.IncludeDeletedNo)
	require.NoError(t, err)
	comment, _, err := env.DB.CreateComment(t.Context(), db.CreateCommentParams{IssueID: issue.ID, Author: "reader", Teammate: "review", Body: "Finding"})
	require.NoError(t, err)
	out := runCLIAs(t, env, dir, "coordinator", "--json", "notify", ref, "--to", "reader/review", "--re", comment.UID,
		"--message", "Inspect", "--follow-up", "2099-11-10T09:30")
	require.Contains(t, out, `"scheduled_on":"2099-11-10T09:30"`)
	storedReply := fetchMetaIssueViaHTTP(t, env, pid, ref)
	var reply notificationValue
	require.NoError(t, json.Unmarshal([]byte(notificationMetadata(t, storedReply.Issue.Metadata)[notificationMetadataKey("reader/review")]), &reply))
	require.Equal(t, comment.UID, reply.Re)
	out = runCLIAs(t, env, dir, "coordinator", "--agent", "--quiet", "notify", ref, "--broadcast", "--teammates",
		"--message", "Inspect together", "--follow-up", "2099-11-11")
	require.Empty(t, strings.TrimSpace(out))
	stored := fetchMetaIssueViaHTTP(t, env, pid, ref)
	metadata := notificationMetadata(t, stored.Issue.Metadata)
	require.Equal(t, `"2099-11-11"`, metadata["scheduled_on"])
	for _, recipient := range []string{"reader", "reader/review"} {
		var request notificationValue
		require.NoError(t, json.Unmarshal([]byte(metadata[notificationMetadataKey(recipient)]), &request))
		require.Equal(t, notificationValue{From: "coordinator", Message: "Inspect together", Broadcast: true}, request)
	}
}

// Reaching the shared date reminds the current owner, or the author when unowned.
func TestNotifyFollowUpDueReminder(t *testing.T) {
	for _, owned := range []bool{false, true} {
		t.Run(fmt.Sprint(owned), func(t *testing.T) {
			env, dir, pid, ref := setupWorkspaceWithIssue(t, "Await external response")
			issue, err := env.DB.IssueByShortID(t.Context(), pid, ref, db.IncludeDeletedNo)
			require.NoError(t, err)
			recipient := issue.Author
			if owned {
				_, _, _, err = env.DB.UpdateOwner(t.Context(), issue.ID, new("waiting-owner"), "coordinator")
				require.NoError(t, err)
				recipient = "waiting-owner"
			}
			runCLIAs(t, env, dir, "sender", "notify", ref, "--to", "alex-outside", "--message", "Please respond", "--follow-up", "2099-11-10T09:30")
			sweeper := daemon.NewDueNotificationSweeper(env.DB, daemon.NewEventPublisher(env.Broadcaster, nil), "UTC")
			require.NoError(t, sweeper.RunOnce(t.Context(), time.Date(2099, 11, 10, 9, 29, 0, 0, time.UTC)))
			require.Empty(t, strings.TrimSpace(runCLI(t, env, dir, "inbox", "--for", recipient, "--context")))
			require.NoError(t, sweeper.RunOnce(t.Context(), time.Date(2099, 11, 10, 9, 30, 0, 0, time.UTC)))
			require.Contains(t, runCLI(t, env, dir, "inbox", "--for", recipient), "Scheduled date reached: 2099-11-10T09:30")
			require.Contains(t, runCLI(t, env, dir, "inbox", "--for", "alex-outside"), "Please respond")
		})
	}
}

func TestNotifyFollowUpKeepsRecurrence(t *testing.T) {
	env, dir, pid, ref := setupWorkspaceWithIssue(t, "Weekly review")
	runCLI(t, env, dir, "schedule", ref, "2099-11-02", "--repeat", "FREQ=WEEKLY", "--timezone", "UTC")
	before, err := env.DB.ListRecurrencesByProject(t.Context(), pid)
	require.NoError(t, err)
	require.Len(t, before, 1)
	original, err := env.DB.IssueByShortID(t.Context(), pid, ref, db.IncludeDeletedNo)
	require.NoError(t, err)
	runCLI(t, env, dir, "notify", ref, "--to", "alex", "--message", "Please decide", "--follow-up", "2099-11-04")
	after, err := env.DB.ListRecurrencesByProject(t.Context(), pid)
	require.NoError(t, err)
	require.Equal(t, before, after)
	updated, err := env.DB.IssueByID(t.Context(), original.ID)
	require.NoError(t, err)
	require.Equal(t, original.RecurrenceID, updated.RecurrenceID)
	require.Equal(t, original.OccurrenceKey, updated.OccurrenceKey)
	runCLI(t, env, dir, "close", ref, "--done", "--message", "Completed the weekly review and recorded the decision.", "--evidence", "test:review outcome checked")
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
	env, dir, pid, ref := setupWorkspaceWithIssue(t, "Old daemon compatibility")
	before, err := env.DB.IssueByShortID(t.Context(), pid, ref, db.IncludeDeletedNo)
	require.NoError(t, err)
	cursor, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	target, err := url.Parse(env.URL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	var mutations atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && (strings.HasSuffix(r.URL.Path, "/notifications") || strings.HasSuffix(r.URL.Path, "/metadata")) {
			mutations.Add(1)
		}
		if r.URL.Path == "/api/v1/health" {
			_, _ = w.Write([]byte(`{"ok":true,"api_schema_version":"0.113.0"}`))
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	resetFlags(t)
	cmd := newRootCmd()
	cmd.SetContext(contextWithBaseURL(t.Context(), server.URL))
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"--workspace", dir, "notify", ref, "--to", "alex", "--message", "Ask", "--follow-up", "2099-11-10"})
	err = cmd.Execute()
	cli := requireCLIError(t, err, ExitValidation)
	require.Equal(t, "daemon_api_too_old", cli.Code)
	require.Contains(t, err.Error(), "notify --follow-up requires daemon API 0.114.0")
	require.Zero(t, mutations.Load())
	after, err := env.DB.IssueByID(t.Context(), before.ID)
	require.NoError(t, err)
	require.Equal(t, before, after)
	afterCursor, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	require.Equal(t, cursor, afterCursor)
}
