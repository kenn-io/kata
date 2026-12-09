package pgstore_test

import (
	"database/sql"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/testenv"
)

// Contract: schema 60 upgrades to 62 by building the reply-target handle and
// provenance identity indexes from existing rows, matching a fresh install, and
// an existing reply still finds its target under another letter case.
func TestCommentReplyToHandleIndexMigrationUpgradesVersion60(t *testing.T) {
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	pgstore.ParallelTestSlot(t)
	ctx := t.Context()
	dsn, cleanup := testenv.NewPostgresContainer(t, ctx)
	t.Cleanup(cleanup)
	const schema = "reply_handle_upgrade"
	store, err := pgstore.OpenWithConfig(ctx, dsn, pgstore.Config{Schema: schema, SchemaMode: pgstore.SchemaModeBootstrap})
	require.NoError(t, err)
	project, err := store.CreateProject(ctx, "reply-project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Discussion", Author: "worker"})
	require.NoError(t, err)
	target, _, err := store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "worker", Body: "Claim"})
	require.NoError(t, err)
	reply, _, err := store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "reviewer", Body: "Agreed", ReplyToUID: target.UID, ReplyKind: "confirm"})
	require.NoError(t, err)
	require.NoError(t, store.Close())
	admin, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close() })
	_, err = admin.ExecContext(ctx, `UPDATE `+schema+`.comments SET reply_to_uid=lower(reply_to_uid) WHERE uid=$1`, reply.UID)
	require.NoError(t, err)
	stampSchemaVersion(ctx, t, admin, schema, "60")

	upgraded, err := pgstore.OpenWithConfig(ctx, dsn, pgstore.Config{Schema: schema, SchemaMode: pgstore.SchemaModeBootstrap})
	require.NoError(t, err)
	t.Cleanup(func() { _ = upgraded.Close() })
	version, err := upgraded.SchemaVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, db.CurrentSchemaVersion(), version)
	var replies int
	require.NoError(t, admin.QueryRowContext(ctx, `SELECT count(*) FROM `+schema+`.comments WHERE lower(substr(reply_to_uid,21))=lower(substr($1,21)) AND upper(reply_to_uid)=upper($1)`, strings.ToLower(target.UID)).Scan(&replies))
	require.Equal(t, 1, replies)

	fresh, err := pgstore.OpenWithConfig(ctx, dsn, pgstore.Config{Schema: "reply_handle_fresh", SchemaMode: pgstore.SchemaModeBootstrap})
	require.NoError(t, err)
	require.NoError(t, fresh.Close())
	definitions := func(targetSchema string) map[string]string {
		t.Helper()
		rows, err := admin.QueryContext(ctx, `SELECT indexname, replace(indexdef, schemaname || '.', '') FROM pg_indexes WHERE schemaname=$1 AND indexname IN ('idx_comments_reply_to_handle','idx_federation_entity_provenance_upper','idx_events_reply_to_lower')`, targetSchema)
		require.NoError(t, err)
		defer func() { _ = rows.Close() }()
		out := map[string]string{}
		for rows.Next() {
			var name, definition string
			require.NoError(t, rows.Scan(&name, &definition))
			out[name] = definition
		}
		require.NoError(t, rows.Err())
		return out
	}
	migrated := definitions(schema)
	require.Len(t, migrated, 3)
	require.Equal(t, definitions("reply_handle_fresh"), migrated, "migrated and fresh schemas must agree")
}
