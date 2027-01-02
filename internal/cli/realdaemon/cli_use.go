package realdaemon

import (
	"testing"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/hooks"
	"go.kenn.io/kata/internal/testenv"
)

// NewCLIUseEnv boots a daemon whose reporter is reporter, for a person at a
// terminal with no hook marker inherited.
func NewCLIUseEnv(t *testing.T, reporter httpd.TelemetryReporter) *testenv.Env {
	t.Helper()
	t.Setenv(hooks.HookVersionEnv, "")
	clitest.StubIsTTY(t, true)
	t.Cleanup(func() { cli.UseTarget.Store(nil) })
	return testenv.New(t, func(cfg *httpd.Config) { cfg.Telemetry = reporter })
}
