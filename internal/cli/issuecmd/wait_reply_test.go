package issuecmd

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/notification"
)

func TestWaitReplyDiscoveryTimeoutUsesWaitDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stdout, err := runWaitReplyDiscoveryUntilContextDone(t, time.Second, 0)
		_ = clitest.RequireCLIError(t, err, ExitWaitTimeout)

		result := parseWaitJSON(t, stdout)
		require.True(t, result.TimedOut)
		require.Equal(t, []string{"example-project#abcd"}, result.Pending)
	})
}

func TestWaitReplyDiscoveryParentDeadlineIsNotWaitTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, err := runWaitReplyDiscoveryUntilContextDone(t, 4*time.Second, 2*time.Second)
		require.Error(t, err)
		if cliErr, ok := errors.AsType[*cli.Error](err); ok {
			require.NotEqual(t, ExitWaitTimeout, cliErr.ExitCode)
		}
	})
}

func runWaitReplyDiscoveryUntilContextDone(t *testing.T, waitTimeout, parentTimeout time.Duration) (string, error) {
	t.Helper()
	var instanceRequests atomic.Int32
	server := clitest.NewMemoryServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/projects/resolve":
			_, _ = w.Write([]byte(`{"project":{"id":1,"name":"example-project"}}`))
		case "/api/v1/instance":
			instanceRequests.Add(1)
			<-r.Context().Done()
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv("KATA_AUTHOR", "")
	t.Setenv("KATA_TEAMMATE", "")
	t.Setenv("KATA_INBOX_USER", "")

	ctx := clitest.ContextWithBaseURL(t.Context(), server.URL)
	if parentTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, parentTimeout)
		t.Cleanup(cancel)
	}
	clitest.ResetFlags(t)
	stdout, _, err := clitest.ExecuteRootCapture(t, ctx,
		"--json", "wait", "example-project#abcd", "--until", "reply",
		"--timeout", waitTimeout.String(), "--poll-interval", "10ms")
	require.Equal(t, int32(1), instanceRequests.Load(), "the test must reach instance discovery")
	return stdout, err
}

// The first successful poll establishes the baseline; a startup 503 and a
// mutation of another inbox must not satisfy a reply wait.
func TestWaitReplyTransientBaselineAndRecipientIsolation(t *testing.T) {
	var polls atomic.Int32
	server := clitest.NewMemoryServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/projects/resolve":
			_, _ = w.Write([]byte(`{"project":{"id":1,"name":"example-project"}}`))
		case strings.HasPrefix(r.URL.Path, "/api/v1/projects/1/issues/"):
			n := polls.Add(1)
			if n == 1 {
				w.WriteHeader(503)
				_, _ = w.Write([]byte(`{"error":{"code":"internal","message":"restarting"}}`))
				return
			}
			slot := `{"from":"worker","message":"old","re":"finding"}`
			if n >= 4 {
				slot = `{"from":"worker","message":"new","re":"reply"}`
			}
			_, _ = fmt.Fprintf(w, `{"issue":{"short_id":"abcd","status":"open","metadata":{"notify.cmVhZGVy":%s,"notify.b3RoZXI":{"message":"poll %d"}}}}`, slot, n)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	clitest.ResetFlags(t)
	t.Setenv("KATA_INBOX_USER", "reader")
	stdout, _, err := clitest.ExecuteRootCapture(t, clitest.ContextWithBaseURL(t.Context(), server.URL), "--json", "wait", "example-project#abcd", "--until", "reply", "--timeout", "5s", "--poll-interval", "25ms")
	require.NoError(t, err)
	require.GreaterOrEqual(t, polls.Load(), int32(4))
	out := parseWaitJSON(t, stdout)
	require.Len(t, out.Results, 1)
	require.Equal(t, "reply", out.Results[0].Reason)
}

func TestWaitReplyExplicitActorOverridesAuthenticatedActor(t *testing.T) {
	var polls atomic.Int32
	authenticatedKey := notification.MetadataKey("authenticated-user")
	requestedKey := notification.MetadataKey("requested-user")
	server := clitest.NewMemoryServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/projects/resolve":
			_, _ = w.Write([]byte(`{"project":{"id":1,"name":"example-project"}}`))
		case r.URL.Path == "/api/v1/instance":
			_, _ = w.Write([]byte(`{"auth":{"actor":"authenticated-user"}}`))
		case strings.HasPrefix(r.URL.Path, "/api/v1/projects/1/issues/"):
			poll := polls.Add(1)
			requestedReply := `{"message":"before"}`
			if poll >= 2 {
				requestedReply = `{"message":"after"}`
			}
			_, _ = fmt.Fprintf(w,
				`{"issue":{"short_id":"abcd","status":"open","metadata":{%q:{"message":"stable"},%q:%s}}}`,
				authenticatedKey, requestedKey, requestedReply)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv("KATA_INBOX_USER", "")
	t.Setenv("KATA_TEAMMATE", "")
	t.Setenv("KATA_AUTHOR", "")
	t.Setenv("KATA_HTTP_TIMEOUT", "")
	clitest.ResetFlags(t)
	stdout, _, err := clitest.ExecuteRootCapture(t, clitest.ContextWithBaseURL(t.Context(), server.URL),
		"--as", "requested-user", "--json", "wait", "example-project#abcd", "--until", "reply",
		"--timeout", "250ms", "--poll-interval", "10ms")
	require.NoError(t, err)
	require.GreaterOrEqual(t, polls.Load(), int32(2))
	result := parseWaitJSON(t, stdout)
	require.Len(t, result.Results, 1)
	require.Equal(t, "reply", result.Results[0].Reason)
}

func TestWaitReplyJoinAndClosedCompletion(t *testing.T) {
	for _, join := range []waitJoin{joinAny, joinAll} {
		t.Run(fmt.Sprint(join), func(t *testing.T) {
			run := waitRun{mode: waitReply, join: join, start: time.Now()}
			targets := []*waitTarget{{state: targetPending}, {state: targetPending}}
			for _, target := range targets {
				require.False(t, evalTarget(run, target, issueState{status: "open"}, ""))
			}
			require.True(t, evalTarget(run, targets[0], issueState{status: "open", reply: jsontext.Value(`{"message":"reply"}`)}, ""))
			require.Equal(t, join == joinAny, waitComplete(targets, join))
			require.True(t, evalTarget(run, targets[1], issueState{status: "closed"}, ""))
			require.Equal(t, "closed", targets[1].result.Reason)
			require.True(t, waitComplete(targets, join))
		})
	}
}

// Delivery keys a teammate's slot by the trimmed actor. A wait that infers
// its inbox from an actor with surrounding spaces must watch the same slot.
func TestWaitReplyInfersNormalizedTeammateInbox(t *testing.T) {
	var polls atomic.Int32
	deliveredKey := notification.MetadataKey("worker/review")
	server := clitest.NewMemoryServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/projects/resolve":
			_, _ = w.Write([]byte(`{"project":{"id":1,"name":"example-project"}}`))
		case r.URL.Path == "/api/v1/instance":
			_, _ = w.Write([]byte(`{"auth":{}}`))
		case strings.HasPrefix(r.URL.Path, "/api/v1/projects/1/issues/"):
			metadata := `{}`
			if polls.Add(1) >= 2 {
				metadata = fmt.Sprintf(`{%q:{"from":"reviewer","message":"latest: reply c:abc123 by reviewer","re":"reply","kind":"reply"}}`, deliveredKey)
			}
			_, _ = fmt.Fprintf(w, `{"issue":{"short_id":"abcd","status":"open","metadata":%s}}`, metadata)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv("KATA_INBOX_USER", "")
	t.Setenv("KATA_TEAMMATE", "")
	t.Setenv("KATA_AUTHOR", "")
	clitest.ResetFlags(t)
	stdout, _, err := clitest.ExecuteRootCapture(t, clitest.ContextWithBaseURL(t.Context(), server.URL),
		"--as", "worker ", "--teammate", "review", "--json", "wait", "example-project#abcd", "--until", "reply",
		"--timeout", "2s", "--poll-interval", "10ms")
	require.NoError(t, err)
	result := parseWaitJSON(t, stdout)
	require.Len(t, result.Results, 1)
	require.Equal(t, "reply", result.Results[0].Reason)
}

func TestWaitReplyOccupied(t *testing.T) {
	for _, layout := range []string{"same", "elsewhere"} {
		t.Run(layout, func(t *testing.T) {
			env, dir, pid := setupCLIWorkspace(t)
			issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: pid, Title: "Request", Author: "coordinator"})
			require.NoError(t, err)
			source := issue
			if layout == "elsewhere" {
				source, _, err = env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: pid, Title: "Finding", Author: "reviewer"})
				require.NoError(t, err)
			}
			root, _, err := env.DB.CreateComment(t.Context(), db.CreateCommentParams{IssueID: source.ID, Author: "reviewer", Body: "Finding"})
			require.NoError(t, err)
			runCLIAs(t, env, dir, "third", "notify", issue.ShortID, "--to", "coordinator", "--message", "Keep this question")
			runCLIAs(t, env, dir, "coordinator", "notify", issue.ShortID, "--to", "worker", "--re", root.UID, "--message", "Please investigate")
			client := http.DefaultClient
			target := &waitTarget{pid: pid, refForAPI: issue.ShortID, replyKey: notification.MetadataKey("coordinator")}
			poll := func() bool {
				st, msg, err := waitFetchState(t.Context(), client, env.URL, target)
				require.NoError(t, err)
				return evalTarget(waitRun{mode: waitReply, start: time.Now()}, target, st, msg)
			}
			require.False(t, poll())
			runCLIAs(t, env, dir, "worker", "comment", source.ShortID, "--reply", root.UID, "--body", "I reproduced this finding with the steps above.")
			require.True(t, poll())
			comments, err := env.DB.CommentsByIssue(t.Context(), source.ID)
			require.NoError(t, err)
			require.Equal(t, comments[1].UID, target.result.Re)
			require.Equal(t, "worker", target.result.From)
			require.Equal(t, "reply", target.result.Kind)
			current, err := env.DB.IssueByID(t.Context(), issue.ID)
			require.NoError(t, err)
			require.Contains(t, string(current.Metadata), "Keep this question")
			require.NotContains(t, string(current.Metadata), notification.MetadataKey("worker")+`"`)
		})
	}
}

func TestWaitReplyHumanComment(t *testing.T) {
	var out strings.Builder
	reporter := waitReporter{w: &out}
	target := waitTarget{arg: "abc1"}
	target.result.Reason = "reply"
	require.NoError(t, reporter.reportHuman(&target))
	target.result.Re = "comment\nuid"
	require.NoError(t, reporter.reportHuman(&target))
	require.Equal(t, "abc1 reply\nabc1 reply comment\\nuid\n", out.String())
}

func TestWaitReplyAutomatic(t *testing.T) {
	deadline, err := notification.MarshalSystem(notification.Deadline, "2026-09-16")
	require.NoError(t, err)
	for _, tc := range []struct {
		slot jsontext.Value
		want string
	}{
		{jsontext.Value(`{"from":"system","message":"Please review"}`), "OK wait abc1 reason=reply from=system\n"},
		{deadline, "OK wait abc1 reason=reply from=system automatic=deadline_on\n"},
	} {
		target := &waitTarget{arg: "abc1", replyKey: notification.MetadataKey("reader")}
		run := waitRun{mode: waitReply, start: time.Now()}
		require.False(t, evalTarget(run, target, issueState{}, ""))
		require.True(t, evalTarget(run, target, issueState{reply: tc.slot}, ""))
		var out strings.Builder
		reporter := waitReporter{w: &out}
		require.NoError(t, reporter.reportAgent(target))
		require.Equal(t, tc.want, out.String())
	}
}
