package pgstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"go.kenn.io/kata/internal/db"
)

// ClaimNextReady retries selection and assignment together on serialization conflicts.
func (s *Store) ClaimNextReady(ctx context.Context, projectID int64, p db.ClaimNextReadyParams) (db.ClaimResult, error) {
	if p.TTL < 0 {
		return db.ClaimResult{}, fmt.Errorf("assignment timeout must not be negative")
	}
	var result db.ClaimResult
	err := s.withSerializableTx(ctx, func(tx *sql.Tx) error {
		var err error
		result, err = s.claimNextReadyTx(ctx, tx, projectID, p)
		return err
	})
	if err != nil {
		return db.ClaimResult{}, err
	}
	return result, nil
}

func (s *Store) claimNextReadyTx(ctx context.Context, tx *sql.Tx, projectID int64, p db.ClaimNextReadyParams) (db.ClaimResult, error) {
	// Check authority even when there are no ready issues to lock.
	project, err := scanProject(tx.QueryRowContext(ctx,
		projectSelect+` WHERE id = $1 AND deleted_at IS NULL FOR SHARE`, projectID))
	if err != nil {
		return db.ClaimResult{}, err
	}
	if err := db.CheckProjectAccessTransaction(ctx, tx, project.UID); err != nil {
		return db.ClaimResult{}, err
	}
	binding, err := scanFederationBinding(tx.QueryRowContext(ctx, federationBindingSelect+` WHERE project_id=$1`, projectID))
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		return db.ClaimResult{}, err
	}
	if binding.Enabled {
		if binding.Role != db.FederationRoleHub {
			if err := ensureProjectWritableTx(ctx, tx, projectID); err != nil {
				return db.ClaimResult{}, err
			}
			return db.ClaimResult{}, db.ErrFederatedSpokeUnsupported
		}
		if err := db.ValidateClaimPrincipal(p.Principal); err != nil {
			return db.ClaimResult{}, err
		}
	}

	var since string
	if p.IdempotencyKey != "" {
		// Receipts use the event clock, independent of the readiness cutoff.
		since = formatStoredTime(time.Now().Add(-db.IdempotencyWindow))
		row := tx.QueryRowContext(ctx, nextClaimReceiptQuery, projectID, p.IdempotencyKey, project.UID, since)
		replay, err := db.ReadNextClaimReplay(ctx, tx, row, nextClaimOwnerUnchangedQuery, func(uid string) (db.Issue, error) {
			return eventIssueByUID(ctx, tx, uid)
		})
		if err != nil || replay.Receipt != nil {
			return replay, err
		}
	}
	result, err := s.selectAndClaimTx(ctx, tx, projectID, p, binding.Enabled)
	if err != nil || p.IdempotencyKey == "" {
		return result, err
	}
	payload, err := db.NextClaimPayload(project.UID, p, result)
	if err != nil {
		return db.ClaimResult{}, err
	}
	_, err = s.insertEventTx(ctx, tx, eventInsert{
		ProjectID: project.ID, ProjectUID: project.UID, ProjectName: project.Name,
		Type: db.NextClaimResolved, Actor: p.Actor, Payload: payload,
	})
	if err != nil {
		return db.ClaimResult{}, err
	}
	// Write first so even a pruned journal head has a successor at commit.
	_, err = tx.ExecContext(ctx, pruneNextClaimReceipts, projectID, since, db.NextClaimPruneBatch)
	return result, err
}

func (s *Store) selectAndClaimTx(ctx context.Context, tx *sql.Tx, projectID int64, p db.ClaimNextReadyParams, hub bool) (db.ClaimResult, error) {
	p.Now = db.ClaimNow(p.Now)
	filter := p.ReadyFilter(p.Now)
	var result db.ClaimResult
	err := db.SelectReady(ctx, func(limit int) ([]db.Issue, error) {
		return readyIssues(ctx, tx, projectID, limit, filter)
	}, func(candidate db.Issue) (bool, error) {
		// Reload the stored owner that the ready view hides on expiry.
		issue, project, err := lockedIssueTx(ctx, tx, candidate.ID, false)
		if err != nil {
			return false, err
		}
		if hub {
			err := checkClaimGateTx(ctx, tx, issue.UID, p.Principal, p.Now)
			if errors.Is(err, db.ErrClaimDenied) {
				return false, nil
			}
			if err != nil {
				return false, err
			}
		}
		// Any failure after expiry starts must abort the whole attempt.
		result, err = s.claimOwnerTx(ctx, tx, db.ClaimOwnerParams{
			IssueID: issue.ID, Actor: p.Actor, IfUnowned: true, TTL: p.TTL, Now: p.Now,
		}, issue, project)
		return true, err
	})
	return result, err
}

// NextClaimAssignment reads the issue and assignment history in one snapshot.
func (s *Store) NextClaimAssignment(ctx context.Context, projectUID, issueUID, assignmentUID string) (db.ClaimResult, error) {
	tx, err := s.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return db.ClaimResult{}, err
	}
	defer func() { _ = tx.Rollback() }()
	return db.ReadNextClaimAssignment(ctx, tx, projectUID, issueUID, assignmentUID, nextClaimOwnerUnchangedQuery, func(uid string) (db.Issue, error) {
		return eventIssueByUID(ctx, tx, uid)
	})
}

// Match only known empty receipts. Unknown versions must reach the decoder.
const emptyNextClaim = `payload::jsonb -> 'version' = '1'::jsonb
    AND payload::jsonb -> 'issue_uid' IS NULL AND payload::jsonb -> 'assignment_event_uid' IS NULL`

const expiredNextClaims = `SELECT id FROM events AS e
    WHERE project_id = $1 AND type = 'project.next_claim_resolved' AND ` + emptyNextClaim + `
    AND created_at < $2 ORDER BY created_at, id LIMIT $3`

const pruneNextClaimReceipts = `DELETE FROM events WHERE id IN (` + expiredNextClaims + `)`

const nextClaimReceiptQuery = `SELECT e.payload, e.actor, e.origin_instance_uid FROM events AS e
    WHERE e.project_id = $1 AND e.type = 'project.next_claim_resolved'
    AND left(e.payload::jsonb ->> 'idempotency_key', 256) = left($2::text, 256)
    AND e.payload::jsonb ->> 'idempotency_key' = $2
    AND e.payload::jsonb ->> 'project_uid' = $3
    AND (e.created_at >= $4 OR (` + emptyNextClaim + `) IS NOT TRUE)
    ORDER BY e.id DESC LIMIT 1`

const nextClaimOwnerUnchangedQuery = `SELECT NOT EXISTS (
    SELECT 1 FROM events WHERE type = 'project.author_rewritten'
    AND payload::jsonb ->> 'project_uid' = $1
    AND left(payload::jsonb ->> 'from', 256) = left($2::text, 256)
    AND payload::jsonb ->> 'from' = $2 AND payload::jsonb ->> 'to' <> $2
    AND id > $3)`
