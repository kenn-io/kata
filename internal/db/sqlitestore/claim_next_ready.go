package sqlitestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"go.kenn.io/kata/internal/db"
)

// AssignmentChangedAfter checks for interruptions to the claim or any project author rewrite.
func (d *Store) AssignmentChangedAfter(ctx context.Context, issueUID, owner string, eventID int64) (bool, error) {
	var changed bool
	err := d.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM events WHERE issue_uid = $1 AND id > $2
		  AND (type IN ('issue.assigned', 'issue.unassigned', 'issue.assignment_expired',
		                'issue.closed', 'issue.reopened', 'issue.moved')
		    OR (type = 'issue.updated' AND (json_type(payload, '$.owner') IS NOT NULL
		                               OR json_type(payload, '$.status') IS NOT NULL))
		    OR (type IN ('issue.snapshot', '`+db.RepeatedImportEventType+`')
		        AND (json_extract(payload, '$.owner') IS DISTINCT FROM $3
		             OR json_extract(payload, '$.status') = 'closed')))
	) OR EXISTS (
		SELECT 1 FROM events
		WHERE project_id = (SELECT project_id FROM issues WHERE uid = $1)
		  AND id > $2 AND type = 'project.author_rewritten'
	)`, issueUID, eventID, owner).Scan(&changed)
	return changed, err
}

// ClaimNextReady selects and assigns one issue under the same write lock.
func (d *Store) ClaimNextReady(ctx context.Context, projectID int64, p db.ClaimNextReadyParams) (db.ClaimResult, error) {
	if p.TTL < 0 {
		return db.ClaimResult{}, fmt.Errorf("assignment timeout must not be negative")
	}
	return retryWrite1(ctx, d, func() (db.ClaimResult, error) {
		tx, err := d.BeginTx(ctx, nil)
		if err != nil {
			return db.ClaimResult{}, err
		}
		defer func() { _ = tx.Rollback() }()
		// Acquire the writer before reading readiness or the federation binding.
		if _, err := tx.ExecContext(ctx, `UPDATE projects SET id=id WHERE id=$1`, projectID); err != nil {
			return db.ClaimResult{}, err
		}
		result, err := d.claimNextReadyTx(ctx, tx, projectID, p)
		if err != nil {
			return db.ClaimResult{}, err
		}
		if err := tx.Commit(); err != nil {
			return db.ClaimResult{}, err
		}
		return result, nil
	})
}

func (d *Store) claimNextReadyTx(ctx context.Context, tx *sql.Tx, projectID int64, p db.ClaimNextReadyParams) (db.ClaimResult, error) {
	project, err := projectByIDTx(ctx, tx, projectID)
	if err != nil {
		return db.ClaimResult{}, err
	}
	if project.DeletedAt != nil {
		return db.ClaimResult{}, db.ErrNotFound
	}
	if err := db.CheckProjectAccessTransaction(ctx, tx, project.UID); err != nil {
		return db.ClaimResult{}, err
	}
	binding, err := federationBindingByProject(ctx, tx, projectID)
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
	// Normally only one due row is needed. Grow the prefix only when
	// another holder's lease excludes every candidate seen so far.
	for seen, limit := 0, 1; ; seen, limit = limit, limit*2 {
		candidates, err := readyIssues(ctx, tx, projectID, limit, p.Filter)
		if err != nil {
			return db.ClaimResult{}, err
		}
		for _, candidate := range candidates[seen:] {
			// ReadyIssues hides expired ownership. Reload it for the expiry event.
			issue, name, err := lookupIssueForEvent(ctx, tx, candidate.ID)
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
			// Once writing starts, any failure must roll back the whole batch.
			return d.claimOwnerTx(ctx, tx, db.ClaimOwnerParams{
				IssueID: issue.ID, Actor: p.Actor, IfUnowned: true, TTL: p.TTL, Now: p.Now,
			}, issue, name, &p)
		}
		if len(candidates) < limit {
			return db.ClaimResult{}, nil
		}
	}
}

const nextClaimReceiptQuery = `SELECT e.actor, e.payload FROM events AS e
    WHERE e.project_id = $1 AND e.type = 'project.next_claim_resolved'
    AND json_extract(e.payload, '$.idempotency_key') = $2
    ORDER BY e.id DESC LIMIT 1`
