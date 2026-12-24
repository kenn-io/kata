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

// stampSchemaVersion marks schema as at version. Below 69 it drops the
// close message index, below 68 comments.tsv,
// below 66 source_snapshot, below 65 the claim issue indexes, below 64 the api_tokens.access column, below 63 the claim
// violation index, below 62 the close idempotency index, below 61 the cron
// access tables, below 60 the schema 60 cron summary indexes, and below 59 it
// returns cron_runs to its shape before schema 59 (the status constraint a fresh schema no longer has, and no
// skipped-run index), so a fixture cannot leave a newer shape behind an older
// stamp. Every fixture that downgrades a schema stamps through here. The
// api_tokens and cron_runs steps are skipped when the table is gone.
func stampSchemaVersion(ctx context.Context, t *testing.T, admin *sql.DB, schema, version string) {
	t.Helper()
	if n, err := strconv.Atoi(version); err != nil || n < 71 {
		_, err := admin.ExecContext(ctx, fmt.Sprintf(`DROP INDEX IF EXISTS %[1]s.idx_events_next_claim`, schema)) // #nosec G201 -- schema is a fixed test identifier.
		require.NoError(t, err)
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
