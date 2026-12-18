package pgstore

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"time"

	"go.kenn.io/kata/internal/db"
)

// LookupIdempotency finds the newest recent issue.created event carrying key.
func (s *Store) LookupIdempotency(
	ctx context.Context,
	projectID int64,
	key string,
	since time.Time,
) (*db.IdempotencyMatch, error) {
	return s.LookupIssueMutationIdempotency(ctx, projectID, "issue.created", key, since)
}

// LookupIssueMutationIdempotency finds the newest recent issue event of the
// requested type carrying key.
func (s *Store) LookupIssueMutationIdempotency(
	ctx context.Context,
	projectID int64,
	eventType string,
	key string,
	since time.Time,
) (*db.IdempotencyMatch, error) {
	return s.lookupIssueMutationIdempotency(ctx, "e.project_id", projectID, eventType, key, since)
}

// LookupIssueMutationIdempotencyByIssue finds a receipt regardless of which
// project the issue belonged to when the mutation committed.
func (s *Store) LookupIssueMutationIdempotencyByIssue(
	ctx context.Context, issueUID, eventType, key string, since time.Time,
) (*db.IdempotencyMatch, error) {
	return s.lookupIssueMutationIdempotency(ctx, "e.issue_uid", issueUID, eventType, key, since)
}

// issueMutationIdempotencyQuery selects the newest keyed receipt of one event
// type within a scope. scopeColumn is supplied only by the two fixed internal
// wrappers above. The event type is written into the statement rather than
// bound, so a generic prepared plan can still prove the partial-index
// predicate. The project-scoped form reads idx_events_idempotency for
// issue.created and idx_events_close_idempotency for issue.closed, so a new key
// does not read the project's whole history. The close index holds the key's
// first 256 characters, which bounds its entries whatever the key length
// without depending on a digest function a FIPS build may disable; the full
// equality keeps the match exact.
func issueMutationIdempotencyQuery(scopeColumn, eventType string) (string, error) {
	typeLiteral, err := db.IdempotentMutationTypeLiteral(eventType)
	if err != nil {
		return "", err
	}
	return eventSelect + ` WHERE e.type = ` + typeLiteral + `
	      AND ` + scopeColumn + ` = $1
	      AND left(e.payload::jsonb ->> 'idempotency_key', 256) = left($2::text, 256)
	      AND e.payload::jsonb ->> 'idempotency_key' = $2
	      AND e.created_at >= $3
	      ORDER BY e.id DESC LIMIT 1`, nil
}

func (s *Store) lookupIssueMutationIdempotency(
	ctx context.Context, scopeColumn string, scopeValue any, eventType, key string, since time.Time,
) (*db.IdempotencyMatch, error) {
	query, err := issueMutationIdempotencyQuery(scopeColumn, eventType)
	if err != nil {
		return nil, err
	}
	event, err := scanEvent(s.QueryRowContext(ctx, query, scopeValue, key, formatStoredTime(since)))
	if errors.Is(err, db.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if event.IssueID == nil {
		return nil, fmt.Errorf("idempotency match has no issue_id")
	}
	issue, err := s.IssueByID(ctx, *event.IssueID)
	if err != nil {
		return nil, fmt.Errorf("read idempotency issue: %w", err)
	}
	var fingerprint sql.NullString
	if err := s.QueryRowContext(ctx,
		`SELECT payload::jsonb ->> 'idempotency_fingerprint' FROM events WHERE id = $1`, event.ID,
	).Scan(&fingerprint); err != nil {
		return nil, mapSQLError(err, nil)
	}
	return &db.IdempotencyMatch{
		IssueID: issue.ID, IssueUID: issue.UID, IssueShortID: issue.ShortID,
		Fingerprint: fingerprint.String, Event: event,
	}, nil
}

// LookupCommentIdempotency finds the newest recent issue.commented event on
// issueUID carrying key and returns the comment that event created.
func (s *Store) LookupCommentIdempotency(
	ctx context.Context,
	issueUID string,
	key string,
	since time.Time,
) (*db.CommentIdempotencyMatch, error) {
	tx, err := s.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	receipt, err := db.LookupCommentReuseReceipt(ctx, tx, issueUID, key, since)
	if err != nil {
		return nil, err
	}
	if receipt != nil {
		comment, err := scanComment(tx.QueryRowContext(ctx,
			commentSelect+` WHERE uid = $1 AND issue_id = (SELECT id FROM issues WHERE uid = $2)`, receipt.CommentUID, issueUID))
		if err != nil {
			return nil, fmt.Errorf("comment reuse receipt comment: %w", err)
		}
		if err := db.HydrateCommentDisplays(ctx, tx.QueryContext, []*db.Comment{&comment}, dollarPlaceholder, db.PostgresCommentUIDExpr); err != nil {
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return &db.CommentIdempotencyMatch{Comment: comment, IssueUID: issueUID, Fingerprint: receipt.Fingerprint}, nil
	}
	query := eventSelect + ` WHERE e.type = 'issue.commented'
      AND e.issue_uid = $1
      AND e.payload::jsonb ->> 'idempotency_key' = $2
      AND e.created_at >= $3
      ORDER BY e.id DESC LIMIT 1`
	event, err := scanEvent(tx.QueryRowContext(ctx, query, issueUID, key, formatStoredTime(since)))
	if errors.Is(err, db.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if event.IssueID == nil || event.IssueUID == nil {
		return nil, fmt.Errorf("comment idempotency match has no issue identity")
	}
	var payload struct {
		CommentUID  string `json:"comment_uid"`
		Fingerprint string `json:"idempotency_fingerprint"`
	}
	if err := json.Unmarshal([]byte(event.Payload), &payload); err != nil {
		return nil, fmt.Errorf("decode comment idempotency payload: %w", err)
	}
	comment, err := scanComment(tx.QueryRowContext(ctx,
		commentSelect+` WHERE issue_id = $1 AND uid = $2`, *event.IssueID, payload.CommentUID))
	if err != nil {
		return nil, fmt.Errorf("comment idempotency match comment: %w", err)
	}
	if err := db.HydrateCommentDisplays(ctx, tx.QueryContext, []*db.Comment{&comment}, dollarPlaceholder, db.PostgresCommentUIDExpr); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &db.CommentIdempotencyMatch{
		Comment: comment, IssueUID: *event.IssueUID,
		Fingerprint: payload.Fingerprint, Event: event,
	}, nil
}
