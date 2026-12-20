package pgstore_test

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/testenv"
)

// rewindSchema55 removes schema objects added after version 55.
func rewindSchema55(ctx context.Context, t *testing.T, admin *sql.DB, schema string) {
	t.Helper()
	_, err := admin.ExecContext(ctx, fmt.Sprintf(`ALTER TABLE %s.pending_claim_requests DROP COLUMN IF EXISTS accepted_upstream`, schema)) // #nosec G201 -- schema is a fixed test identifier.
	require.NoError(t, err)
	_, err = admin.ExecContext(ctx, fmt.Sprintf(`DROP INDEX IF EXISTS %s.idx_issues_metadata`, schema)) // #nosec G201 -- schema is a fixed test identifier.
	require.NoError(t, err)
}

// stampSchemaVersion marks schema as at version. Below 64 it drops the effective
// status checkpoint. Below 63 it restores project-only
// issue sync uniqueness. Below 62 it drops the schema
// 62 close idempotency index, below 61 the cron access tables, below 60 the
// schema 60 cron summary indexes, and below 59 it returns cron_runs to its shape
// before schema 59 (the status constraint a fresh schema no longer has, and no
// skipped-run index), so a fixture cannot leave a newer shape behind an older
// stamp. Every fixture that downgrades a schema stamps through here. The
// cron_runs step is skipped when the table is gone.
func stampSchemaVersion(ctx context.Context, t *testing.T, admin *sql.DB, schema, version string) {
	t.Helper()
	if n, err := strconv.Atoi(version); err != nil || n < 64 {
		_, err := admin.ExecContext(ctx, fmt.Sprintf(`ALTER TABLE %s.import_mappings DROP COLUMN IF EXISTS observed_effective_status`, schema)) // #nosec G201 -- schema is a fixed test identifier.
		require.NoError(t, err)
	}
	if n, err := strconv.Atoi(version); err != nil || n < 63 {
		restoreIssueSyncBindingsBefore63(ctx, t, admin, schema)
	}
	if n, err := strconv.Atoi(version); err != nil || n < 62 {
		dropSchema62CloseIdempotencyIndex(ctx, t, admin, schema)
	}
	if n, err := strconv.Atoi(version); err != nil || n < 61 {
		dropSchema61CronAccessTables(ctx, t, admin, schema)
	}
	if n, err := strconv.Atoi(version); err != nil || n < 60 {
		dropSchema60CronSummaryIndexes(ctx, t, admin, schema)
	}
	if n, err := strconv.Atoi(version); err != nil || n < 59 {
		restoreCronRunsBefore59(ctx, t, admin, schema)
	}
	_, err := admin.ExecContext(ctx, fmt.Sprintf(`UPDATE %s.meta SET value=$1 WHERE key='schema_version'`, schema), version) // #nosec G201 -- schema is a fixed test identifier.
	require.NoError(t, err)
}

// restoreIssueSyncBindingsBefore63 replaces the binding identity index with
// the project-only uniqueness constraint schema 62 declared inline.
func restoreIssueSyncBindingsBefore63(ctx context.Context, t *testing.T, admin *sql.DB, schema string) {
	t.Helper()
	_, err := admin.ExecContext(ctx, fmt.Sprintf(`DROP INDEX IF EXISTS %[1]s.idx_issue_sync_bindings_identity; ALTER TABLE %[1]s.issue_sync_bindings DROP CONSTRAINT IF EXISTS issue_sync_bindings_project_id_key; ALTER TABLE %[1]s.issue_sync_bindings ADD CONSTRAINT issue_sync_bindings_project_id_key UNIQUE (project_id)`, schema)) // #nosec G201 -- schema is a fixed test identifier.
	require.NoError(t, err)
}

func restoreCronRunsBefore59(ctx context.Context, t *testing.T, admin *sql.DB, schema string) {
	t.Helper()
	var present bool
	require.NoError(t, admin.QueryRowContext(ctx, `SELECT to_regclass(quote_ident($1)||'.cron_runs') IS NOT NULL`, schema).Scan(&present))
	if !present {
		return
	}
	_, err := admin.ExecContext(ctx, fmt.Sprintf(`DROP INDEX IF EXISTS %s.idx_cron_runs_project_skipped`, schema)) // #nosec G201 -- schema is a fixed test identifier.
	require.NoError(t, err)
	var checked bool
	require.NoError(t, admin.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_constraint WHERE conrelid=(quote_ident($1)||'.cron_runs')::regclass AND conname='cron_runs_status_check')`, schema).Scan(&checked))
	if checked {
		return
	}
	_, err = admin.ExecContext(ctx, fmt.Sprintf(`ALTER TABLE %s.cron_runs ADD CONSTRAINT cron_runs_status_check CHECK (status IN ('running','succeeded','failed','cancelled','unknown'))`, schema)) // #nosec G201 -- schema is a fixed test identifier.
	require.NoError(t, err)
}

// issueMetadataIndex returns the definition of idx_issues_metadata in schema,
// or "" when the schema has none.
func issueMetadataIndex(ctx context.Context, t *testing.T, admin *sql.DB, schema string) string {
	t.Helper()
	var definition sql.NullString
	err := admin.QueryRowContext(ctx, `SELECT replace(indexdef,$1||'.','') FROM pg_indexes WHERE schemaname=$1 AND indexname='idx_issues_metadata'`, schema).Scan(&definition)
	if errors.Is(err, sql.ErrNoRows) {
		return ""
	}
	require.NoError(t, err)
	return definition.String
}

// Contract: schema 55 upgrades to 56 by adding the GIN index on issue
// metadata, matching a fresh install, and a key-only metadata filter across
// projects still returns the issue that has the key. The next migration marks
// previously attempted claims as accepted upstream.
func TestIssueMetadataIndexAndClaimAcceptanceMigrationsUpgradeVersion55(t *testing.T) {
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	pgstore.ParallelTestSlot(t)
	ctx := t.Context()
	dsn, cleanup := testenv.NewPostgresContainer(t, ctx)
	t.Cleanup(cleanup)
	const schema = "issue_metadata_index_upgrade"
	store, err := pgstore.OpenWithConfig(ctx, dsn, pgstore.Config{Schema: schema, SchemaMode: pgstore.SchemaModeBootstrap})
	require.NoError(t, err)
	project, err := store.CreateProject(ctx, "metadata-upgrade")
	require.NoError(t, err)
	flagged, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "Flagged", Author: "worker",
		Metadata: map[string]jsontext.Value{"work.attention": jsontext.Value(`"stuck"`)},
	})
	require.NoError(t, err)
	plain, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Plain", Author: "worker"})
	require.NoError(t, err)
	principal := db.ClaimPrincipal{HolderInstanceUID: store.InstanceUID(), Holder: "worker", ClientKind: "agent"}
	accepted, err := store.EnqueuePendingClaim(ctx, db.PendingClaimParams{ProjectID: project.ID, IssueRef: flagged.ShortID, Principal: principal, ClaimKind: "hard"})
	require.NoError(t, err)
	_, err = store.EnqueuePendingClaim(ctx, db.PendingClaimParams{ProjectID: project.ID, IssueRef: plain.ShortID, Principal: principal, ClaimKind: "hard"})
	require.NoError(t, err)
	require.NoError(t, store.MarkPendingClaimAttempt(ctx, accepted.RequestUID, "refresh failed", time.Now()))
	require.NoError(t, store.Close())
	admin, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close() })
	rewindSchema55(ctx, t, admin, schema)
	stampSchemaVersion(ctx, t, admin, "issue_metadata_index_upgrade", "55")

	upgraded, err := pgstore.OpenWithConfig(ctx, dsn, pgstore.Config{Schema: schema, SchemaMode: pgstore.SchemaModeBootstrap})
	require.NoError(t, err)
	t.Cleanup(func() { _ = upgraded.Close() })
	version, err := upgraded.SchemaVersion(ctx)
	require.NoError(t, err)
	assert.Equal(t, db.CurrentSchemaVersion(), version)
	claims, err := upgraded.ListPendingClaimRequests(ctx, project.ID, 10)
	require.NoError(t, err)
	require.Empty(t, claims)
	var acceptedUpstream bool
	var rejectedAt string
	require.NoError(t, admin.QueryRowContext(ctx, `SELECT accepted_upstream, rejected_at FROM issue_metadata_index_upgrade.pending_claim_requests WHERE request_uid=$1`, accepted.RequestUID).Scan(&acceptedUpstream, &rejectedAt))
	assert.True(t, acceptedUpstream)
	_, err = time.Parse(time.RFC3339Nano, rejectedAt)
	require.NoError(t, err)
	now := time.Now().UTC().Truncate(time.Millisecond)
	params := db.PendingClaimParams{ProjectID: project.ID, IssueRef: flagged.ShortID, Principal: principal, ClaimKind: "hard", Now: now}
	first, err := upgraded.EnqueuePendingClaim(ctx, params)
	require.NoError(t, err)
	params.ClaimKind, params.TTL, params.Now = "timed", 5*time.Minute, now.Add(23*time.Hour)
	repeat, err := upgraded.EnqueuePendingClaim(ctx, params)
	require.NoError(t, err)
	assert.Equal(t, first.RequestUID, repeat.RequestUID)
	assert.Equal(t, first.RequestedAt, repeat.RequestedAt)
	assert.Equal(t, "hard", repeat.ClaimKind)
	params.Now = now.Add(25 * time.Hour)
	replacement, err := upgraded.EnqueuePendingClaim(ctx, params)
	require.NoError(t, err)
	assert.NotEqual(t, first.RequestUID, replacement.RequestUID)
	assert.Equal(t, "timed", replacement.ClaimKind)
	issues, err := upgraded.ListAllIssues(ctx, db.ListAllIssuesParams{
		CreatedFirst: true,
		Meta:         []db.MetaFilter{{Key: "work.attention"}},
	})
	require.NoError(t, err)
	require.Len(t, issues, 1)
	assert.Equal(t, flagged.ID, issues[0].ID)

	fresh, err := pgstore.OpenWithConfig(ctx, dsn, pgstore.Config{Schema: "issue_metadata_index_fresh", SchemaMode: pgstore.SchemaModeBootstrap})
	require.NoError(t, err)
	t.Cleanup(func() { _ = fresh.Close() })
	migrated := issueMetadataIndex(ctx, t, admin, schema)
	assert.Equal(t, issueMetadataIndex(ctx, t, admin, "issue_metadata_index_fresh"), migrated, "migrated and fresh schemas must agree")
	assert.Equal(t, "CREATE INDEX idx_issues_metadata ON issues USING gin (((metadata)::jsonb))", migrated)
}

// Schema 62's project-only constraint is replaced while retaining existing bindings.
func TestIssueSyncBindingMigrationUpgradesVersion62(t *testing.T) {
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	ctx := t.Context()
	dsn, cleanup := testenv.NewPostgresContainer(t, ctx)
	t.Cleanup(cleanup)
	const schema = "issue_sync_binding_upgrade"
	config := pgstore.Config{Schema: schema, SchemaMode: pgstore.SchemaModeBootstrap}
	store, err := pgstore.OpenWithConfig(ctx, dsn, config)
	require.NoError(t, err)
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	params := db.UpsertIssueSyncBindingParams{ProjectID: project.ID, Provider: "github", SourceKey: "github:example", RemoteID: "example", DisplayName: "Example", Config: jsontext.Value(`{}`), IntervalSeconds: 60}
	first, err := store.UpsertIssueSyncBinding(ctx, params)
	require.NoError(t, err)
	require.NoError(t, store.Close())

	admin, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close() })
	// Schema 62 declared the uniqueness inline without a constraint name;
	// PostgreSQL names it issue_sync_bindings_project_id_key, which migration 63 drops.
	stampSchemaVersion(ctx, t, admin, schema, "62")
	var constraint string
	err = admin.QueryRowContext(ctx, `SELECT conname FROM pg_constraint WHERE conrelid='issue_sync_binding_upgrade.issue_sync_bindings'::regclass AND contype='u'`).Scan(&constraint)
	require.NoError(t, err)
	require.Equal(t, "issue_sync_bindings_project_id_key", constraint)
	upgraded, err := pgstore.OpenWithConfig(ctx, dsn, config)
	require.NoError(t, err)
	t.Cleanup(func() { _ = upgraded.Close() })
	var projectOnlyConstraints int
	err = admin.QueryRowContext(ctx, `SELECT count(*) FROM pg_constraint
WHERE conrelid='issue_sync_binding_upgrade.issue_sync_bindings'::regclass
  AND contype='u' AND conkey = ARRAY[(SELECT attnum FROM pg_attribute
    WHERE attrelid=conrelid AND attname='project_id')]::smallint[]`).Scan(&projectOnlyConstraints)
	require.NoError(t, err)
	require.Zero(t, projectOnlyConstraints)
	retained, err := upgraded.IssueSyncBindingByID(ctx, first.ID)
	require.NoError(t, err)
	require.Equal(t, first.SourceKey, retained.SourceKey)
	params.Provider, params.SourceKey = "todoist", "todoist:example"
	second, err := upgraded.UpsertIssueSyncBinding(ctx, params)
	require.NoError(t, err)
	require.NotEqual(t, first.ID, second.ID)
}
