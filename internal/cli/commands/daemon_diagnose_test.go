package commands

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	kitdaemon "go.kenn.io/kit/daemon"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemonruntime"
)

func TestDaemonUnreachableProfileRecoveryAdvice(t *testing.T) {
	home, _, uid, _ := realdaemon.StoppedProfileCLI(t)
	profile, err := config.ResolveLocalProfile(config.CatalogDaemonConfig{Name: "work", Local: true, Home: home, InstanceUID: uid})
	require.NoError(t, err)
	ns, err := daemonruntime.NewNamespaceForHome(home, profile.StorageID)
	require.NoError(t, err)
	require.NoError(t, ns.EnsureDirs())

	for _, tc := range []struct {
		name, command string
		managed       bool
	}{
		{name: "ordinary", command: "list"},
		{name: "service managed", command: "list", managed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.managed {
				require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("autostart = false\n"), 0600))
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "fixture unavailable", http.StatusServiceUnavailable)
			}))
			t.Cleanup(server.Close)
			address := strings.TrimPrefix(server.URL, "http://")
			_, err := (kitdaemon.RuntimeStore{Dir: ns.DataDir}).Write(kitdaemon.RuntimeRecord{Service: "kata", PID: os.Getpid(), Network: "tcp", Address: address})
			require.NoError(t, err)
			if tc.managed {
				clitest.SettledCLIUse(t, func(t *testing.T) {
					_, _, err := clitest.ExecuteRootCapture(t, t.Context(), "--daemon", "work", tc.command)
					cliErr := clitest.RequireCLIError(t, err, cli.ExitDaemonUnavail)
					require.Equal(t, 1, strings.Count(cliErr.Message, "autostart = false"))
					require.NotContains(t, cliErr.Message, "service manager")
					require.Contains(t, cliErr.Hint, "service manager")
				})
				return
			}
			_, _, err = clitest.ExecuteRootCapture(t, t.Context(), "--daemon", "work", tc.command)
			cliErr := clitest.RequireCLIError(t, err, cli.ExitDaemonUnavail)
			require.Equal(t, "local_unreachable", cliErr.Code)
			require.Contains(t, cliErr.Message, "503")
			require.Contains(t, cliErr.Hint, "daemon recover")
		})
	}
}
