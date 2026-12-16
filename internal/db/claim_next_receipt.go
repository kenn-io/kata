package db

import (
	"database/sql"
	"encoding/json/v2"
	"errors"
)

// NextClaimResolved is the project audit event for a keyed selection.
const NextClaimResolved = "project.next_claim_resolved"

// NextClaimReceipt records a selection independent of the issue's lifetime.
// The actor is stored in the event header. Empty selections omit both UIDs.
type NextClaimReceipt struct {
	Actor              string `json:"-"`
	Key                string `json:"idempotency_key"`
	Fingerprint        string `json:"idempotency_fingerprint"`
	IssueUID           string `json:"issue_uid,omitempty"`
	AssignmentEventUID string `json:"assignment_event_uid,omitempty"`
}

// NextClaimPayload encodes the outcome without copying mutable issue state.
func NextClaimPayload(p ClaimNextReadyParams, result ClaimResult) (string, error) {
	r := NextClaimReceipt{Key: p.IdempotencyKey, Fingerprint: p.IdempotencyFingerprint}
	if result.Event != nil {
		r.IssueUID = result.Issue.UID
		r.AssignmentEventUID = result.Event.UID
	}
	payload, err := json.Marshal(r)
	return string(payload), err
}

// ScanNextClaimReceipt returns nil on a miss and a non-nil receipt even for an empty queue.
func ScanNextClaimReceipt(row *sql.Row) (*NextClaimReceipt, error) {
	var r NextClaimReceipt
	var payload []byte
	if err := row.Scan(&r.Actor, &payload); errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(payload, &r); err != nil {
		return nil, err
	}
	return &r, nil
}
