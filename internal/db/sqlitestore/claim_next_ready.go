package sqlitestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"go.kenn.io/kata/internal/db"
)

// ClaimNextReady selects and assigns one issue under the same write lock.
func (d *Store) ClaimNextReady(ctx context.Context, projectID int64, p db.ClaimNextReadyParams) (db.ClaimResult, error) {
	if p.TTL < 0 {
		return db.ClaimResult{}, fmt.Errorf("assignment timeout must not be negative")
	}
	// An empty keyless read linearizes at its read snapshot. If it finds
	// work, start over under the writer lock, including authorization.
	if p.IdempotencyKey == "" {
		found, err := d.probeNextReady(ctx, projectID, p)
		if err != nil || !found {
			return db.ClaimResult{}, err
		}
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

func (d *Store) probeNextReady(ctx context.Context, projectID int64, p db.ClaimNextReadyParams) (bool, error) {
	tx, err := d.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, _, err := nextClaimAuthority(ctx, tx, projectID, p.Principal); err != nil {
		return false, err
	}
	rows, err := readyIssues(ctx, tx, projectID, 1, p.ReadyFilter(db.ClaimNow(p.Now)))
	return len(rows) > 0, err
}

func nextClaimAuthority(ctx context.Context, tx *sql.Tx, projectID int64, principal db.ClaimPrincipal) (db.Project, bool, error) {
	project, err := projectByIDTx(ctx, tx, projectID)
	if err != nil {
		return db.Project{}, false, err
	}
	if project.DeletedAt != nil {
		return db.Project{}, false, db.ErrNotFound
	}
	if err := db.CheckProjectAccessTransaction(ctx, tx, project.UID); err != nil {
		return db.Project{}, false, err
	}
	binding, err := federationBindingByProject(ctx, tx, projectID)
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		return db.Project{}, false, err
	}
	if binding.Enabled {
		if binding.Role != db.FederationRoleHub {
			if err := ensureProjectWritableTx(ctx, tx, projectID); err != nil {
				return db.Project{}, false, err
			}
			return db.Project{}, false, db.ErrFederatedSpokeUnsupported
		}
		if err := db.ValidateClaimPrincipal(principal); err != nil {
			return db.Project{}, false, err
		}
	}

	return project, binding.Enabled, nil
}

func (d *Store) claimNextReadyTx(ctx context.Context, tx *sql.Tx, projectID int64, p db.ClaimNextReadyParams) (db.ClaimResult, error) {
	project, hub, err := nextClaimAuthority(ctx, tx, projectID, p.Principal)
	if err != nil {
		return db.ClaimResult{}, err
	}
	var since string
	if p.IdempotencyKey != "" {
		// Receipts use the event clock, independent of the readiness cutoff.
		since = time.Now().UTC().Add(-db.IdempotencyWindow).Format(sqliteTimeFormat)
		row := tx.QueryRowContext(ctx, nextClaimReceiptQuery, projectID, p.IdempotencyKey, project.UID, since)
		replay, err := db.ReadNextClaimReplay(ctx, tx, row, nextClaimOwnerUnchangedQuery, func(uid string) (db.Issue, error) {
			return eventIssueByUID(ctx, tx, uid)
		})
		if err != nil || replay.Receipt != nil {
			return replay, err
		}
	}
	result, err := d.selectAndClaimTx(ctx, tx, projectID, p, hub)
	if err != nil || p.IdempotencyKey == "" {
		return result, err
	}
	payload, err := db.NextClaimPayload(project.UID, p, result)
	if err != nil {
		return db.ClaimResult{}, err
	}
	_, err = d.insertEventTx(ctx, tx, eventInsert{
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
			IssueID: issue.ID, Actor: p.Actor, IfUnowned: true, TTL: p.TTL, Now: p.Now,
		}, issue, name)
		return true, err
	})
	return result, err
}

// NextClaimAssignment reads the issue and assignment history in one snapshot.
func (d *Store) NextClaimAssignment(ctx context.Context, projectUID, issueUID, assignmentUID string) (db.ClaimResult, error) {
	tx, err := d.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return db.ClaimResult{}, err
	}
	defer func() { _ = tx.Rollback() }()
	return db.ReadNextClaimAssignment(ctx, tx, projectUID, issueUID, assignmentUID, nextClaimOwnerUnchangedQuery, func(uid string) (db.Issue, error) {
		return eventIssueByUID(ctx, tx, uid)
	})
}

// Match only known empty receipts. Unknown versions must reach the decoder.
const emptyNextClaim = `json_extract(payload, '$.version') = 1
    AND json_type(payload, '$.issue_uid') IS NULL AND json_type(payload, '$.assignment_event_uid') IS NULL`

const expiredNextClaims = `SELECT id FROM events AS e
    WHERE project_id = $1 AND type = 'project.next_claim_resolved' AND ` + emptyNextClaim + `
    AND created_at < $2 ORDER BY created_at, id LIMIT $3`

const pruneNextClaimReceipts = `DELETE FROM events WHERE id IN (` + expiredNextClaims + `)`

const nextClaimReceiptQuery = `SELECT e.payload, e.actor, e.origin_instance_uid FROM events AS e
    WHERE e.project_id = $1 AND e.type = 'project.next_claim_resolved'
    AND json_extract(e.payload, '$.idempotency_key') = $2
    AND json_extract(e.payload, '$.project_uid') = $3
    AND (e.created_at >= $4 OR (` + emptyNextClaim + `) IS NOT TRUE)
    ORDER BY e.id DESC LIMIT 1`

const nextClaimOwnerUnchangedQuery = `SELECT NOT EXISTS (
    SELECT 1 FROM events AS e WHERE type = 'project.author_rewritten'
    AND json_extract(payload, '$.project_uid') = $1
    AND json_extract(payload, '$.from') = $2 AND json_extract(payload, '$.to') <> $2
    AND id > $3)`
