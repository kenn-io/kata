package endtoend

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/testenv"
)

const (
	waitFastPoll = "25ms"
)

const (
	waitMutDelay = 120 * time.Millisecond
)

func TestWaitClosesAfterDelay(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	ref := realdaemon.CreateIssue(t, env, pid, "will close soon")

	errc := make(chan error, 1)
	go func() {
		time.Sleep(waitMutDelay) //nolint:kennlint // sleeptest: the real command must find the issue open before it closes
		errc <- closeIssueHTTP(t.Context(), env, pid, ref)
	}()

	stdout, _, err := realdaemon.RunCLIWithErr(t, env, dir,
		"wait", ref, "--poll-interval", waitFastPoll, "--timeout", clitest.WaitSafetyNet)
	require.NoError(t, <-errc)
	require.NoError(t, err)
	assert.Contains(t, stdout, ref)
	assert.Contains(t, stdout, "closed")
}

// closeIssueHTTP closes an issue via the daemon's close action using the TUI
// bypass (reason=done, no evidence). Returns an error instead of failing a
// *testing.T so it is safe to call from a background goroutine.
func closeIssueHTTP(ctx context.Context, env *testenv.Env, pid int64, ref string) error {
	return postJSONExpectOK(ctx,
		fmt.Sprintf("%s/api/v1/projects/%d/issues/%s/actions/close", env.URL, pid, ref),
		map[string]any{"actor": "tester", "source": "tui", "reason": "done"})
}

// postJSONExpectOK POSTs body as JSON and returns an error unless the daemon
// answers 200.
func postJSONExpectOK(ctx context.Context, url string, body any) error {
	bs, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(bs))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req) //nolint:gosec // test-only loopback
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("POST %s: %d %s", url, resp.StatusCode, respBody)
	}
	return nil
}

func waitReadProxy(t *testing.T, env *testenv.Env, afterRead func(*http.Response) error) string {
	t.Helper()
	backend, err := url.Parse(env.URL)
	require.NoError(t, err)
	proxy := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(backend) },
		ModifyResponse: func(resp *http.Response) error {
			if resp.Request.Method == http.MethodGet {
				assert.NoError(t, afterRead(resp), "mutate issue after wait read")
			}
			return nil
		},
	}
	srv := httptest.NewServer(proxy)
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestWaitRecheck(t *testing.T) {
	for _, tc := range []struct {
		name                string
		remember, transient bool
	}{
		{name: "remember first match", remember: true},
		{name: "closed again"},
		{name: "failed reread", transient: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, dir, pid := realdaemon.SetupCLIWorkspace(t)
			a := realdaemon.CreateIssue(t, env, pid, "first")
			b := realdaemon.CreateIssue(t, env, pid, "second")
			require.NoError(t, closeIssueHTTP(t.Context(), env, pid, a))
			path := fmt.Sprintf("/api/v1/projects/%d/issues/", pid)
			var readsA, readsB atomic.Int32
			waitURL := waitReadProxy(t, env, func(resp *http.Response) error {
				if resp.StatusCode != http.StatusOK {
					return nil
				}
				ctx := resp.Request.Context()
				switch resp.Request.URL.Path {
				case path + b:
					if readsB.Add(1) == 1 {
						return closeIssueHTTP(ctx, env, pid, b)
					}
				case path + a:
					switch readsA.Add(1) {
					case 1:
						if tc.transient {
							return nil
						}
						return postJSONExpectOK(ctx, env.URL+path+a+"/actions/reopen", map[string]any{"actor": "tester", "source": "tui"})
					case 2:
						if tc.transient {
							resp.StatusCode = http.StatusServiceUnavailable
						} else {
							return closeIssueHTTP(ctx, env, pid, a)
						}
					}
				}
				return nil
			})
			args := []string{"--workspace", dir, "wait", a, b, "--all"}
			if !tc.remember {
				args = append(args, "--recheck")
			}
			args = append(args, "--agent", "--poll-interval", waitFastPoll, "--timeout", clitest.WaitSafetyNet)
			stdout, _, err := clitest.ExecuteRootCapture(t, clitest.ContextWithBaseURL(t.Context(), waitURL), args...)
			require.NoError(t, err)
			assert.Equal(t, fmt.Sprintf("OK wait %s reason=closed\nOK wait %s reason=closed\n", a, b), stdout)
			if !tc.remember {
				require.GreaterOrEqual(t, readsA.Load(), int32(3))
			} else {
				assert.Equal(t, int32(1), readsA.Load())
			}
		})
	}
}
