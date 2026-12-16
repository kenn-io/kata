package db

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"time"
)

// NextClaimResolved is the project audit event for a keyed selection.
const NextClaimResolved = "project.next_claim_resolved"

// IdempotencyWindow is the lookback for time-limited retries (spec §3.6).
const IdempotencyWindow = 7 * 24 * time.Hour

// NextClaimPruneBatch caps the cleanup work in one keyed selection.
const NextClaimPruneBatch = 16

const nextClaimReceiptVersion = 1

// NextClaimReceipt records a selection independent of the issue's lifetime.
// ProjectUID survives merges that rebind the event header to the target.
// Empty selections omit the issue and assignment UIDs.
type NextClaimReceipt struct {
	Version            int    `json:"version"`
	ProjectUID         string `json:"project_uid"`
	Key                string `json:"idempotency_key"`
	Fingerprint        string `json:"idempotency_fingerprint"`
	IssueUID           string `json:"issue_uid,omitempty"`
	AssignmentEventUID string `json:"assignment_event_uid,omitempty"`
}

// NextClaimPayload encodes the outcome without copying mutable issue state.
func NextClaimPayload(projectUID string, p ClaimNextReadyParams, result ClaimResult) (string, error) {
	r := NextClaimReceipt{Version: nextClaimReceiptVersion, ProjectUID: projectUID, Key: p.IdempotencyKey, Fingerprint: p.IdempotencyFingerprint}
	if result.Event != nil {
		r.IssueUID = result.Issue.UID
		r.AssignmentEventUID = result.Event.UID
	}
	payload, err := json.Marshal(r)
	return string(payload), err
}

// ReadNextClaimReplay reads the receipt, current issue and assignment from
// one snapshot. A missing issue still consumes the key, even after purge.
func ReadNextClaimReplay(ctx context.Context, tx *sql.Tx, row *sql.Row, rewriteQuery string, lookup func(string) (Issue, error)) (ClaimResult, error) {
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
	result, err := ReadNextClaimAssignment(ctx, tx, r.ProjectUID, r.IssueUID, r.AssignmentEventUID, rewriteQuery, lookup)
	result.Receipt = &r
	return result, err
}

// ReadNextClaimAssignment checks the same history on the hub and on a
// caught-up replica. Relay replicas need not have the hub's receipt.
func ReadNextClaimAssignment(ctx context.Context, tx *sql.Tx, projectUID, issueUID, assignmentUID, rewriteQuery string, lookup func(string) (Issue, error)) (ClaimResult, error) {
	var result ClaimResult
	if issueUID == "" {
		return result, nil
	}
	issue, err := lookup(issueUID)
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
	var latest, actor string
	var assignmentID int64
	err = tx.QueryRowContext(ctx, `SELECT uid, actor, id FROM events WHERE issue_uid=$1
 AND type IN ('issue.assigned','issue.unassigned','issue.assignment_expired','issue.moved')
 ORDER BY id DESC LIMIT 1`, issueUID).Scan(&latest, &actor, &assignmentID)
	if errors.Is(err, sql.ErrNoRows) {
		return result, nil
	}
	if err != nil {
		return ClaimResult{}, err
	}
	if latest != assignmentUID {
		return result, nil
	}
	// Rewrites preserve the expiry and do not emit issue events. The first
	// rewrite away from the original owner breaks continuity even if reversed.
	if err := tx.QueryRowContext(ctx, rewriteQuery, projectUID, actor, assignmentID).Scan(&result.AssignmentCurrent); err != nil {
		return ClaimResult{}, err
	}
	return result, nil
}
