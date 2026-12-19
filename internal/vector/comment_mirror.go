package vector

import (
	"context"
	"database/sql"
	"fmt"
	"slices"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kit/search/sqlquery"
)

type mirroredComment struct {
	db.CommentContent
	revision int64
}

// Comments have no canonical revision. Compare only the current page with
// stored text, keeping just the key and revision across pages. A project
// move alone leaves the vector valid.
func (ix *Index) commentRevisions(ctx context.Context, q sqlquery.Queryer, page []db.CommentContent, known map[string]mirrorKey) ([]mirroredComment, error) {
	out := make([]mirroredComment, len(page))
	existing := make(map[string]int, len(page))
	var ids []string
	for i, c := range page {
		key, found := known[c.UID]
		out[i] = mirroredComment{CommentContent: c, revision: key.revision + 1}
		if found {
			existing[c.UID] = i
			ids = append(ids, c.UID)
		}
	}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := ix.commentRows(ctx, q, "comment_uid,issue_uid,content", ids)
	if err != nil {
		return nil, fmt.Errorf("vector: read mirrored comments: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var uid, parent, body string
		if err := rows.Scan(&uid, &parent, &body); err != nil {
			return nil, fmt.Errorf("vector: scan mirrored comment: %w", err)
		}
		c := &out[existing[uid]]
		if c.IssueUID == parent && c.Body == body {
			c.revision = known[uid].revision
		}
	}
	return out, rows.Err()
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
		list := func(ctx context.Context, afterID *int64, limit int) ([]mirroredComment, error) {
			page, err := source.ListCommentContent(ctx, afterID, limit)
			if err != nil {
				return nil, err
			}
			return ix.commentRevisions(ctx, executor, page, known)
		}
		identify := func(c mirroredComment) (*int64, string, mirrorKey) {
			return new(c.ID), c.UID, mirrorKey{revision: c.revision, projectUID: c.ProjectUID}
		}
		changed, stale, err = syncMirror(ctx, list, identify, known, allowed, func(page []mirroredComment) (int, error) {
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
	return changed, nil
}

func (ix *Index) writeComments(ctx context.Context, updates []mirroredComment, stale []string) (int, error) {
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
		_, err = tx.ExecContext(ctx, insert+`
 ON CONFLICT(comment_uid) DO UPDATE SET issue_uid=excluded.issue_uid,project_uid=excluded.project_uid,
 content=excluded.content,content_revision=excluded.content_revision`, c.UID, c.IssueUID, c.ProjectUID, c.Body, c.revision)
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
