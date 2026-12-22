package main

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestCommentFindingFlagsCLI(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: pid, Title: "Review", Author: "tester"})
	require.NoError(t, err)
	ref := issue.ShortID
	first := runCLI(t, env, dir, "comment", ref, "--finding", "major", "--scope", "internal/parser.go:L10-L20", "--finding-key", "review-r1-1", "-m", "The parser drops the last value.")
	require.Contains(t, first, "comment appended")
	again := runCLI(t, env, dir, "comment", ref, "--finding", "blocker", "--finding-key", "review-r1-1", "-m", "Same finding, later round.")
	require.Contains(t, again, "finding already recorded with this key as major", "a reused key names the stored severity")
	require.Contains(t, again, "unchanged; check status with kata show <ref> --findings all and refute the resolution to reopen")
	comments, err := env.DB.CommentsByIssue(t.Context(), issue.ID)
	require.NoError(t, err)
	require.Equal(t, db.CommentFinding{FindingSeverity: "major", FindingScope: "internal/parser.go:L10-L20", FindingKey: "review-r1-1"}, comments[0].CommentFinding)

	handle := "c:" + strings.ToLower(comments[0].UID[20:])
	runCLI(t, env, dir, "comment", ref, "--accept-risk", handle, "-m", "Only the offline importer reaches this path, and nobody runs it.")
	comments, err = env.DB.CommentsByIssue(t.Context(), issue.ID)
	require.NoError(t, err)
	require.Len(t, comments, 2)
	require.Equal(t, comments[0].UID, comments[1].ReplyToUID)
	require.Equal(t, db.ReplyKindAcceptRisk, comments[1].ReplyKind)
}

func TestCommentFindingFlagsUsage(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want []string
	}{
		{[]string{"comment", "abc4", "--finding", "", "-m", "body"}, []string{"blocker", "major", "nit"}},
		{[]string{"comment", "abc4", "--finding", "   ", "-m", "body"}, []string{"blocker", "major", "nit"}},
		{[]string{"comment", "abc4", "--finding", "major", "--finding-key", "", "-m", "body"}, []string{"--finding-key"}},
		{[]string{"comment", "abc4", "--finding", "major", "--finding-key", "   ", "-m", "body"}, []string{"--finding-key"}},
		{[]string{"show", "abc4", "--findings="}, []string{"--findings must be open or all"}},
		{[]string{"show", "abc4", "--comment", "c:abcdef", "--findings", "open"}, []string{"--comment", "--findings"}},
		{[]string{"show", "abc4", "--comment", "last", "--findings", "open"}, []string{"--comment", "--findings"}},
		{[]string{"show", "abc4", "--json", "--planning-dates", "--findings", "all"}, []string{"--planning-dates", "--findings"}},
		{[]string{"comment", "abc4", "--scope", "a.go", "-m", "body"}, []string{"--scope and --finding-key require --finding"}},
		{[]string{"comment", "abc4", "--finding", "nit", "--reply", "c:abc123", "-m", "body"}, []string{"finding", "reply"}},
		{[]string{"comment", "abc4", "--accept-risk", "c:abc123", "--confirm", "c:abc123", "-m", "body"}, []string{"accept-risk", "confirm"}},
	} {
		resetRunEEntered(t)
		resetFlags(t)
		_, stderr, err := executeRootCapture(t, t.Context(), tc.args...)
		require.Error(t, err, tc.args)
		for _, want := range tc.want {
			require.Contains(t, stderr+err.Error(), want, tc.args)
		}
	}
}

func TestCommentFindingFlagsRejectOlderDaemons(t *testing.T) {
	t.Setenv("KATA_TEAMMATE", "")
	for _, args := range [][]string{
		{"comment", "abc1", "--finding", "blocker", "--body", "Finding"},
		{"comment", "abc1", "--accept-risk", "c:abcdef", "--body", strings.Repeat("rationale ", 5)},
	} {
		var commentCalls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/health":
				_ = json.MarshalWrite(w, map[string]any{"ok": true, "api_schema_version": "0.134.0"})
			case "/api/v1/projects/resolve":
				_, _ = w.Write([]byte(`{"project":{"id":1,"name":"example-project","uid":"01HAAAAAAAAAAAAAAAAAAAAAAA"}}`))
			default:
				commentCalls.Add(1)
				http.NotFound(w, r)
			}
		}))
		resetRunEEntered(t)
		resetFlags(t)
		_, _, err := executeRootCapture(t, contextWithBaseURL(t.Context(), server.URL), append([]string{"--project", "example-project"}, args...)...)
		server.Close()
		var cliErr *cliError
		require.ErrorAs(t, err, &cliErr, args)
		require.Equal(t, "daemon_api_too_old", cliErr.Code)
		require.Zero(t, commentCalls.Load())
	}
}

func TestShowFindingsAndCloseWarningCLI(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: pid, Title: "Review", Author: "tester"})
	require.NoError(t, err)
	ref := issue.ShortID
	runCLI(t, env, dir, "comment", ref, "--finding", "blocker", "--scope", "internal/parser.go:L10", "-m", "The parser drops the last value.")
	runCLI(t, env, dir, "comment", ref, "--finding", "major", "-m", "The old importer misses a value.")
	runCLI(t, env, dir, "comment", ref, "-m", "A plain note.")
	comments, err := env.DB.CommentsByIssue(t.Context(), issue.ID)
	require.NoError(t, err)
	blocker := "c:" + strings.ToLower(comments[0].UID[20:])
	major := "c:" + strings.ToLower(comments[1].UID[20:])
	runCLI(t, env, dir, "comment", ref, "--accept-risk", major, "-m", "The old importer is retired and its remaining risk is accepted.")

	human := runCLI(t, env, dir, "show", ref, "--findings", "open")
	require.Contains(t, human, "blocker finding · open · scope internal/parser.go:L10")
	require.NotContains(t, human, "A plain note.")
	agent := runCLI(t, env, dir, "--agent", "show", ref, "--findings", "all")
	require.Contains(t, agent, "finding_severity")
	require.Contains(t, agent, "finding_status")
	index := runCLI(t, env, dir, "--agent", "show", ref, "--findings", "all", "--comments", "index")
	require.Contains(t, index, "finding_severity=blocker finding_status=open")
	require.Contains(t, index, "finding_severity=major finding_status=resolved")
	humanIndex := runCLI(t, env, dir, "show", ref, "--findings", "all", "--comments", "index")
	require.Contains(t, humanIndex, "blocker finding · open")
	require.Contains(t, humanIndex, "major finding · resolved")

	closed := runCLI(t, env, dir, "close", ref, "--done", "--message", "Implemented the example behavior and ran the focused tests.", "--test", "go test ./internal/example")
	require.Contains(t, closed, "1 open blocker finding(s): "+blocker)
	require.Contains(t, closed, "reopen", "the hint names a step that works on a closed issue")
}
