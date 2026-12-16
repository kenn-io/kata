package pgstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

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

	if p.IdempotencyKey != "" {
		receipt, err := db.ScanNextClaimReceipt(tx.QueryRowContext(ctx, nextClaimReceiptQuery, projectID, p.IdempotencyKey))
		if err != nil || receipt != nil {
			return db.ClaimResult{Receipt: receipt}, err
		}
	}
	result, err := s.selectAndClaimTx(ctx, tx, projectID, p, binding.Enabled)
	if err != nil || p.IdempotencyKey == "" {
		return result, err
	}
	payload, err := db.NextClaimPayload(p, result)
	if err != nil {
		return db.ClaimResult{}, err
	}
	_, err = s.insertEventTx(ctx, tx, eventInsert{
		ProjectID: project.ID, ProjectUID: project.UID, ProjectName: project.Name,
		Type: db.NextClaimResolved, Actor: p.Actor, Payload: payload,
	})
	return result, err
}

func (s *Store) selectAndClaimTx(ctx context.Context, tx *sql.Tx, projectID int64, p db.ClaimNextReadyParams, hub bool) (db.ClaimResult, error) {
	p.Now = db.ClaimNow(p.Now)
	p.Filter.At = p.Now
	p.Filter.PriorityFirst, p.Filter.Unowned, p.Filter.Owner = true, true, ""
	// Grow the due prefix only if other holders have leased every row so far.
	for seen, limit := 0, 1; ; seen, limit = limit, limit*2 {
		candidates, err := readyIssues(ctx, tx, projectID, limit, p.Filter)
		if err != nil {
			return db.ClaimResult{}, err
		}
		for i := seen; i < len(candidates); i++ {
			// Reload the stored owner that the ready view hides on expiry.
			issue, project, err := lockedIssueTx(ctx, tx, candidates[i].ID, false)
			if err != nil {
				return db.ClaimResult{}, err
			}
			if hub {
				err := checkClaimGateTx(ctx, tx, issue.UID, p.Principal, p.Now)
				if errors.Is(err, db.ErrClaimDenied) {
					continue
				}
				if err != nil {
					return db.ClaimResult{}, err
				}
			}
			// Any failure after expiry starts must abort the whole attempt.
			return s.claimOwnerTx(ctx, tx, db.ClaimOwnerParams{
				IssueID: issue.ID, Actor: p.Actor, IfUnowned: true, TTL: p.TTL, Now: p.Now,
			}, issue, project)
		}
		if len(candidates) < limit {
			return db.ClaimResult{}, nil
		}
	}
}

const nextClaimReceiptQuery = `SELECT e.actor, e.payload FROM events AS e
    WHERE e.project_id = $1 AND e.type = 'project.next_claim_resolved'
    AND left(e.payload::jsonb ->> 'idempotency_key', 256) = left($2::text, 256)
    AND e.payload::jsonb ->> 'idempotency_key' = $2
    ORDER BY e.id DESC LIMIT 1`
