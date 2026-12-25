package daemoncmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	kitdaemon "go.kenn.io/kit/daemon"

	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/daemonruntime"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/db/storeopen"
	"go.kenn.io/kata/internal/rootbridge"
	"go.kenn.io/kata/internal/version"
)

func TestDetachedDaemonReceivesMigrationConsent(t *testing.T) {
	for _, tc := range []struct {
		name string
		want bool
	}{{"no consent", false}, {"consent", true}} {
		t.Run(tc.name, func(t *testing.T) {
			args := detachedDaemonArgs("127.0.0.1:0", true, false, tc.want)
			if tc.want {
				require.Contains(t, args, "--allow-dev-migration")
			} else {
				require.NotContains(t, args, "--allow-dev-migration")
			}
			require.Equal(t, []string{"daemon", "start", "--foreground"}, args[:3])
			require.Equal(t, []string{"--listen", "127.0.0.1:0", "--insecure-readonly"}, args[len(args)-3:])
		})
	}
}

func TestDaemonStartResolvesMigrationConsent(t *testing.T) {
	for _, tc := range []struct {
		name, env  string
		flag, want bool
	}{
		{"default", "", false, false}, {"flag", "", true, true},
		{"environment", "1", false, true}, {"invalid environment", "true", false, false},
	} {
		for _, foreground := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/foreground=%t", tc.name, foreground), func(t *testing.T) {
				clitest.SetupKataEnv(t)
				t.Setenv("KATA_ALLOW_DEV_MIGRATION", tc.env)
				originalRun, originalStart := runDaemonForeground, startDetachedDaemon
				t.Cleanup(func() { runDaemonForeground, startDetachedDaemon = originalRun, originalStart })
				called := false
				runDaemonForeground = func(_ context.Context, _ string, _, _ bool, allow bool) error {
					require.True(t, foreground)
					called = true
					require.Equal(t, tc.want, allow)
					return nil
				}
				startDetachedDaemon = func(_ context.Context, _ string, _, _ bool, allow bool) (daemonStartOutput, error) {
					require.False(t, foreground)
					called = true
					require.Equal(t, tc.want, allow)
					return daemonStartOutput{}, nil
				}
				args := []string{"daemon", "start"}
				if foreground {
					args = append(args, "--foreground")
				}
				if tc.flag {
					args = append(args, "--allow-dev-migration")
				}
				_, _, err := clitest.ExecuteRootCapture(t, t.Context(), args...)
				require.NoError(t, err)
				require.True(t, called)
			})
		}
	}
}

func TestDevelopmentDaemonRefusesUpgradeWithoutConsent(t *testing.T) {
	home := clitest.SetupKataEnv(t)
	t.Setenv("KATA_ALLOW_DEV_MIGRATION", "")
	original := version.Version
	version.Version = "dev"
	t.Cleanup(func() { version.Version = original })
	path := filepath.Join(home, "kata.db")
	s, err := sqlitestore.Open(t.Context(), path)
	require.NoError(t, err)
	_, err = s.ExecContext(t.Context(), `UPDATE meta SET value=? WHERE key='schema_version'`, db.CurrentSchemaVersion()-1)
	require.NoError(t, err)
	require.NoError(t, s.Close())
	before, err := os.ReadFile(path) //nolint:gosec // G304: temporary test database.
	require.NoError(t, err)
	_, _, err = clitest.ExecuteRootCapture(t, t.Context(), "daemon", "start", "--foreground", "--listen", "127.0.0.1:0")
	require.ErrorContains(t, err, "development build")
	require.ErrorContains(t, err, home)
	require.ErrorContains(t, err, path)
	require.ErrorContains(t, err, "--allow-dev-migration")
	after, err := os.ReadFile(path) //nolint:gosec // G304: temporary test database.
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestDaemonMigrationConsentPreservesData(t *testing.T) {
	for _, build := range []string{"dev", "v0.18.0"} {
		t.Run(build, func(t *testing.T) {
			home := clitest.SetupKataEnv(t)
			t.Setenv("KATA_ALLOW_DEV_MIGRATION", "")
			original := version.Version
			version.Version = build
			t.Cleanup(func() { version.Version = original })
			path := filepath.Join(home, "kata.db")
			s, err := sqlitestore.Open(t.Context(), path)
			require.NoError(t, err)
			_, err = s.CreateProject(t.Context(), "example-project")
			require.NoError(t, err)
			_, err = s.ExecContext(t.Context(), `UPDATE meta SET value='40' WHERE key='schema_version'`)
			require.NoError(t, err)
			require.NoError(t, s.Close())
			// Stop the daemon deterministically once startup finishes opening
			// storage and reaches background runners.
			ctx, cancel := context.WithCancel(t.Context())
			t.Cleanup(cancel)
			origRunner := runExternalRootRunner
			t.Cleanup(func() { runExternalRootRunner = origRunner })
			runExternalRootRunner = func(ctx context.Context, _ *rootbridge.Runner) error {
				cancel()
				return ctx.Err()
			}
			args := []string{"daemon", "start", "--foreground", "--listen", "127.0.0.1:0"}
			if build == "dev" {
				args = append(args, "--allow-dev-migration")
			}
			_, _, err = clitest.ExecuteRootCapture(t, ctx, args...)
			require.NoError(t, err)
			s, err = sqlitestore.Open(t.Context(), path, db.ReadOnly())
			require.NoError(t, err)
			defer func() { _ = s.Close() }()
			ver, err := s.SchemaVersion(t.Context())
			require.NoError(t, err)
			require.Equal(t, db.CurrentSchemaVersion(), ver)
			project, err := s.ProjectByName(t.Context(), "example-project")
			require.NoError(t, err)
			require.Equal(t, "example-project", project.Name)
		})
	}
}

func TestDaemonCheckStartupEnforcesMigrationConsent(t *testing.T) {
	home := clitest.SetupKataEnv(t)
	t.Setenv("KATA_ALLOW_DEV_MIGRATION", "")
	original := version.Version
	version.Version = "dev"
	t.Cleanup(func() { version.Version = original })
	path := filepath.Join(home, "kata.db")
	s, err := sqlitestore.Open(t.Context(), path)
	require.NoError(t, err)
	_, err = s.ExecContext(t.Context(), `UPDATE meta SET value=? WHERE key='schema_version'`, db.CurrentSchemaVersion()-1)
	require.NoError(t, err)
	require.NoError(t, s.Close())

	_, _, err = clitest.ExecuteRootCapture(t, t.Context(), "daemon", "start", "--check-startup")
	require.ErrorIs(t, err, storeopen.ErrMigrationConsentRequired)

	_, _, err = clitest.ExecuteRootCapture(t, t.Context(), "daemon", "start", "--check-startup", "--allow-dev-migration")
	require.NoError(t, err)
}

func TestDaemonIdleReplacementChecksConsentBeforeStopping(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("sleep helper does not handle Windows stop events")
	}
	for _, consent := range []bool{false, true} {
		t.Run(fmt.Sprintf("consent=%t", consent), func(t *testing.T) {
			home := clitest.SetupKataEnv(t)
			t.Setenv("KATA_ALLOW_DEV_MIGRATION", "")
			if consent {
				t.Setenv("KATA_ALLOW_DEV_MIGRATION", "1")
			}
			originalVersion := version.Version
			version.Version = "dev"
			t.Cleanup(func() { version.Version = originalVersion })
			path := filepath.Join(home, "kata.db")
			s, err := sqlitestore.Open(t.Context(), path)
			require.NoError(t, err)
			_, err = s.ExecContext(t.Context(), `UPDATE meta SET value='40' WHERE key='schema_version'`)
			require.NoError(t, err)
			require.NoError(t, s.Close())
			child := startSleepProcess(t)
			server := writeIdleDaemonHealthServer(t, true)
			writeRuntimeRecordFor(t, home, strings.TrimPrefix(server.URL, "http://"), child.Process.Pid)
			originalLaunch := launchDetachedDaemon
			t.Cleanup(func() { launchDetachedDaemon = originalLaunch })
			launched := false
			launchDetachedDaemon = func(context.Context, string, string, bool, bool, bool) (daemonStartOutput, error) {
				launched = true
				return daemonStartOutput{}, errors.New("test replacement launch reached")
			}
			_, _, err = clitest.ExecuteRootCapture(t, t.Context(), "daemon", "start")
			if consent {
				require.ErrorContains(t, err, "test replacement launch reached")
				require.True(t, launched)
				return
			}
			require.ErrorIs(t, err, storeopen.ErrMigrationConsentRequired)
			require.False(t, launched)
			require.True(t, kitdaemon.ProcessAlive(child.Process.Pid), "refused replacement must leave the old daemon running")
		})
	}
}

func TestAutoRestartForwardsDevMigrationConsent(t *testing.T) {
	exe := filepath.Join(t.TempDir(), "kata")
	require.NoError(t, os.WriteFile(exe, nil, 0o600))
	stubDaemonExecutable(t, func() (string, error) { return exe, nil })
	for _, tc := range []struct {
		name      string
		env       string
		wantFlags []string
	}{
		{"without_consent", "", nil},
		{"with_consent", "1", []string{"--allow-dev-migration"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("KATA_ALLOW_DEV_MIGRATION", tc.env)
			orig := sendDaemonRestart
			t.Cleanup(func() { sendDaemonRestart = orig })
			var gotFlags []string
			sendDaemonRestart = func(_ context.Context, _ *daemonruntime.Namespace, previous kitdaemon.RuntimeRecord, _ string, flags []string) (kitdaemon.RuntimeRecord, error) {
				gotFlags = flags
				return previous, nil
			}
			_, err := client.RestartLocalDaemon(t.Context(), &daemonruntime.Namespace{DataDir: t.TempDir()}, kitdaemon.RuntimeRecord{PID: 42})
			require.NoError(t, err)
			require.Equal(t, tc.wantFlags, gotFlags)
		})
	}
}
