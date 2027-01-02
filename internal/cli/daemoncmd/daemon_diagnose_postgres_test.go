package daemoncmd

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kitdaemon "go.kenn.io/kit/daemon"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/daemonruntime"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/telemetry"
	"go.kenn.io/kata/internal/testenv/pgenv"
)

func TestDaemonDiagnosePostgresMigrationLock(t *testing.T) {
	if testing.Short() {
		t.Skip("requires postgres testcontainer")
	}
	clitest.ResetFlags(t)
	ctx := t.Context()
	dsn, cleanup := pgenv.NewPostgresContainer(t, ctx)
	t.Cleanup(cleanup)

	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	t.Setenv("KATA_DB", "")
	t.Setenv("KATA_DSN", dsn)
	t.Setenv("KATA_SERVER", "")
	t.Setenv("PORT", "")
	t.Setenv("KATA_AUTH_TOKEN", "")
	t.Chdir(t.TempDir())

	originalTelemetry := newTelemetryReporter
	newTelemetryReporter = func(telemetry.Options) telemetry.Client { return telemetry.DisabledReporter() }
	t.Cleanup(func() { newTelemetryReporter = originalTelemetry })

	// Bootstrap the schema first so a live daemon can serve it.
	store, err := pgstore.Open(ctx, dsn)
	require.NoError(t, err)
	require.NoError(t, store.Close())

	// Hold the database-wide migration lock from another session (simulating
	// another schema migrating or importing in the same Postgres database).
	migrator, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = migrator.Close() })
	lockTx, err := migrator.BeginTx(ctx, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = lockTx.Rollback() })
	_, err = lockTx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('kata:pgstore:migrations', 0))`)
	require.NoError(t, err)

	// When no daemon is ready and the migration lock is held, diagnose must
	// report storage_busy with neutral next-action wording.
	out, _, err := clitest.ExecuteRootCapture(t, ctx, "daemon", "diagnose", "--json")
	require.NoError(t, err)
	var busyResult cli.DaemonDiagnosis
	require.NoError(t, json.Unmarshal([]byte(out), &busyResult))
	assert.Equal(t, "storage_busy", busyResult.State)
	assert.Contains(t, busyResult.Message, "PostgreSQL migration lock")
	assert.Contains(t, busyResult.NextAction, "wait for the storage migration or import")

	// Definitive project errors from readable metadata must not be masked by a
	// database-wide migration lock held by another schema.
	t.Run("definitive_missing_project_not_masked_by_db_wide_lock", func(t *testing.T) {
		out, _, err := clitest.ExecuteRootCapture(t, ctx, "daemon", "diagnose", "--expect-project-uid", "01HZZZZZZZZZZZZZZZZZZZZZ01", "--json")
		require.NoError(t, err)
		var projResult cli.DaemonDiagnosis
		require.NoError(t, json.Unmarshal([]byte(out), &projResult))
		assert.Equal(t, "missing_project", projResult.State)
	})

	// When a replacement import also holds ACCESS EXCLUSIVE on meta longer than
	// the diagnose timeout, the fallback lock probe must use a fresh bounded
	// context and still report storage_busy instead of unreadable_storage.
	_, err = lockTx.ExecContext(ctx, `LOCK TABLE kata.meta IN ACCESS EXCLUSIVE MODE`)
	require.NoError(t, err)
	t.Run("blocked_metadata_timeout_still_reports_storage_busy", func(t *testing.T) {
		t.Setenv("KATA_HTTP_TIMEOUT", "500ms")
		out, _, err := clitest.ExecuteRootCapture(t, ctx, "daemon", "diagnose", "--json")
		require.NoError(t, err)
		var blockedResult cli.DaemonDiagnosis
		require.NoError(t, json.Unmarshal([]byte(out), &blockedResult))
		assert.Equal(t, "storage_busy", blockedResult.State)
		assert.Contains(t, blockedResult.Message, "PostgreSQL migration lock")
		assert.Contains(t, blockedResult.NextAction, "wait for the storage migration or import")
	})

	// Release the lock briefly so our daemon can finish Open/bootstrap, then
	// re-acquire it while the daemon is healthy and ready.
	require.NoError(t, lockTx.Rollback())

	// A current-home PostgreSQL schema mismatch in validate mode must remain
	// version_mismatch even while another schema holds the database-wide lock.
	t.Run("validate_mode_version_mismatch_not_masked_by_db_wide_lock", func(t *testing.T) {
		mismatchCfg := pgstore.ConfigFromValues("mismatch_schema", "bootstrap", "", true)
		mismatchStore, openErr := pgstore.OpenWithConfig(ctx, dsn, mismatchCfg)
		require.NoError(t, openErr)
		require.NoError(t, mismatchStore.Close())
		oldVersion := db.CurrentSchemaVersion() - 1
		_, execErr := migrator.ExecContext(ctx, `UPDATE mismatch_schema.meta SET value = $1 WHERE key = 'schema_version'`, fmt.Sprint(oldVersion))
		require.NoError(t, execErr)

		mismatchLockTx, txErr := migrator.BeginTx(ctx, nil)
		require.NoError(t, txErr)
		defer func() { _ = mismatchLockTx.Rollback() }()
		_, execErr = mismatchLockTx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('kata:pgstore:migrations', 0))`)
		require.NoError(t, execErr)

		t.Setenv("KATA_POSTGRES_SCHEMA", "mismatch_schema")
		t.Setenv("KATA_POSTGRES_SCHEMA_MODE", "validate")
		out, _, diagErr := clitest.ExecuteRootCapture(t, ctx, "daemon", "diagnose", "--json")
		require.NoError(t, diagErr)
		var mismatchResult cli.DaemonDiagnosis
		require.NoError(t, json.Unmarshal([]byte(out), &mismatchResult))
		assert.Equal(t, "version_mismatch", mismatchResult.State)
		assert.Equal(t, oldVersion, mismatchResult.SchemaVersion)
		assert.Contains(t, mismatchResult.NextAction, "run kata daemon stop, stop every other daemon and import using this database")
		assert.Contains(t, mismatchResult.NextAction, "kata storage postgres migrate")
		assert.NotContains(t, mismatchResult.NextAction, "unset every KATA_*")
	})

	ns, err := daemonruntime.NewNamespace()
	require.NoError(t, err)
	daemonCtx, daemonCancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- runDaemonWithListen(daemonCtx, "127.0.0.1:0", false, true) }()
	t.Cleanup(func() {
		daemonCancel()
		select {
		case err := <-done:
			if err != nil && !errors.Is(err, context.Canceled) {
				t.Errorf("daemon did not stop cleanly: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("daemon did not stop after context cancellation")
		}
	})

	//nolint:kennlint // sleeptest: Waiting for live HTTP listener and runtime record on real Postgres.
	require.Eventually(t, func() bool {
		recs, listErr := (kitdaemon.RuntimeStore{Dir: ns.DataDir}).List()
		return listErr == nil && len(recs) > 0
	}, 10*time.Second, 20*time.Millisecond)

	lockTx2, err := migrator.BeginTx(ctx, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = lockTx2.Rollback() })
	_, err = lockTx2.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('kata:pgstore:migrations', 0))`)
	require.NoError(t, err)

	// A healthy, ready daemon must stay ready even while another session holds
	// the database-wide PostgreSQL migration lock.
	out, _, err = clitest.ExecuteRootCapture(t, ctx, "daemon", "diagnose", "--json")
	require.NoError(t, err)
	var readyResult cli.DaemonDiagnosis
	require.NoError(t, json.Unmarshal([]byte(out), &readyResult))
	assert.Equal(t, "ready", readyResult.State)
}

func TestDaemonPreflightCarriesPostgresValidationPolicy(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	t.Setenv("KATA_DSN", "postgres://db.example/kata")
	t.Setenv("KATA_DB", "")
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(`
[storage.postgres]
schema = "runtime_store"
mode = "validate"
schema_owner = "runtime_schema_owner"
`), 0o600))

	startup, err := preflightDaemonStartup(t.Context(), "127.0.0.1:0", false, false)
	require.NoError(t, err)
	assert.Equal(t, "runtime_store", startup.StoreConfig.Postgres.Schema)
	assert.Equal(t, "validate", string(startup.StoreConfig.Postgres.SchemaMode))
	assert.Equal(t, "runtime_schema_owner", startup.StoreConfig.Postgres.SchemaOwner)
}

func TestDaemonDiagnoseOlderPostgresProfile(t *testing.T) {
	if testing.Short() {
		t.Skip("requires postgres testcontainer")
	}
	clitest.ResetFlags(t)
	clientHome := clitest.SetupKataEnv(t)
	t.Chdir(t.TempDir())
	ctx := t.Context()
	dsn, cleanup := pgenv.NewPostgresContainer(t, ctx)
	t.Cleanup(cleanup)
	store, err := pgstore.Open(ctx, dsn)
	require.NoError(t, err)
	uid := store.InstanceUID()
	_, err = store.DB.ExecContext(ctx, "UPDATE kata.meta SET value = $1 WHERE key = 'schema_version'", fmt.Sprint(db.CurrentSchemaVersion()-1))
	require.NoError(t, err)
	require.NoError(t, store.Close())

	home := t.TempDir()
	cfg := fmt.Sprintf("active_daemon = 'work'\n[[daemon]]\nname = 'work'\nlocal = true\nhome = %q\ninstance_uid = %q\n", home, uid)
	require.NoError(t, os.WriteFile(filepath.Join(clientHome, "config.toml"), []byte(cfg), 0600))
	const migrate = "stop every other daemon and import using this database; in PostgreSQL validate mode, run kata storage postgres migrate (if the daemon uses a separate runtime role, set KATA_DSN to the schema-owner URL for this command only); then "
	for name, mode := range map[string]string{"default": "", "validate": "mode = 'validate'\n"} {
		t.Run(name, func(t *testing.T) {
			cfg := fmt.Sprintf("[storage]\ndsn = %q\n[storage.postgres]\nschema = 'kata'\n%sallow_insecure = true\n", dsn, mode)
			require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(cfg), 0600))
			out, _, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "diagnose", "--json")
			require.NoError(t, err)
			assertDiagnosticState(t, out, "version_mismatch")
			assert.Contains(t, out, "run kata daemon stop, "+migrate+"run kata daemon start with this binary, and restart the other daemons with it too")

			require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("socket_activation = 'systemd'\n"+cfg), 0600))
			out, _, err = clitest.ExecuteRootCapture(t, t.Context(), "daemon", "diagnose", "--json")
			require.NoError(t, err)
			assertDiagnosticState(t, out, "version_mismatch")
			assert.Contains(t, out, "stop the systemd socket and service units that run this home's daemon, "+migrate+"set the service unit to run this kata binary, reload systemd (systemctl daemon-reload, with --user for user units), start both units again, and restart the other daemons with this binary")
		})
	}
}
