package commands

import (
	"encoding/json/v2"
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
)

func TestPostFollowupCommentFailureRecommendsSafeKeyedRetry(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		http.Error(writer, "temporary failure", http.StatusServiceUnavailable)
	}))
	t.Cleanup(server.Close)

	err := cli.PostFollowupCommentWithKey(t.Context(), server.Client(), server.URL,
		1, "abc1", "example-agent", "finished work", "", "close-comment:close-request-1")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "rerun the original kata close command with the same --idempotency-key")
}

func TestComment_AppendsToIssue(t *testing.T) {
	env, dir := clitest.SetupCLIEnv(t)
	short := clitest.CreateIssueViaHTTP(t, env, dir, "x")

	out := clitest.RunCLI(t, env, dir, "comment", short, "--body", "looks good")
	assert.True(t, strings.Contains(out, "looks good") || strings.Contains(out, "comment"))
}

func TestComment_MessageShorthandAppendsToIssue(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	short := clitest.CreateIssue(t, env, pid, "x")

	clitest.RunCLI(t, env, dir, "comment", short, "-m", "looks good")

	issue := clitest.FetchIssueViaHTTPWithComments(t, env, pid, short)
	require.Len(t, issue.Comments, 1)
	assert.Equal(t, "looks good", issue.Comments[0].Body)
}

func TestComment_EditUpdatesExistingCommentByUID(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	short := clitest.CreateIssue(t, env, pid, "x")
	clitest.RunCLI(t, env, dir, "comment", short, "--body", "token=leaked")
	issue := clitest.FetchIssueViaHTTPWithComments(t, env, pid, short)
	require.Len(t, issue.Comments, 1)
	commentUID := issue.Comments[0].UID
	require.NotEmpty(t, commentUID)

	out := clitest.RunCLI(t, env, dir, "comment", "edit", short, commentUID, "--body", "[redacted]")
	assert.True(t, strings.Contains(out, "comment edited") || strings.Contains(out, "comment"))

	updated := clitest.FetchIssueViaHTTPWithComments(t, env, pid, short)
	require.Len(t, updated.Comments, 1)
	assert.Equal(t, commentUID, updated.Comments[0].UID)
	assert.Equal(t, "[redacted]", updated.Comments[0].Body)
	assert.NotContains(t, clitest.RunCLI(t, env, dir, "show", short), "token=leaked")
	assert.Contains(t, clitest.RunCLI(t, env, dir, "show", short), commentUID)
	assert.Contains(t, clitest.RunCLI(t, env, dir, "--agent", "show", short), "uid="+commentUID)
}

func TestComment_RelationshipFlagSuggestsEditCommentComposition(t *testing.T) {
	clitest.ResetRunEEntered(t)
	clitest.ResetFlags(t)

	_, stderr, err := clitest.ExecuteRootCapture(t, t.Context(),
		"comment", "abc4", "--blocks", "d4ex")

	require.Error(t, err)
	assert.Contains(t, stderr, "kata comment does not support --blocks")
	assert.Contains(t, stderr, `kata edit abc4 --blocks d4ex --comment "..."`)
}

func TestComment_AgentOutput(t *testing.T) {
	env, dir := clitest.SetupCLIEnv(t)
	short := clitest.CreateIssueViaHTTP(t, env, dir, "x")

	out := clitest.RunCLI(t, env, dir, "--agent", "comment", short, "--body", "looks good")

	assert.Regexp(t, `(?m)^OK comment \S+`, out)
	assert.Contains(t, out, "Comment: appended")
}

func TestComment_MessageAliasAppendsToIssue(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	short := clitest.CreateIssue(t, env, pid, "x")

	clitest.RunCLI(t, env, dir, "comment", short, "--message", "looks good")

	issue := clitest.FetchIssueViaHTTPWithComments(t, env, pid, short)
	require.Len(t, issue.Comments, 1)
	assert.Equal(t, "looks good", issue.Comments[0].Body)
}

func TestComment_MessageAliasIsTheBodyFlag(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	short := clitest.CreateIssue(t, env, pid, "x")
	bodyFile := filepath.Join(t.TempDir(), "body.md")
	require.NoError(t, os.WriteFile(bodyFile, []byte("from file"), 0o600))

	clitest.RunCLI(t, env, dir, "comment", short, "--body", "first", "--message", "second")
	clitest.RunCLI(t, env, dir, "comment", short, "--message", "third", "--body", "fourth")
	issue := clitest.FetchIssueViaHTTPWithComments(t, env, pid, short)
	require.Len(t, issue.Comments, 2)
	assert.Equal(t, "second", issue.Comments[0].Body)
	assert.Equal(t, "fourth", issue.Comments[1].Body)

	_, out, err := clitest.RunCLIWithErr(t, env, dir, "comment", short, "--message", "")
	require.Error(t, err)
	assert.Contains(t, out, "comment body is required")

	for _, value := range []string{"x", ""} {
		_, out, err = clitest.RunCLIWithErr(t, env, dir, "comment", short, "--message", value, "--body-file", bodyFile)
		require.Error(t, err)
		assert.Contains(t, out, "must pass exactly one of")
		_, out, err = clitest.RunCLIWithErr(t, env, dir, "comment", short, "--message", value, "--body-stdin")
		require.Error(t, err)
		assert.Contains(t, out, "must pass exactly one of")
	}
}

func TestComment_EditAcceptsMessageAlias(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	short := clitest.CreateIssue(t, env, pid, "x")
	clitest.RunCLI(t, env, dir, "comment", short, "--body", "draft")
	commentUID := clitest.FetchIssueViaHTTPWithComments(t, env, pid, short).Comments[0].UID

	clitest.RunCLI(t, env, dir, "comment", "edit", short, commentUID, "--message", "final")

	updated := clitest.FetchIssueViaHTTPWithComments(t, env, pid, short)
	require.Len(t, updated.Comments, 1)
	assert.Equal(t, "final", updated.Comments[0].Body)

	_, out, err := clitest.RunCLIWithErr(t, env, dir, "comment", "edit", short, commentUID, "--message", "")
	require.Error(t, err)
	assert.Contains(t, out, "comment body is required")
	_, out, err = clitest.RunCLIWithErr(t, env, dir, "comment", "edit", short, commentUID, "--body", "a", "--message", "b", "--body-stdin")
	require.Error(t, err)
	assert.Contains(t, out, "must pass exactly one of")
}

func TestComment_IdempotencyKeyRetainsOneComment(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	issue := clitest.CreateIssue(t, env, pid, "Review task")
	for range 2 {
		clitest.RunCLI(t, env, dir, "comment", issue, "--body", "Confirmed result", "--idempotency-key", "cron-result:example-run:complete")
	}
	loaded := clitest.FetchIssueViaHTTPWithComments(t, env, pid, issue)
	require.Len(t, loaded.Comments, 1)
	require.Equal(t, "Confirmed result", loaded.Comments[0].Body)
}

func TestComment_ReplayOutput(t *testing.T) {
	for _, mode := range []string{"human", "agent"} {
		t.Run(mode, func(t *testing.T) {
			env, dir, pid := clitest.SetupCLIWorkspace(t)
			issue := clitest.CreateIssue(t, env, pid, "Review task")
			args := []string{"comment", issue, "-m", "Original note", "--idempotency-key", "note-1"}
			if mode == "agent" {
				args = append([]string{"--agent"}, args...)
			}
			first := clitest.RunCLI(t, env, dir, args...)
			if mode == "agent" {
				assert.Regexp(t, `(?m)^OK comment \S+\n`, first)
				assert.Contains(t, first, "Comment: appended")
			} else {
				assert.Equal(t, "comment appended", first)
			}
			loaded := clitest.FetchIssueViaHTTPWithComments(t, env, pid, issue)
			require.Len(t, loaded.Comments, 1)
			uid := loaded.Comments[0].UID
			for _, edited := range []bool{false, true} {
				if edited {
					clitest.RunCLI(t, env, dir, "comment", "edit", issue, uid, "-m", "Corrected note")
				}
				out := clitest.RunCLI(t, env, dir, args...)
				if mode == "agent" {
					assert.Regexp(t, `(?m)^OK comment \S+ changed=false\n`, out)
					assert.Contains(t, out, "Comment: existing comment reused")
				} else {
					assert.Equal(t, "existing comment reused", out)
				}
				var result struct {
					Changed bool `json:"changed"`
					Comment struct {
						UID string `json:"uid"`
					} `json:"comment"`
					Event any `json:"event"`
				}
				jsonOut := clitest.RunCLI(t, env, dir, "--json", "comment", issue, "-m", "Original note", "--idempotency-key", "note-1")
				require.NoError(t, json.Unmarshal([]byte(jsonOut), &result))
				assert.False(t, result.Changed)
				assert.Equal(t, uid, result.Comment.UID)
				assert.Nil(t, result.Event)
			}
			loaded = clitest.FetchIssueViaHTTPWithComments(t, env, pid, issue)
			require.Len(t, loaded.Comments, 1)
			assert.Equal(t, "Corrected note", loaded.Comments[0].Body)
		})
	}
}
