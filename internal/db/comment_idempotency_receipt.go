package db

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"time"
)

// CommentReceiptPrefix identifies local retry receipts for reused findings.
// The stable issue UID keeps the receipts attached when an issue moves.
const CommentReceiptPrefix = "comment_receipt."

// IdempotencyWindow is the replay period for mutation requests.
const IdempotencyWindow = 7 * 24 * time.Hour

// CommentReuseReceipt records the request that returned an existing finding.
type CommentReuseReceipt struct {
	CommentUID  string    `json:"comment_uid"`
	Fingerprint string    `json:"fingerprint"`
	CreatedAt   time.Time `json:"created_at"`
}

func commentReceiptKey(issueUID, key string) string {
	sum := sha256.Sum256([]byte(key))
	return fmt.Sprintf("%s%s.%x", CommentReceiptPrefix, issueUID, sum)
}

// SaveCommentReuseReceipt commits alongside the duplicate-finding decision.
// Expired receipts for this issue are collected on subsequent writes.
func SaveCommentReuseReceipt(ctx context.Context, tx Transaction, issueUID, key, fingerprint, commentUID string, now time.Time) error {
	if key == "" {
		return nil
	}
	prefix := CommentReceiptPrefix + issueUID + "."
	if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key >= $1 AND key < $2 AND substr(value,1,24)<$3`, prefix, prefix+"g", now.Add(-IdempotencyWindow).UTC().Format("2006-01-02T15:04:05.000Z")); err != nil {
		return fmt.Errorf("prune comment receipts: %w", err)
	}
	receipt := CommentReuseReceipt{CommentUID: commentUID, Fingerprint: fingerprint, CreatedAt: now.UTC()}
	encoded, err := json.Marshal(receipt)
	if err != nil {
		return fmt.Errorf("encode comment receipt: %w", err)
	}
	value := now.UTC().Format("2006-01-02T15:04:05.000Z") + string(encoded)
	_, err = tx.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES($1,$2) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, commentReceiptKey(issueUID, key), value)
	if err != nil {
		return fmt.Errorf("save comment receipt: %w", err)
	}
	return nil
}

// LookupCommentReuseReceipt returns an unexpired receipt if one exists.
func LookupCommentReuseReceipt(ctx context.Context, tx Transaction, issueUID, key string, since time.Time) (*CommentReuseReceipt, error) {
	var value string
	err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=$1`, commentReceiptKey(issueUID, key)).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read comment receipt: %w", err)
	}
	if len(value) < 24 {
		return nil, errors.New("invalid comment receipt")
	}
	var receipt CommentReuseReceipt
	if err := json.Unmarshal([]byte(value[24:]), &receipt); err != nil {
		return nil, fmt.Errorf("decode comment receipt: %w", err)
	}
	if receipt.CreatedAt.Before(since) {
		return nil, nil
	}
	return &receipt, nil
}

// DeleteCommentReceipts removes local retry state when an issue is purged.
func DeleteCommentReceipts(ctx context.Context, tx Transaction, issueUID string) error {
	prefix := CommentReceiptPrefix + issueUID + "."
	_, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key >= $1 AND key < $2`, prefix, prefix+"g")
	return err
}

// DeleteProjectCommentReceipts removes receipts for the project's issues.
func DeleteProjectCommentReceipts(ctx context.Context, tx Transaction, projectID int64) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE substr(key,1,length($1))=$1 AND substr(key,length($1)+1,26) IN (SELECT uid FROM issues WHERE project_id=$2)`, CommentReceiptPrefix, projectID)
	return err
}
