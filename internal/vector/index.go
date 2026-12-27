// Package vector manages kata's derived semantic-search state: a sidecar
// SQLite database holding issue and optional comment mirrors plus kit's
// sqlitevec vector store (generation bookkeeping and per-generation vec0 KNN
// tables). Everything in the sidecar is rebuildable from kata.db: on any
// structural mismatch the file is deleted and rebuilt, never migrated.
package vector

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"runtime"
	"sync"
	"sync/atomic"

	"go.kenn.io/kata/internal/sqliteconfig"
	kitvec "go.kenn.io/kit/vector"
	"go.kenn.io/kit/vector/pgvector"
	"go.kenn.io/kit/vector/sqlitevec"
)

// mirrorSchemaVersion guards the kata-owned tables in the sidecar. Bump it
// when issue_mirror or vector_meta change shape, or to discard stored vectors
// that a since-fixed bug may have poisoned; mismatch deletes the file and the
// daemon re-embeds from kata.db.
//
// 2: discard vectors written before the embedding client rejected null
// components and zero-norm vectors; stamped-invalid vectors are otherwise
// served forever.
const mirrorSchemaVersion = "2"

const vectorsPrefix = "issue_vectors"
const commentVectorsPrefix = "comment_vectors"

type documentStore struct {
	store     *sqlitevec.Store[string, string]
	pgStore   *pgvector.Store[string, string]
	flowStore kitvec.Store[string, string]
	lifecycle lifecycleStore
	prefix    string
}

// Index binds separate issue and comment stores to one sidecar or PostgreSQL pool.
type Index struct {
	db *sql.DB
	pg *postgresIndex
	documentStore
	comments        documentStore
	commentsEnabled atomic.Bool

	rejectedMu sync.Mutex
	rejected   map[string]bool
}

// Open opens (or creates) the sidecar at path. A mirror schema version
// mismatch deletes and recreates the file: the sidecar is derived state and
// re-embedding is the supported rebuild path.
func Open(ctx context.Context, path string) (*Index, error) {
	db, err := openSidecar(ctx, path)
	if err != nil {
		return nil, err
	}
	ok, err := mirrorSchemaCurrent(ctx, db)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	if !ok {
		_ = db.Close()
		if err := removeSidecar(path); err != nil {
			return nil, err
		}
		if db, err = openSidecar(ctx, path); err != nil {
			return nil, err
		}
	}
	if err := ensureMirrorSchema(ctx, db); err != nil {
		_ = db.Close()
		return nil, err
	}
	open := func(table, id, prefix string) (documentStore, error) {
		store, err := sqlitevec.New[string, string](ctx, db, sqlitevec.Schema{
			DocsTable: table, IDColumn: id, ContentColumn: "content", EmbedGenColumn: "embed_gen",
			VectorsPrefix: prefix, RevisionColumn: "content_revision",
		})
		return documentStore{store: store, flowStore: store, lifecycle: store, prefix: prefix}, err
	}
	issues, err := open("issue_mirror", "issue_uid", vectorsPrefix)
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("vector: init kit store: %w", err)
	}
	comments, err := open("comment_mirror", "comment_uid", commentVectorsPrefix)
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("vector: init comment store: %w", err)
	}
	return &Index{db: db, documentStore: issues, comments: comments}, nil
}

// OpenPostgres binds the semantic index to canonical pgvector tables on an
// already prepared Kata PostgreSQL pool. The caller retains ownership of db.
func OpenPostgres(ctx context.Context, db *sql.DB) (*Index, error) {
	pg := &postgresIndex{db: db}
	if err := pg.validate(ctx); err != nil {
		return nil, err
	}
	open := func(prefix, id string) (documentStore, error) {
		store, err := pgvector.New[string, string](ctx, db, pgvector.Schema{
			DocsTable: prefix + "_mirror", IDColumn: id, ContentColumn: "content", RevisionColumn: "content_revision", Prefix: prefix, SharedChunks: true,
			Begin: func(ctx context.Context, _ *sql.TxOptions) (*sql.Tx, error) { return pg.beginReconcilerTx(ctx) },
		})
		return documentStore{pgStore: store, flowStore: store, lifecycle: store, prefix: prefix}, err
	}
	issues, err := open("issue_vector", "issue_uid")
	if err != nil {
		return nil, fmt.Errorf("vector: init kit postgres store: %w", err)
	}
	comments, err := open("comment_vector", "comment_uid")
	if err != nil {
		return nil, fmt.Errorf("vector: init postgres comment store: %w", err)
	}
	return &Index{db: db, pg: pg, documentStore: issues, comments: comments}, nil
}

// SetCommentEmbeddings sets the daemon's startup policy for indexing and serving comments.
func (ix *Index) SetCommentEmbeddings(enabled bool) {
	ix.commentsEnabled.Store(enabled)
}

// CommentEmbeddingsEnabled reports the daemon's startup policy for comments.
func (ix *Index) CommentEmbeddingsEnabled() bool {
	return ix.commentsEnabled.Load()
}

// Retire releases idle SQLite connections while admitted searches finish.
// Stop the pool's opener goroutine once the last reader drops the index.
func (ix *Index) Retire() {
	if ix.pg == nil {
		ix.db.SetMaxIdleConns(0)
		runtime.AddCleanup(ix, func(db *sql.DB) { _ = db.Close() }, ix.db)
	}
}

// Close releases the sidecar handle. A Postgres-backed index runs on the
// caller's pool and must not close it.
func (ix *Index) Close() error {
	if ix.pg != nil {
		return nil
	}
	return ix.db.Close()
}

func openSidecar(ctx context.Context, path string) (*sql.DB, error) {
	registerSidecarExtension()
	fast := sqliteconfig.FastTestMode()
	db, err := sql.Open(sidecarDriver, sidecarDSN(path, fast))
	if err != nil {
		return nil, fmt.Errorf("vector: open sidecar %s: %w", path, err)
	}
	if err := sqliteconfig.ConfigureWAL(ctx, db, fast); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("vector: configure sidecar %s: %w", path, err)
	}
	return db, nil
}

func removeSidecar(path string) error {
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("vector: reset sidecar %s: %w", p, err)
		}
	}
	return nil
}

// mirrorSchemaCurrent reports whether vector_meta exists and records the
// current mirror schema version. A missing table (fresh file) is current.
func mirrorSchemaCurrent(ctx context.Context, db *sql.DB) (bool, error) {
	var n int
	if err := db.QueryRowContext(ctx,
		`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'vector_meta'`,
	).Scan(&n); err != nil {
		return false, fmt.Errorf("vector: probe sidecar: %w", err)
	}
	if n == 0 {
		return true, nil
	}
	var v string
	err := db.QueryRowContext(ctx,
		`SELECT value FROM vector_meta WHERE key = 'mirror_schema_version'`).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("vector: read mirror schema version: %w", err)
	}
	return v == mirrorSchemaVersion, nil
}

func ensureMirrorSchema(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS vector_meta (
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS issue_mirror (
  issue_uid        TEXT PRIMARY KEY,
  project_uid      TEXT NOT NULL,
  content          TEXT NOT NULL,
  content_revision INTEGER NOT NULL,
  embed_gen        TEXT
);
CREATE TABLE IF NOT EXISTS comment_mirror (
  comment_uid      TEXT PRIMARY KEY,
  issue_uid        TEXT NOT NULL,
  project_uid      TEXT NOT NULL,
  content          TEXT NOT NULL,
  content_revision INTEGER NOT NULL,
  embed_gen        TEXT
);
CREATE INDEX IF NOT EXISTS comment_mirror_by_project ON comment_mirror(project_uid, comment_uid, content_revision);
INSERT INTO vector_meta (key, value) VALUES ('mirror_schema_version', '`+mirrorSchemaVersion+`')
ON CONFLICT(key) DO NOTHING;`)
	if err != nil {
		return fmt.Errorf("vector: ensure mirror schema: %w", err)
	}
	return nil
}

// ArtifactDimensionsSupported separates portable limits from PostgreSQL's
// halfvec limit. It does not create generations or spend on embeddings.
func (ix *Index) ArtifactDimensionsSupported(dimensions int) bool {
	return ix != nil && dimensions > 0 && (ix.pg == nil || dimensions <= maxPostgresHalfvecDimensions)
}
