package pgstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"go.kenn.io/kata/internal/db"
)

// AssignmentChangedAfter checks for interruptions to the claim or any project author rewrite.
func (s *Store) AssignmentChangedAfter(ctx context.Context, issueUID, owner string, eventID int64) (bool, error) {
	var changed bool
	err := s.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM events WHERE issue_uid = $1 AND id > $2
		  AND (type IN ('issue.assigned', 'issue.unassigned', 'issue.assignment_expired',
		                'issue.closed', 'issue.reopened', 'issue.moved')
		    OR (type = 'issue.updated' AND payload::jsonb ?| ARRAY['owner', 'status'])
		    OR (type IN ('issue.snapshot', '`+db.RepeatedImportEventType+`')
		        AND (payload::jsonb ->> 'owner' IS DISTINCT FROM $3
		             OR payload::jsonb ->> 'status' = 'closed')))
	) OR EXISTS (
		SELECT 1 FROM events
		WHERE project_id = (SELECT project_id FROM issues WHERE uid = $1)
		  AND id > $2 AND type = 'project.author_rewritten'
	)`, issueUID, eventID, owner).Scan(&changed)
	return changed, mapSQLError(err, nil)
}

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
			if binding.Enabled {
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
			}, issue, project, &p)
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
