package endtoend

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestEditBlockingCycleUndo(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	a := realdaemon.CreateIssueViaHTTPFull(t, env, dir, "Order parts")
	b := realdaemon.CreateIssueViaHTTPFull(t, env, dir, "Pack boxes")
	c := realdaemon.CreateIssueViaHTTPFull(t, env, dir, "Ship order")
	for _, edge := range [][2]string{{a.ShortID, b.ShortID}, {b.ShortID, c.ShortID}} {
		_, stderr, err := realdaemon.RunCLIWithErr(t, env, dir, "edit", edge[0], "--blocks", edge[1])
		require.NoError(t, err)
		assert.Empty(t, stderr)
	}
	t.Setenv("KATA_AUTHOR", "other-worker")
	_, err := env.DB.EnableProjectFederation(t.Context(), pid, "tester")
	require.NoError(t, err)
	for _, issue := range []clitest.CreatedIssue{a, c} {
		_, err := env.DB.AcquireClaim(t.Context(), db.AcquireClaimParams{
			ProjectID: pid, IssueRef: issue.UID, ClaimKind: "hard", Now: time.Now().UTC(),
			Principal: db.ClaimPrincipal{HolderInstanceUID: env.DB.InstanceUID(), Holder: "tester", ClientKind: "cli"},
		})
		require.NoError(t, err)
	}
	path := "kata#" + c.ShortID + " → kata#" + a.ShortID + " → kata#" + b.ShortID + " → kata#" + c.ShortID
	for _, tc := range []struct {
		flag, subject, subjectUID, peer, mode, teammate string
	}{
		{"blocks", c.ShortID, c.UID, a.UID, "--agent", "reviewer-7"},
		{"blocked-by", a.UID, a.UID, c.UID, "--json", ""},
	} {
		t.Run(tc.flag, func(t *testing.T) {
			if tc.teammate == "" {
				t.Setenv("KATA_TEAMMATE", "bad/handle")
			}
			args := []string{"edit", tc.subject, "--" + tc.flag, tc.peer, "--as", "tester", "--teammate=" + tc.teammate, tc.mode}
			args = append(args, realdaemon.SelectProjectResolutionRemote(t, env, dir, env.URL, "named")...)
			want := []string{"edit", "--remove-" + tc.flag, tc.peer, "--daemon", "example-remote", "--project", "kata", "--workspace", dir, tc.mode}
			out, stderr, err := realdaemon.RunCLIWithErr(t, env, dir, args...)
			require.NoError(t, err)
			var next string
			if tc.mode == "--json" {
				assert.Empty(t, stderr)
				var got struct {
					Hints []cli.Hint `json:"hints"`
				}
				require.NoError(t, json.Unmarshal([]byte(out), &got))
				require.Len(t, got.Hints, 1)
				assert.Equal(t, "blocking_cycle", got.Hints[0].Code)
				assert.Contains(t, got.Hints[0].Message, path)
				next = got.Hints[0].Next
			} else {
				assert.Contains(t, out, "changed=true")
				assert.Contains(t, stderr, "Hint: open blocking cycle "+path)
				_, next, _ = strings.Cut(strings.TrimSpace(stderr), "undo with: ")
			}
			require.NotEmpty(t, next)
			undo := clitest.RetryShellArgs(t, next)
			assert.Equal(t, append(want, "--as", "tester", "--teammate", tc.teammate, "--", tc.subjectUID), undo)
			_, stderr, err = clitest.ExecuteRootCapture(t, clitest.ContextWithBaseURL(t.Context(), env.URL), undo...)
			require.NoError(t, err, stderr)
			assert.Contains(t, realdaemon.RunCLI(t, env, dir, "ready", "--agent"), a.ShortID)
		})
	}
}

func TestEditBlockingCycleUndoFromAnotherWorkspace(t *testing.T) {
	for _, source := range []string{"workspace", "relative", "unnamed runtime", "named", "named relative", "workspace daemon", "active", "environment"} {
		t.Run(source, func(t *testing.T) {
			second := testenv.New(t)
			env, dir, _ := realdaemon.SetupCLIWorkspace(t)
			other, _ := realdaemon.InitLocalBoundWorkspace(t, env, "other")
			a := realdaemon.CreateIssueViaHTTPFull(t, env, dir, "Subject")
			b := realdaemon.CreateIssueViaHTTPFull(t, env, other, "Peer")
			realdaemon.RunCLI(t, env, other, "edit", b.ShortID, "--blocks", a.UID)
			realdaemon.SelectProjectResolutionRemote(t, env, other, second.URL, "workspace")
			t.Chdir(dir)
			args := []string{"edit", a.ShortID, "--blocks", "other#" + b.ShortID}
			want := []string{"edit", "--remove-blocks", b.UID}
			switch source {
			case "workspace", "relative", "unnamed runtime":
				if source == "unnamed runtime" {
					require.NoError(t, clitest.WriteRuntimeFor(env.Home, strings.TrimPrefix(env.URL, "http://")))
				} else {
					realdaemon.SelectProjectResolutionRemote(t, env, dir, env.URL, "workspace")
				}
				if source == "relative" {
					args = append(args, "--workspace", ".", "--project", "kata")
				}
				start, err := filepath.Abs(".")
				require.NoError(t, err)
				want = append(want, "--project", "kata", "--workspace", start)
			case "named relative":
				args = append(args, realdaemon.SelectProjectResolutionRemote(t, env, dir, env.URL, "named")...)
				args = append(args, "--workspace", ".", "--project", "kata")
				start, err := filepath.Abs(".")
				require.NoError(t, err)
				want = append(want, "--daemon", "example-remote", "--project", "kata", "--workspace", start)
			case "named", "workspace daemon", "active":
				if source == "workspace daemon" {
					realdaemon.SelectProjectResolutionRemote(t, env, dir, env.URL, "named")
					clitest.WriteStringFile(t, filepath.Join(dir, ".kata.local.toml"), "version = 1\n[server]\ndaemon = \"example-remote\"\n")
				} else {
					args = append(args, realdaemon.SelectProjectResolutionRemote(t, env, dir, env.URL, source)...)
				}
				want = append(want, "--daemon", "example-remote", "--project", "kata")
			case "environment":
				realdaemon.SelectProjectResolutionRemote(t, env, dir, env.URL, "environment")
				want = append(want, "--project", "kata")
			}
			_, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), args...)
			require.NoError(t, err, stderr)
			_, next, ok := strings.Cut(strings.TrimSpace(stderr), "undo with: ")
			require.True(t, ok, stderr)
			t.Chdir(other)
			undo := clitest.RetryShellArgs(t, next)
			assert.Equal(t, append(want, "--", a.UID), undo)
			out, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), undo...)
			require.NoError(t, err, stderr)
			assert.Contains(t, out, "-blocks other#"+b.ShortID)
			assert.Contains(t, realdaemon.RunCLI(t, env, other, "ready", "--agent"), b.ShortID)
		})
	}
}

func TestEditBlockingCycleOutput(t *testing.T) {
	env, dir, pid, a := realdaemon.SetupWorkspaceWithIssue(t, "First")
	b := realdaemon.CreateIssue(t, env, pid, "Second")
	realdaemon.CreateLinkViaHTTP(t, env, pid, a, "blocks", b)

	t.Run("tab in actor omits only undo", func(t *testing.T) {
		out, stderr, err := realdaemon.RunCLIWithErr(t, env, dir, "edit", b, "--blocks", a, "--as", "test\tactor", "--agent")
		require.NoError(t, err)
		assert.Contains(t, out, "changed=true")
		assert.Contains(t, stderr, "open blocking cycle kata#"+b+" → kata#"+a+" → kata#"+b)
		assert.NotContains(t, stderr, "undo with:")
		realdaemon.RunCLI(t, env, dir, "edit", b, "--remove-blocks", a)
	})

	proxy := interceptingProxy(t, env, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/comments") {
			return false
		}
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return true
	})
	for _, mode := range []string{"--agent", "--json"} {
		out, stderr, err := runCLIAgainst(t, proxy, dir, "edit", b, "--blocks", a, "--comment", "follow-up", mode)
		require.ErrorContains(t, err, "comment")
		assert.Empty(t, out)
		assert.Contains(t, stderr, "open blocking cycle kata#"+b+" → kata#"+a+" → kata#"+b)
		assert.Contains(t, stderr, "--remove-blocks")
		if mode == "--agent" {
			assert.Contains(t, stderr, "ERR edit")
		} else {
			var failure struct {
				Error struct {
					Hint string `json:"hint"`
				} `json:"error"`
			}
			require.NoError(t, json.Unmarshal([]byte(stderr), &failure))
			assert.Contains(t, failure.Error.Hint, "open blocking cycle")
		}
		realdaemon.RunCLI(t, env, dir, "edit", b, "--remove-blocks", a)
	}

	truncated := interceptingProxy(t, env, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/comments") {
			return false
		}
		w.Header().Set("Content-Length", "10")
		_, _ = w.Write([]byte("{"))
		return true
	})
	_, stderr, err := runCLIAgainst(t, truncated, dir, "edit", b, "--blocks", a, "--comment", "follow-up", "--json")
	require.Error(t, err)
	assert.Contains(t, stderr, "mutation result may be unknown")
	assert.NotContains(t, stderr, "retry with: kata comment")
	assert.Contains(t, stderr, "open blocking cycle")
	assert.Contains(t, stderr, "--remove-blocks")
}

func interceptingProxy(t *testing.T, env *testenv.Env, intercept func(http.ResponseWriter, *http.Request) bool) string {
	t.Helper()
	target, err := url.Parse(env.URL)
	require.NoError(t, err)
	// Rewrite, unlike the default director, adds no X-Forwarded-For header,
	// which the daemon would read as a remote caller.
	proxy := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(target) }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !intercept(w, r) {
			proxy.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func runCLIAgainst(t *testing.T, baseURL, dir string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	return clitest.ExecuteRootCapture(t, clitest.ContextWithBaseURL(t.Context(), baseURL), append([]string{"--workspace", dir}, args...)...)
}
