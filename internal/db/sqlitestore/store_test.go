package sqlitestore_test

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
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
	for _, name := range []string{"idx_cron_runs_project_skipped", "idx_events_cron_summary_v2", "idx_cron_runs_summary_v2"} {
		_, err = d.ExecContext(ctx, `DROP INDEX `+name)
		require.NoError(t, err)
	}
	_, err = d.ExecContext(ctx, `DROP INDEX idx_events_close_idempotency; DROP TABLE cron_access_teams; DROP TABLE cron_access_policies`)
	require.NoError(t, err)
	_, err = d.ExecContext(ctx, `ALTER TABLE pending_claim_requests DROP COLUMN accepted_upstream`)
	require.NoError(t, err)
	stampSchemaVersion(ctx, t, d, 53)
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
	for _, name := range []string{"idx_cron_runs_project_skipped", "idx_events_cron_summary_v2", "idx_cron_runs_summary_v2"} {
		_, err = d.ExecContext(ctx, `DROP INDEX `+name)
		require.NoError(t, err)
	}
	_, err = d.ExecContext(ctx, `DROP INDEX idx_events_close_idempotency; DROP TABLE cron_access_teams; DROP TABLE cron_access_policies`)
	require.NoError(t, err)
	stampSchemaVersion(ctx, t, d, 57)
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

// stageBindingsBefore71 writes a physical file at a schema before 71:
// project_id carries the inline UNIQUE, there are no composite unique indexes,
// the first binding's status has recognizable values, and the id sequence
// remembers a deleted binding. The first binding's project also has an issue
// closed with the message "Retired the old formatter", which only files at
// schema 69 and later have indexed.
func stageBindingsBefore71(t *testing.T, path string, version int) (first, removed db.IssueSyncBinding) {
	t.Helper()
	ctx := t.Context()
	d, err := sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	project, err := d.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	other, err := d.CreateProject(ctx, "other-project")
	require.NoError(t, err)
	first, err = d.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: project.ID, Provider: "github", SourceKey: "github:example", RemoteID: "example", DisplayName: "Example", Config: []byte(`{}`), IntervalSeconds: 60})
	require.NoError(t, err)
	removed, err = d.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: other.ID, Provider: "github", SourceKey: "github:other", RemoteID: "other", DisplayName: "Other", Config: []byte(`{}`), IntervalSeconds: 60})
	require.NoError(t, err)
	_, err = d.ExecContext(ctx, `UPDATE issue_sync_status SET last_created=7, last_error='example failure' WHERE binding_id=?`, first.ID)
	require.NoError(t, err)
	_, err = d.ExecContext(ctx, `DELETE FROM issue_sync_bindings WHERE id=?`, removed.ID)
	require.NoError(t, err)
	issue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Upgrade", Author: "tester"})
	require.NoError(t, err)
	_, _, _, err = d.CloseIssue(ctx, issue.ID, "wontfix", "tester", "Retired the old formatter", nil)
	require.NoError(t, err)
	stampSchemaVersion(ctx, t, d, version)
	require.NoError(t, d.Close())
	// The inline UNIQUE cannot be removed with DROP INDEX, so rebuild the table
	// with it and carry over the due index, trigger and original status key.
	raw, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = raw.Close() })
	raw.SetMaxOpenConns(1)
	var tableDDL, triggerDDL string
	require.NoError(t, raw.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE name='issue_sync_bindings'`).Scan(&tableDDL))
	require.NoError(t, raw.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE name='trg_issue_sync_identity_immutable'`).Scan(&triggerDDL))
	tableDDL = strings.Replace(tableDDL, "CREATE TABLE issue_sync_bindings", "CREATE TABLE legacy_issue_sync_bindings", 1)
	tableDDL = strings.Replace(tableDDL, "project_id       INTEGER NOT NULL REFERENCES", "project_id       INTEGER NOT NULL UNIQUE REFERENCES", 1)
	require.Contains(t, tableDDL, "NOT NULL UNIQUE")
	_, err = raw.ExecContext(ctx, tableDDL+`; INSERT INTO legacy_issue_sync_bindings SELECT * FROM issue_sync_bindings; DROP TABLE issue_sync_bindings; ALTER TABLE legacy_issue_sync_bindings RENAME TO issue_sync_bindings; CREATE INDEX idx_issue_sync_bindings_due ON issue_sync_bindings(enabled, project_id, interval_seconds); `+triggerDDL)
	require.NoError(t, err)
	// The copy reset the AUTOINCREMENT high-water mark to the highest surviving id.
	_, err = raw.ExecContext(ctx, `UPDATE sqlite_sequence SET seq=? WHERE name='issue_sync_bindings'`, removed.ID)
	require.NoError(t, err)
	return first, removed
}

// The schema 70 to 71 step rebuilds issue_sync_bindings in place. An injected
// foreign-key fault must roll the whole upgrade back to the starting schema,
// and the same file must then upgrade with its rows, ids, status, indexes,
// trigger, id high-water mark, close message search and link history index
// intact. Schemas 67 through 69 reach 71 through the same step.
func TestUpgradeInPlaceRebuildsIssueSyncBindings(t *testing.T) {
	for _, version := range []int{67, 68, 69, 70} {
		t.Run(strconv.Itoa(version), func(t *testing.T) { checkIssueSyncBindingRebuild(t, version) })
	}
}

func checkIssueSyncBindingRebuild(t *testing.T, from int) {
	t.Helper()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "kata.db")
	first, removed := stageBindingsBefore71(t, path, from)
	raw, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = raw.Close() })
	count := func(query string, args ...any) (n int) {
		t.Helper()
		require.NoError(t, raw.QueryRowContext(ctx, query, args...).Scan(&n))
		return n
	}
	catalogEntries := func(name string) int {
		return count(`SELECT count(*) FROM sqlite_master WHERE name=? AND tbl_name='issue_sync_bindings'`, name)
	}
	closeIndexes := count(`SELECT count(*) FROM sqlite_master WHERE name='close_messages_fts'`)
	require.Equal(t, from >= 69, closeIndexes == 1, "only files at schema 69 and later start with the close message index")
	const linkHistory = `SELECT count(*) FROM sqlite_master WHERE name='idx_events_link_history' AND tbl_name='events'`
	linkIndexes := count(linkHistory)
	require.Equal(t, from == 70, linkIndexes == 1, "only a schema-70 file starts with the link history index")
	const tableDDL = `SELECT sql FROM sqlite_master WHERE name='issue_sync_bindings'`

	// Fault injection: a status row without its binding, which a database that
	// enforces foreign keys cannot hold. The rebuild's foreign-key check fails.
	_, err = raw.ExecContext(ctx, `INSERT INTO issue_sync_status(binding_id, project_id) VALUES(?, ?)`, first.ID+100, first.ProjectID)
	require.NoError(t, err)
	require.ErrorContains(t, sqlitestore.UpgradeInPlace(ctx, path), "foreign keys")
	var ddl, version string
	require.NoError(t, raw.QueryRowContext(ctx, tableDDL).Scan(&ddl))
	assert.Contains(t, ddl, "NOT NULL UNIQUE", "the failed rebuild must leave the old table")
	require.NoError(t, raw.QueryRowContext(ctx, `SELECT value FROM meta WHERE key='schema_version'`).Scan(&version))
	assert.Equal(t, strconv.Itoa(from), version)
	assert.Equal(t, closeIndexes, count(`SELECT count(*) FROM sqlite_master WHERE name='close_messages_fts'`))
	assert.Equal(t, linkIndexes, count(linkHistory))
	assert.Zero(t, catalogEntries("idx_issue_sync_bindings_identity"))
	assert.Equal(t, 1, catalogEntries("idx_issue_sync_bindings_due"))
	assert.Equal(t, 1, catalogEntries("trg_issue_sync_identity_immutable"))
	assert.Equal(t, 1, count(`SELECT count(*) FROM issue_sync_bindings WHERE id=?`, first.ID))
	assert.Equal(t, int(removed.ID), count(`SELECT seq FROM sqlite_sequence WHERE name='issue_sync_bindings'`))
	_, err = raw.ExecContext(ctx, `DELETE FROM issue_sync_status WHERE binding_id=?`, first.ID+100)
	require.NoError(t, err)

	require.NoError(t, sqlitestore.UpgradeInPlace(ctx, path))
	require.NoError(t, raw.QueryRowContext(ctx, tableDDL).Scan(&ddl))
	assert.NotContains(t, ddl, "NOT NULL UNIQUE")
	for _, name := range []string{"idx_issue_sync_bindings_identity", "idx_issue_sync_bindings_provider", "idx_issue_sync_bindings_due", "trg_issue_sync_identity_immutable"} {
		assert.Equal(t, 1, catalogEntries(name), name)
	}
	assert.Equal(t, 1, count(`SELECT count(*) FROM pragma_foreign_key_list('issue_sync_status') WHERE "table"='issue_sync_bindings' AND "from"='binding_id' AND on_delete='CASCADE'`))
	assert.Zero(t, count(`SELECT count(*) FROM pragma_foreign_key_check`))
	assert.Equal(t, 1, count(linkHistory))

	d, err := sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.Close() })
	retained, err := d.IssueSyncBindingByID(ctx, first.ID)
	require.NoError(t, err)
	assert.Equal(t, first.SourceKey, retained.SourceKey)
	status, err := d.IssueSyncStatusByBinding(ctx, first.ID)
	require.NoError(t, err)
	assert.Equal(t, 7, status.LastCreated)
	assert.Equal(t, "example failure", status.LastError)
	hits, err := d.SearchFTS(ctx, db.SearchFTSParams{ProjectID: first.ProjectID, Query: "formatter"})
	require.NoError(t, err)
	require.Len(t, hits, 1)
	assert.Equal(t, []string{"close_message"}, hits[0].MatchedIn)
	assert.Equal(t, 1, count(`SELECT count(*) FROM close_messages_fts`), "each close message must be indexed once")
	second, err := d.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: first.ProjectID, Provider: "todoist", SourceKey: "todoist:example", RemoteID: "example", DisplayName: "Example", Config: []byte(`{}`), IntervalSeconds: 60})
	require.NoError(t, err)
	assert.Greater(t, second.ID, removed.ID, "the id of a deleted binding must not be reused")
	// Import mappings name a source by project and source key only, so no other
	// provider may hold the same key.
	_, err = d.ExecContext(ctx, `INSERT INTO issue_sync_bindings(project_id, provider, source_key, remote_id, display_name, interval_seconds) VALUES(?, 'linear', 'github:example', 'example', 'Example', 60)`, first.ProjectID)
	require.ErrorContains(t, err, "UNIQUE")
	_, err = d.ExecContext(ctx, `INSERT INTO issue_sync_bindings(project_id, provider, source_key, remote_id, display_name, interval_seconds) VALUES(?, 'github', 'github:second', 'second', 'Second', 60)`, first.ProjectID)
	require.ErrorContains(t, err, "UNIQUE")
	_, err = d.ExecContext(ctx, `UPDATE issue_sync_bindings SET provider='linear' WHERE id=?`, first.ID)
	require.ErrorContains(t, err, "immutable")
	_, err = d.ExecContext(ctx, `DELETE FROM issue_sync_bindings WHERE id=?`, second.ID)
	require.NoError(t, err)
	var statuses int
	require.NoError(t, d.QueryRowContext(ctx, `SELECT count(*) FROM issue_sync_status WHERE binding_id=?`, second.ID).Scan(&statuses))
	assert.Zero(t, statuses, "deleting a binding must still cascade to its status")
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
