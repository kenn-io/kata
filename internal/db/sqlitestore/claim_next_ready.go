package sqlitestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/crondb"
)

// ClaimNextReady selects and assigns one issue in the same transaction.
func (d *Store) ClaimNextReady(ctx context.Context, projectID int64, p db.ClaimNextReadyParams) (db.ClaimResult, error) {
	if p.TTL < 0 {
		return db.ClaimResult{}, fmt.Errorf("assignment timeout must not be negative")
	}
	var result db.ClaimResult
	err := d.withProjectAccessTx(ctx, func(tx *sql.Tx) error {
		if err := crondb.LockCronProject(ctx, tx, projectID); err != nil {
			return err
		}
		var err error
		result, err = d.claimNextReadyTx(ctx, tx, projectID, p)
		return err
	})
	if err != nil {
		return db.ClaimResult{}, err
	}
	return result, nil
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
		row := tx.QueryRowContext(ctx, nextClaimQuery, projectID, p.IdempotencyKey, p.IdempotencyFingerprint)
		replay, err := db.ReadNextClaim(row, func(uid string) (db.Issue, error) { return eventIssueByUID(ctx, tx, uid) })
		if err != nil || replay.ReplayFingerprint != "" {
			return replay, err
		}
	}
	return d.selectAndClaimTx(ctx, tx, projectID, p, hub)
}

func (d *Store) selectAndClaimTx(ctx context.Context, tx *sql.Tx, projectID int64, p db.ClaimNextReadyParams, hub bool) (db.ClaimResult, error) {
	return db.SelectReady(ctx, p, hub, func(limit int, filter db.ReadyIssuesFilter) ([]db.Issue, error) {
		return readyIssues(ctx, tx, projectID, limit, filter)
	}, func(id int64) (db.Issue, string, error) {
		return lookupIssueForEvent(ctx, tx, id)
	}, func(uid string, principal db.ClaimPrincipal, now time.Time) error {
		return checkClaimGateTx(ctx, tx, uid, principal, now)
	}, func(params db.ClaimOwnerParams, issue db.Issue, project string) (db.ClaimResult, error) {
		return d.claimOwnerTx(ctx, tx, params, issue, project)
	})
}

const nextClaimQuery = `SELECT issue_uid, actor, origin_instance_uid, json_extract(payload, '$.idempotency_fingerprint') FROM events WHERE project_id = $1 AND type = 'issue.assigned' AND json_extract(payload, '$.idempotency_key') = $2 ORDER BY (json_extract(payload, '$.idempotency_fingerprint') = $3) DESC NULLS LAST, id DESC LIMIT 1`
