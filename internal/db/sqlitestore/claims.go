package sqlitestore

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/notification"

	katauid "go.kenn.io/kata/internal/uid"
)

type claimStore interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// AcquireClaim creates a live claim for an issue, or returns the current live
// holder when arbitration denies the request.
func (d *Store) AcquireClaim(ctx context.Context, p db.AcquireClaimParams) (db.LeaseResult, error) {
	now := claimNow(p.Now)
	if err := validateClaimPrincipal(p.Principal); err != nil {
		return db.LeaseResult{}, err
	}
	if p.ClaimKind != "hard" && p.ClaimKind != "timed" {
		return db.LeaseResult{}, fmt.Errorf("%w: claim_kind must be hard or timed", db.ErrClaimValidation)
	}
	var expiresAt *time.Time
	if p.ClaimKind == "timed" {
		if err := validateTimedClaimTTL(p.TTL); err != nil {
			return db.LeaseResult{}, err
		}
		expires := now.Add(p.TTL).UTC()
		expiresAt = &expires
	}

	return d.withLeaseTx(ctx, func(conn *sql.Conn) (leaseOutcome, error) {
		var out leaseOutcome
		issue, projectName, err := resolveClaimIssueTx(ctx, conn, p.ProjectID, p.IssueRef)
		if err != nil {
			return leaseOutcome{}, err
		}
		expiredEvents, err := d.expireTimedClaimsTx(ctx, conn, now, 0)
		if err != nil {
			return leaseOutcome{}, err
		}
		out.Result.Events = append(out.Result.Events, expiredEvents...)
		live, err := liveClaimForIssueTx(ctx, conn, issue.UID)
		if err == nil {
			same := sameClaimPrincipal(live, p.Principal)
			out.Result = resultForClaimWithEvents(live, same, out.Result.Events)
			if same {
				return out, nil
			}
			return out, db.ErrClaimDenied
		}
		if !errors.Is(err, db.ErrNotFound) {
			return leaseOutcome{}, err
		}

		claimUID, err := katauid.New()
		if err != nil {
			return leaseOutcome{}, fmt.Errorf("generate claim uid: %w", err)
		}
		acquiredAt := now.UTC().Format(sqliteTimeFormat)
		var expiresValue any
		if expiresAt != nil {
			expiresValue = expiresAt.UTC().Format(sqliteTimeFormat)
		}
		res, err := conn.ExecContext(ctx, `
			INSERT INTO issue_claims(
			  claim_uid, project_id, issue_id, issue_uid, holder, holder_instance_uid,
			  client_kind, purpose, claim_kind, acquired_at, expires_at, updated_at
			)
			VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			claimUID, issue.ProjectID, issue.ID, issue.UID, p.Principal.Holder,
			p.Principal.HolderInstanceUID, p.Principal.ClientKind, p.Purpose,
			p.ClaimKind, acquiredAt, expiresValue, acquiredAt)
		if err != nil {
			return leaseOutcome{}, fmt.Errorf("insert issue claim: %w", err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			return leaseOutcome{}, fmt.Errorf("issue claim last id: %w", err)
		}
		claim, err := claimByIDTx(ctx, conn, id)
		if err != nil {
			return leaseOutcome{}, err
		}
		evt, err := d.insertClaimEventTx(ctx, conn, claimEventInput{
			ProjectID: issue.ProjectID, ProjectName: projectName, IssueID: issue.ID,
			Type: "claim.acquired", Actor: p.Principal.Holder, Claim: claim,
		})
		if err != nil {
			return leaseOutcome{}, err
		}
		out.Result = resultForClaimWithEvents(claim, true, out.Result.Events)
		out.Result.Event = &evt
		return out, nil
	})
}

// RenewClaim extends a live timed claim held by the same principal.
func (d *Store) RenewClaim(ctx context.Context, p db.RenewClaimParams) (db.LeaseResult, error) {
	now := claimNow(p.Now)
	if err := validateClaimPrincipal(p.Principal); err != nil {
		return db.LeaseResult{}, err
	}
	if err := validateTimedClaimTTL(p.TTL); err != nil {
		return db.LeaseResult{}, err
	}

	return d.withLeaseTx(ctx, func(conn *sql.Conn) (leaseOutcome, error) {
		var out leaseOutcome
		issue, _, err := resolveClaimIssueTx(ctx, conn, p.ProjectID, p.IssueRef)
		if err != nil {
			return leaseOutcome{}, err
		}
		liveBefore, err := liveClaimForIssueTx(ctx, conn, issue.UID)
		if err != nil && !errors.Is(err, db.ErrNotFound) {
			return leaseOutcome{}, err
		}
		expiredEvents, err := d.expireTimedClaimsTx(ctx, conn, now, 0)
		if err != nil {
			return leaseOutcome{}, err
		}
		out.Result.Events = append(out.Result.Events, expiredEvents...)
		live, err := liveClaimForIssueTx(ctx, conn, issue.UID)
		if errors.Is(err, db.ErrNotFound) {
			if claimExpiredThisPass(liveBefore, p.Principal, now) {
				expired, expiredErr := claimByIDTx(ctx, conn, liveBefore.ID)
				if expiredErr != nil {
					return leaseOutcome{}, expiredErr
				}
				out.Result = resultForClaimWithEvents(expired, false, out.Result.Events)
				out.CommitErr = db.ErrClaimExpired
				return out, nil
			}
			return out, db.ErrClaimNotHeld
		}
		if err != nil {
			return leaseOutcome{}, err
		}
		out.Result = resultForClaimWithEvents(live, sameClaimPrincipal(live, p.Principal), out.Result.Events)
		if !sameClaimPrincipal(live, p.Principal) {
			return out, db.ErrClaimNotHeld
		}
		if live.ClaimKind != "timed" {
			return out, fmt.Errorf("%w: hard claims cannot be renewed", db.ErrClaimValidation)
		}
		expiresAt := now.Add(p.TTL).UTC().Format(sqliteTimeFormat)
		if _, err := conn.ExecContext(ctx, `
			UPDATE issue_claims
			   SET expires_at = ?, revision = revision + 1, updated_at = ?
			 WHERE id = ?`,
			expiresAt, now.UTC().Format(sqliteTimeFormat), live.ID); err != nil {
			return leaseOutcome{}, fmt.Errorf("renew issue claim: %w", err)
		}
		renewed, err := claimByIDTx(ctx, conn, live.ID)
		if err != nil {
			return leaseOutcome{}, err
		}
		out.Result = resultForClaimWithEvents(renewed, true, out.Result.Events)
		return out, nil
	})
}

// ReleaseClaim releases a live claim only when the requester is the holder.
func (d *Store) ReleaseClaim(ctx context.Context, p db.ReleaseClaimParams) (db.LeaseResult, error) {
	now := claimNow(p.Now)
	if err := validateClaimPrincipal(p.Principal); err != nil {
		return db.LeaseResult{}, err
	}

	return d.withLeaseTx(ctx, func(conn *sql.Conn) (leaseOutcome, error) {
		var out leaseOutcome
		issue, projectName, err := resolveClaimIssueTx(ctx, conn, p.ProjectID, p.IssueRef)
		if err != nil {
			return leaseOutcome{}, err
		}
		liveBefore, err := liveClaimForIssueTx(ctx, conn, issue.UID)
		if err != nil && !errors.Is(err, db.ErrNotFound) {
			return leaseOutcome{}, err
		}
		expiredEvents, err := d.expireTimedClaimsTx(ctx, conn, now, 0)
		if err != nil {
			return leaseOutcome{}, err
		}
		out.Result.Events = append(out.Result.Events, expiredEvents...)
		live, err := liveClaimForIssueTx(ctx, conn, issue.UID)
		if errors.Is(err, db.ErrNotFound) {
			if claimExpiredThisPass(liveBefore, p.Principal, now) {
				expired, expiredErr := claimByIDTx(ctx, conn, liveBefore.ID)
				if expiredErr != nil {
					return leaseOutcome{}, expiredErr
				}
				out.Result = resultForClaimWithEvents(expired, false, out.Result.Events)
				out.CommitErr = db.ErrClaimExpired
				return out, nil
			}
			return out, db.ErrClaimNotHeld
		}
		if err != nil {
			return leaseOutcome{}, err
		}
		out.Result = resultForClaimWithEvents(live, sameClaimPrincipal(live, p.Principal), out.Result.Events)
		if !sameClaimPrincipal(live, p.Principal) {
			return out, db.ErrClaimNotHeld
		}
		released, evt, err := d.releaseClaimTx(ctx, conn, live, issue.ID, projectName,
			"claim.released", p.Principal.Holder, p.Reason, now)
		if err != nil {
			return leaseOutcome{}, err
		}
		out.Result = resultForClaimWithEvents(released, true, out.Result.Events)
		out.Result.Event = &evt
		return out, nil
	})
}

// ForceReleaseClaim releases any live claim for the issue. Authorization is
// intentionally enforced above this DB helper.
func (d *Store) ForceReleaseClaim(ctx context.Context, p db.ForceReleaseClaimParams) (db.LeaseResult, error) {
	now := claimNow(p.Now)
	if strings.TrimSpace(p.Actor) == "" {
		return db.LeaseResult{}, fmt.Errorf("%w: actor is required", db.ErrClaimValidation)
	}

	return d.withLeaseTx(ctx, func(conn *sql.Conn) (leaseOutcome, error) {
		var out leaseOutcome
		issue, projectName, err := resolveClaimIssueTx(ctx, conn, p.ProjectID, p.IssueRef)
		if err != nil {
			return leaseOutcome{}, err
		}
		liveBefore, err := liveClaimForIssueTx(ctx, conn, issue.UID)
		if err != nil && !errors.Is(err, db.ErrNotFound) {
			return leaseOutcome{}, err
		}
		expiredEvents, err := d.expireTimedClaimsTx(ctx, conn, now, 0)
		if err != nil {
			return leaseOutcome{}, err
		}
		out.Result.Events = append(out.Result.Events, expiredEvents...)
		live, err := liveClaimForIssueTx(ctx, conn, issue.UID)
		if errors.Is(err, db.ErrNotFound) {
			if claimTimedExpiredThisPass(liveBefore, now) {
				expired, expiredErr := claimByIDTx(ctx, conn, liveBefore.ID)
				if expiredErr != nil {
					return leaseOutcome{}, expiredErr
				}
				out.Result = resultForClaimWithEvents(expired, false, out.Result.Events)
				out.CommitErr = db.ErrClaimExpired
				return out, nil
			}
			return out, db.ErrClaimNotHeld
		}
		if err != nil {
			return leaseOutcome{}, err
		}
		released, evt, err := d.releaseClaimTx(ctx, conn, live, issue.ID, projectName,
			"claim.force_released", p.Actor, p.Reason, now)
		if err != nil {
			return leaseOutcome{}, err
		}
		out.Result = resultForClaimWithEvents(released, true, out.Result.Events)
		out.Result.Event = &evt
		return out, nil
	})
}

// ClaimStatus returns the live claim after expiring stale timed claims.
func (d *Store) ClaimStatus(ctx context.Context, projectID int64, issueRef string, now time.Time) (db.ClaimStatus, error) {
	now = claimNow(now)
	out := db.ClaimStatus{HubNow: now}
	err := d.withImmediateClaimTx(ctx, func(conn *sql.Conn) error {
		issue, _, err := resolveClaimIssueTx(ctx, conn, projectID, issueRef)
		if err != nil {
			return err
		}
		expiredEvents, err := d.expireTimedClaimsTx(ctx, conn, now, 0)
		if err != nil {
			return err
		}
		live, err := liveClaimForIssueTx(ctx, conn, issue.UID)
		if errors.Is(err, db.ErrNotFound) {
			out = db.ClaimStatus{HubNow: now, Events: expiredEvents}
			return nil
		}
		if err != nil {
			return err
		}
		out = db.ClaimStatus{
			Held:   true,
			Holder: principalForClaim(live),
			Claim:  &live,
			HubNow: now,
			Events: expiredEvents,
		}
		return nil
	})
	return out, err
}

// ClaimStatusReadOnly returns the currently cached live claim without expiring
// timed claims or writing audit events. It is for display-only surfaces that
// must not mutate local spoke state.
func (d *Store) ClaimStatusReadOnly(ctx context.Context, projectID int64, issueRef string, now time.Time) (db.ClaimStatus, error) {
	now = claimNow(now)
	issue, _, err := resolveClaimIssueTx(ctx, d, projectID, issueRef)
	if err != nil {
		return db.ClaimStatus{}, err
	}
	live, err := liveClaimForIssueTx(ctx, d, issue.UID)
	if errors.Is(err, db.ErrNotFound) {
		return db.ClaimStatus{HubNow: now}, nil
	}
	if err != nil {
		return db.ClaimStatus{}, err
	}
	return db.ClaimStatus{
		Held:   true,
		Holder: principalForClaim(live),
		Claim:  &live,
		HubNow: now,
	}, nil
}

// LiveClaimsByIssues returns the unreleased claims of the given issues without
// expiring timed claims or writing audit events.
func (d *Store) LiveClaimsByIssues(ctx context.Context, projectID int64, issueIDs []int64) (map[int64]db.IssueClaim, error) {
	claims := make(map[int64]db.IssueClaim, len(issueIDs))
	if len(issueIDs) == 0 {
		return claims, nil
	}
	encoded, err := json.Marshal(issueIDs)
	if err != nil {
		return nil, err
	}
	rows, err := d.QueryContext(ctx, issueClaimSelect+`
 WHERE project_id = ? AND released_at IS NULL
   AND issue_id IN (SELECT value FROM json_each(?))`, projectID, string(encoded))
	if err != nil {
		return nil, fmt.Errorf("live claims by issues: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		claim, err := scanIssueClaim(rows)
		if err != nil {
			return nil, err
		}
		claims[claim.IssueID] = claim
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("live claims by issues: %w", err)
	}
	return claims, nil
}

// EnqueuePendingClaim stores or returns an unresolved offline claim request.
func (d *Store) EnqueuePendingClaim(ctx context.Context, p db.PendingClaimParams) (db.PendingClaimRequest, error) {
	now := claimNow(p.Now)
	if err := validateClaimPrincipal(p.Principal); err != nil {
		return db.PendingClaimRequest{}, err
	}
	if p.ClaimKind != "hard" && p.ClaimKind != "timed" {
		return db.PendingClaimRequest{}, fmt.Errorf("%w: claim_kind must be hard or timed", db.ErrClaimValidation)
	}
	var ttlSeconds *int64
	if p.ClaimKind == "timed" {
		if err := validateTimedClaimTTL(p.TTL); err != nil {
			return db.PendingClaimRequest{}, err
		}
		seconds := int64(p.TTL / time.Second)
		ttlSeconds = &seconds
	}

	var out db.PendingClaimRequest
	err := d.withImmediateClaimTx(ctx, func(conn *sql.Conn) error {
		issue, _, err := resolveClaimIssueTx(ctx, conn, p.ProjectID, p.IssueRef)
		if err != nil {
			return err
		}
		out, err = activePendingClaimRequestForPrincipalTx(ctx, conn, issue.UID, p.Principal)
		if err == nil {
			if !db.PendingClaimExpired(out, now) {
				return nil
			}
			stamp := now.UTC().Format(sqliteTimeFormat)
			if _, err := conn.ExecContext(ctx, `UPDATE pending_claim_requests SET rejected_at = ?, last_attempt_at = ?, last_error = ? WHERE request_uid = ?`, stamp, stamp, "set aside: waited past limit", out.RequestUID); err != nil {
				return err
			}
			err = db.ErrNotFound
		}
		if !errors.Is(err, db.ErrNotFound) {
			return err
		}
		requestUID, err := katauid.New()
		if err != nil {
			return fmt.Errorf("generate pending claim request uid: %w", err)
		}
		res, err := conn.ExecContext(ctx, `
			INSERT INTO pending_claim_requests(
			  request_uid, project_id, issue_id, issue_uid, holder, holder_instance_uid,
			  client_kind, claim_kind, ttl_seconds, purpose, requested_at
			)
			VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			requestUID, issue.ProjectID, issue.ID, issue.UID, p.Principal.Holder,
			p.Principal.HolderInstanceUID, p.Principal.ClientKind, p.ClaimKind, ttlSeconds,
			p.Purpose, now.Add(-p.QueuedAge).UTC().Format(sqliteTimeFormat))
		if err != nil {
			return fmt.Errorf("insert pending claim request: %w", err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			return fmt.Errorf("pending claim request last id: %w", err)
		}
		out, err = pendingClaimRequestByIDTx(ctx, conn, id)
		return err
	})
	return out, err
}

// ResolvePendingClaim marks a pending request resolved and caches the hub claim.
func (d *Store) ResolvePendingClaim(ctx context.Context, requestUID string, claim db.IssueClaim) error {
	requestUID = strings.TrimSpace(requestUID)
	if requestUID == "" {
		return db.ErrNotFound
	}
	return d.withImmediateClaimTx(ctx, func(conn *sql.Conn) error {
		pending, err := pendingClaimRequestByUIDTx(ctx, conn, requestUID)
		if err != nil {
			return err
		}
		if pending.RejectedAt != nil {
			return fmt.Errorf("%w: pending claim rejected", db.ErrClaimValidation)
		}
		if pending.ResolvedAt != nil {
			return nil
		}
		issue, _, err := resolveClaimIssueTx(ctx, conn, pending.ProjectID, pending.IssueUID)
		if err != nil {
			return err
		}
		if err := validatePendingClaimResolution(pending, issue, claim); err != nil {
			return err
		}
		now := claimNow(claim.UpdatedAt)
		claim.ProjectID = issue.ProjectID
		claim.IssueID = issue.ID
		claim.IssueUID = issue.UID
		if claim.AcquiredAt.IsZero() {
			claim.AcquiredAt = now
		}
		if claim.UpdatedAt.IsZero() {
			claim.UpdatedAt = now
		}
		if err := d.applyClaimStatusTx(ctx, conn, issue.ProjectID, issue.UID, db.ClaimStatus{
			Held:   true,
			Holder: principalForClaim(claim),
			Claim:  &claim,
			HubNow: now,
		}); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `
			UPDATE pending_claim_requests
			   SET resolved_at = ?, last_error = NULL
			 WHERE request_uid = ?`,
			now.UTC().Format(sqliteTimeFormat), requestUID); err != nil {
			return fmt.Errorf("resolve pending claim request: %w", err)
		}
		return nil
	})
}

// RejectPendingClaim marks a pending request terminally rejected.
func (d *Store) RejectPendingClaim(ctx context.Context, requestUID, reason string, now time.Time) error {
	requestUID = strings.TrimSpace(requestUID)
	if requestUID == "" {
		return db.ErrNotFound
	}
	stamp := claimNow(now).UTC().Format(sqliteTimeFormat)
	return d.withImmediateClaimTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx, `
			UPDATE pending_claim_requests
			   SET rejected_at = ?, last_attempt_at = ?, last_error = ?
			 WHERE request_uid = ? AND rejected_at IS NULL AND resolved_at IS NULL`,
			stamp, stamp, reason, requestUID)
		if err != nil {
			return fmt.Errorf("reject pending claim request: %w", err)
		}
		changed, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("reject pending claim rows affected: %w", err)
		}
		if changed == 0 {
			_, err := pendingClaimRequestByUIDTx(ctx, conn, requestUID)
			return err
		}
		return nil
	})
}

// ListPendingClaimRequests returns unresolved pending claim requests for a project.
func (d *Store) ListPendingClaimRequests(ctx context.Context, projectID int64, limit int) ([]db.PendingClaimRequest, error) {
	q := pendingClaimRequestSelect + `
		 WHERE project_id = ? AND rejected_at IS NULL AND resolved_at IS NULL
		 ORDER BY requested_at ASC, id ASC`
	if limit > 0 {
		q += fmt.Sprintf(" LIMIT %d", limit)
	}
	rows, err := d.QueryContext(ctx, q, projectID)
	if err != nil {
		return nil, fmt.Errorf("list pending claim requests: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []db.PendingClaimRequest
	for rows.Next() {
		pending, err := scanPendingClaimRequest(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, pending)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list pending claim requests rows: %w", err)
	}
	return out, nil
}

// ListPendingClaimRequestsForIssue returns unresolved pending claim requests for an issue.
func (d *Store) ListPendingClaimRequestsForIssue(
	ctx context.Context,
	projectID int64,
	issueUID string,
	limit int,
) ([]db.PendingClaimRequest, error) {
	q := pendingClaimRequestSelect + `
		 WHERE project_id = ? AND issue_uid = ? AND rejected_at IS NULL AND resolved_at IS NULL
		 ORDER BY requested_at DESC, id DESC`
	if limit > 0 {
		q += fmt.Sprintf(" LIMIT %d", limit)
	}
	rows, err := d.QueryContext(ctx, q, projectID, issueUID)
	if err != nil {
		return nil, fmt.Errorf("list pending claim requests for issue: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []db.PendingClaimRequest
	for rows.Next() {
		pending, err := scanPendingClaimRequest(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, pending)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list pending claim requests for issue rows: %w", err)
	}
	return out, nil
}

// MarkPendingClaimAttempt records a retry attempt and latest retry error.
func (d *Store) MarkPendingClaimAttempt(ctx context.Context, requestUID, lastError string, now time.Time) error {
	return d.markPendingClaimAttempt(ctx, requestUID, lastError, now, false)
}

// MarkPendingClaimAccepted records that the hub accepted a pending request.
func (d *Store) MarkPendingClaimAccepted(ctx context.Context, requestUID, lastError string, now time.Time) error {
	return d.markPendingClaimAttempt(ctx, requestUID, lastError, now, true)
}

func (d *Store) markPendingClaimAttempt(ctx context.Context, requestUID, lastError string, now time.Time, accepted bool) error {
	requestUID = strings.TrimSpace(requestUID)
	if requestUID == "" {
		return db.ErrNotFound
	}
	stamp := claimNow(now).UTC().Format(sqliteTimeFormat)
	return d.withImmediateClaimTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx, `
			UPDATE pending_claim_requests
			   SET last_attempt_at = ?, last_error = ?, accepted_upstream = accepted_upstream OR ?
			 WHERE request_uid = ? AND rejected_at IS NULL AND resolved_at IS NULL`,
			stamp, lastError, accepted, requestUID)
		if err != nil {
			return fmt.Errorf("mark pending claim attempt: %w", err)
		}
		changed, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("mark pending claim rows affected: %w", err)
		}
		if changed == 0 {
			_, err := pendingClaimRequestByUIDTx(ctx, conn, requestUID)
			return err
		}
		return nil
	})
}

// ClaimStatusRefreshError returns the latest throttling marker for show refresh.
func (d *Store) ClaimStatusRefreshError(
	ctx context.Context,
	projectID int64,
	issueUID string,
) (db.ClaimStatusRefreshError, error) {
	key := claimStatusRefreshErrorKey(projectID, issueUID)
	if key == "" {
		return db.ClaimStatusRefreshError{}, db.ErrNotFound
	}
	var raw string
	err := d.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, key).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return db.ClaimStatusRefreshError{}, db.ErrNotFound
	}
	if err != nil {
		return db.ClaimStatusRefreshError{}, fmt.Errorf("read claim status refresh error: %w", err)
	}
	var stored struct {
		StatusCode    int       `json:"status_code"`
		LastAttemptAt time.Time `json:"last_attempt_at"`
		LastError     string    `json:"last_error"`
	}
	if err := json.Unmarshal([]byte(raw), &stored); err != nil {
		return db.ClaimStatusRefreshError{}, fmt.Errorf("decode claim status refresh error: %w", err)
	}
	return db.ClaimStatusRefreshError{
		ProjectID:     projectID,
		IssueUID:      strings.TrimSpace(issueUID),
		StatusCode:    stored.StatusCode,
		LastAttemptAt: stored.LastAttemptAt,
		LastError:     stored.LastError,
	}, nil
}

// MarkClaimStatusRefreshError records a transient show claim-status refresh failure.
func (d *Store) MarkClaimStatusRefreshError(
	ctx context.Context,
	projectID int64,
	issueUID string,
	statusCode int,
	lastError string,
	now time.Time,
) error {
	key := claimStatusRefreshErrorKey(projectID, issueUID)
	if key == "" {
		return db.ErrNotFound
	}
	stored := struct {
		StatusCode    int       `json:"status_code"`
		LastAttemptAt time.Time `json:"last_attempt_at"`
		LastError     string    `json:"last_error"`
	}{
		StatusCode:    statusCode,
		LastAttemptAt: claimNow(now),
		LastError:     lastError,
	}
	raw, err := json.Marshal(stored)
	if err != nil {
		return fmt.Errorf("encode claim status refresh error: %w", err)
	}
	return d.RetryTransient(ctx, func() error {
		_, err := d.ExecContext(ctx, `
			INSERT INTO meta(key, value) VALUES(?, ?)
			ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
			key, string(raw))
		if err != nil {
			return fmt.Errorf("mark claim status refresh error: %w", err)
		}
		return nil
	})
}

// ClearClaimStatusRefreshError removes a show claim-status refresh failure marker.
func (d *Store) ClearClaimStatusRefreshError(ctx context.Context, projectID int64, issueUID string) error {
	key := claimStatusRefreshErrorKey(projectID, issueUID)
	if key == "" {
		return db.ErrNotFound
	}
	return d.RetryTransient(ctx, func() error {
		_, err := d.ExecContext(ctx, `DELETE FROM meta WHERE key = ?`, key)
		if err != nil {
			return fmt.Errorf("clear claim status refresh error: %w", err)
		}
		return nil
	})
}

func claimStatusRefreshErrorKey(projectID int64, issueUID string) string {
	return db.ClaimStatusRefreshErrorKey(projectID, issueUID)
}

// UpsertClaimCache stores a live claim as the local cached authoritative status.
func (d *Store) UpsertClaimCache(ctx context.Context, claim db.IssueClaim) error {
	return d.ApplyClaimStatus(ctx, claim.ProjectID, claim.IssueUID, db.ClaimStatus{
		Held:   true,
		Holder: principalForClaim(claim),
		Claim:  &claim,
		HubNow: claim.UpdatedAt,
	})
}

// ApplyClaimStatus reconciles local cache with a hub claim status response.
func (d *Store) ApplyClaimStatus(ctx context.Context, projectID int64, issueUID string, status db.ClaimStatus) error {
	// Release the read snapshot before acquiring a writer connection. The
	// preparation is repeated under the writer lock so queued refreshes cannot
	// overwrite a newer cache value committed in between.
	changed, err := d.claimStatusNeedsWrite(ctx, projectID, issueUID, status)
	if err != nil || !changed {
		return err
	}
	return d.withImmediateClaimTx(ctx, func(conn *sql.Conn) error {
		return d.applyClaimStatusTx(ctx, conn, projectID, issueUID, status)
	})
}

func (d *Store) claimStatusNeedsWrite(ctx context.Context, projectID int64, issueUID string, status db.ClaimStatus) (bool, error) {
	tx, err := d.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	update, err := prepareClaimStatusTx(ctx, tx, projectID, issueUID, status)
	return update != nil, err
}

// CheckClaimGate verifies whether a holder may mutate a federated issue.
func (d *Store) CheckClaimGate(ctx context.Context, p db.ClaimGateParams) error {
	now := claimNow(p.Now)
	if err := validateClaimPrincipal(p.Principal); err != nil {
		return err
	}
	tx, err := d.BeginTx(ctx, &sql.TxOptions{ReadOnly: !p.ApplyTransactionFence})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	issue, err := resolveClaimGateIssueTx(ctx, tx, p.ProjectID, p.IssueRef)
	if err != nil {
		return err
	}
	if err := checkClaimGateTx(ctx, tx, issue.UID, p.Principal, now); err != nil {
		return err
	}
	if p.ApplyTransactionFence {
		return tx.Commit()
	}
	return nil
}

func checkClaimGateTx(ctx context.Context, tx claimStore, issueUID string, principal db.ClaimPrincipal, now time.Time) error {
	live, err := liveClaimForIssueTx(ctx, tx, issueUID)
	if errors.Is(err, db.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if live.ClaimKind == "timed" && live.ExpiresAt != nil && !live.ExpiresAt.After(now) {
		return nil
	}
	if !sameClaimGateHolder(live, principal) {
		return db.ErrClaimDenied
	}
	return nil
}

func resolveClaimGateIssueTx(ctx context.Context, tx claimStore, projectID int64, issueRef string) (db.Issue, error) {
	issueRef = strings.TrimSpace(issueRef)
	if issueRef == "" {
		return db.Issue{}, db.ErrNotFound
	}
	const q = `
		SELECT i.id, i.uid, i.project_id, p.uid, i.short_id, i.title, i.body, i.status,
		       i.closed_reason, i.owner, i.assignment_expires_on, i.priority, i.author,
		       i.metadata, i.revision, i.content_revision,
		       i.recurrence_id, i.occurrence_key,
		       i.created_at, i.updated_at, i.closed_at, i.deleted_at
		  FROM issues i
		  JOIN projects p ON p.id = i.project_id
		 WHERE i.project_id = ?
		   AND (i.short_id = ? OR i.uid = ?)`
	var issue db.Issue
	err := tx.QueryRowContext(ctx, q, projectID, issueRef, issueRef).Scan(
		&issue.ID, &issue.UID, &issue.ProjectID, &issue.ProjectUID, &issue.ShortID,
		&issue.Title, &issue.Body, &issue.Status, &issue.ClosedReason, &issue.Owner,
		&issue.AssignmentExpiresOn, &issue.Priority, &issue.Author, &issue.Metadata,
		&issue.Revision, &issue.ContentRevision,
		&issue.RecurrenceID, &issue.OccurrenceKey, &issue.CreatedAt, &issue.UpdatedAt,
		&issue.ClosedAt, &issue.DeletedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return db.Issue{}, db.ErrNotFound
	}
	if err != nil {
		return db.Issue{}, fmt.Errorf("resolve claim gate issue: %w", err)
	}
	return issue, nil
}

// ExpireTimedClaims releases stale timed claims and emits one claim.expired
// event for each row this call transitions from live to released.
func (d *Store) ExpireTimedClaims(ctx context.Context, now time.Time, limit int) ([]db.Event, error) {
	now = claimNow(now)
	var out []db.Event
	err := d.withImmediateClaimTx(ctx, func(conn *sql.Conn) error {
		events, err := d.expireTimedClaimsTx(ctx, conn, now, limit)
		if err != nil {
			return err
		}
		out = events
		return nil
	})
	return out, err
}

// ExpireTimedClaimsForProject releases stale timed claims for one project.
func (d *Store) ExpireTimedClaimsForProject(ctx context.Context, projectID int64, now time.Time, limit int) ([]db.Event, error) {
	now = claimNow(now)
	var out []db.Event
	err := d.withImmediateClaimTx(ctx, func(conn *sql.Conn) error {
		events, err := d.expireTimedClaimsForProjectTx(ctx, conn, projectID, now, limit)
		if err != nil {
			return err
		}
		out = events
		return nil
	})
	return out, err
}

// ExpireTimedClaimsTx releases stale timed claims without emitting events.
func ExpireTimedClaimsTx(ctx context.Context, tx claimStore, now time.Time) error {
	stamp := claimNow(now).UTC().Format(sqliteTimeFormat)
	if _, err := tx.ExecContext(ctx, `
		UPDATE issue_claims
		   SET released_at = ?,
		       release_reason = COALESCE(release_reason, 'expired'),
		       revision = revision + 1,
		       updated_at = ?
		 WHERE released_at IS NULL
		   AND claim_kind = 'timed'
		   AND expires_at <= ?`,
		stamp, stamp, stamp); err != nil {
		return fmt.Errorf("expire timed claims: %w", err)
	}
	return nil
}

func (d *Store) expireTimedClaimsTx(ctx context.Context, tx claimStore, now time.Time, limit int) ([]db.Event, error) {
	expired, err := expiredTimedClaimsTx(ctx, tx, now, limit)
	if err != nil {
		return nil, err
	}
	return d.expireTimedClaimRowsTx(ctx, tx, expired, now)
}

func (d *Store) expireTimedClaimsForProjectTx(
	ctx context.Context,
	tx claimStore,
	projectID int64,
	now time.Time,
	limit int,
) ([]db.Event, error) {
	expired, err := expiredTimedClaimsForProjectTx(ctx, tx, projectID, now, limit)
	if err != nil {
		return nil, err
	}
	return d.expireTimedClaimRowsTx(ctx, tx, expired, now)
}

func (d *Store) expireTimedClaimRowsTx(
	ctx context.Context,
	tx claimStore,
	expired []db.IssueClaim,
	now time.Time,
) ([]db.Event, error) {
	events := make([]db.Event, 0, len(expired))
	stamp := now.UTC().Format(sqliteTimeFormat)
	for _, claim := range expired {
		res, err := tx.ExecContext(ctx, `
			UPDATE issue_claims
			   SET released_at = ?,
			       release_reason = 'expired',
			       revision = revision + 1,
			       updated_at = ?
			 WHERE id = ? AND released_at IS NULL`,
			stamp, stamp, claim.ID)
		if err != nil {
			return nil, fmt.Errorf("expire timed claim %s: %w", claim.ClaimUID, err)
		}
		changed, err := res.RowsAffected()
		if err != nil {
			return nil, fmt.Errorf("expire timed claim rows affected: %w", err)
		}
		if changed == 0 {
			continue
		}
		released, err := claimByIDTx(ctx, tx, claim.ID)
		if err != nil {
			return nil, err
		}
		evt, err := d.insertClaimEventTx(ctx, tx, claimEventInput{
			ProjectID: released.ProjectID, IssueID: released.IssueID,
			Type: "claim.expired", Actor: "system", Claim: released, Reason: "expired",
		})
		if err != nil {
			return nil, err
		}
		events = append(events, evt)
	}
	return events, nil
}

func (d *Store) applyClaimStatusTx(ctx context.Context, tx claimStore, projectID int64, issueUID string, status db.ClaimStatus) error {
	update, err := prepareClaimStatusTx(ctx, tx, projectID, issueUID, status)
	if err != nil || update == nil {
		return err
	}
	if update.live != nil {
		if update.claim != nil && update.live.ClaimUID == update.claim.ClaimUID {
			if err := updateCachedClaimInPlaceTx(ctx, tx, update.live.ID, *update.claim); err != nil {
				return err
			}
			return assertSingleLiveClaimTx(ctx, tx, update.issueUID)
		}
		reason := "status_refresh"
		if update.claim != nil {
			reason = "status_refresh_replaced"
		}
		if err := releaseCachedClaimTx(ctx, tx, update.live.ID, reason, update.now); err != nil {
			return err
		}
	}
	if update.claim != nil {
		if err := insertCachedClaimTx(ctx, tx, *update.claim); err != nil {
			return err
		}
	}
	return assertSingleLiveClaimTx(ctx, tx, update.issueUID)
}

type claimStatusUpdate struct {
	issueUID string
	now      time.Time
	live     *db.IssueClaim
	claim    *db.IssueClaim
}

// prepareClaimStatusTx validates a hub response against one consistent cache
// snapshot. A nil update means no persisted claim field would change.
func prepareClaimStatusTx(ctx context.Context, tx claimStore, projectID int64, issueUID string, status db.ClaimStatus) (*claimStatusUpdate, error) {
	issue, _, err := resolveClaimIssueTx(ctx, tx, projectID, issueUID)
	if err != nil {
		return nil, err
	}
	now := claimNow(status.HubNow)
	if status.Held && status.Claim != nil {
		if err := validateStatusClaimIssueIdentity(issue, *status.Claim); err != nil {
			return nil, err
		}
	}
	latestUpdatedAt, hasLatest, err := latestClaimUpdatedAtForIssueTx(ctx, tx, issue.UID)
	if err != nil {
		return nil, err
	}
	if hasLatest && !status.HubNow.IsZero() && status.HubNow.Before(latestUpdatedAt) {
		return nil, assertSingleLiveClaimTx(ctx, tx, issue.UID)
	}
	live, liveErr := liveClaimForIssueTx(ctx, tx, issue.UID)
	if liveErr != nil && !errors.Is(liveErr, db.ErrNotFound) {
		return nil, liveErr
	}

	update := &claimStatusUpdate{issueUID: issue.UID, now: now}
	if liveErr == nil {
		update.live = &live
	}
	if !status.Held || status.Claim == nil {
		if update.live == nil {
			return nil, assertSingleLiveClaimTx(ctx, tx, issue.UID)
		}
		return update, nil
	}

	claim, err := normalizeCachedClaim(status, issue, now)
	if err != nil {
		return nil, err
	}
	if liveErr == nil && live.ClaimUID == claim.ClaimUID {
		if staleSameClaimRefresh(live, claim) || sameCachedClaim(live, claim) {
			return nil, assertSingleLiveClaimTx(ctx, tx, issue.UID)
		}
	}
	update.claim = &claim
	return update, nil
}

// Compare the fields written by updateCachedClaimInPlaceTx, excluding local IDs
// and release metadata. Normalization has already fixed the issue identity.
func sameCachedClaim(live, incoming db.IssueClaim) bool {
	sameExpiry := live.ExpiresAt == nil && incoming.ExpiresAt == nil ||
		live.ExpiresAt != nil && incoming.ExpiresAt != nil && sameCachedClaimTime(*live.ExpiresAt, *incoming.ExpiresAt)
	return live.Holder == incoming.Holder &&
		live.HolderInstanceUID == incoming.HolderInstanceUID &&
		live.ClientKind == incoming.ClientKind &&
		live.Purpose == incoming.Purpose &&
		live.ClaimKind == incoming.ClaimKind &&
		sameCachedClaimTime(live.AcquiredAt, incoming.AcquiredAt) && sameExpiry &&
		live.Revision == incoming.Revision && sameCachedClaimTime(live.UpdatedAt, incoming.UpdatedAt)
}

func sameCachedClaimTime(a, b time.Time) bool {
	// Compare exactly what the cache writes: SQLite stores milliseconds, while
	// hub timestamps may carry finer precision or a different time zone.
	return a.UTC().Format(sqliteTimeFormat) == b.UTC().Format(sqliteTimeFormat)
}

func validatePendingClaimResolution(pending db.PendingClaimRequest, issue db.Issue, claim db.IssueClaim) error {
	return db.ValidatePendingClaimResolution(pending, issue, claim)
}

func validateStatusClaimIssueIdentity(issue db.Issue, claim db.IssueClaim) error {
	return db.ValidateStatusClaimIssueIdentity(issue, claim)
}

func normalizeCachedClaim(status db.ClaimStatus, issue db.Issue, now time.Time) (db.IssueClaim, error) {
	return db.NormalizeCachedClaim(status, issue, now)
}

func insertCachedClaimTx(ctx context.Context, tx claimStore, claim db.IssueClaim) error {
	var expires any
	if claim.ExpiresAt != nil {
		expires = claim.ExpiresAt.UTC().Format(sqliteTimeFormat)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO issue_claims(
		  claim_uid, project_id, issue_id, issue_uid, holder, holder_instance_uid,
		  client_kind, purpose, claim_kind, acquired_at, expires_at, revision, updated_at
		)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		claim.ClaimUID, claim.ProjectID, claim.IssueID, claim.IssueUID, claim.Holder,
		claim.HolderInstanceUID, claim.ClientKind, claim.Purpose, claim.ClaimKind,
		claim.AcquiredAt.UTC().Format(sqliteTimeFormat), expires, claim.Revision,
		claim.UpdatedAt.UTC().Format(sqliteTimeFormat)); err != nil {
		return fmt.Errorf("insert cached issue claim: %w", err)
	}
	return nil
}

func updateCachedClaimInPlaceTx(ctx context.Context, tx claimStore, id int64, claim db.IssueClaim) error {
	var expires any
	if claim.ExpiresAt != nil {
		expires = claim.ExpiresAt.UTC().Format(sqliteTimeFormat)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE issue_claims
		   SET holder = ?,
		       holder_instance_uid = ?,
		       client_kind = ?,
		       purpose = ?,
		       claim_kind = ?,
		       acquired_at = ?,
		       expires_at = ?,
		       revision = ?,
		       updated_at = ?
		 WHERE id = ? AND released_at IS NULL`,
		claim.Holder, claim.HolderInstanceUID, claim.ClientKind, claim.Purpose,
		claim.ClaimKind, claim.AcquiredAt.UTC().Format(sqliteTimeFormat), expires,
		claim.Revision, claim.UpdatedAt.UTC().Format(sqliteTimeFormat), id); err != nil {
		return fmt.Errorf("update cached issue claim: %w", err)
	}
	return nil
}

func releaseCachedClaimTx(ctx context.Context, tx claimStore, id int64, reason string, now time.Time) error {
	stamp := now.UTC().Format(sqliteTimeFormat)
	if _, err := tx.ExecContext(ctx, `
		UPDATE issue_claims
		   SET released_at = ?, release_reason = ?, revision = revision + 1, updated_at = ?
		 WHERE id = ? AND released_at IS NULL`,
		stamp, reason, stamp, id); err != nil {
		return fmt.Errorf("release cached issue claim: %w", err)
	}
	return nil
}

func staleSameClaimRefresh(live, incoming db.IssueClaim) bool {
	return db.StaleSameClaimRefresh(live, incoming)
}

func assertSingleLiveClaimTx(ctx context.Context, tx claimStore, issueUID string) error {
	var n int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM issue_claims WHERE issue_uid = ? AND released_at IS NULL`,
		issueUID).Scan(&n); err != nil {
		return fmt.Errorf("count live issue claims: %w", err)
	}
	if n > 1 {
		return fmt.Errorf("%w: multiple live claims for issue", db.ErrClaimValidation)
	}
	return nil
}

// commitClaimTx is a package-local test seam for forcing a transient failure
// at the claim transaction's commit point; production commits directly.
var commitClaimTx = func(ctx context.Context, conn *sql.Conn) error {
	_, err := conn.ExecContext(ctx, "COMMIT")
	return err
}

// leaseOutcome is one lease attempt's result. A non-nil CommitErr is returned
// to the caller after the transaction commits: the expired-during-this-pass
// paths must persist their expiry writes while still failing the request.
// Because each attempt produces a fresh value, a rolled-back attempt can
// neither contribute events to nor stick an error onto the attempt that wins.
type leaseOutcome struct {
	Result    db.LeaseResult
	CommitErr error
}

// withLeaseTx runs fn under the same RetryTransient + BEGIN IMMEDIATE
// discipline as withImmediateClaimTx, taking the whole outcome as fn's return
// value instead of letting fn write to captured state. fn's outcome is kept
// even when fn returns an error, so the denied/not-held paths can report the
// current holder alongside their sentinel error.
func (d *Store) withLeaseTx(
	ctx context.Context,
	fn func(*sql.Conn) (leaseOutcome, error),
) (db.LeaseResult, error) {
	var out leaseOutcome
	err := d.RetryTransient(ctx, func() error {
		attempt, attemptErr := d.leaseAttempt(ctx, fn)
		out = attempt
		return attemptErr
	})
	if err != nil {
		return out.Result, err
	}
	return out.Result, out.CommitErr
}

func (d *Store) leaseAttempt(
	ctx context.Context,
	fn func(*sql.Conn) (leaseOutcome, error),
) (leaseOutcome, error) {
	conn, err := d.Conn(ctx)
	if err != nil {
		return leaseOutcome{}, fmt.Errorf("acquire conn: %w", err)
	}
	defer func() { _ = conn.Close() }()

	if err := d.beginImmediateTransaction(ctx, conn); err != nil {
		return leaseOutcome{}, fmt.Errorf("begin immediate: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		}
	}()

	out, err := fn(conn)
	if err != nil {
		return out, err
	}
	if err := commitClaimTx(ctx, conn); err != nil {
		return out, fmt.Errorf("commit: %w", err)
	}
	committed = true
	return out, nil
}

func (d *Store) withImmediateClaimTx(ctx context.Context, fn func(*sql.Conn) error) error {
	_, err := d.withLeaseTx(ctx, func(conn *sql.Conn) (leaseOutcome, error) {
		return leaseOutcome{}, fn(conn)
	})
	return err
}

func (d *Store) releaseClaimTx(
	ctx context.Context,
	tx claimStore,
	claim db.IssueClaim,
	issueID int64,
	projectName, eventType, actor, reason string,
	now time.Time,
) (db.IssueClaim, db.Event, error) {
	stamp := now.UTC().Format(sqliteTimeFormat)
	if _, err := tx.ExecContext(ctx, `
		UPDATE issue_claims
		   SET released_at = ?, release_reason = ?, revision = revision + 1, updated_at = ?
		 WHERE id = ? AND released_at IS NULL`,
		stamp, reason, stamp, claim.ID); err != nil {
		return db.IssueClaim{}, db.Event{}, fmt.Errorf("release issue claim: %w", err)
	}
	released, err := claimByIDTx(ctx, tx, claim.ID)
	if err != nil {
		return db.IssueClaim{}, db.Event{}, err
	}
	evt, err := d.insertClaimEventTx(ctx, tx, claimEventInput{
		ProjectID: claim.ProjectID, ProjectName: projectName, IssueID: issueID,
		Type: eventType, Actor: actor, Claim: released, Reason: reason,
	})
	if err != nil {
		return db.IssueClaim{}, db.Event{}, err
	}
	return released, evt, nil
}

type claimWorkMutationInput struct {
	ProjectID                  int64
	ProjectName                string
	IssueID                    int64
	IssueUID                   string
	OffendingEventUID          string
	EventType                  string
	Actor                      string
	HolderActor                string
	HolderInstanceUID          string
	OffendingOriginInstanceUID string
	RequireClaim               bool
}

type federationIngestClaimAuditIssue struct {
	UID          string
	RequireClaim bool
}

func (d *Store) annotateFederationIngestClaimWorkTx(
	ctx context.Context,
	tx *sql.Tx,
	projectID int64,
	ev db.RemoteEvent,
	rootHolder db.ClaimPrincipal,
) ([]db.Event, error) {
	// These audits describe federation ingest, so they must not inherit the
	// sync request's display contribution.
	ctx = db.WithoutEventTeammate(ctx)
	issueUIDs, err := federationIngestClaimAuditIssueUIDs(ev)
	if err != nil {
		return nil, err
	}
	if len(issueUIDs) == 0 {
		return nil, nil
	}
	if rootHolder.HolderInstanceUID == "" {
		rootHolder.HolderInstanceUID = ev.OriginInstanceUID
	}
	if rootHolder.Holder == "" {
		rootHolder.Holder = ev.Actor
	}
	binding, err := scanFederationBinding(tx.QueryRowContext(ctx,
		federationBindingSelect+` WHERE project_id = ?`, projectID))
	if err != nil {
		return nil, err
	}
	groupProjectIDs, err := federationBindingGroupProjectIDs(ctx, tx, binding)
	if err != nil {
		return nil, err
	}
	var events []db.Event
	for _, issue := range issueUIDs {
		target, err := issueForClaimAuditInGroupTx(ctx, tx, groupProjectIDs, issue.UID)
		if errors.Is(err, db.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		auditEvents, err := d.annotateClaimWorkMutationTx(ctx, tx, claimWorkMutationInput{
			ProjectID:                  target.ProjectID,
			ProjectName:                target.ProjectName,
			IssueID:                    target.IssueID,
			IssueUID:                   issue.UID,
			OffendingEventUID:          ev.EventUID,
			EventType:                  ev.Type,
			Actor:                      ev.Actor,
			HolderActor:                rootHolder.Holder,
			HolderInstanceUID:          rootHolder.HolderInstanceUID,
			OffendingOriginInstanceUID: ev.OriginInstanceUID,
			RequireClaim:               issue.RequireClaim,
		})
		if err != nil {
			return nil, err
		}
		events = append(events, auditEvents...)
	}
	return events, nil
}

func federationIngestClaimAuditIssueUIDs(ev db.RemoteEvent) ([]federationIngestClaimAuditIssue, error) {
	payload := db.PayloadMap(ev.Payload)
	out := make([]federationIngestClaimAuditIssue, 0, 1)
	seen := map[string]struct{}{}
	add := func(issue federationIngestClaimAuditIssue) {
		uid := issue.UID
		if uid == "" {
			return
		}
		if _, ok := seen[uid]; ok {
			return
		}
		seen[uid] = struct{}{}
		out = append(out, issue)
	}
	if claimWorkMutationRequiresClaim(ev.Type) && !attentionOnlyMetadataEvent(ev.Type, ev.Payload) {
		add(federationIngestClaimAuditIssue{UID: db.EventIssueUID(ev.IssueUID), RequireClaim: true})
	}
	if ev.Type == "issue.snapshot" {
		add(federationIngestClaimAuditIssue{UID: db.EventIssueUID(ev.IssueUID), RequireClaim: true})
	}
	if ev.Type == "issue.created" || ev.Type == "issue.snapshot" || claimWorkMutationRequiresPeerClaim(ev.Type) {
		refs, err := payloadReferencedIssueUIDs(ev, payload)
		if err != nil {
			return nil, err
		}
		for _, ref := range refs {
			add(federationIngestClaimAuditIssue{
				UID:          ref,
				RequireClaim: true,
			})
		}
	}
	return out, nil
}

func (d *Store) annotateClaimWorkMutationTx(
	ctx context.Context,
	tx claimStore,
	in claimWorkMutationInput,
) ([]db.Event, error) {
	hub, err := enabledHubFederationBindingTx(ctx, tx, in.ProjectID)
	if err != nil {
		return nil, err
	}
	if !hub {
		return nil, nil
	}
	events, err := d.expireTimedClaimsForProjectTx(ctx, tx, in.ProjectID, time.Now().UTC(), 0)
	if err != nil {
		return nil, err
	}
	if in.OffendingEventUID == "" {
		uid, err := latestClaimOffendingEventUIDTx(ctx, tx, in.ProjectID, in.IssueUID, in.EventType, in.Actor)
		if err != nil && !errors.Is(err, db.ErrNotFound) {
			return nil, err
		}
		in.OffendingEventUID = uid
	}
	shouldAuditClaim := in.RequireClaim || claimWorkMutationRequiresClaim(in.EventType)
	live, err := liveClaimForIssueTx(ctx, tx, in.IssueUID)
	if errors.Is(err, db.ErrNotFound) {
		return events, nil
	}
	if err != nil {
		return nil, err
	}
	if !shouldAuditClaim {
		return events, nil
	}
	holderActor := in.HolderActor
	if holderActor == "" {
		holderActor = in.Actor
	}
	if !claimWorkCoveredByLiveClaim(live, in.HolderInstanceUID, holderActor) {
		offendingOrigin := in.OffendingOriginInstanceUID
		if offendingOrigin == "" {
			offendingOrigin = in.HolderInstanceUID
		}
		evt, err := d.insertClaimEventTx(ctx, tx, claimEventInput{
			ProjectID: in.ProjectID, ProjectName: in.ProjectName, IssueID: in.IssueID,
			Type: "claim.violated", Actor: in.Actor, Claim: live, Reason: "uncovered_work",
			OffendingEventUID: in.OffendingEventUID, OffendingEventType: in.EventType,
			OffendingOriginInstanceUID: offendingOrigin,
		})
		if err != nil {
			return nil, err
		}
		events = append(events, evt)
	}
	if in.EventType == "issue.closed" {
		_, evt, err := d.releaseClaimTx(ctx, tx, live, in.IssueID, in.ProjectName,
			"claim.released", in.Actor, "issue_closed", time.Now().UTC())
		if err != nil {
			return nil, err
		}
		events = append(events, evt)
	}
	return events, nil
}

func claimWorkMutationRequiresClaim(eventType string) bool {
	switch eventType {
	case "issue.moved", "issue.updated", db.RepeatedImportEventType, "issue.assigned", "issue.unassigned", "issue.assignment_renewed",
		"issue.assignment_expired",
		"issue.priority_set", "issue.priority_cleared",
		"issue.closed", "issue.reopened", "issue.soft_deleted", "issue.restored",
		"issue.labeled", "issue.unlabeled", "issue.linked", "issue.unlinked",
		"issue.links_changed", "issue.metadata_updated":
		return true
	default:
		return false
	}
}

// attentionOnlyMetadataEvent identifies notification-slot writes, including
// the ones a typed reply makes in its comment transaction. Comments need no
// lease, so the attention they raise must not count as uncovered work.
func attentionOnlyMetadataEvent(eventType string, payload jsontext.Value) bool {
	return eventType == "issue.metadata_updated" && notification.AttentionOnlyDiff(payload)
}

func claimWorkMutationRequiresPeerClaim(eventType string) bool {
	switch eventType {
	case "issue.linked", "issue.unlinked", "issue.links_changed":
		return true
	default:
		return false
	}
}

func claimWorkCoveredByLiveClaim(claim db.IssueClaim, holderInstanceUID, actor string) bool {
	return claim.HolderInstanceUID == holderInstanceUID && claim.Holder == actor
}

func enabledHubFederationBindingTx(ctx context.Context, tx claimStore, projectID int64) (bool, error) {
	var role string
	var enabled int
	err := tx.QueryRowContext(ctx,
		`SELECT role, enabled FROM federation_bindings WHERE project_id = ?`, projectID).
		Scan(&role, &enabled)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check claim federation binding: %w", err)
	}
	return enabled == 1 && role == string(db.FederationRoleHub), nil
}

type federationClaimAuditTarget struct {
	IssueID     int64
	ProjectID   int64
	ProjectName string
}

func issueForClaimAuditInGroupTx(
	ctx context.Context,
	tx *sql.Tx,
	projectIDs []int64,
	issueUID string,
) (federationClaimAuditTarget, error) {
	if len(projectIDs) == 0 {
		return federationClaimAuditTarget{}, db.ErrNotFound
	}
	placeholders, projectArgs := projectIDPlaceholders(projectIDs)
	args := make([]any, 0, len(projectArgs)+1)
	args = append(args, issueUID)
	args = append(args, projectArgs...)
	var target federationClaimAuditTarget
	//nolint:gosec // IN values use generated ? placeholders with separately bound integer IDs.
	err := tx.QueryRowContext(ctx, `
		SELECT i.id, i.project_id, p.name
		  FROM issues i
		  JOIN projects p ON p.id = i.project_id
		 WHERE i.uid = ?
		   AND i.project_id IN (`+placeholders+`)`, args...).
		Scan(&target.IssueID, &target.ProjectID, &target.ProjectName)
	if errors.Is(err, sql.ErrNoRows) {
		return federationClaimAuditTarget{}, db.ErrNotFound
	}
	if err != nil {
		return federationClaimAuditTarget{}, fmt.Errorf("lookup claim audit issue: %w", err)
	}
	return target, nil
}

func latestClaimOffendingEventUIDTx(
	ctx context.Context,
	tx claimStore,
	projectID int64,
	issueUID string,
	eventType string,
	actor string,
) (string, error) {
	var uid string
	err := tx.QueryRowContext(ctx, `
		SELECT uid
		  FROM events
		 WHERE project_id = ?
		   AND issue_uid = ?
		   AND type = ?
		   AND actor = ?
		 ORDER BY id DESC
		 LIMIT 1`, projectID, issueUID, eventType, actor).Scan(&uid)
	if errors.Is(err, sql.ErrNoRows) {
		return "", db.ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("lookup claim violation offender event: %w", err)
	}
	return uid, nil
}

type claimEventInput struct {
	ProjectID                  int64
	ProjectName                string
	IssueID                    int64
	Type                       string
	Actor                      string
	Claim                      db.IssueClaim
	Reason                     string
	OffendingEventUID          string
	OffendingEventType         string
	OffendingOriginInstanceUID string
}

func (d *Store) insertClaimEventTx(ctx context.Context, tx claimStore, in claimEventInput) (db.Event, error) {
	payload := map[string]any{
		"claim_uid":           in.Claim.ClaimUID,
		"holder":              in.Claim.Holder,
		"holder_instance_uid": in.Claim.HolderInstanceUID,
		"client_kind":         in.Claim.ClientKind,
		"claim_kind":          in.Claim.ClaimKind,
		"purpose":             in.Claim.Purpose,
		"acquired_at":         in.Claim.AcquiredAt.UTC().Format(sqliteTimeFormat),
	}
	if in.Claim.ExpiresAt != nil {
		payload["expires_at"] = in.Claim.ExpiresAt.UTC().Format(sqliteTimeFormat)
	}
	if in.Claim.ReleasedAt != nil {
		payload["released_at"] = in.Claim.ReleasedAt.UTC().Format(sqliteTimeFormat)
	}
	if in.Reason != "" {
		payload["reason"] = in.Reason
	}
	if in.Type == "claim.violated" {
		payload["issue_uid"] = in.Claim.IssueUID
		payload["offending_event_uid"] = in.OffendingEventUID
		payload["offending_event_type"] = in.OffendingEventType
		payload["offending_origin_instance_uid"] = in.OffendingOriginInstanceUID
		payload["actor"] = in.Actor
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return db.Event{}, fmt.Errorf("marshal claim event payload: %w", err)
	}
	stamped, err := db.StampEventTeammate(ctx, in.Type, string(b))
	if err != nil {
		return db.Event{}, err
	}
	b = []byte(stamped)
	eventUID, err := katauid.New()
	if err != nil {
		return db.Event{}, fmt.Errorf("generate event uid: %w", err)
	}
	now := time.Now().UTC()
	createdAt := now.Format(sqliteTimeFormat)
	clock, err := nextClaimEventHLC(ctx, tx, now)
	if err != nil {
		return db.Event{}, fmt.Errorf("next event hlc: %w", err)
	}
	projectUID, projectName, err := claimEventProjectIdentityTx(ctx, tx, in.ProjectID, in.ProjectName)
	if err != nil {
		return db.Event{}, err
	}
	issueUID := in.Claim.IssueUID
	contentHash, err := db.EventContentHash(db.EventHashInput{
		UID:               eventUID,
		OriginInstanceUID: d.instanceUID,
		ProjectUID:        projectUID,
		ProjectName:       projectName,
		IssueUID:          &issueUID,
		Type:              in.Type,
		Actor:             in.Actor,
		HLCPhysicalMS:     clock.PhysicalMS,
		HLCCounter:        clock.Counter,
		CreatedAt:         createdAt,
		Payload:           jsontext.Value(b),
	})
	if err != nil {
		return db.Event{}, fmt.Errorf("content hash: %w", err)
	}
	res, err := tx.ExecContext(ctx, `
		INSERT INTO events(
		  uid, origin_instance_uid, project_id, project_name, issue_id, issue_uid,
		  type, actor, payload, hlc_physical_ms, hlc_counter, content_hash, created_at
		)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		eventUID, d.instanceUID, in.ProjectID, projectName, in.IssueID, issueUID,
		in.Type, in.Actor, string(b), clock.PhysicalMS, clock.Counter, contentHash, createdAt)
	if err != nil {
		return db.Event{}, fmt.Errorf("insert claim event: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return db.Event{}, err
	}
	e, err := scanEvent(tx.QueryRowContext(ctx, eventSelectByID, id))
	if err != nil {
		return db.Event{}, fmt.Errorf("read claim event: %w", err)
	}
	return e, nil
}

// ClaimViolationSummary type lives in internal/db/params.go (it's part of
// the neutral Storage contract); this file only references it as
// db.ClaimViolationSummary.

// UnresolvedClaimViolationsForIssue returns recent unresolved violations for a
// single issue plus the full unresolved count. A release, expiry, or force
// release resolves prior violations; without a release boundary, violations are
// considered after the first claim acquisition. If the issue has never had a
// claim acquisition, no violations are unresolved for display yet.
func (d *Store) UnresolvedClaimViolationsForIssue(
	ctx context.Context,
	projectID int64,
	issueUID string,
	limit int,
) ([]db.ClaimViolationSummary, int64, error) {
	if limit < 0 {
		limit = 0
	}
	cutoff, err := claimViolationCutoffForIssue(ctx, d, projectID, issueUID)
	if err != nil {
		return nil, 0, err
	}
	count, err := countUnresolvedClaimViolationsForIssue(ctx, d, projectID, issueUID, cutoff)
	if err != nil {
		return nil, 0, err
	}
	if limit == 0 {
		return []db.ClaimViolationSummary{}, count, nil
	}
	rows, err := d.QueryContext(ctx, issueClaimViolationsQuery, projectID, issueUID, cutoff, limit)
	if err != nil {
		return nil, 0, fmt.Errorf("list unresolved claim violations for issue: %w", err)
	}
	defer func() { _ = rows.Close() }()
	violations, err := scanClaimViolationSummaries(rows)
	if err != nil {
		return nil, 0, err
	}
	return violations, count, nil
}

// UnresolvedClaimViolationsForProject returns the most recent unresolved
// violations across one project plus the full unresolved count.
func (d *Store) UnresolvedClaimViolationsForProject(
	ctx context.Context,
	projectID int64,
	limit int,
) ([]db.ClaimViolationSummary, int64, error) {
	if limit < 0 {
		limit = 0
	}
	count, err := countUnresolvedClaimViolationsForProject(ctx, d, projectID)
	if err != nil {
		return nil, 0, err
	}
	if limit == 0 {
		return []db.ClaimViolationSummary{}, count, nil
	}
	rows, err := d.QueryContext(ctx, projectClaimViolationsQuery, projectID, limit)
	if err != nil {
		return nil, 0, fmt.Errorf("list unresolved claim violations for project: %w", err)
	}
	defer func() { _ = rows.Close() }()
	violations, err := scanClaimViolationSummaries(rows)
	if err != nil {
		return nil, 0, err
	}
	return violations, count, nil
}

// The unary + on cutoff project IDs makes SQLite seek each issue even without statistics.
const projectClaimViolationsQuery = claimViolationSelect + `
		 WHERE e.project_id = ?
		   AND e.type = 'claim.violated'
		   AND e.id > COALESCE(
				(SELECT MAX(r.id)
				   FROM events r
				  WHERE +r.project_id = e.project_id
				    AND r.issue_uid = e.issue_uid
				    AND r.type IN ('claim.released', 'claim.expired', 'claim.force_released')),
				(SELECT MIN(a.id)
				   FROM events a
				  WHERE +a.project_id = e.project_id
				    AND a.issue_uid = e.issue_uid
				    AND a.type = 'claim.acquired'),
				9223372036854775807)
		 ORDER BY e.id DESC
		 LIMIT ?`

const claimViolationSelect = `
	SELECT e.id, e.uid, COALESCE(e.issue_uid, ''),
	       COALESCE(i.short_id, ''),
	       COALESCE(json_extract(e.payload, '$.offending_event_uid'),
	                json_extract(e.payload, '$.event_uid'), ''),
	       COALESCE(json_extract(e.payload, '$.offending_event_type'),
	                json_extract(e.payload, '$.event_type'), ''),
	       COALESCE(json_extract(e.payload, '$.offending_origin_instance_uid'),
	                json_extract(e.payload, '$.origin_instance_uid'), ''),
	       COALESCE(json_extract(e.payload, '$.actor'), e.actor, ''),
	       COALESCE(json_extract(e.payload, '$.reason'), ''),
	       e.created_at
	  FROM events e
	  LEFT JOIN issues i ON i.project_id = e.project_id AND i.uid = e.issue_uid`

// issueClaimViolationsQuery lists one issue's violations after the cutoff.
// Unary + keeps the planner on the issue's events rather than every project
// event after the cutoff.
const issueClaimViolationsQuery = claimViolationSelect + `
	 WHERE +e.project_id = ?
	   AND e.issue_uid = ?
	   AND e.type = 'claim.violated'
	   AND e.id > ?
	 ORDER BY e.id DESC
	 LIMIT ?`

func claimViolationCutoffForIssue(ctx context.Context, q queryer, projectID int64, issueUID string) (int64, error) {
	var cutoff int64
	// Unary + keeps project_id out of index selection: without ANALYZE
	// statistics SQLite otherwise walks every event in the project.
	err := q.QueryRowContext(ctx, `
		SELECT COALESCE(
			(SELECT MAX(id)
			   FROM events
			  WHERE +project_id = ?
			    AND issue_uid = ?
			    AND type IN ('claim.released', 'claim.expired', 'claim.force_released')),
			(SELECT MIN(id)
			   FROM events
			  WHERE +project_id = ?
			    AND issue_uid = ?
			    AND type = 'claim.acquired'),
			9223372036854775807)`,
		projectID, issueUID, projectID, issueUID).Scan(&cutoff)
	if err != nil {
		return 0, fmt.Errorf("claim violation cutoff: %w", err)
	}
	return cutoff, nil
}

func countUnresolvedClaimViolationsForIssue(
	ctx context.Context,
	q queryer,
	projectID int64,
	issueUID string,
	cutoff int64,
) (int64, error) {
	var count int64
	// Unary + keeps the count on the issue's events after the cutoff.
	err := q.QueryRowContext(ctx, `
		SELECT COUNT(*)
		  FROM events
		 WHERE +project_id = ?
		   AND issue_uid = ?
		   AND type = 'claim.violated'
		   AND id > ?`, projectID, issueUID, cutoff).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("count unresolved claim violations for issue: %w", err)
	}
	return count, nil
}

func countUnresolvedClaimViolationsForProject(ctx context.Context, q queryer, projectID int64) (int64, error) {
	var count int64
	err := q.QueryRowContext(ctx, `
		SELECT COUNT(*)
		  FROM events e
		 WHERE e.project_id = ?
		   AND e.type = 'claim.violated'
		   AND e.id > COALESCE(
				(SELECT MAX(r.id)
				   FROM events r
				  WHERE +r.project_id = e.project_id
				    AND r.issue_uid = e.issue_uid
				    AND r.type IN ('claim.released', 'claim.expired', 'claim.force_released')),
				(SELECT MIN(a.id)
				   FROM events a
				  WHERE +a.project_id = e.project_id
				    AND a.issue_uid = e.issue_uid
				    AND a.type = 'claim.acquired'),
				9223372036854775807)`, projectID).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("count unresolved claim violations for project: %w", err)
	}
	return count, nil
}

func scanClaimViolationSummaries(rows *sql.Rows) ([]db.ClaimViolationSummary, error) {
	out := []db.ClaimViolationSummary{}
	for rows.Next() {
		var v db.ClaimViolationSummary
		if err := rows.Scan(
			&v.EventID, &v.EventUID, &v.IssueUID, &v.IssueShortID,
			&v.OffendingEventUID, &v.OffendingEventType, &v.OffendingOriginInstanceUID,
			&v.Actor, &v.Reason, &v.At,
		); err != nil {
			return nil, fmt.Errorf("scan claim violation: %w", err)
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate claim violations: %w", err)
	}
	return out, nil
}

func resolveClaimIssueTx(ctx context.Context, tx claimStore, projectID int64, issueRef string) (db.Issue, string, error) {
	issueRef = strings.TrimSpace(issueRef)
	if issueRef == "" {
		return db.Issue{}, "", db.ErrNotFound
	}
	const q = `
		SELECT i.id, i.uid, i.project_id, p.uid, i.short_id, i.title, i.body, i.status,
		       i.closed_reason, i.owner, i.assignment_expires_on, i.priority, i.author,
		       i.metadata, i.revision, i.content_revision,
		       i.recurrence_id, i.occurrence_key,
		       i.created_at, i.updated_at, i.closed_at, i.deleted_at, p.name
		  FROM issues i
		  JOIN projects p ON p.id = i.project_id
		 WHERE i.project_id = ?
		   AND (i.short_id = ? OR i.uid = ?)`
	var issue db.Issue
	var projectName string
	err := tx.QueryRowContext(ctx, q, projectID, issueRef, issueRef).Scan(
		&issue.ID, &issue.UID, &issue.ProjectID, &issue.ProjectUID, &issue.ShortID,
		&issue.Title, &issue.Body, &issue.Status, &issue.ClosedReason, &issue.Owner,
		&issue.AssignmentExpiresOn, &issue.Priority, &issue.Author, &issue.Metadata,
		&issue.Revision, &issue.ContentRevision,
		&issue.RecurrenceID, &issue.OccurrenceKey, &issue.CreatedAt, &issue.UpdatedAt,
		&issue.ClosedAt, &issue.DeletedAt, &projectName)
	if errors.Is(err, sql.ErrNoRows) {
		return db.Issue{}, "", db.ErrNotFound
	}
	if err != nil {
		return db.Issue{}, "", fmt.Errorf("resolve claim issue: %w", err)
	}
	return issue, projectName, nil
}

const issueClaimSelect = `SELECT id, claim_uid, project_id, issue_id, issue_uid,
       holder, holder_instance_uid, client_kind, purpose, claim_kind,
       acquired_at, expires_at, released_at, release_reason, revision, updated_at
  FROM issue_claims`

func liveClaimForIssueTx(ctx context.Context, tx claimStore, issueUID string) (db.IssueClaim, error) {
	return scanIssueClaim(tx.QueryRowContext(ctx,
		issueClaimSelect+` WHERE issue_uid = ? AND released_at IS NULL`, issueUID))
}

func claimByIDTx(ctx context.Context, tx claimStore, id int64) (db.IssueClaim, error) {
	return scanIssueClaim(tx.QueryRowContext(ctx, issueClaimSelect+` WHERE id = ?`, id))
}

const pendingClaimRequestSelect = `SELECT id, request_uid, project_id, issue_id, issue_uid,
       holder, holder_instance_uid, client_kind, claim_kind, ttl_seconds, purpose, requested_at,
       last_attempt_at, last_error, rejected_at, resolved_at, accepted_upstream
  FROM pending_claim_requests`

func pendingClaimRequestByIDTx(ctx context.Context, tx claimStore, id int64) (db.PendingClaimRequest, error) {
	return scanPendingClaimRequest(tx.QueryRowContext(ctx, pendingClaimRequestSelect+` WHERE id = ?`, id))
}

func pendingClaimRequestByUIDTx(ctx context.Context, tx claimStore, requestUID string) (db.PendingClaimRequest, error) {
	return scanPendingClaimRequest(tx.QueryRowContext(ctx, pendingClaimRequestSelect+` WHERE request_uid = ?`, requestUID))
}

func activePendingClaimRequestForPrincipalTx(
	ctx context.Context,
	tx claimStore,
	issueUID string,
	principal db.ClaimPrincipal,
) (db.PendingClaimRequest, error) {
	pending, err := scanPendingClaimRequest(tx.QueryRowContext(ctx, pendingClaimRequestSelect+`
		 WHERE issue_uid = ?
		   AND holder_instance_uid = ?
		   AND holder = ?
		   AND client_kind = ?
		   AND rejected_at IS NULL AND resolved_at IS NULL
		 ORDER BY requested_at ASC, id ASC
		 LIMIT 1`, issueUID, principal.HolderInstanceUID, principal.Holder, principal.ClientKind))
	if err == nil || !errors.Is(err, db.ErrNotFound) || principal.HolderInstanceUID == "" {
		return pending, err
	}
	// Older JSONL imports may carry active pending rows from before
	// holder_instance_uid was persisted. Treat those as holder/client scoped.
	return scanPendingClaimRequest(tx.QueryRowContext(ctx, pendingClaimRequestSelect+`
		 WHERE issue_uid = ?
		   AND holder_instance_uid = ''
		   AND holder = ?
		   AND client_kind = ?
		   AND rejected_at IS NULL AND resolved_at IS NULL
		 ORDER BY requested_at ASC, id ASC
		 LIMIT 1`, issueUID, principal.Holder, principal.ClientKind))
}

func latestClaimUpdatedAtForIssueTx(ctx context.Context, tx claimStore, issueUID string) (time.Time, bool, error) {
	var updatedAt time.Time
	err := tx.QueryRowContext(ctx, `
		SELECT updated_at
		  FROM issue_claims
		 WHERE issue_uid = ?
		 ORDER BY updated_at DESC, id DESC
		 LIMIT 1`, issueUID).Scan(&updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, fmt.Errorf("latest issue claim updated_at: %w", err)
	}
	return updatedAt, true, nil
}

func expiredTimedClaimsTx(ctx context.Context, tx claimStore, now time.Time, limit int) ([]db.IssueClaim, error) {
	q := issueClaimSelect + `
		 WHERE released_at IS NULL
		   AND claim_kind = 'timed'
		   AND expires_at <= ?
		 ORDER BY expires_at ASC, id ASC`
	if limit > 0 {
		q += fmt.Sprintf(" LIMIT %d", limit)
	}
	rows, err := tx.QueryContext(ctx, q, now.UTC().Format(sqliteTimeFormat))
	if err != nil {
		return nil, fmt.Errorf("list expired timed claims: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []db.IssueClaim
	for rows.Next() {
		claim, err := scanIssueClaim(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, claim)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list expired timed claims rows: %w", err)
	}
	return out, nil
}

func expiredTimedClaimsForProjectTx(
	ctx context.Context,
	tx claimStore,
	projectID int64,
	now time.Time,
	limit int,
) ([]db.IssueClaim, error) {
	q := issueClaimSelect + `
		 WHERE project_id = ?
		   AND released_at IS NULL
		   AND claim_kind = 'timed'
		   AND expires_at <= ?
		 ORDER BY expires_at ASC, id ASC`
	if limit > 0 {
		q += fmt.Sprintf(" LIMIT %d", limit)
	}
	rows, err := tx.QueryContext(ctx, q, projectID, now.UTC().Format(sqliteTimeFormat))
	if err != nil {
		return nil, fmt.Errorf("list expired timed claims for project: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []db.IssueClaim
	for rows.Next() {
		claim, err := scanIssueClaim(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, claim)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list expired timed claims for project rows: %w", err)
	}
	return out, nil
}

func nextClaimEventHLC(ctx context.Context, tx claimStore, now time.Time) (db.EventHLCTimestamp, error) {
	var last db.EventHLCTimestamp
	err := tx.QueryRowContext(ctx, `
		SELECT hlc_physical_ms, hlc_counter
		  FROM events
		 ORDER BY hlc_physical_ms DESC, hlc_counter DESC
		 LIMIT 1`).Scan(&last.PhysicalMS, &last.Counter)
	if errors.Is(err, sql.ErrNoRows) {
		return db.NextEventHLCValue(db.EventHLCTimestamp{}, now), nil
	}
	if err != nil {
		return db.EventHLCTimestamp{}, err
	}
	return db.NextEventHLCValue(last, now), nil
}

func claimEventProjectIdentityTx(ctx context.Context, tx claimStore, projectID int64, projectName string) (string, string, error) {
	var storedUID, storedName string
	if err := tx.QueryRowContext(ctx,
		`SELECT uid, name FROM projects WHERE id = ?`, projectID).
		Scan(&storedUID, &storedName); err != nil {
		return "", "", fmt.Errorf("resolve claim event project identity: %w", err)
	}
	if projectName == "" {
		projectName = storedName
	}
	return storedUID, projectName, nil
}

func scanIssueClaim(r rowScanner) (db.IssueClaim, error) {
	var (
		c             db.IssueClaim
		expiresAt     sql.NullTime
		releasedAt    sql.NullTime
		releaseReason sql.NullString
	)
	err := r.Scan(&c.ID, &c.ClaimUID, &c.ProjectID, &c.IssueID, &c.IssueUID,
		&c.Holder, &c.HolderInstanceUID, &c.ClientKind, &c.Purpose, &c.ClaimKind,
		&c.AcquiredAt, &expiresAt, &releasedAt, &releaseReason, &c.Revision, &c.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return db.IssueClaim{}, db.ErrNotFound
	}
	if err != nil {
		return db.IssueClaim{}, fmt.Errorf("scan issue claim: %w", err)
	}
	if expiresAt.Valid {
		c.ExpiresAt = &expiresAt.Time
	}
	if releasedAt.Valid {
		c.ReleasedAt = &releasedAt.Time
	}
	if releaseReason.Valid {
		c.ReleaseReason = &releaseReason.String
	}
	return c, nil
}

func scanPendingClaimRequest(r rowScanner) (db.PendingClaimRequest, error) {
	var (
		p             db.PendingClaimRequest
		ttlSeconds    sql.NullInt64
		lastAttemptAt sql.NullTime
		lastError     sql.NullString
		rejectedAt    sql.NullTime
		resolvedAt    sql.NullTime
	)
	err := r.Scan(&p.ID, &p.RequestUID, &p.ProjectID, &p.IssueID, &p.IssueUID,
		&p.Holder, &p.HolderInstanceUID, &p.ClientKind, &p.ClaimKind, &ttlSeconds,
		&p.Purpose, &p.RequestedAt, &lastAttemptAt, &lastError, &rejectedAt, &resolvedAt, &p.AcceptedUpstream)
	if errors.Is(err, sql.ErrNoRows) {
		return db.PendingClaimRequest{}, db.ErrNotFound
	}
	if err != nil {
		return db.PendingClaimRequest{}, fmt.Errorf("scan pending claim request: %w", err)
	}
	if ttlSeconds.Valid {
		p.TTLSeconds = &ttlSeconds.Int64
	}
	if lastAttemptAt.Valid {
		p.LastAttemptAt = &lastAttemptAt.Time
	}
	if lastError.Valid {
		p.LastError = &lastError.String
	}
	if rejectedAt.Valid {
		p.RejectedAt = &rejectedAt.Time
	}
	if resolvedAt.Valid {
		p.ResolvedAt = &resolvedAt.Time
	}
	return p, nil
}

func validateClaimPrincipal(p db.ClaimPrincipal) error {
	return db.ValidateClaimPrincipal(p)
}

func validateTimedClaimTTL(ttl time.Duration) error {
	return db.ValidateTimedClaimTTL(ttl)
}

func claimNow(now time.Time) time.Time {
	return db.ClaimNow(now)
}

func sameClaimPrincipal(c db.IssueClaim, p db.ClaimPrincipal) bool {
	return db.SameClaimPrincipal(c, p)
}

func sameClaimGateHolder(c db.IssueClaim, p db.ClaimPrincipal) bool {
	return db.SameClaimGateHolder(c, p)
}

func claimExpiredThisPass(c db.IssueClaim, p db.ClaimPrincipal, now time.Time) bool {
	return sameClaimPrincipal(c, p) && claimTimedExpiredThisPass(c, now)
}

func claimTimedExpiredThisPass(c db.IssueClaim, now time.Time) bool {
	return c.ID != 0 &&
		c.ClaimKind == "timed" &&
		c.ExpiresAt != nil &&
		!c.ExpiresAt.After(now)
}

func principalForClaim(c db.IssueClaim) db.ClaimPrincipal {
	return db.PrincipalForClaim(c)
}

func resultForClaimWithEvents(c db.IssueClaim, granted bool, events []db.Event) db.LeaseResult {
	return db.LeaseResultFor(c, granted, events)
}

// CountLiveClaims returns the number of unreleased issue_claims rows for
// projectID that are still in force.
func (d *Store) CountLiveClaims(ctx context.Context, projectID int64) (int64, error) {
	var count int64
	if err := d.QueryRowContext(ctx, `
		SELECT COUNT(*)
		  FROM issue_claims
		 WHERE project_id = ?
		   AND released_at IS NULL
		   AND (claim_kind = 'hard' OR expires_at > strftime('%Y-%m-%dT%H:%M:%fZ','now'))`,
		projectID).Scan(&count); err != nil {
		return 0, fmt.Errorf("count live claims: %w", err)
	}
	return count, nil
}

// CountPendingClaims returns the number of pending_claim_requests rows for
// projectID that are still open.
func (d *Store) CountPendingClaims(ctx context.Context, projectID int64) (int64, error) {
	var count int64
	if err := d.QueryRowContext(ctx, `
		SELECT COUNT(*)
		  FROM pending_claim_requests
		 WHERE project_id = ?
		   AND rejected_at IS NULL
		   AND resolved_at IS NULL`,
		projectID).Scan(&count); err != nil {
		return 0, fmt.Errorf("count pending claims: %w", err)
	}
	return count, nil
}

// ClaimCleanupRequests lists rejected claims whose issues need rebuilding.
func (d *Store) ClaimCleanupRequests(ctx context.Context, projectID int64) ([]string, error) {
	return db.ClaimCleanupRequests(ctx, d, projectID)
}

// FinishClaimCleanup acknowledges the requests included in a rebuild.
func (d *Store) FinishClaimCleanup(ctx context.Context, requests []string) error {
	return db.FinishClaimCleanup(ctx, d, requests)
}
