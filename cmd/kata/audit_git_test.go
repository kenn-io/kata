package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	kataclient "go.kenn.io/kata/pkg/client"
	gitcmd "go.kenn.io/kit/git/cmd"
)

func TestAuditClosesVerifyGit(t *testing.T) {
	env, dir, pid, ref := setupWorkspaceWithIssue(t, "check evidence")
	runGit(t, dir, "init", "-q")
	runGit(t, dir, "config", "user.email", "test@example.com")
	runGit(t, dir, "config", "user.name", "Test")
	runGit(t, dir, "commit", "--allow-empty", "-qm", "base")
	runGit(t, dir, "update-ref", "refs/remotes/origin/main", "HEAD")
	runGit(t, dir, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "review me"), []byte("review"), 0o600))
	runGit(t, dir, "add", "review me")
	runGit(t, dir, "commit", "-qm", "review")
	head, err := gitcmd.New().Output(t.Context(), dir, "rev-parse", "HEAD")
	require.NoError(t, err)
	sha := strings.TrimSpace(string(head))[:10]
	runCLI(t, env, dir, "close", ref, "--done", "--commit", sha, "--reviewed", "review me",
		"--message", "Checked the new file and verified it in the repository.")
	require.Equal(t, "No drift detected", runCLI(t, env, dir, "audit", "closes", "--verify-git", "--base", "HEAD"))
	out, err := runCLICapture(t, env, dir, "audit", "closes", "--verify-git", "--json")
	require.Error(t, err)
	require.Equal(t, 1, exitCodeForErr(err, true))
	var report struct {
		Drift []struct {
			Issue string
			Items []struct{ Evidence, Status string }
		}
	}
	require.NoError(t, json.Unmarshal([]byte(out), &report))
	require.Len(t, report.Drift, 1)
	require.Equal(t, ref, report.Drift[0].Issue)
	require.Len(t, report.Drift[0].Items, 2)
	require.Contains(t, out, "unreachable")
	require.Contains(t, out, "missing path")
	require.Contains(t, out, "review me")
	other := createIssue(t, env, pid, "unknown")
	runCLI(t, env, dir, "close", other, "--done", "--commit", strings.Repeat("0", 40),
		"--message", "Checked the older commit in a different repository.")
	out, err = runCLICapture(t, env, dir, "audit", "closes", "--verify-git", "--agent", "--base", "HEAD")
	require.Error(t, err)
	require.Contains(t, out, other)
	require.Contains(t, out, "unknown commit")
	require.NotContains(t, out, "issue="+ref)
	require.Contains(t, runCLI(t, env, dir, "audit", "closes", "--verify-git", "--reason", "wontfix", "--json"), `"drift":[]`)
	for _, args := range [][]string{{"--base", "HEAD"}, {"--verify-git", "--base", "absent"}} {
		_, err := runCLICapture(t, env, dir, append([]string{"audit", "closes"}, args...)...)
		require.ErrorContains(t, err, "--base")
	}
}

func TestAuditGitCloseUnavailable(t *testing.T) {
	for _, response := range []string{
		`{"reset_required":true,"events":[]}`,
		`{"events":[{"event_id":12,"type":"issue.closed","payload":{"evidence":[{"type":"test"}]}}]}`,
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(response))
		}))
		t.Cleanup(server.Close)
		client, err := kataclient.New(server.URL)
		require.NoError(t, err)
		items, err := auditGitClose(t.Context(), client, 1, 11, t.TempDir(), "HEAD")
		require.NoError(t, err)
		require.Equal(t, []auditGitDrift{{"close event", "history unavailable"}}, items)
	}
}
