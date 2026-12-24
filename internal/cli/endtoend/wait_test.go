package endtoend

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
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
