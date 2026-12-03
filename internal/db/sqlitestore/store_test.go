package sqlitestore_test

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/uid"
)

func TestOpen_AppliesPragmas(t *testing.T) { //nolint:paralleltest // sets KATA_TEST_FAST_SQLITE
	t.Setenv("KATA_TEST_FAST_SQLITE", "")

	d := openTestDB(t)

	var fk int
	require.NoError(t, d.QueryRowContext(t.Context(), "PRAGMA foreign_keys").Scan(&fk))
	assert.Equal(t, 1, fk)

	var mode string
	require.NoError(t, d.QueryRowContext(t.Context(), "PRAGMA journal_mode").Scan(&mode))
	assert.Equal(t, "wal", mode)
}

// TestOpen_OnFreshDBBootstrapsSchema confirms the new Open contract: a fresh
// path returns a handle whose meta table and schema_version row are already
// in place, courtesy of the bootstrap-on-Open transaction.
func TestOpen_OnFreshDBBootstrapsSchema(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "kata.db")
	d, err := sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.Close() })

	var n int
	require.NoError(t, d.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='meta'`).Scan(&n))
	assert.Equal(t, 1, n)

	v, err := d.SchemaVersion(ctx)
	require.NoError(t, err)
	assert.Equal(t, db.CurrentSchemaVersion(), v)
}

// TestOpen_IsIdempotentAfterBootstrap confirms that re-opening an
// already-bootstrapped DB succeeds and reports the same schema_version and
// instance_uid.
func TestOpen_IsIdempotentAfterBootstrap(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "kata.db")

	d1, err := sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	uid1 := d1.InstanceUID()
	require.NoError(t, d1.Close())

	d2, err := sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = d2.Close() })

	v, err := d2.SchemaVersion(ctx)
	require.NoError(t, err)
	assert.Equal(t, db.CurrentSchemaVersion(), v)
	assert.Equal(t, uid1, d2.InstanceUID())
}

func TestClaimAcceptanceMigrationUpgradesVersion53(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "kata.db")
	d, err := sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	project, err := d.CreateProject(ctx, "claim-upgrade")
	require.NoError(t, err)
	issue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "claim", Author: "tester"})
	require.NoError(t, err)
	pending, err := d.EnqueuePendingClaim(ctx, db.PendingClaimParams{ProjectID: project.ID, IssueRef: issue.UID, Principal: db.ClaimPrincipal{Holder: "tester", HolderInstanceUID: d.InstanceUID(), ClientKind: "cli"}, ClaimKind: "hard"})
	require.NoError(t, err)
	require.NoError(t, d.MarkPendingClaimAttempt(ctx, pending.RequestUID, "refresh failed", time.Now()))
	_, err = d.EnqueuePendingClaim(ctx, db.PendingClaimParams{ProjectID: project.ID, IssueRef: issue.UID, Principal: db.ClaimPrincipal{Holder: "other", HolderInstanceUID: d.InstanceUID(), ClientKind: "cli"}, ClaimKind: "hard"})
	require.NoError(t, err)
	_, err = d.ExecContext(ctx, `ALTER TABLE pending_claim_requests DROP COLUMN accepted_upstream`)
	require.NoError(t, err)
	_, err = d.ExecContext(ctx, `UPDATE meta SET value='53' WHERE key='schema_version'`)
	require.NoError(t, err)
	require.NoError(t, d.Close())
	require.NoError(t, sqlitestore.UpgradeInPlace(ctx, path))
	d, err = sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.Close() })
	version, err := d.SchemaVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, db.CurrentSchemaVersion(), version)
	requests, err := d.ListPendingClaimRequests(ctx, project.ID, 0)
	require.NoError(t, err)
	require.Empty(t, requests)
}

func TestPendingClaimUpgradeSetsAsideExistingRequests(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "kata.db")
	d, err := sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	project, err := d.CreateProject(ctx, "claim-upgrade")
	require.NoError(t, err)
	issue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "claim", Author: "tester"})
	require.NoError(t, err)
	params := db.PendingClaimParams{ProjectID: project.ID, IssueRef: issue.UID, Principal: db.ClaimPrincipal{Holder: "tester", HolderInstanceUID: d.InstanceUID(), ClientKind: "cli"}, ClaimKind: "hard"}
	_, err = d.EnqueuePendingClaim(ctx, params)
	require.NoError(t, err)
	_, err = d.ExecContext(ctx, `UPDATE meta SET value='57' WHERE key='schema_version'`)
	require.NoError(t, err)
	require.NoError(t, d.Close())
	require.NoError(t, sqlitestore.UpgradeInPlace(ctx, path))
	d, err = sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.Close() })
	requests, err := d.ListPendingClaimRequests(ctx, project.ID, 0)
	require.NoError(t, err)
	require.Empty(t, requests)
	for row, exportErr := range d.ExportPendingClaimRequests(ctx, db.ExportFilter{}) {
		require.NoError(t, exportErr)
		require.NotNil(t, row.RejectedAt)
		_, err = time.Parse(time.RFC3339Nano, *row.RejectedAt)
		require.NoError(t, err)
	}
	_, err = d.EnqueuePendingClaim(ctx, params)
	require.NoError(t, err)
	requests, err = d.ListPendingClaimRequests(ctx, project.ID, 0)
	require.NoError(t, err)
	require.Len(t, requests, 1)
}

func TestPendingClaimReaskPreservesOrReplacesRequest(t *testing.T) {
	ctx := t.Context()
	d := openTestDB(t)
	project, err := d.CreateProject(ctx, "claim-reask")
	require.NoError(t, err)
	issue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "claim", Author: "tester"})
	require.NoError(t, err)
	now := time.Now().UTC().Truncate(time.Millisecond)
	params := db.PendingClaimParams{ProjectID: project.ID, IssueRef: issue.UID, Principal: db.ClaimPrincipal{Holder: "tester", HolderInstanceUID: d.InstanceUID(), ClientKind: "cli"}, ClaimKind: "hard", Now: now}
	first, err := d.EnqueuePendingClaim(ctx, params)
	require.NoError(t, err)
	params.ClaimKind, params.TTL, params.Now = "timed", 5*time.Minute, now.Add(23*time.Hour)
	repeat, err := d.EnqueuePendingClaim(ctx, params)
	require.NoError(t, err)
	require.Equal(t, first.RequestUID, repeat.RequestUID)
	require.Equal(t, "hard", repeat.ClaimKind)
	require.Equal(t, first.RequestedAt, repeat.RequestedAt)
	params.Now = now.Add(25 * time.Hour)
	replacement, err := d.EnqueuePendingClaim(ctx, params)
	require.NoError(t, err)
	require.NotEqual(t, first.RequestUID, replacement.RequestUID)
	require.Equal(t, "timed", replacement.ClaimKind)
	require.Equal(t, params.Now, replacement.RequestedAt)
}

func TestQueuedClaimExpiresBeforeGrant(t *testing.T) {
	ctx := t.Context()
	d := openTestDB(t)
	project, err := d.CreateProject(ctx, "queued-claim")
	require.NoError(t, err)
	issue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "claim", Author: "tester"})
	require.NoError(t, err)
	params := db.AcquireClaimParams{ProjectID: project.ID, IssueRef: issue.UID, Principal: db.ClaimPrincipal{Holder: "tester", HolderInstanceUID: d.InstanceUID(), ClientKind: "cli"}, ClaimKind: "timed", TTL: 5 * time.Minute, QueuedAge: 300 * time.Second}
	_, err = d.AcquireClaim(ctx, params)
	require.ErrorIs(t, err, db.ErrClaimRequestStale)
	status, err := d.ClaimStatusReadOnly(ctx, project.ID, issue.UID, time.Now())
	require.NoError(t, err)
	require.False(t, status.Held)
	params.QueuedAge = 299 * time.Second
	params.Now = time.Now().UTC().Truncate(time.Millisecond)
	result, err := d.AcquireClaim(ctx, params)
	require.NoError(t, err)
	require.True(t, result.Granted)
	require.Equal(t, params.Now.Add(params.TTL), *result.Claim.ExpiresAt)
	params.QueuedAge = 301 * time.Second
	result, err = d.AcquireClaim(ctx, params)
	require.NoError(t, err)
	require.True(t, result.Granted)
	params.Principal.Holder = "other"
	_, err = d.AcquireClaim(ctx, params)
	require.ErrorIs(t, err, db.ErrClaimDenied)
}

func TestOpen_RejectsVersionZeroExistingTables(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "kata.db")

	d, err := sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	_, err = d.ExecContext(ctx, `UPDATE meta SET value='0' WHERE key='schema_version'`)
	require.NoError(t, err)
	require.NoError(t, d.Close())

	reopened, err := sqlitestore.Open(ctx, path)
	assert.Nil(t, reopened)
	require.Error(t, err)
	assert.ErrorIs(t, err, sqlitestore.ErrSchemaCutoverRequired)
}

func TestSchema_ProjectNameRejectsHash(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	_, err := d.ExecContext(t.Context(),
		`INSERT INTO projects(uid, name) VALUES('01HZNQ7VFPK1XGD8R5MABCD4EX', 'has#hash')`,
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "CHECK")
}

func TestSchemaVersion(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()
	v, err := d.SchemaVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, db.CurrentSchemaVersion(), v)
}

func TestOpen_TimestampColumnsScanIntoTime(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)

	projectUID, err := uid.New()
	require.NoError(t, err)
	_, err = d.ExecContext(t.Context(), `INSERT INTO projects(uid, name) VALUES(?,'x')`, projectUID)
	require.NoError(t, err)

	rows, err := d.QueryContext(t.Context(), `SELECT created_at FROM projects`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	require.True(t, rows.Next())
	var ts any
	require.NoError(t, rows.Scan(&ts))
	// modernc.org/sqlite returns time.Time for DATETIME columns
	_, ok := ts.(interface{ Year() int })
	assert.True(t, ok, "expected time.Time, got %T", ts)
}

func TestCheckpointTruncatesWAL(t *testing.T) { //nolint:paralleltest // sets KATA_TEST_FAST_SQLITE
	t.Setenv("KATA_TEST_FAST_SQLITE", "")

	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "kata.db")
	d, err := sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.Close() })
	d.SetMaxOpenConns(1)

	_, err = d.ExecContext(ctx, `PRAGMA wal_autocheckpoint=0`)
	require.NoError(t, err)
	_, err = d.ExecContext(ctx, `CREATE TABLE checkpoint_noise(id INTEGER PRIMARY KEY, body BLOB)`)
	require.NoError(t, err)
	_, err = d.ExecContext(ctx, `
		WITH RECURSIVE seq(x) AS (
			SELECT 1
			UNION ALL
			SELECT x + 1 FROM seq WHERE x < 128
		)
		INSERT INTO checkpoint_noise(body)
		SELECT randomblob(4096) FROM seq`)
	require.NoError(t, err)

	before, err := os.Stat(path + "-wal")
	require.NoError(t, err)
	require.Positive(t, before.Size(), "test setup must create WAL frames")

	require.NoError(t, d.Checkpoint(ctx))

	after, err := os.Stat(path + "-wal")
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	require.NoError(t, err)
	assert.Zero(t, after.Size(), "TRUNCATE checkpoint should leave no WAL bytes")
}

func TestOpenUsesFastSQLitePragmasWhenTestHarnessRequestsIt(t *testing.T) { //nolint:paralleltest // sets KATA_TEST_FAST_SQLITE
	t.Setenv("KATA_TEST_FAST_SQLITE", "1")

	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "kata.db")
	d, err := sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.Close() })

	var mode string
	require.NoError(t, d.QueryRowContext(t.Context(), "PRAGMA journal_mode").Scan(&mode))
	assert.Equal(t, "wal", mode)

	var sync int
	require.NoError(t, d.QueryRowContext(t.Context(), "PRAGMA synchronous").Scan(&sync))
	assert.Zero(t, sync)

	var tempStore int
	require.NoError(t, d.QueryRowContext(t.Context(), "PRAGMA temp_store").Scan(&tempStore))
	assert.Equal(t, 2, tempStore)
}

func TestOpenURICharactersUseExactPath(t *testing.T) {
	ctx := t.Context()
	t.Setenv("KATA_HOME", t.TempDir())
	names := []string{"example#database.db", "example%2Fdatabase.db"}
	if runtime.GOOS != "windows" {
		names = append(names, "example?mode=ro.db")
	}
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), name)
			store, err := sqlitestore.Open(ctx, path)
			require.NoError(t, err)
			project, err := store.CreateProject(ctx, "example-project")
			require.NoError(t, err)
			instance := store.InstanceUID()
			require.NoError(t, store.Close())
			info, err := os.Stat(path)
			require.NoError(t, err)
			require.Positive(t, info.Size(), "the exact path, including URI punctuation, holds the database")
			store, err = sqlitestore.Open(ctx, path, db.ReadOnly())
			require.NoError(t, err)
			defer func() { require.NoError(t, store.Close()) }()
			restored, err := store.ProjectByID(ctx, project.ID)
			require.NoError(t, err)
			require.Equal(t, project.UID, restored.UID)
			var restoredInstance string
			require.NoError(t, store.QueryRowContext(ctx, `SELECT value FROM meta WHERE key='instance_uid'`).Scan(&restoredInstance))
			require.Equal(t, instance, restoredInstance)
		})
	}
}
