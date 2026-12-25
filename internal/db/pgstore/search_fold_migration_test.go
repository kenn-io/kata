package pgstore_test

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/testenv/pgenv"
)

// restoreSearchBefore74 returns search to schema 73, which indexed text as
// written and ignored accents with unaccent.
func restoreSearchBefore74(ctx context.Context, t *testing.T, admin *sql.DB, schema string) {
	t.Helper()
	_, err := admin.ExecContext(ctx, fmt.Sprintf(`BEGIN;
SET LOCAL search_path TO %s;
CREATE EXTENSION IF NOT EXISTS unaccent WITH SCHEMA public;
ALTER TEXT SEARCH CONFIGURATION kata_simple_unaccent
  ALTER MAPPING FOR hword, hword_part, word WITH public.unaccent, pg_catalog.simple;
CREATE OR REPLACE FUNCTION kata_search_vector(value text) RETURNS tsvector
LANGUAGE plpgsql COST 10000 IMMUTABLE STRICT SET search_path FROM CURRENT AS $$
BEGIN
  RETURN to_tsvector('kata_simple_unaccent', kata_search_text(value)) || strip(to_tsvector('kata_simple_unaccent', value));
EXCEPTION WHEN program_limit_exceeded THEN
  RETURN to_tsvector('kata_simple_unaccent', value);
END $$;
CREATE OR REPLACE FUNCTION rebuild_issue_search(p_issue_id BIGINT) RETURNS void LANGUAGE plpgsql AS $$
BEGIN
  INSERT INTO issues_search (issue_id, tsv)
    SELECT id, kata_search_vector(title || ' ' || coalesce(body, ''))
    FROM issues WHERE id = p_issue_id
    ON CONFLICT (issue_id) DO UPDATE SET tsv = EXCLUDED.tsv;
END $$;
ALTER TABLE issues_search DROP COLUMN title_fold, DROP COLUMN body_fold;
ALTER TABLE comments DROP COLUMN body_fold;
ALTER TABLE comments ALTER COLUMN tsv SET EXPRESSION AS (kata_search_vector(body));
DROP FUNCTION kata_fold(text);
UPDATE issues_search s SET tsv = kata_search_vector(i.title || ' ' || coalesce(i.body, ''))
  FROM issues i WHERE i.id = s.issue_id;
REINDEX INDEX idx_events_close_message_search;
COMMIT;`, schema)) // #nosec G201 -- schema is a fixed test identifier.
	require.NoError(t, err)
}

// Contract: schema 73 upgrades to 74 by folding the text already stored, so
// old text is found, and later edits and deletes leave no stale hits.
func TestSearchFoldMigrationUpgradesVersion73(t *testing.T) {
	pgstore.ParallelTestSlot(t)
	ctx := t.Context()
	dsn, cleanup := pgenv.NewPostgresContainer(t, ctx)
	t.Cleanup(cleanup)
	admin, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close() })
	cfg := pgstore.Config{Schema: "search_fold_upgrade", SchemaMode: pgstore.SchemaModeBootstrap}
	store, err := pgstore.OpenWithConfig(ctx, dsn, cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	stampSchemaVersion(ctx, t, admin, cfg.Schema, "73")
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "ОТЧЁТ", Body: "Straße", Author: "tester"})
	require.NoError(t, err)
	_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "tester", Body: "Łódź"})
	require.NoError(t, err)
	_, _, _, err = store.CloseIssue(ctx, issue.ID, "wontfix", "tester", "Ｆｉｘｅｄ", nil)
	require.NoError(t, err)
	require.NoError(t, store.Close())

	upgraded, err := pgstore.OpenWithConfig(ctx, dsn, cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = upgraded.Close() })
	version, err := upgraded.SchemaVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, db.CurrentSchemaVersion(), version)
	found := func(query string) int {
		t.Helper()
		hits, err := upgraded.SearchFTS(ctx, db.SearchFTSParams{ProjectID: project.ID, Query: query})
		require.NoError(t, err)
		return len(hits)
	}
	for _, query := range []string{"отчет", "strasse", "lodz", "fixed"} {
		require.Equal(t, 1, found(query), query)
	}

	title, body := "replaced", "replaced"
	_, _, _, err = upgraded.EditIssue(ctx, db.EditIssueParams{IssueID: issue.ID, Title: &title, Body: &body, Actor: "tester"})
	require.NoError(t, err)
	require.Zero(t, found("отчет"))
	require.Zero(t, found("strasse"))
	require.Equal(t, 1, found("replaced"))
	_, err = upgraded.PurgeIssue(ctx, issue.ID, "tester", nil)
	require.NoError(t, err)
	for _, query := range []string{"replaced", "lodz", "fixed"} {
		require.Zero(t, found(query), query)
	}
}

// Contract: a database that can't hold every character is refused by name,
// before PostgreSQL fails on an encoding conversion.
func TestOpenRefusesNonUTF8Database(t *testing.T) {
	pgstore.ParallelTestSlot(t)
	ctx := t.Context()
	dsn, cleanup := pgenv.NewPostgresContainer(t, ctx)
	t.Cleanup(cleanup)
	admin, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close() })
	_, err = admin.ExecContext(ctx,
		`CREATE DATABASE kata_latin1 ENCODING 'LATIN1' LC_COLLATE 'C' LC_CTYPE 'C' TEMPLATE template0`)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = admin.ExecContext(context.WithoutCancel(ctx), `DROP DATABASE kata_latin1 WITH (FORCE)`)
	})
	latin1, err := url.Parse(dsn)
	require.NoError(t, err)
	latin1.Path = "/kata_latin1"

	store, err := pgstore.OpenWithConfig(ctx, latin1.String(),
		pgstore.Config{Schema: "kata", SchemaMode: pgstore.SchemaModeBootstrap})

	if err == nil {
		_ = store.Close()
	}
	require.ErrorContains(t, err, "Kata needs a UTF8 database")
}

// Contract: PostgreSQL doesn't spend more time compiling a search than running
// it, whatever it estimates the search to cost.
func TestOpenTurnsJITOff(t *testing.T) {
	pgstore.ParallelTestSlot(t)
	ctx := t.Context()
	dsn, cleanup := pgenv.NewPostgresContainer(t, ctx)
	t.Cleanup(cleanup)
	store, err := pgstore.OpenWithConfig(ctx, dsn,
		pgstore.Config{Schema: "kata", SchemaMode: pgstore.SchemaModeBootstrap})
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	var jit string
	require.NoError(t, store.QueryRowContext(ctx, `SHOW jit`).Scan(&jit))

	require.Equal(t, "off", jit)
}
