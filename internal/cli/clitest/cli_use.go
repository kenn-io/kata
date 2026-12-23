package clitest

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/hooks"
	"go.kenn.io/kata/internal/testenv"
)

// NewCLIUseEnv boots a daemon whose reporter is reporter, for a person at a
// terminal with no hook marker inherited.
func NewCLIUseEnv(t *testing.T, reporter httpd.TelemetryReporter) *testenv.Env {
	t.Helper()
	t.Setenv(hooks.HookVersionEnv, "")
	StubIsTTY(t, true)
	t.Cleanup(func() { cli.UseTarget.Store(nil) })
	return testenv.New(t, func(cfg *httpd.Config) { cfg.Telemetry = reporter })
}

// CLIUseDaemon counts telemetry posts and returns the configured status and receipt.
type CLIUseDaemon struct {
	URL     string
	Status  atomic.Int32
	Posts   atomic.Int32
	Receipt atomic.Value
}

// NewCLIUseDaemon starts a CLIUseDaemon that accepts every report.
func NewCLIUseDaemon(t *testing.T) *CLIUseDaemon {
	t.Helper()
	d := &CLIUseDaemon{}
	d.Status.Store(http.StatusAccepted)
	d.Receipt.Store("queued")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/ui/telemetry" {
			http.NotFound(w, r)
			return
		}
		status, receipt := int(d.Status.Load()), d.Receipt.Load()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = fmt.Fprintf(w, `{"status":%q}`, receipt)
		d.Posts.Add(1)
	}))
	server.Config.SetKeepAlivesEnabled(false)
	t.Cleanup(server.Close)
	d.URL = server.URL
	return d
}

// WaitForPosts waits until the daemon has received this many reports.
func (d *CLIUseDaemon) WaitForPosts(t *testing.T, want int32) {
	t.Helper()
	//nolint:kennlint // sleeptest: Wait for real HTTP handlers before asserting counts or changing their response.
	require.Eventually(t, func() bool { return d.Posts.Load() == want }, 5*time.Second, time.Millisecond)
}

// SetCLIUseClock fixes the time that CLI use reports see until the test ends.
func SetCLIUseClock(t *testing.T, now time.Time) {
	t.Helper()
	saved := cli.CLIUseNow
	cli.CLIUseNow = func() time.Time { return now }
	t.Cleanup(func() { cli.CLIUseNow = saved })
}

// ReportCLIUseTo runs the use report for a typed command that used the daemon at url.
func ReportCLIUseTo(t *testing.T, url string) {
	t.Helper()
	cmd := FindCommand(t, "projects", "list")
	cmd.SetContext(t.Context())
	cli.UseTarget.Store(&client.ResolvedDaemon{BaseURL: url})
	t.Cleanup(func() { cli.UseTarget.Store(nil) })
	cli.ReportCLIUse(cmd)
}
