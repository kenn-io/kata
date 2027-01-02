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
	"go.kenn.io/kata/internal/testenv/pgenv"
)

// rewindSchema55 removes schema objects added after version 55.
func rewindSchema55(ctx context.Context, t *testing.T, admin *sql.DB, schema string) {
	t.Helper()
	_, err := admin.ExecContext(ctx, fmt.Sprintf(`ALTER TABLE %s.pending_claim_requests DROP COLUMN IF EXISTS accepted_upstream`, schema)) // #nosec G201 -- schema is a fixed test identifier.
	require.NoError(t, err)
	_, err = admin.ExecContext(ctx, fmt.Sprintf(`DROP INDEX IF EXISTS %s.idx_issues_metadata`, schema)) // #nosec G201 -- schema is a fixed test identifier.
	require.NoError(t, err)
}

// stampSchemaVersion removes newer optional vector tables, indexes and cron
// objects before stamping a fixture. This keeps the physical schema consistent
// with the version that the migration under test will read.
func stampSchemaVersion(ctx context.Context, t *testing.T, admin *sql.DB, schema, version string) {
	t.Helper()
	if n, err := strconv.Atoi(version); err != nil || n < 80 {
		_, err := admin.ExecContext(ctx, fmt.Sprintf(`DROP INDEX IF EXISTS %[1]s.idx_events_project_created, %[1]s.idx_events_project_type_id`, schema)) // #nosec G201 -- schema is a fixed test identifier.
		require.NoError(t, err)
	}
	if n, err := strconv.Atoi(version); err != nil || n < 79 {
		_, err := admin.ExecContext(ctx, fmt.Sprintf(`DROP TABLE IF EXISTS %[1]s.federation_reset_import_mappings; ALTER TABLE IF EXISTS %[1]s.federation_bindings DROP COLUMN IF EXISTS replay_generation`, schema)) // #nosec G201 -- schema is a fixed test identifier.
		require.NoError(t, err)
	}
	if n, err := strconv.Atoi(version); err != nil || n < 78 {
		_, err := admin.ExecContext(ctx, fmt.Sprintf(`DROP INDEX IF EXISTS %[1]s.idx_events_link_uids, %[1]s.idx_events_project_events; DROP FUNCTION IF EXISTS %[1]s.kata_event_link_uids(text, text, text)`, schema)) // #nosec G201 -- schema is a fixed test identifier.
		require.NoError(t, err)
	}
	if n, err := strconv.Atoi(version); err != nil || n < 77 {
		_, err := admin.ExecContext(ctx, fmt.Sprintf(`
			CREATE OR REPLACE FUNCTION %[1]s.kata_search_vector(value text) RETURNS tsvector
			LANGUAGE plpgsql COST 10000 IMMUTABLE STRICT SET search_path = %[1]s AS $$
			BEGIN
			  RETURN to_tsvector('kata_simple_unaccent', kata_search_text(value)) || strip(to_tsvector('kata_simple_unaccent', value));
			EXCEPTION WHEN program_limit_exceeded THEN
			  RETURN to_tsvector('kata_simple_unaccent', value);
			END $$;
		`, schema)) // #nosec G201 -- schema is a fixed test identifier.
		require.NoError(t, err)
	}
	if n, err := strconv.Atoi(version); err != nil || n < 76 {
		_, err := admin.ExecContext(ctx, fmt.Sprintf(`DROP INDEX IF EXISTS %[1]s.idx_events_issue_status`, schema)) // #nosec G201 -- schema is a fixed test identifier.
		require.NoError(t, err)
	}
	if n, err := strconv.Atoi(version); err != nil || n < 75 {
		_, err := admin.ExecContext(ctx, fmt.Sprintf(`DROP INDEX IF EXISTS %[1]s.uniq_federation_quarantine_active; CREATE UNIQUE INDEX uniq_federation_quarantine_active ON %[1]s.federation_quarantine(project_id, direction) WHERE skipped_at IS NULL`, schema)) // #nosec G201 -- schema is a fixed test identifier.
		require.NoError(t, err)
	}
	if n, err := strconv.Atoi(version); err != nil || n < 74 {
		_, err := admin.ExecContext(ctx, fmt.Sprintf(`
			ALTER TABLE IF EXISTS %[1]s.issues_search DROP COLUMN IF EXISTS title_fold, DROP COLUMN IF EXISTS body_fold;
			ALTER TABLE IF EXISTS %[1]s.comments DROP COLUMN IF EXISTS body_fold;
			CREATE OR REPLACE FUNCTION %[1]s.rebuild_issue_search(p_issue_id BIGINT) RETURNS void LANGUAGE plpgsql AS $$
			BEGIN
				INSERT INTO issues_search (issue_id, tsv)
					SELECT id, kata_search_vector(title || ' ' || coalesce(body, ''))
					FROM issues WHERE id = p_issue_id
					ON CONFLICT (issue_id) DO UPDATE SET tsv = EXCLUDED.tsv;
			END $$;
		`, schema)) // #nosec G201 -- schema is a fixed test identifier.
		require.NoError(t, err)
	}
	if n, err := strconv.Atoi(version); err != nil || n < 73 {
		_, err := admin.ExecContext(ctx, fmt.Sprintf(`DROP INDEX IF EXISTS %[1]s.idx_events_next_claim`, schema)) // #nosec G201 -- schema is a fixed test identifier.
		require.NoError(t, err)
	}
	if n, err := strconv.Atoi(version); err != nil || n < 72 {
		_, err := admin.ExecContext(ctx, fmt.Sprintf(`DROP TABLE IF EXISTS %[1]s.comment_vector_chunks, %[1]s.comment_vector_stamps, %[1]s.comment_vector_generations, %[1]s.comment_vector_mirror`, schema)) // #nosec G201 -- schema is a fixed test identifier.
		require.NoError(t, err)
	}
	if n, err := strconv.Atoi(version); err != nil || n < 71 {
		restoreIssueSyncBindingsBefore71(ctx, t, admin, schema)
	}
	if n, err := strconv.Atoi(version); err != nil || n < 69 {
		_, err := admin.ExecContext(ctx, fmt.Sprintf(`DROP INDEX IF EXISTS %[1]s.idx_events_close_message_search`, schema)) // #nosec G201 -- schema is a fixed test identifier.
		require.NoError(t, err)
	}
	if n, err := strconv.Atoi(version); err != nil || n < 68 {
		_, err := admin.ExecContext(ctx, fmt.Sprintf(`ALTER TABLE IF EXISTS %s.comments DROP COLUMN IF EXISTS tsv`, schema)) // #nosec G201 -- schema is a fixed test identifier.
		require.NoError(t, err)
	}
	if n, err := strconv.Atoi(version); err != nil || n < 66 {
		_, err := admin.ExecContext(ctx, fmt.Sprintf("ALTER TABLE IF EXISTS %s.import_mappings DROP COLUMN IF EXISTS source_snapshot", schema)) // #nosec G201 -- schema is a fixed test identifier.
		require.NoError(t, err)
	}
	if n, err := strconv.Atoi(version); err != nil || n < 65 {
		_, err := admin.ExecContext(ctx, fmt.Sprintf(`DROP INDEX IF EXISTS %[1]s.idx_issue_claims_issue, %[1]s.idx_pending_claim_requests_issue`, schema)) // #nosec G201 -- schema is a fixed test identifier.
		require.NoError(t, err)
	}
	if n, err := strconv.Atoi(version); err != nil || n < 64 {
		_, err := admin.ExecContext(ctx, fmt.Sprintf(`ALTER TABLE IF EXISTS %s.api_tokens DROP COLUMN IF EXISTS access`, schema)) // #nosec G201 -- schema is a fixed test identifier.
		require.NoError(t, err)
	}
	if n, err := strconv.Atoi(version); err != nil || n < 63 {
		_, err := admin.ExecContext(ctx, fmt.Sprintf(`DROP INDEX IF EXISTS %s.idx_events_claim_violated`, schema)) // #nosec G201 -- schema is a fixed test identifier.
		require.NoError(t, err)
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

// restoreIssueSyncBindingsBefore71 replaces the binding unique indexes with
// the project-only uniqueness constraint earlier schemas declared inline.
func restoreIssueSyncBindingsBefore71(ctx context.Context, t *testing.T, admin *sql.DB, schema string) {
	t.Helper()
	_, err := admin.ExecContext(ctx, fmt.Sprintf(`DROP INDEX IF EXISTS %[1]s.idx_issue_sync_bindings_identity, %[1]s.idx_issue_sync_bindings_provider; ALTER TABLE %[1]s.issue_sync_bindings DROP CONSTRAINT IF EXISTS issue_sync_bindings_project_id_key; ALTER TABLE %[1]s.issue_sync_bindings ADD CONSTRAINT issue_sync_bindings_project_id_key UNIQUE (project_id)`, schema)) // #nosec G201 -- schema is a fixed test identifier.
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
	dsn, cleanup := pgenv.NewPostgresContainer(t, ctx)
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

// Schema 70's project-only constraint is replaced while retaining existing
// bindings and close message search. Schemas 67 through 69 reach 71 through the
// same migration.
func TestIssueSyncBindingMigrationUpgradesVersion70(t *testing.T) {
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	ctx := t.Context()
	dsn, cleanup := pgenv.NewPostgresContainer(t, ctx)
	t.Cleanup(cleanup)
	for _, version := range []string{"67", "68", "69", "70"} {
		t.Run(version, func(t *testing.T) { checkIssueSyncBindingMigration(t, dsn, version) })
	}
}

func checkIssueSyncBindingMigration(t *testing.T, dsn, version string) {
	t.Helper()
	ctx := t.Context()
	schema := "issue_sync_binding_upgrade_" + version
	config := pgstore.Config{Schema: schema, SchemaMode: pgstore.SchemaModeBootstrap}
	store, err := pgstore.OpenWithConfig(ctx, dsn, config)
	require.NoError(t, err)
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	params := db.UpsertIssueSyncBindingParams{ProjectID: project.ID, Provider: "github", SourceKey: "github:example", RemoteID: "example", DisplayName: "Example", Config: jsontext.Value(`{}`), IntervalSeconds: 60}
	first, err := store.UpsertIssueSyncBinding(ctx, params)
	require.NoError(t, err)
	_, err = store.ExecContext(ctx, `UPDATE issue_sync_status SET last_created=7, last_error='example failure' WHERE binding_id=$1`, first.ID)
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Upgrade", Author: "tester"})
	require.NoError(t, err)
	_, _, _, err = store.CloseIssue(ctx, issue.ID, "wontfix", "tester", "Retired the old formatter", nil)
	require.NoError(t, err)
	require.NoError(t, store.Close())

	admin, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close() })
	// Schema 70 declared the uniqueness inline without a constraint name;
	// PostgreSQL names it issue_sync_bindings_project_id_key, which migration 71 drops.
	stampSchemaVersion(ctx, t, admin, schema, version)
	closeIndexes := func() (n int) {
		t.Helper()
		require.NoError(t, admin.QueryRowContext(ctx, `SELECT count(*) FROM pg_indexes WHERE schemaname=$1 AND indexname='idx_events_close_message_search'`, schema).Scan(&n))
		return n
	}
	require.Equal(t, version >= "69", closeIndexes() == 1, "only schemas 69 and 70 start with the close message index")
	var constraint string
	err = admin.QueryRowContext(ctx, `SELECT conname FROM pg_constraint WHERE conrelid=$1::regclass AND contype='u'`, schema+".issue_sync_bindings").Scan(&constraint)
	require.NoError(t, err)
	require.Equal(t, "issue_sync_bindings_project_id_key", constraint)
	upgraded, err := pgstore.OpenWithConfig(ctx, dsn, config)
	require.NoError(t, err)
	t.Cleanup(func() { _ = upgraded.Close() })
	var projectOnlyConstraints int
	err = admin.QueryRowContext(ctx, `SELECT count(*) FROM pg_constraint
WHERE conrelid=$1::regclass
  AND contype='u' AND conkey = ARRAY[(SELECT attnum FROM pg_attribute
    WHERE attrelid=conrelid AND attname='project_id')]::smallint[]`, schema+".issue_sync_bindings").Scan(&projectOnlyConstraints)
	require.NoError(t, err)
	require.Zero(t, projectOnlyConstraints)
	retained, err := upgraded.IssueSyncBindingByID(ctx, first.ID)
	require.NoError(t, err)
	require.Equal(t, first.SourceKey, retained.SourceKey)
	status, err := upgraded.IssueSyncStatusByBinding(ctx, first.ID)
	require.NoError(t, err)
	require.Equal(t, 7, status.LastCreated)
	require.Equal(t, "example failure", status.LastError)
	require.Equal(t, 1, closeIndexes())
	hits, err := upgraded.SearchFTS(ctx, db.SearchFTSParams{ProjectID: project.ID, Query: "formatter"})
	require.NoError(t, err)
	require.Len(t, hits, 1)
	require.Equal(t, []string{"close_message"}, hits[0].MatchedIn)
	params.Provider, params.SourceKey = "todoist", "todoist:example"
	second, err := upgraded.UpsertIssueSyncBinding(ctx, params)
	require.NoError(t, err)
	require.NotEqual(t, first.ID, second.ID)
	// Import mappings name a source by project and source key only, so no other
	// provider may hold the same key.
	_, err = upgraded.ExecContext(ctx, `INSERT INTO issue_sync_bindings(project_id, provider, source_key, remote_id, display_name, interval_seconds) VALUES($1, 'linear', 'github:example', 'example', 'Example', 60)`, project.ID)
	require.ErrorContains(t, err, "idx_issue_sync_bindings_identity")
	_, err = upgraded.ExecContext(ctx, `INSERT INTO issue_sync_bindings(project_id, provider, source_key, remote_id, display_name, interval_seconds) VALUES($1, 'github', 'github:second', 'second', 'Second', 60)`, project.ID)
	require.ErrorContains(t, err, "idx_issue_sync_bindings_provider")
}
