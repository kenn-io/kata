package vector

import (
	"context"
	"database/sql"
	"fmt"
	"hash/fnv"
	"math"
	"slices"

	"go.kenn.io/kata/internal/db"
)

// Kit compares revisions for equality. Comments have no revision counter,
// and a project move alone should keep the vector usable.
func commentMirrorKey(c db.CommentContent) (int64, string, mirrorKey) {
	h := fnv.New64a()
	_, _ = h.Write([]byte(c.IssueUID))
	_, _ = h.Write([]byte(c.Body))
	return c.ID, c.UID, mirrorKey{revision: int64(h.Sum64() & math.MaxInt64), projectUID: c.ProjectUID}
}

// RefreshCommentMirror removes hidden comments only after a complete scan.
// With consent off the entire mirror is stale, without reading canonical text.
func (ix *Index) RefreshCommentMirror(ctx context.Context, source db.Storage, allowed func(context.Context, string) (bool, error), currentKey string) (int, error) {
	var executor mirrorQuerier = ix.db
	table := "comment_mirror"
	if ix.pg != nil {
		conn, err := ix.pg.reconcilerExecutor()
		if err != nil {
			return 0, err
		}
		executor = conn
		table = "comment_vector_mirror"
	}
	known, err := loadMirrorKeys(ctx, executor, `SELECT comment_uid,content_revision,project_uid FROM `+table)
	if err != nil {
		return 0, fmt.Errorf("vector: scan comment mirror: %w", err)
	}
	enabled := ix.commentsEnabled.Load()
	var changed int
	var stale []string
	if enabled {
		changed, stale, err = syncMirror(ctx, source.ListCommentContent, commentMirrorKey, known, allowed, func(page []db.CommentContent) (int, error) {
			return ix.writeComments(ctx, page, nil)
		})
		if err != nil {
			return changed, err
		}
	} else {
		for uid := range known {
			stale = append(stale, uid)
		}
	}
	for page := range slices.Chunk(stale, mirrorPageSize) {
		n, err := ix.writeComments(ctx, nil, page)
		if err != nil {
			return changed, err
		}
		changed += n
	}
	if !enabled {
		// SQLite cannot reopen a retired key. Keep the current empty generation.
		err = ix.reclaimOthers(ctx, ix.comments, currentKey, true)
	}
	return changed, err
}

func (ix *Index) writeComments(ctx context.Context, updates []db.CommentContent, stale []string) (int, error) {
	var tx *sql.Tx
	var err error
	insert := `INSERT INTO comment_mirror(comment_uid,issue_uid,project_uid,content,content_revision) VALUES (?,?,?,?,?)`
	remove := `DELETE FROM comment_mirror WHERE comment_uid=?`
	if ix.pg != nil {
		tx, err = ix.pg.beginReconcilerTx(ctx)
		insert = `INSERT INTO comment_vector_mirror(comment_uid,issue_uid,project_uid,content,content_revision) VALUES ($1,$2,$3,$4,$5)`
		remove = `DELETE FROM comment_vector_mirror WHERE comment_uid=$1`
	} else {
		tx, err = ix.db.BeginTx(ctx, nil)
	}
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	for _, c := range updates {
		_, _, key := commentMirrorKey(c)
		_, err = tx.ExecContext(ctx, insert+`
 ON CONFLICT(comment_uid) DO UPDATE SET issue_uid=excluded.issue_uid,project_uid=excluded.project_uid,
 content=excluded.content,content_revision=excluded.content_revision`, c.UID, c.IssueUID, c.ProjectUID, c.Body, key.revision)
		if err != nil {
			return 0, fmt.Errorf("vector: upsert comment %s: %w", c.UID, err)
		}
	}
	for _, uid := range stale {
		// PostgreSQL cascades to the shared chunks and stamps.
		if ix.pg == nil {
			if err := ix.comments.store.DeleteVectorsTx(ctx, tx, uid); err != nil {
				return 0, err
			}
		}
		if _, err := tx.ExecContext(ctx, remove, uid); err != nil {
			return 0, fmt.Errorf("vector: delete comment %s: %w", uid, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return len(updates) + len(stale), nil
}
