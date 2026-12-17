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
	// The event header identifies a pulled receipt and its enrollment actor.
	Actor             string `json:"-"`
	OriginInstanceUID string `json:"-"`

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
	if err := row.Scan(&payload, &r.Actor, &r.OriginInstanceUID); errors.Is(err, sql.ErrNoRows) {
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
	if issue.Owner == nil {
		return result, nil
	}
	r := NextClaimReceipt{ProjectUID: projectUID, IssueUID: issueUID, AssignmentEventUID: assignmentUID}
	result.AssignmentCurrent, result.RenewalEventUID, err = nextClaimContinuous(ctx, tx, r, issue, rewriteQuery)
	if err != nil {
		return ClaimResult{}, err
	}
	return result, nil
}

// NextClaimEventSelect is shared by the issue history and each store's
// indexed lookup of project-wide rewrites affecting this holder.
const NextClaimEventSelect = `SELECT e.uid, e.origin_instance_uid, p.uid,
 COALESCE(e.issue_uid,''), COALESCE(e.related_issue_uid,''), e.type, e.actor,
 e.payload, e.hlc_physical_ms, e.hlc_counter, e.created_at
 FROM events e JOIN projects p ON p.id = e.project_id`

const nextClaimHistory = NextClaimEventSelect + `
 WHERE e.issue_uid = $1 AND (e.hlc_physical_ms, e.hlc_counter) >=
 (SELECT hlc_physical_ms, hlc_counter FROM events WHERE uid = $2 AND issue_uid = $1)`

func nextClaimEvents(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]FoldEvent, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var events []FoldEvent
	for rows.Next() {
		var e FoldEvent
		var payload string
		if err := rows.Scan(&e.UID, &e.OriginInstanceUID, &e.ProjectUID, &e.IssueUID, &e.RelatedIssueUID,
			&e.Type, &e.Actor, &payload, &e.HLCPhysicalMS, &e.HLCCounter, &e.CreatedAt); err != nil {
			return nil, err
		}
		e.Payload = []byte(payload)
		events = append(events, e)
	}
	return events, rows.Err()
}

func nextClaimContinuous(ctx context.Context, tx *sql.Tx, r NextClaimReceipt, issue Issue, rewriteQuery string) (bool, string, error) {
	events, err := nextClaimEvents(ctx, tx, nextClaimHistory, r.IssueUID, r.AssignmentEventUID)
	if err != nil {
		return false, "", err
	}
	for _, assignment := range events {
		if assignment.UID != r.AssignmentEventUID {
			continue
		}
		// Project rewrites have no issue UID. Only the first rewrite away
		// from this holder can matter, even when a later one reverses it.
		rewrites, err := nextClaimEvents(ctx, tx, rewriteQuery, r.ProjectUID, assignment.Actor, assignment.HLCPhysicalMS)
		if err != nil {
			return false, "", err
		}
		current, renewal := uninterruptedAssignment(r, issue, assignment, append(events, rewrites...))
		return current, renewal, nil
	}
	return false, "", nil
}

// The recorded assignment establishes the entire lease. Replay only later
// events in fold order. Losing the project, owner or lease even once breaks
// continuity, regardless of what kind of event changed it.
func uninterruptedAssignment(r NextClaimReceipt, issue Issue, assignment FoldEvent, events []FoldEvent) (bool, string) {
	p := newFoldProjection()
	p.Issues[r.IssueUID] = FoldIssue{UID: r.IssueUID, ProjectUID: r.ProjectUID}
	p.apply(assignment)
	original := p.Issues[r.IssueUID]
	if !stringPointersEqual(original.Owner, issue.Owner) {
		return false, ""
	}
	var renewalUID string
	expiry := original.AssignmentExpiresOn
	start := clockOf(assignment)
	sortFoldEvents(events)
	for _, e := range events {
		if compareClock(clockOf(e), start) <= 0 {
			continue
		}
		renewed := p.apply(e)
		current := p.Issues[r.IssueUID]
		if current.ProjectUID != original.ProjectUID || current.lastMoveUID != original.lastMoveUID ||
			!stringPointersEqual(current.Owner, original.Owner) {
			return false, ""
		}
		if renewed {
			// Only an applied renewal advances the spoke's pull position.
			renewalUID = e.UID
		} else if !sameLeaseExpiry(expiry, current.AssignmentExpiresOn) {
			return false, ""
		}
		expiry = current.AssignmentExpiresOn
	}
	if issue.AssignmentExpiresOn == nil {
		return expiry == nil, renewalUID
	}
	return expiry != nil && SameFederatedTimestamp(*expiry, issue.AssignmentExpiresOn.Format(time.RFC3339Nano)), renewalUID
}

func sameLeaseExpiry(a, b *string) bool {
	return stringPointersEqual(a, b) || a != nil && b != nil && SameFederatedTimestamp(*a, *b)
}

type nextClaimPullKey struct{}

// WithNextClaimPull identifies the assignment a direct pull must confirm
// even when a reset moved the project cursor past its original event.
func WithNextClaimPull(ctx context.Context, issueUID, assignmentUID string) context.Context {
	return context.WithValue(ctx, nextClaimPullKey{}, NextClaimReceipt{IssueUID: issueUID, AssignmentEventUID: assignmentUID})
}

// NextClaimPull returns the requested issue and assignment, or empty strings for a normal pull.
func NextClaimPull(ctx context.Context) (string, string) {
	r, _ := ctx.Value(nextClaimPullKey{}).(NextClaimReceipt)
	return r.IssueUID, r.AssignmentEventUID
}
