package sqlitestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"go.kenn.io/kata/internal/db"
)

// ClaimNextReady selects and assigns one issue in the same transaction.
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

func nextClaimAuthority(ctx context.Context, tx *sql.Tx, projectID int64, principal db.ClaimPrincipal) (bool, error) {
	project, err := projectByIDTx(ctx, tx, projectID)
	if err != nil {
		return false, err
	}
	if project.DeletedAt != nil {
		return false, db.ErrNotFound
	}
	if err := db.CheckProjectAccessTransaction(ctx, tx, project.UID); err != nil {
		return false, err
	}
	binding, err := federationBindingByProject(ctx, tx, projectID)
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		return false, err
	}
	if binding.Enabled {
		if binding.Role != db.FederationRoleHub {
			if err := ensureProjectWritableTx(ctx, tx, projectID); err != nil {
				return false, err
			}
			return false, db.ErrFederatedSpokeUnsupported
		}
		if err := db.ValidateClaimPrincipal(principal); err != nil {
			return false, err
		}
	}

	return binding.Enabled, nil
}

func (d *Store) claimNextReadyTx(ctx context.Context, tx *sql.Tx, projectID int64, p db.ClaimNextReadyParams) (db.ClaimResult, error) {
	hub, err := nextClaimAuthority(ctx, tx, projectID, p.Principal)
	if err != nil {
		return db.ClaimResult{}, err
	}
	if p.IdempotencyKey != "" {
		row := tx.QueryRowContext(ctx, nextClaimQuery, projectID, p.IdempotencyKey)
		replay, err := db.ReadNextClaim(row, func(uid string) (db.Issue, error) { return eventIssueByUID(ctx, tx, uid) })
		if err != nil || replay.ReplayFingerprint != "" {
			return replay, err
		}
	}
	return d.selectAndClaimTx(ctx, tx, projectID, p, hub)
}

func (d *Store) selectAndClaimTx(ctx context.Context, tx *sql.Tx, projectID int64, p db.ClaimNextReadyParams, hub bool) (db.ClaimResult, error) {
	p.Now = db.ClaimNow(p.Now)
	filter := p.ReadyFilter(p.Now)
	var result db.ClaimResult
	err := db.SelectReady(ctx, func(limit int) ([]db.Issue, error) {
		return readyIssues(ctx, tx, projectID, limit, filter)
	}, func(candidate db.Issue) (bool, error) {
		// ReadyIssues hides expired ownership. Reload it for the expiry event.
		issue, name, err := lookupIssueForEvent(ctx, tx, candidate.ID)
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
		// Once writing starts, any failure must roll back the whole batch.
		result, err = d.claimOwnerTx(ctx, tx, db.ClaimOwnerParams{
			IssueID: issue.ID, Actor: p.Actor, IfUnowned: true, TTL: p.TTL, IdempotencyKey: p.IdempotencyKey, IdempotencyFingerprint: p.IdempotencyFingerprint, Now: p.Now,
		}, issue, name)
		return true, err
	})
	return result, err
}

const nextClaimQuery = `SELECT issue_uid, payload FROM events WHERE project_id = $1 AND type = 'issue.assigned' AND json_extract(payload, '$.idempotency_key') = $2 ORDER BY id DESC LIMIT 1`
