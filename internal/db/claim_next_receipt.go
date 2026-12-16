package db

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
)

// NextClaimResolved is the project audit event for a keyed selection.
const NextClaimResolved = "project.next_claim_resolved"

const nextClaimReceiptVersion = 1

// NextClaimReceipt records a selection independent of the issue's lifetime.
// Empty selections omit both UIDs.
type NextClaimReceipt struct {
	Version            int    `json:"version"`
	Key                string `json:"idempotency_key"`
	Fingerprint        string `json:"idempotency_fingerprint"`
	IssueUID           string `json:"issue_uid,omitempty"`
	AssignmentEventUID string `json:"assignment_event_uid,omitempty"`
}

// NextClaimPayload encodes the outcome without copying mutable issue state.
func NextClaimPayload(p ClaimNextReadyParams, result ClaimResult) (string, error) {
	r := NextClaimReceipt{Version: nextClaimReceiptVersion, Key: p.IdempotencyKey, Fingerprint: p.IdempotencyFingerprint}
	if result.Event != nil {
		r.IssueUID = result.Issue.UID
		r.AssignmentEventUID = result.Event.UID
	}
	payload, err := json.Marshal(r)
	return string(payload), err
}

// ReadNextClaimReplay reads the receipt, current issue and assignment from
// one snapshot. A missing issue still consumes the key, even after purge.
func ReadNextClaimReplay(ctx context.Context, tx *sql.Tx, row *sql.Row, lookup func(string) (Issue, error)) (ClaimResult, error) {
	var r NextClaimReceipt
	var payload []byte
	if err := row.Scan(&payload); errors.Is(err, sql.ErrNoRows) {
		return ClaimResult{}, nil
	} else if err != nil {
		return ClaimResult{}, err
	}
	if err := json.Unmarshal(payload, &r); err != nil {
		return ClaimResult{}, err
	}
	if r.Version != nextClaimReceiptVersion {
		return ClaimResult{}, fmt.Errorf("unsupported next claim receipt version %d", r.Version)
	}
	result := ClaimResult{Receipt: &r}
	if r.IssueUID == "" {
		return result, nil
	}
	issue, err := lookup(r.IssueUID)
	if errors.Is(err, ErrNotFound) {
		return result, nil
	}
	if err != nil {
		return ClaimResult{}, err
	}
	if issue.DeletedAt != nil {
		return result, nil
	}
	result.Issue = issue
	// idx_events_issue_uid_id lets us walk backwards on this issue only.
	// Renewals extend the original assignment without replacing its UID.
	var latest string
	err = tx.QueryRowContext(ctx, `SELECT uid FROM events WHERE issue_uid=$1
 AND type IN ('issue.assigned','issue.unassigned','issue.assignment_expired')
 ORDER BY id DESC LIMIT 1`, r.IssueUID).Scan(&latest)
	if errors.Is(err, sql.ErrNoRows) {
		return result, nil
	}
	if err != nil {
		return ClaimResult{}, err
	}
	result.AssignmentCurrent = latest == r.AssignmentEventUID
	return result, nil
}
