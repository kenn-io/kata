package pgstore_test

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/testenv/pgenv"
)

func TestEventResolvedIssueIndexMigrationUpgradesVersion42(t *testing.T) {
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	pgstore.ParallelTestSlot(t)
	ctx := t.Context()
	dsn, cleanup := pgenv.NewPostgresContainer(t, ctx)
	t.Cleanup(cleanup)
	store, err := pgstore.OpenWithConfig(ctx, dsn, pgstore.Config{Schema: "history_upgrade", SchemaMode: pgstore.SchemaModeBootstrap})
	require.NoError(t, err)
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	issue, created, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Retained history", Author: "worker"})
	require.NoError(t, err)
	require.NoError(t, store.Close())
	admin, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close() })
	dropLaterReadyAndEventIndexes(ctx, t, admin, "history_upgrade")
	_, err = admin.ExecContext(ctx, `DROP INDEX IF EXISTS history_upgrade.idx_events_resolved_issue_uid; DROP INDEX IF EXISTS history_upgrade.idx_events_reset_from; DROP INDEX IF EXISTS history_upgrade.idx_issues_uid_prefix; DROP INDEX IF EXISTS history_upgrade.idx_issues_project_uid_prefix`)
	require.NoError(t, err)
	stampSchemaVersion(ctx, t, admin, "history_upgrade", "42")
	upgraded, err := pgstore.OpenWithConfig(ctx, dsn, pgstore.Config{Schema: "history_upgrade", SchemaMode: pgstore.SchemaModeBootstrap})
	require.NoError(t, err)
	t.Cleanup(func() { _ = upgraded.Close() })
	version, err := upgraded.SchemaVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, db.CurrentSchemaVersion(), version)
	events, err := upgraded.EventsAfter(ctx, db.EventsAfterParams{IssueUID: issue.UID, Limit: 10})
	require.NoError(t, err)
	require.Len(t, events, 1)
	require.Equal(t, created.UID, events[0].UID)
	// Schema 43 adds the resolved index and schema 51 replaces it.
	indexes := eventIssueIndexes(ctx, t, admin, "history_upgrade")
	require.NotContains(t, indexes, "idx_events_resolved_issue_uid")
	require.Contains(t, indexes, "idx_events_issue_uid_id")
}
