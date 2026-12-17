package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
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
		`{"events":[{"event_id":11,"type":"issue.updated","payload":{}}]}`,
		`{"events":[{"event_id":11,"type":"issue.closed","payload":{"evidence":"invalid"}}]}`,
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(response))
		}))
		t.Cleanup(server.Close)
		client, err := kataclient.New(server.URL)
		require.NoError(t, err)
		items, err := auditGitClose(t.Context(), client, 1, 11, "abcd", t.TempDir(), "HEAD")
		require.NoError(t, err)
		require.Equal(t, []auditGitDrift{{"close event", "history unavailable"}}, items)
	}
}

func TestAuditGitResetHistory(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusNotFound, http.StatusForbidden, http.StatusInternalServerError} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Query().Get("issue") == "" {
					_, _ = w.Write([]byte(`{"reset_required":true,"events":[]}`))
					return
				}
				assert.Equal(t, "abcd", r.URL.Query().Get("issue"))
				assert.Equal(t, "10", r.URL.Query().Get("after_id"))
				assert.Equal(t, "1", r.URL.Query().Get("limit"))
				if status != http.StatusOK {
					w.WriteHeader(status)
					return
				}
				_, _ = w.Write([]byte(`{"events":[{"event_id":11,"event_uid":"close","type":"issue.closed","payload":{"evidence":[{"type":"reviewed-paths","paths":["missing"]}]}}]}`))
			}))
			t.Cleanup(server.Close)
			client, err := kataclient.New(server.URL)
			require.NoError(t, err)
			dir := t.TempDir()
			runGit(t, dir, "init", "-q")
			items, err := auditGitClose(t.Context(), client, 1, 11, "abcd", dir, "HEAD")
			if status == http.StatusInternalServerError {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			if status == http.StatusOK {
				require.Equal(t, []auditGitDrift{{"missing", "missing path"}}, items)
			} else {
				require.Equal(t, []auditGitDrift{{"close event", "history unavailable"}}, items)
			}
		})
	}
}

func TestAuditGitPathsAndDanglingBase(t *testing.T) {
	env, dir, pid, ref := setupWorkspaceWithIssue(t, "review paths")
	runGit(t, dir, "init", "-q")
	runGit(t, dir, "config", "user.email", "test@example.com")
	runGit(t, dir, "config", "user.name", "Test")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "readme"), []byte("fixture"), 0o600))
	require.NoError(t, os.Mkdir(filepath.Join(dir, "sub"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sub", "file"), []byte("fixture"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "outside"), []byte("fixture"), 0o600))
	runGit(t, dir, "add", "readme", "outside", "sub/file")
	if filepath.Separator == '/' {
		require.NoError(t, os.WriteFile(filepath.Join(dir, `sub\literal`), []byte("fixture"), 0o600))
		runGit(t, dir, "add", `sub\literal`)
	}
	runGit(t, dir, "commit", "-qm", "base")
	runGit(t, dir, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/missing")
	args := []string{"close", ref, "--done", "--reviewed", "readme", "--reviewed", "./readme", "--reviewed", filepath.Join("sub", "file"), "--reviewed", "sub//file", "--reviewed", "sub/./file", "--reviewed", ".", "--reviewed", "./", "--reviewed", "missing/../readme", "--reviewed", "../outside"}
	if filepath.Separator == '/' {
		args = append(args, "--reviewed", `sub\literal`)
	}
	runCLI(t, env, dir, append(args, "--message", "Reviewed the recorded paths for this fixture change.")...)
	other := createIssue(t, env, pid, "another path")
	runCLI(t, env, dir, "close", other, "--done", "--reviewed", "gone", "--message", "Reviewed another recorded path for this fixture change.")
	out, err := runCLICapture(t, env, filepath.Join(dir, "sub"), "audit", "closes", "--verify-git", "--json")
	require.Error(t, err)
	require.Equal(t, 1, exitCodeForErr(err, true))
	require.Contains(t, out, "missing/../readme")
	require.Contains(t, out, "../outside")
	require.Contains(t, out, "gone")
	require.NotContains(t, out, `"evidence":"readme"`)
	require.NotContains(t, out, `"evidence":"./readme"`)
	nativePath, err := json.Marshal(filepath.Join("sub", "file"))
	require.NoError(t, err)
	require.NotContains(t, out, `"evidence":`+string(nativePath))
	require.NotContains(t, out, `sub\\literal`)
	require.NotContains(t, out, `"evidence":"sub//file"`)
	require.NotContains(t, out, `"evidence":"sub/./file"`)
	require.NotContains(t, out, `"evidence":"."`)
	require.NotContains(t, out, `"evidence":"./"`)
}

func TestAuditGitEvidenceValidation(t *testing.T) {
	for _, tc := range []struct {
		name, payload string
		want          []auditGitDrift
		wantErr       bool
	}{
		{"malformed SHA", `{"type":"commit","sha":"HEAD:../x"}`, []auditGitDrift{{"HEAD:../x", "unknown commit"}}, false},
		{"outside path", `{"type":"reviewed-paths","paths":["../outside"]}`, []auditGitDrift{{"../outside", "missing path"}}, false},
		{"valid SHA Git error", `{"type":"commit","sha":"0123456789abcdef0123456789abcdef01234567"}`, nil, true},
		{"valid path Git error", `{"type":"reviewed-paths","paths":["readme"]}`, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"events":[{"event_id":11,"event_uid":"close","type":"issue.closed","payload":{"evidence":[` + tc.payload + `]}}]}`))
			}))
			t.Cleanup(server.Close)
			client, err := kataclient.New(server.URL)
			require.NoError(t, err)
			dir := t.TempDir()
			items, err := auditGitClose(t.Context(), client, 1, 11, "abcd", dir, "HEAD")
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.want, items)
			}
		})
	}
}
