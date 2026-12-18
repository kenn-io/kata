package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kataclient "go.kenn.io/kata/pkg/client"
	gitcmd "go.kenn.io/kit/git/cmd"
)

func TestAuditGitBatchedHistory(t *testing.T) {
	dir := t.TempDir()
	runGit(t, dir, "init", "-q")
	runGit(t, dir, "config", "user.email", "test@example.com")
	runGit(t, dir, "config", "user.name", "Test")
	runGit(t, dir, "commit", "--allow-empty", "-qm", "base")
	var requests []string
	var mu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		mu.Lock()
		requests = append(requests, q.Encode())
		mu.Unlock()
		after, err := strconv.Atoi(q.Get("after_id"))
		assert.NoError(t, err)
		w.Header().Set("Content-Type", "application/json")
		if after == 9 {
			_, _ = w.Write([]byte(`{"events":[{"event_id":10,"event_uid":"a","type":"issue.closed","payload":{"evidence":[{"type":"reviewed-paths","paths":["first"]}]}},{"event_id":11,"event_uid":"noise","type":"issue.closed","payload":{"evidence":[{"type":"reviewed-paths","paths":["noise"]}]}},{"event_id":13,"event_uid":"b","type":"issue.closed","payload":{"evidence":[{"type":"reviewed-paths","paths":["second"]}]}}]}`))
		} else {
			_, _ = w.Write([]byte(`{"events":[{"event_id":1000,"event_uid":"c","type":"issue.closed","payload":{"evidence":[{"type":"reviewed-paths","paths":["third"]}]}}]}`))
		}
	}))
	t.Cleanup(server.Close)
	client, err := kataclient.New(server.URL)
	require.NoError(t, err)
	cmd := &cobra.Command{}
	var out bytes.Buffer
	cmd.SetOut(&out)
	rows := `{"rows":[{"event_id":13,"issue":"bbbb","evidence_types":["reviewed-paths"]},{"event_id":1000,"issue":"cccc","evidence_types":["reviewed-paths"]},{"event_id":10,"issue":"aaaa","evidence_types":["reviewed-paths"]},{"event_id":11,"issue":"skip","evidence_types":["test"]}]}`
	err = verifyAuditGit(t.Context(), cmd, client, 1, dir, "HEAD", []byte(rows))
	require.Error(t, err)
	mu.Lock()
	defer mu.Unlock()
	require.Len(t, requests, 2)
	require.Contains(t, requests[0], "after_id=9")
	require.Contains(t, requests[0], "limit=4")
	require.Contains(t, requests[1], "after_id=999")
	require.Equal(t, "bbbb\n  evidence second: missing path\ncccc\n  evidence third: missing path\naaaa\n  evidence first: missing path\n", out.String())
}

func TestAuditGitBatchedReset(t *testing.T) {
	dir := t.TempDir()
	runGit(t, dir, "init", "-q")
	runGit(t, dir, "config", "user.email", "test@example.com")
	runGit(t, dir, "config", "user.name", "Test")
	runGit(t, dir, "commit", "--allow-empty", "-qm", "base")
	var requests []string
	var mu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		mu.Lock()
		requests = append(requests, q.Encode())
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch q.Get("issue") {
		case "":
			_, _ = w.Write([]byte(`{"reset_required":true,"events":[]}`))
		case "aaaa":
			_, _ = w.Write([]byte(`{"events":[{"event_id":10,"event_uid":"a","type":"issue.closed","payload":{"evidence":[{"type":"reviewed-paths","paths":["first"]}]}}]}`))
		case "bbbb":
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	t.Cleanup(server.Close)
	client, err := kataclient.New(server.URL)
	require.NoError(t, err)
	cmd := &cobra.Command{}
	var out bytes.Buffer
	cmd.SetOut(&out)
	rows := `{"rows":[{"event_id":12,"issue":"bbbb","evidence_types":["commit"]},{"event_id":10,"issue":"aaaa","evidence_types":["reviewed-paths"]}]}`
	err = verifyAuditGit(t.Context(), cmd, client, 1, dir, "HEAD", []byte(rows))
	require.Error(t, err)
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []string{"after_id=9&limit=3", "after_id=11&limit=1", "after_id=11&issue=bbbb&limit=1", "after_id=9&limit=1", "after_id=9&issue=aaaa&limit=1"}, requests)
	require.Equal(t, "bbbb\n  evidence close event: history unavailable\naaaa\n  evidence first: missing path\n", out.String())
}

func TestAuditGitBatchRetryLaterClose(t *testing.T) {
	for _, reset := range []bool{true, false} {
		t.Run(strconv.FormatBool(reset), func(t *testing.T) {
			dir := t.TempDir()
			runGit(t, dir, "init", "-q")
			runGit(t, dir, "config", "user.email", "test@example.com")
			runGit(t, dir, "config", "user.name", "Test")
			runGit(t, dir, "commit", "--allow-empty", "-qm", "base")
			var mu sync.Mutex
			var requests []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				mu.Lock()
				requests = append(requests, q.Encode())
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				switch {
				case q.Get("issue") != "":
					w.WriteHeader(http.StatusNotFound)
				case q.Get("after_id") == "9" && q.Get("limit") == "3":
					if reset {
						_, _ = w.Write([]byte(`{"reset_required":true,"events":[]}`))
					} else {
						_, _ = w.Write([]byte(`{"events":[{"event_id":10,"event_uid":"a","type":"issue.closed","payload":{"evidence":[{"type":"reviewed-paths","paths":["first"]}]}}]}`))
					}
				case q.Get("after_id") == "11":
					_, _ = w.Write([]byte(`{"events":[{"event_id":12,"event_uid":"b","type":"issue.closed","payload":{"evidence":[{"type":"reviewed-paths","paths":["later"]}]}}]}`))
				default:
					_, _ = w.Write([]byte(`{"reset_required":true,"events":[]}`))
				}
			}))
			t.Cleanup(server.Close)
			client, err := kataclient.New(server.URL)
			require.NoError(t, err)
			cmd := &cobra.Command{}
			var out bytes.Buffer
			cmd.SetOut(&out)
			rows := `{"rows":[{"event_id":10,"issue":"aaaa","evidence_types":["reviewed-paths"]},{"event_id":12,"issue":"bbbb","evidence_types":["reviewed-paths"]}]}`
			require.Error(t, verifyAuditGit(t.Context(), cmd, client, 1, dir, "HEAD", []byte(rows)))
			require.Contains(t, out.String(), "bbbb\n  evidence later: missing path\n")
			mu.Lock()
			defer mu.Unlock()
			require.Contains(t, requests, "after_id=11&limit=1")
			require.NotContains(t, requests, "after_id=11&issue=bbbb&limit=1")
		})
	}
}

func TestAuditGitAgentOutput(t *testing.T) {
	env, dir, _, ref := setupWorkspaceWithIssue(t, "agent drift")
	runGit(t, dir, "init", "-q")
	runGit(t, dir, "config", "user.email", "test@example.com")
	runGit(t, dir, "config", "user.name", "Test")
	runGit(t, dir, "commit", "--allow-empty", "-qm", "base")
	runCLI(t, env, dir, "close", ref, "--done", "--reviewed", "one", "--reviewed", "two", "--message", "Reviewed two paths for this synthetic fixture change.")
	for _, tc := range []struct {
		name     string
		args     []string
		wantCode int
	}{
		{"clean", []string{"--reason", "wontfix"}, 0},
		{"drift", nil, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetFlags(t)
			cmd := newRootCmd()
			var stdout, stderr bytes.Buffer
			cmd.SetOut(&stdout)
			cmd.SetErr(&stderr)
			args := append([]string{"--workspace", dir, "audit", "closes", "--verify-git", "--base", "HEAD", "--agent"}, tc.args...)
			code := executeRootCmd(contextWithBaseURL(t.Context(), env.URL), cmd, args, &stderr)
			require.Equal(t, tc.wantCode, code)
			if code == 0 {
				require.Equal(t, "OK audit_drift count=0\n", stdout.String())
				require.Empty(t, stderr.String())
			} else {
				require.Empty(t, stdout.String())
				require.True(t, strings.HasPrefix(stderr.String(), "ERR audit_drift checks_failed: count=2\n"), stderr.String())
				require.Equal(t, 1, strings.Count(stderr.String(), "ERR "))
				require.Contains(t, stderr.String(), "issue="+ref+" evidence=one status=\"missing path\"")
				require.Contains(t, stderr.String(), "issue="+ref+" evidence=two status=\"missing path\"")
			}
			resetFlags(t)
			cmd = newRootCmd()
			stdout.Reset()
			stderr.Reset()
			cmd.SetOut(&stdout)
			cmd.SetErr(&stderr)
			args = append([]string{"--workspace", dir, "audit", "closes", "--verify-git", "--base", "HEAD"}, tc.args...)
			code = executeRootCmd(contextWithBaseURL(t.Context(), env.URL), cmd, args, &stderr)
			require.Equal(t, tc.wantCode, code)
			if code == 0 {
				require.Equal(t, "No drift detected\n", stdout.String())
				require.Empty(t, stderr.String())
			} else {
				require.Contains(t, stdout.String(), "evidence one: missing path")
				require.Contains(t, stdout.String(), "evidence two: missing path")
				require.Contains(t, stderr.String(), "audit drift detected")
			}
		})
	}
}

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
	resetFlags(t)
	cmd := newRootCmd()
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	code := executeRootCmd(contextWithBaseURL(t.Context(), env.URL), cmd, []string{"--workspace", dir, "audit", "closes", "--verify-git", "--agent", "--base", "HEAD"}, &stderr)
	require.Equal(t, 1, code)
	out = stderr.String()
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
				require.Contains(t, err.Error(), `issue "abcd"`)
				if strings.Contains(tc.name, "SHA") {
					require.Contains(t, err.Error(), `evidence "0123456789abcdef0123456789abcdef01234567"`)
				} else {
					require.Contains(t, err.Error(), `evidence "readme"`)
				}
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.want, items)
			}
		})
	}
	t.Run("ancestry Git error", func(t *testing.T) {
		dir := t.TempDir()
		runGit(t, dir, "init", "-q")
		runGit(t, dir, "config", "user.email", "test@example.com")
		runGit(t, dir, "config", "user.name", "Test")
		runGit(t, dir, "commit", "--allow-empty", "-qm", "base")
		out, err := gitcmd.New().Output(t.Context(), dir, "rev-parse", "HEAD")
		require.NoError(t, err)
		sha := strings.TrimSpace(string(out))
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"events":[{"event_id":11,"event_uid":"close","type":"issue.closed","payload":{"evidence":[{"type":"commit","sha":"` + sha + `"}]}}]}`))
		}))
		t.Cleanup(server.Close)
		client, err := kataclient.New(server.URL)
		require.NoError(t, err)
		_, err = auditGitClose(t.Context(), client, 1, 11, "abcd", dir, "invalid-base")
		require.ErrorContains(t, err, `issue "abcd" evidence "`+sha+`": check ancestry`)
	})
}
