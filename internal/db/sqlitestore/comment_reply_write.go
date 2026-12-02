package sqlitestore

import (
	"context"
	"database/sql"
	"errors"

	"go.kenn.io/kata/internal/db"
)

func validateLocalCommentReplyTx(ctx context.Context, tx *sql.Tx, uid string, p db.CreateCommentParams, source db.Issue) error {
	if !p.ValidateReply {
		return nil
	}
	var target *db.Issue
	var duplicate *db.Comment
	if p.ReplyToUID != "" {
		var issue db.Issue
		targetArgs := []any{}
		targetUIDPredicate := db.CommentUIDHandleLookupPredicate("c.uid", p.ReplyToUID, &targetArgs, func(int) string { return "?" }, db.CommentDisplaySQLite)
		targetArgs = append(targetArgs, source.ProjectID)
		err := tx.QueryRowContext(ctx, `SELECT i.id,i.uid,i.project_id,i.status FROM comments c JOIN issues i ON i.id=c.issue_id JOIN projects p ON p.id=i.project_id WHERE `+targetUIDPredicate+` AND i.project_id=? AND i.deleted_at IS NULL AND p.deleted_at IS NULL`, targetArgs...).Scan(&issue.ID, &issue.UID, &issue.ProjectID, &issue.Status)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil {
			target = &issue
		}
		if !p.Force && p.Teammate != "" {
			duplicateArgs := []any{source.ProjectID}
			replyTargetPredicate := db.CommentUIDHandleLookupPredicate("reply_to_uid", p.ReplyToUID, &duplicateArgs, func(int) string { return "?" }, db.CommentDisplaySQLite)
			duplicateArgs = append(duplicateArgs, p.ReplyKind, p.Author, p.Teammate)
			comment, err := scanComment(tx.QueryRowContext(ctx, `SELECT `+commentColumns+` FROM comments WHERE issue_id IN (SELECT id FROM issues WHERE project_id=?) AND `+replyTargetPredicate+` AND reply_kind=? AND author=? AND COALESCE(teammate,'')=? ORDER BY created_at,uid LIMIT 1`, duplicateArgs...))
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if err == nil {
				duplicate = &comment
			}
		}
	}
	return db.ValidateLocalCommentReply(uid, p, source, target, duplicate)
}
