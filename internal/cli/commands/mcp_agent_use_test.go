package commands

import (
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/mcpcmd"
	"go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/hooks"
	"go.kenn.io/kata/internal/tui/tuiclient"
	kataclient "go.kenn.io/kata/pkg/client"
)

func TestDisabledTelemetrySharedAcrossTerminalCallers(t *testing.T) {
	for _, first := range []string{"cli", "hook", "tui", "mcp", "cli-outcome", "tui-outcome"} {
		t.Run(first, func(t *testing.T) {
			t.Setenv("KATA_HOME", t.TempDir())
			t.Setenv("KATA_AUTH_TOKEN", "")
			clitest.StubIsTTY(t, true)
			target := clitest.NewCLIUseDaemon(t)
			target.Receipt.Store("disabled")
			synctest.Test(t, func(t *testing.T) {
				report := func(caller string) {
					switch caller {
					case "mcp":
						c, err := kataclient.NewWithHTTPClient(target.URL, http.DefaultClient)
						require.NoError(t, err)
						observe, stop := mcpcmd.StartMCPAgentUseReporter(t.Context(), c, client.ResolvedDaemon{BaseURL: target.URL}, false)
						observe()
						synctest.Wait()
						stop()
					case "cli-outcome":
						t.Setenv(hooks.HookVersionEnv, "")
						cmd := clitest.NewRootCmd()
						cmd, _, err := cmd.Find([]string{"search"})
						require.NoError(t, err)
						cli.UseTarget.Store(&client.ResolvedDaemon{BaseURL: target.URL})
						cli.ReportCLIOutcome(cmd, "search_empty", "")
					case "tui-outcome":
						require.NoError(t, tuiclient.NewClient(target.URL, http.DefaultClient).ReportOutcome(t.Context(), "search_empty", ""))
					case "tui":
						require.NoError(t, tuiclient.NewClient(target.URL, http.DefaultClient).ReportScreenViewed(t.Context(), "issues"))
					default:
						t.Setenv(hooks.HookVersionEnv, "")
						if caller == "hook" {
							t.Setenv(hooks.HookVersionEnv, "1")
						}
						clitest.ReportCLIUseTo(t, target.URL)
					}
				}
				report(first)
				require.Equal(t, int32(1), target.Posts.Load())
				for _, caller := range []string{"cli", "hook", "tui", "mcp", "cli-outcome", "tui-outcome"} {
					report(caller)
				}
				require.Equal(t, int32(1), target.Posts.Load())
			})
		})
	}
}

func TestMCPAgentUseSeesHookFullDayMarker(t *testing.T) {
	for _, receipt := range []string{"full", "disabled"} {
		t.Run(receipt, func(t *testing.T) {
			t.Setenv("KATA_HOME", t.TempDir())
			t.Setenv("KATA_AUTH_TOKEN", "")
			t.Setenv(hooks.HookVersionEnv, "1")
			var posts atomic.Int32
			server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodPost, r.Method)
				assert.Equal(t, "/api/v1/ui/telemetry", r.URL.Path)
				status := "queued"
				if posts.Add(1) == 2 {
					status = receipt
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusAccepted)
				_, _ = w.Write([]byte(`{"status":"` + status + `"}`))
			}))
			server.Config.SetKeepAlivesEnabled(false)
			server.Start()
			synctest.Test(t, func(t *testing.T) {
				clitest.SetCLIUseClock(t, time.Date(2026, 10, 2, 23, 59, 0, 0, time.UTC))
				c, err := kataclient.NewWithHTTPClient(server.URL, server.Client())
				require.NoError(t, err)
				observe, stop := mcpcmd.StartMCPAgentUseReporter(t.Context(), c, client.ResolvedDaemon{BaseURL: server.URL}, false)
				defer stop()
				observe()
				synctest.Wait()
				require.EqualValues(t, 1, posts.Load())

				clitest.ReportCLIUseTo(t, server.URL)
				require.EqualValues(t, 2, posts.Load())
				observe()
				synctest.Wait()
				require.EqualValues(t, 2, posts.Load(), "the running reporter sees the hook's marker")
				require.NoError(t, os.Remove(client.TelemetryDayMarkerPath(client.ResolvedDaemon{BaseURL: server.URL}, "agent-full-")))
				if receipt == "disabled" {
					require.NoError(t, os.Remove(client.TelemetryDisabledMarkerPath(server.URL)))
				}
				observe()
				synctest.Wait()
				require.EqualValues(t, 2, posts.Load(), "persisted stop stays cached for the day")
				clitest.SetCLIUseClock(t, time.Date(2026, 10, 3, 0, 0, 0, 0, time.UTC))
				observe()
				synctest.Wait()
				require.EqualValues(t, 3, posts.Load())
			})
		})
	}
}
