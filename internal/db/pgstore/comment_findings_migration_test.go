package pgstore_test

import (
	"context"
	"database/sql"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/testenv"
)

// dropCommentFindingColumns returns comments to its shape before schema 66.
// It is a no-op for a fixture that already dropped the comments table.
func dropCommentFindingColumns(ctx context.Context, t *testing.T, admin *sql.DB, schema string) {
	t.Helper()
	var present bool
	require.NoError(t, admin.QueryRowContext(ctx, `SELECT to_regclass(quote_ident($1)||'.comments') IS NOT NULL`, schema).Scan(&present))
	if !present {
		return
	}
	_, err := admin.ExecContext(ctx, fmt.Sprintf(`ALTER TABLE %s.comments DROP COLUMN IF EXISTS finding_severity, DROP COLUMN IF EXISTS finding_scope, DROP COLUMN IF EXISTS finding_key, DROP COLUMN IF EXISTS finding_disposition`, schema)) // #nosec G201 -- schema is a fixed test identifier.
	require.NoError(t, err)
}

// Contract: schema 62 upgrades to 66 by adding the nullable finding columns,
// keeping existing comments as plain comments, matching a fresh install.
func TestCommentFindingsMigrationUpgradesVersion62(t *testing.T) {
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	ctx := t.Context()
	dsn, cleanup := testenv.NewPostgresContainer(t, ctx)
	t.Cleanup(cleanup)
	const schema = "comment_findings_upgrade"
	store, err := pgstore.OpenWithConfig(ctx, dsn, pgstore.Config{Schema: schema, SchemaMode: pgstore.SchemaModeBootstrap})
	require.NoError(t, err)
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Task", Author: "worker"})
	require.NoError(t, err)
	existing, _, err := store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "worker", Body: "Existing comment"})
	require.NoError(t, err)
	require.NoError(t, store.Close())
	admin, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close() })
	stampSchemaVersion(ctx, t, admin, schema, "62")
	var owner string
	require.NoError(t, admin.QueryRowContext(ctx, `SELECT current_user`).Scan(&owner))
	_, err = pgstore.OpenWithConfig(ctx, dsn, pgstore.Config{Schema: schema, SchemaOwner: owner, SchemaMode: pgstore.SchemaModeValidate})
	require.Error(t, err, "runtime credentials must not open schema 62")
	upgraded, err := pgstore.OpenWithConfig(ctx, dsn, pgstore.Config{Schema: schema, SchemaMode: pgstore.SchemaModeBootstrap})
	require.NoError(t, err)
	t.Cleanup(func() { _ = upgraded.Close() })
	version, err := upgraded.SchemaVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, db.CurrentSchemaVersion(), version)
	comments, err := upgraded.CommentsByIssue(ctx, issue.ID)
	require.NoError(t, err)
	require.Len(t, comments, 1)
	require.Equal(t, existing.UID, comments[0].UID)
	require.Equal(t, db.CommentFinding{}, comments[0].CommentFinding)
	finding, _, err := upgraded.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "reviewer", Body: "Finding", FindingSeverity: "blocker"})
	require.NoError(t, err)
	require.Equal(t, "blocker", finding.FindingSeverity)
	fresh, err := pgstore.OpenWithConfig(ctx, dsn, pgstore.Config{Schema: "comment_findings_fresh", SchemaMode: pgstore.SchemaModeBootstrap})
	require.NoError(t, err)
	t.Cleanup(func() { _ = fresh.Close() })
	require.Equal(t, projectAccessStructure(t, fresh, "comment_findings_fresh"), projectAccessStructure(t, upgraded, schema), "upgrade and canonical schemas must agree")
}
