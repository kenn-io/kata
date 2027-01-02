package pgstore_test

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kitvec "go.kenn.io/kit/vector"

	"go.kenn.io/kata/internal/daemon/search"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/embedding"
	"go.kenn.io/kata/internal/testenv/pgenv"
	"go.kenn.io/kata/internal/vector"
)

func TestVectorCatalogMigrationPreservesVectors(t *testing.T) {
	if testing.Short() {
		t.Skip("requires pgvector testcontainer")
	}
	pgstore.ParallelTestSlot(t)
	ctx := t.Context()
	dsn, cleanup := pgenv.NewPostgresWithPgvectorContainer(t, ctx)
	t.Cleanup(cleanup)
	store, err := pgstore.OpenWithConfig(ctx, dsn, pgstore.Config{Schema: "vector_upgrade", SchemaMode: pgstore.SchemaModeBootstrap})
	require.NoError(t, err)
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	var issues []db.Issue
	for _, title := range []string{"first issue", "second issue", "skipped issue"} {
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: title, Author: "operator"})
		require.NoError(t, err)
		issues = append(issues, issue)
	}
	updated, err := store.EditIssueAtomic(ctx, db.EditIssueAtomicParams{IssueID: issues[0].ID, Actor: "operator", Body: new("updated content")})
	require.NoError(t, err)
	issues[0] = updated.Issue
	require.Positive(t, issues[0].ContentRevision)
	var calls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		http.Error(w, "unexpected embedding", http.StatusInternalServerError)
	}))
	t.Cleanup(provider.Close)
	embedder, err := embedding.New(embedding.Config{BaseURL: provider.URL, Model: "model", Dims: 2, Salt: "example"})
	require.NoError(t, err)
	key := embedder.Generation().Fingerprint()
	buildingKey := (kitvec.Generation{Model: "other", Dimensions: 2}).Fingerprint()
	require.NoError(t, store.Close())
	admin, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close() })
	_, err = admin.ExecContext(ctx, `
		SET search_path TO vector_upgrade, public;
		DROP TABLE issue_vector_chunks, issue_vector_stamps, issue_vector_generations, issue_vector_mirror;
		CREATE TABLE issue_vector_mirror (issue_uid TEXT PRIMARY KEY, project_uid TEXT NOT NULL, content TEXT NOT NULL, content_revision BIGINT NOT NULL, embed_gen TEXT);
		CREATE TABLE issue_vector_generations (ordinal BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY, gen_key TEXT NOT NULL UNIQUE, model TEXT NOT NULL, dimensions INTEGER NOT NULL CHECK(dimensions > 0), state TEXT NOT NULL CHECK(state IN ('building','active','retired')));
		CREATE TABLE issue_vector_stamps (gen_key TEXT NOT NULL REFERENCES issue_vector_generations(gen_key) ON DELETE CASCADE, issue_uid TEXT NOT NULL REFERENCES issue_vector_mirror(issue_uid) ON DELETE CASCADE, revision BIGINT NOT NULL, PRIMARY KEY(gen_key, issue_uid));
		CREATE TABLE issue_vector_chunks (gen_key TEXT NOT NULL REFERENCES issue_vector_generations(gen_key) ON DELETE CASCADE, issue_uid TEXT NOT NULL REFERENCES issue_vector_mirror(issue_uid) ON DELETE CASCADE, chunk_index INTEGER NOT NULL, embedding public.halfvec NOT NULL, PRIMARY KEY(gen_key, issue_uid, chunk_index));
		CREATE INDEX idx_issue_vector_chunks_generation ON issue_vector_chunks(gen_key);
		DROP INDEX idx_events_project_moves;
		DROP INDEX idx_issues_metadata;
		ALTER TABLE pending_claim_requests DROP COLUMN accepted_upstream`)
	require.NoError(t, err)
	stampSchemaVersion(ctx, t, admin, "vector_upgrade", "51")
	for i, issue := range issues {
		embedGen := key
		if i == 1 {
			embedGen = buildingKey
		}
		_, err := admin.ExecContext(ctx, `INSERT INTO vector_upgrade.issue_vector_mirror(issue_uid, project_uid, content, content_revision, embed_gen) VALUES ($1, $2, $3, $4, $5)`, issue.UID, project.UID, embedding.EmbedText(issue.Title, issue.Body), issue.ContentRevision, embedGen)
		require.NoError(t, err)
	}
	_, err = admin.ExecContext(ctx, `INSERT INTO vector_upgrade.issue_vector_generations(gen_key, model, dimensions, state) VALUES ($1, 'model', 2, 'active'), ($2, 'other', 2, 'building')`, key, buildingKey)
	require.NoError(t, err)
	for i, issue := range issues {
		_, err = admin.ExecContext(ctx, `INSERT INTO vector_upgrade.issue_vector_stamps(gen_key, issue_uid, revision) VALUES ($1, $2, $3)`, key, issue.UID, issue.ContentRevision)
		require.NoError(t, err)
		if i < 2 {
			value := "[1,0]"
			if i == 1 {
				value = "[0,1]"
			}
			_, err = admin.ExecContext(ctx, `INSERT INTO vector_upgrade.issue_vector_chunks(gen_key, issue_uid, chunk_index, embedding) VALUES ($1, $2, 0, $3::public.halfvec)`, key, issue.UID, value)
			require.NoError(t, err)
		}
	}
	_, err = admin.ExecContext(ctx, `INSERT INTO vector_upgrade.issue_vector_stamps(gen_key, issue_uid, revision) VALUES ($1, $2, $3), ($1, $4, $5)`, buildingKey, issues[0].UID, issues[0].ContentRevision-1, issues[1].UID, issues[1].ContentRevision)
	require.NoError(t, err)
	upgraded, err := pgstore.OpenWithConfig(ctx, dsn, pgstore.Config{Schema: "vector_upgrade", SchemaMode: pgstore.SchemaModeBootstrap})
	require.NoError(t, err)
	t.Cleanup(func() { _ = upgraded.Close() })
	idx, err := vector.OpenPostgres(ctx, upgraded.DB)
	require.NoError(t, err)
	release, err := idx.AcquireReconcilerLease(ctx)
	require.NoError(t, err)
	t.Cleanup(func() {
		if release != nil {
			_ = release()
		}
	})
	require.NoError(t, idx.EnsureBuilding(ctx, buildingKey, kitvec.Generation{Model: "other", Dimensions: 2}))
	hits, err := idx.Query(ctx, key, kitvec.Vector{1, 0}, 2)
	require.NoError(t, err)
	require.Len(t, hits, 2)
	assert.Equal(t, issues[0].UID, hits[0].Doc)
	assert.InDelta(t, 1, hits[0].Score, 0.001)
	assert.Equal(t, issues[1].UID, hits[1].Doc)
	assert.InDelta(t, 0, hits[1].Score, 0.001)
	backlog, err := idx.Backlog(ctx, key)
	require.NoError(t, err)
	assert.Zero(t, backlog)
	backlog, err = idx.Backlog(ctx, buildingKey)
	require.NoError(t, err)
	assert.EqualValues(t, 2, backlog)
	require.NoError(t, release())
	release = nil
	reconcileCtx, cancel := context.WithCancel(ctx)
	reconciler := search.NewReconciler(upgraded, idx, embedder, search.ReconcilerConfig{BatchSize: 64, SweepEvery: time.Hour})
	done := make(chan error, 1)
	go func() { done <- reconciler.Run(reconcileCtx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			require.ErrorIs(t, err, context.Canceled)
		case <-time.After(time.Second):
			t.Error("reconciler did not stop")
		}
	})
	//nolint:kennlint // sleeptest: Native database and HTTP worker progress requires real I/O; bounded polling observes retained state.
	require.Eventually(t, func() bool { return reconciler.Health().LastSuccessAt != nil }, 5*time.Second, 10*time.Millisecond)
	assert.Zero(t, calls.Load())
	after, err := idx.Query(ctx, key, kitvec.Vector{1, 0}, 2)
	require.NoError(t, err)
	assert.Equal(t, hits, after)
}

// A 71 database can have the issue catalog or acquire pgvector after upgrade.
func TestCommentVectorCatalogMigration(t *testing.T) {
	for _, installed := range []bool{true, false} {
		name := "late"
		if installed {
			name = "installed"
		}
		t.Run(name, func(t *testing.T) {
			pgstore.ParallelTestSlot(t)
			ctx := t.Context()
			dsn, cleanup := pgenv.NewPostgresContainer(t, ctx)
			t.Cleanup(cleanup)
			admin, err := sql.Open("pgx", dsn)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, admin.Close()) })
			install := func() {
				_, err := admin.ExecContext(ctx, "CREATE EXTENSION vector WITH SCHEMA public")
				require.NoError(t, err)
			}
			if installed {
				install()
			}
			cfg := pgstore.Config{Schema: "comment_upgrade", SchemaMode: pgstore.SchemaModeBootstrap}
			open := func() *pgstore.Store {
				store, err := pgstore.OpenWithConfig(ctx, dsn, cfg)
				require.NoError(t, err)
				return store
			}
			store := open()
			if installed {
				_, err = store.ExecContext(ctx, "INSERT INTO issue_vector_mirror VALUES ('issue','project','text',1)")
				require.NoError(t, err)
			}
			require.NoError(t, store.Close())
			stampSchemaVersion(ctx, t, admin, cfg.Schema, "71")
			store = open()
			var version int
			require.NoError(t, store.QueryRowContext(ctx, "SELECT value FROM meta WHERE key='schema_version'").Scan(&version))
			require.Equal(t, db.CurrentSchemaVersion(), version)
			if !installed {
				var absent bool
				require.NoError(t, store.QueryRowContext(ctx, "SELECT to_regclass('comment_vector_mirror') IS NULL").Scan(&absent))
				require.True(t, absent)
				require.NoError(t, store.Close())
				install()
				store = open()
			}
			t.Cleanup(func() { require.NoError(t, store.Close()) })
			if installed {
				var content string
				require.NoError(t, store.QueryRowContext(ctx, "SELECT content FROM issue_vector_mirror").Scan(&content))
				require.Equal(t, "text", content)
			}
			for _, table := range []string{"comment_vector_stamps", "comment_vector_chunks"} {
				var indexed bool
				require.NoError(t, store.QueryRowContext(ctx, `SELECT EXISTS (
					SELECT FROM pg_index i JOIN pg_attribute a
					  ON a.attrelid = i.indrelid AND a.attnum = i.indkey[0]
					WHERE i.indrelid = $1::regclass AND a.attname = 'doc_key'
				)`, table).Scan(&indexed))
				require.True(t, indexed, "%s needs a leading doc_key index for cascades", table)
			}
			_, err = store.ExecContext(ctx, `INSERT INTO comment_vector_mirror VALUES ('comment','issue','project','text',1);
INSERT INTO comment_vector_generations (gen_key, fingerprint,dimension,state) VALUES ('key','key',2,'active');
INSERT INTO comment_vector_stamps SELECT id,'comment',1 FROM comment_vector_generations;
INSERT INTO comment_vector_chunks SELECT id,'comment',0,'[1,0]'::public.halfvec FROM comment_vector_generations;
DELETE FROM comment_vector_mirror`)
			require.NoError(t, err)
			var remaining int
			require.NoError(t, store.QueryRowContext(ctx, "SELECT (SELECT count(*) FROM comment_vector_stamps) + (SELECT count(*) FROM comment_vector_chunks)").Scan(&remaining))
			require.Zero(t, remaining)
		})
	}
}
