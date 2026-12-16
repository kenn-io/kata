package db

import (
	"context"
	"database/sql"
	"fmt"
)

type commentContentQuerier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// Both the mirror sweep and the dispatch check exclude every spoke,
// including a relay that may generate issue artifacts locally.
const liveCommentContent = `SELECT c.id, c.uid, i.uid, p.uid, c.body
 FROM comments c
 JOIN issues i ON i.id = c.issue_id
 JOIN projects p ON p.id = i.project_id
 WHERE i.deleted_at IS NULL AND p.deleted_at IS NULL
 AND NOT EXISTS (SELECT 1 FROM federation_bindings b WHERE b.project_id = p.id AND b.role = 'spoke')
 AND `

// ListCommentContent pages the live comment feed in canonical ID order.
func ListCommentContent(ctx context.Context, q commentContentQuerier, afterID int64, limit int) ([]CommentContent, error) {
	if limit <= 0 {
		limit = 500
	}
	return ReadCommentContent(ctx, q, `c.id > $1 ORDER BY c.id LIMIT $2`, afterID, limit)
}

// ReadCommentContent applies the backend's paging or authorized UID predicate
// to the same live rows for mirror refresh and dispatch revalidation.
func ReadCommentContent(ctx context.Context, q commentContentQuerier, predicate string, args ...any) ([]CommentContent, error) {
	rows, err := q.QueryContext(ctx, liveCommentContent+predicate, args...)
	if err != nil {
		return nil, fmt.Errorf("read comment content: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []CommentContent
	for rows.Next() {
		var c CommentContent
		if err := rows.Scan(&c.ID, &c.UID, &c.IssueUID, &c.ProjectUID, &c.Body); err != nil {
			return nil, fmt.Errorf("scan comment content: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
