package vector

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"fmt"
	"math"
	"slices"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kit/search/sqlquery"
)

// Parent UIDs cannot contain NUL. A project move alone keeps the same revision.
func commentRevision(c db.CommentContent) int64 {
	sum := sha256.Sum256([]byte(c.IssueUID + "\x00" + c.Body))
	return int64(binary.BigEndian.Uint64(sum[:8]) & math.MaxInt64)
}

// RefreshCommentMirror removes hidden comments only after a complete scan.
// With consent off the entire mirror is stale, without reading canonical text.
func (ix *Index) RefreshCommentMirror(ctx context.Context, source db.Storage, allowed func(context.Context, string) (bool, error)) (int, error) {
	var executor sqlquery.Queryer = ix.db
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
		identify := func(c db.CommentContent) (int64, string, mirrorKey) {
			return c.ID, c.UID, mirrorKey{revision: commentRevision(c), projectUID: c.ProjectUID}
		}
		changed, stale, err = syncMirror(ctx, source.ListCommentContent, identify, known, allowed, func(page []db.CommentContent) (int, error) {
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
		if ix.pg == nil {
			if err := ix.pruneMirror(ctx, ix.comments, page); err != nil {
				return changed, err
			}
			changed += len(page)
			continue
		}
		n, err := ix.writeComments(ctx, nil, page)
		if err != nil {
			return changed, err
		}
		changed += n
	}
	return changed, nil
}

func (ix *Index) writeComments(ctx context.Context, updates []db.CommentContent, stale []string) (int, error) {
	var tx *sql.Tx
	var err error
	insert := `INSERT INTO comment_mirror(comment_uid,issue_uid,project_uid,content,content_revision) VALUES (?,?,?,?,?)`

	if ix.pg != nil {
		tx, err = ix.pg.beginReconcilerTx(ctx)
		insert = `INSERT INTO comment_vector_mirror(comment_uid,issue_uid,project_uid,content,content_revision) VALUES ($1,$2,$3,$4,$5)`

	} else {
		tx, err = ix.db.BeginTx(ctx, nil)
	}
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	for _, c := range updates {
		_, err = tx.ExecContext(ctx, insert+`
 ON CONFLICT(comment_uid) DO UPDATE SET issue_uid=excluded.issue_uid,project_uid=excluded.project_uid,
 content=excluded.content,content_revision=excluded.content_revision`, c.UID, c.IssueUID, c.ProjectUID, c.Body, commentRevision(c))
		if err != nil {
			return 0, fmt.Errorf("vector: upsert comment %s: %w", c.UID, err)
		}
	}
	for _, uid := range stale {
		if _, err := tx.ExecContext(ctx, `DELETE FROM comment_vector_mirror WHERE comment_uid=$1`, uid); err != nil {
			return 0, fmt.Errorf("vector: delete comment %s: %w", uid, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return len(updates) + len(stale), nil
}
