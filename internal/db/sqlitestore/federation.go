package sqlitestore

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/url"
	"slices"
	"strings"
	"time"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/crondb"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/db/mcpevent"
	"go.kenn.io/kata/internal/shortid"
	katauid "go.kenn.io/kata/internal/uid"
)

// ListFederationBindings returns every configured federation binding ordered by
// local project id. A fresh non-federated database returns an empty non-nil
// slice.
func (d *Store) ListFederationBindings(ctx context.Context) ([]db.FederationBinding, error) {
	rows, err := d.QueryContext(ctx, federationBindingSelect+` ORDER BY project_id ASC`)
	if err != nil {
		return nil, fmt.Errorf("list federation bindings: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []db.FederationBinding{}
	for rows.Next() {
		b, err := scanFederationBinding(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// FederationBindingByProject returns the binding for one local project.
func (d *Store) FederationBindingByProject(ctx context.Context, projectID int64) (db.FederationBinding, error) {
	return federationBindingByProject(ctx, d, projectID)
}

// RebindFederationBinding conditionally updates one spoke endpoint without
// rewriting its cursor, push, actor, identity, or sync fields.
func (d *Store) RebindFederationBinding(
	ctx context.Context,
	p db.RebindFederationBindingParams,
) (db.FederationBinding, error) {
	return retryWrite1(ctx, d, func() (db.FederationBinding, error) {
		return d.rebindFederationBinding(ctx, p)
	})
}

func (d *Store) rebindFederationBinding(
	ctx context.Context,
	p db.RebindFederationBindingParams,
) (db.FederationBinding, error) {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return db.FederationBinding{}, err
	}
	defer func() { _ = tx.Rollback() }()

	if err := crondb.LockCronProject(ctx, tx, p.ProjectID); err != nil {
		return db.FederationBinding{}, err
	}
	current, err := federationBindingByProject(ctx, tx, p.ProjectID)
	if err != nil {
		return db.FederationBinding{}, err
	}
	if current.Role != db.FederationRoleSpoke {
		return db.FederationBinding{}, db.ErrFederationNotSpoke
	}
	if current.HubProjectID != p.HubProjectID || current.HubProjectUID != p.HubProjectUID {
		return db.FederationBinding{}, db.ErrFederationRebindConflict
	}
	converged := current.HubURL == p.TargetHubURL && !current.AllowInsecure
	if !converged && (current.HubURL != p.ExpectedHubURL || current.AllowInsecure != p.ExpectedAllowInsecure) {
		return db.FederationBinding{}, db.ErrFederationRebindConflict
	}
	if converged {
		if err := tx.Commit(); err != nil {
			return db.FederationBinding{}, err
		}
		return current, nil
	}
	allowInsecure := 0
	if p.ExpectedAllowInsecure {
		allowInsecure = 1
	}
	result, err := tx.ExecContext(ctx, `
		UPDATE federation_bindings
		   SET hub_url = ?,
		       allow_insecure = 0,
		       updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		 WHERE project_id = ?
		   AND role = ?
		   AND hub_project_id = ?
		   AND hub_project_uid = ?
		   AND hub_url = ?
		   AND allow_insecure = ?`,
		p.TargetHubURL, p.ProjectID, string(db.FederationRoleSpoke),
		p.HubProjectID, p.HubProjectUID, p.ExpectedHubURL, allowInsecure)
	if err != nil {
		return db.FederationBinding{}, fmt.Errorf("rebind federation binding: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return db.FederationBinding{}, err
	}
	if count == 0 {
		return db.FederationBinding{}, db.ErrFederationRebindConflict
	}
	rebound, err := federationBindingByProject(ctx, tx, p.ProjectID)
	if err != nil {
		return db.FederationBinding{}, err
	}
	if err := tx.Commit(); err != nil {
		return db.FederationBinding{}, err
	}
	return rebound, nil
}

// FederationSyncStatusByProject returns the stored sync status for one local
// federation project.
func (d *Store) FederationSyncStatusByProject(ctx context.Context, projectID int64) (db.FederationSyncStatus, error) {
	return scanFederationSyncStatus(d.QueryRowContext(ctx, `
		SELECT project_id, last_pull_started_at, last_pull_success_at,
		       last_push_started_at, last_push_success_at,
		       last_error_at, last_error, last_reset_at
		  FROM federation_sync_status
		 WHERE project_id = ?`, projectID))
}

// RecordFederationSyncPullStarted records the start after any held-poll success.
func (d *Store) RecordFederationSyncPullStarted(ctx context.Context, projectID int64, at time.Time) error {
	return d.RetryTransient(ctx, func() error {
		_, err := d.ExecContext(ctx, `INSERT INTO federation_sync_status(project_id,last_pull_started_at)
SELECT ?,? WHERE EXISTS(SELECT 1 FROM federation_bindings WHERE project_id=?)
ON CONFLICT(project_id) DO UPDATE SET last_pull_started_at=MAX(excluded.last_pull_started_at,
COALESCE(strftime('%Y-%m-%dT%H:%M:%fZ',last_pull_started_at,'+0.001 seconds'),excluded.last_pull_started_at),
COALESCE(strftime('%Y-%m-%dT%H:%M:%fZ',last_pull_success_at,'+0.001 seconds'),excluded.last_pull_started_at))`, projectID, at.UTC().Format(sqliteTimeFormat), projectID)
		return err
	})
}

// RecordFederationSyncPullSuccess records that a pull attempt completed.
func (d *Store) RecordFederationSyncPullSuccess(ctx context.Context, projectID int64, at time.Time) error {
	return d.upsertFederationSyncTime(ctx, projectID, "last_pull_success_at", at)
}

// RecordFederationHeldPullSuccess records an idle poll without hiding an unfinished pull.
func (d *Store) RecordFederationHeldPullSuccess(ctx context.Context, projectID int64, at time.Time) error {
	completion, complete := db.FederationBaselineComplete(ctx)
	if !complete {
		return d.RetryTransient(ctx, func() error {
			_, err := d.ExecContext(ctx, `INSERT INTO federation_sync_status(project_id, last_pull_success_at)
				SELECT ?, ? WHERE EXISTS (SELECT 1 FROM federation_bindings WHERE project_id = ?)
				ON CONFLICT(project_id) DO UPDATE SET last_pull_success_at = excluded.last_pull_success_at
				WHERE (last_pull_started_at IS NULL OR (last_pull_success_at IS NOT NULL AND last_pull_started_at <= last_pull_success_at))
				AND (last_pull_success_at IS NULL OR last_pull_success_at < excluded.last_pull_success_at)`, projectID, at.UTC().Format(sqliteTimeFormat), projectID)
			return err
		})
	}
	return d.RetryTransient(ctx, func() error {
		tx, err := d.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		if _, err := tx.ExecContext(ctx, `INSERT INTO federation_sync_status(project_id, last_pull_success_at)
			SELECT ?, ? WHERE EXISTS (SELECT 1 FROM federation_bindings WHERE project_id = ?)
			ON CONFLICT(project_id) DO UPDATE SET last_pull_success_at = excluded.last_pull_success_at
			WHERE (last_pull_started_at IS NULL OR (last_pull_success_at IS NOT NULL AND last_pull_started_at <= last_pull_success_at))
			AND (last_pull_success_at IS NULL OR last_pull_success_at < excluded.last_pull_success_at)`, projectID, at.UTC().Format(sqliteTimeFormat), projectID); err != nil {
			return err
		}
		var currentHorizon, currentGeneration, currentCursor int64
		err = tx.QueryRowContext(ctx,
			`SELECT replay_horizon_event_id, replay_generation, pull_cursor_event_id FROM federation_bindings WHERE project_id = ?`,
			projectID).Scan(&currentHorizon, &currentGeneration, &currentCursor)
		if errors.Is(err, sql.ErrNoRows) {
			return tx.Commit()
		}
		if err != nil {
			return err
		}
		if currentHorizon == completion.ReplayHorizonEventID && currentGeneration == completion.ReplayGeneration && (!completion.RequireCursorMatch || currentCursor == completion.ExpectedCursor) {
			var interrupted bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
				SELECT 1 FROM federation_sync_status
				 WHERE project_id = ?
				   AND last_pull_started_at IS NOT NULL
				   AND (last_pull_success_at IS NULL OR last_pull_started_at > last_pull_success_at)
			)`, projectID).Scan(&interrupted); err != nil {
				return err
			}
			if !interrupted {
				if err := feddb.CompleteFederationImportMappings(ctx, tx, projectID); err != nil {
					return err
				}
			}
		}
		return tx.Commit()
	})
}

// RecordFederationSyncPushStarted records that outbound federation work began.
func (d *Store) RecordFederationSyncPushStarted(ctx context.Context, projectID int64, at time.Time) error {
	return d.upsertFederationSyncTime(ctx, projectID, "last_push_started_at", at)
}

// RecordFederationSyncPushSuccess records that outbound federation work completed.
func (d *Store) RecordFederationSyncPushSuccess(ctx context.Context, projectID int64, at time.Time) error {
	return d.upsertFederationSyncTime(ctx, projectID, "last_push_success_at", at)
}

// RecordFederationSyncReset records that a reset completed.
func (d *Store) RecordFederationSyncReset(ctx context.Context, projectID int64, at time.Time) error {
	return d.upsertFederationSyncTime(ctx, projectID, "last_reset_at", at)
}

// RecordFederationSyncError records the latest federation sync error.
func (d *Store) RecordFederationSyncError(ctx context.Context, projectID int64, syncErr error, at time.Time) error {
	msg := ""
	if syncErr != nil {
		msg = syncErr.Error()
	}
	return d.RetryTransient(ctx, func() error {
		_, err := d.ExecContext(ctx, `
			INSERT INTO federation_sync_status(project_id, last_error_at, last_error)
			SELECT ?, ?, ?
			WHERE EXISTS (SELECT 1 FROM federation_bindings WHERE project_id = ?)
			ON CONFLICT(project_id) DO UPDATE SET
				last_error_at = excluded.last_error_at,
				last_error = excluded.last_error`,
			projectID, at.UTC().Format(sqliteTimeFormat), msg, projectID)
		if err != nil {
			return fmt.Errorf("record federation sync error: %w", err)
		}
		return nil
	})
}

// ClearFederationSyncError clears the project-level sync error after the whole
// per-binding runner pass succeeds.
func (d *Store) ClearFederationSyncError(ctx context.Context, projectID int64) error {
	return d.RetryTransient(ctx, func() error {
		_, err := d.ExecContext(ctx, `
			INSERT INTO federation_sync_status(project_id, last_error_at, last_error)
			SELECT ?, NULL, NULL
			WHERE EXISTS (SELECT 1 FROM federation_bindings WHERE project_id = ?)
			ON CONFLICT(project_id) DO UPDATE SET
				last_error_at = NULL,
				last_error = NULL`, projectID, projectID)
		if err != nil {
			return fmt.Errorf("clear federation sync error: %w", err)
		}
		return nil
	})
}

// RecordFederationQuarantine creates or returns the active quarantine that
// starts at one event. A direct spoke can hold several refused groups at once.
// A relay delivers in order, so its first active quarantine in a direction
// stands for everything after it, and a second failure returns that one. Like
// the sync-status writers, it no-ops (zero quarantine, nil error) when the
// project has no federation binding: an in-flight sync pass that loaded the
// binding before a leave must not recreate quarantine state for a standalone
// or archived project.
func (d *Store) RecordFederationQuarantine(
	ctx context.Context,
	p db.RecordFederationQuarantineParams,
) (db.FederationQuarantine, error) {
	return retryWrite1(ctx, d, func() (db.FederationQuarantine, error) {
		return d.recordFederationQuarantine(ctx, p)
	})
}

func (d *Store) recordFederationQuarantine(
	ctx context.Context,
	p db.RecordFederationQuarantineParams,
) (db.FederationQuarantine, error) {
	if err := validateFederationQuarantine(p); err != nil {
		return db.FederationQuarantine{}, err
	}
	eventUIDs, err := json.Marshal(p.EventUIDs)
	if err != nil {
		return db.FederationQuarantine{}, fmt.Errorf("encode federation quarantine event uids: %w", err)
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return db.FederationQuarantine{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if p.RelayBindingUID != "" {
		if err := lockProjectAccess(ctx, tx); err != nil {
			return db.FederationQuarantine{}, err
		}
		grant, err := d.upstreamRelayGrantTx(ctx, tx, p.RelayBindingUID)
		if err != nil {
			return db.FederationQuarantine{}, err
		}
		if grant.ProjectID == nil || *grant.ProjectID != p.ProjectID || grant.RelayResetEpoch != p.RelayResetEpoch {
			return db.FederationQuarantine{}, db.ErrNotFound
		}
		active, err := activeFederationQuarantine(ctx, tx, p.ProjectID, p.Direction)
		if !errors.Is(err, db.ErrNotFound) {
			return active, err
		}
	}

	_, err = tx.ExecContext(ctx, `
		INSERT INTO federation_quarantine(
			project_id, direction, first_event_id, last_event_id, event_uids, error, created_at
		)
		SELECT ?, ?, ?, ?, ?, ?, ?
		WHERE EXISTS (SELECT 1 FROM federation_bindings WHERE project_id = ?)
		ON CONFLICT(project_id, direction, first_event_id) WHERE skipped_at IS NULL DO NOTHING`,
		p.ProjectID, string(p.Direction), p.FirstEventID, p.LastEventID, string(eventUIDs),
		p.Error, p.CreatedAt.UTC().Format(sqliteTimeFormat), p.ProjectID)
	if err != nil {
		return db.FederationQuarantine{}, fmt.Errorf("record federation quarantine: %w", err)
	}
	quarantine, err := scanFederationQuarantine(tx.QueryRowContext(ctx,
		federationQuarantineSelect+` WHERE project_id = ? AND direction = ? AND first_event_id = ? AND skipped_at IS NULL`,
		p.ProjectID, string(p.Direction), p.FirstEventID))
	if errors.Is(err, db.ErrNotFound) {
		// The guarded insert no-opped: no binding row, so leave already tore
		// this project down (or it was never federated). Surface the no-op,
		// not an error — the in-flight pass has nothing left to quarantine.
		if commitErr := tx.Commit(); commitErr != nil {
			return db.FederationQuarantine{}, commitErr
		}
		return db.FederationQuarantine{}, nil
	}
	if err != nil {
		return db.FederationQuarantine{}, err
	}
	if err := tx.Commit(); err != nil {
		return db.FederationQuarantine{}, err
	}
	return quarantine, nil
}

// ActiveFederationQuarantine returns the oldest unresolved quarantine for one
// project/direction.
func (d *Store) ActiveFederationQuarantine(
	ctx context.Context,
	projectID int64,
	direction db.FederationQuarantineDirection,
) (db.FederationQuarantine, error) {
	return activeFederationQuarantine(ctx, d, projectID, direction)
}

func activeFederationQuarantine(
	ctx context.Context,
	q sqlReader,
	projectID int64,
	direction db.FederationQuarantineDirection,
) (db.FederationQuarantine, error) {
	return scanFederationQuarantine(q.QueryRowContext(ctx,
		federationQuarantineSelect+` WHERE project_id = ? AND direction = ? AND skipped_at IS NULL ORDER BY id ASC LIMIT 1`,
		projectID, string(direction)))
}

// ActiveFederationQuarantinesByProject returns all unresolved quarantines for
// one project.
func (d *Store) ActiveFederationQuarantinesByProject(ctx context.Context, projectID int64) ([]db.FederationQuarantine, error) {
	rows, err := d.QueryContext(ctx,
		federationQuarantineSelect+` WHERE project_id = ? AND skipped_at IS NULL ORDER BY id ASC`, projectID)
	if err != nil {
		return nil, fmt.Errorf("list active federation quarantines: %w", err)
	}
	defer func() { _ = rows.Close() }()
	return scanFederationQuarantines(rows)
}

// CountActiveFederationEnrollments returns the number of non-revoked
// federation_enrollments rows visible to projectID: project-specific
// enrollments (project_id = projectID) plus globally-scoped ones (project_id
// IS NULL). The Hub-role guard stays in the caller — this method is a raw
// count.
func (d *Store) CountActiveFederationEnrollments(ctx context.Context, projectID int64) (int64, error) {
	var count int64
	if err := d.QueryRowContext(ctx, `
		SELECT COUNT(*)
		  FROM federation_enrollments
		 WHERE revoked_at IS NULL
		   AND (project_id = ? OR project_id IS NULL)`,
		projectID).Scan(&count); err != nil {
		return 0, fmt.Errorf("count federation enrollments: %w", err)
	}
	return count, nil
}

// SkipFederationQuarantine marks a quarantine skipped and resolves exactly the
// events it lists. Push quarantine skip never deletes local events; it only
// records that the operator gave up sending them. The cursor then passes the
// resolved prefix, so an earlier event that still waits is not passed over.
func (d *Store) SkipFederationQuarantine(ctx context.Context, p db.SkipFederationQuarantineParams) (db.FederationQuarantine, error) {
	return retryWrite1(ctx, d, func() (db.FederationQuarantine, error) {
		return d.skipFederationQuarantine(ctx, p)
	})
}

func (d *Store) skipFederationQuarantine(ctx context.Context, p db.SkipFederationQuarantineParams) (db.FederationQuarantine, error) {
	actor := strings.TrimSpace(p.Actor)
	if actor == "" {
		return db.FederationQuarantine{}, fmt.Errorf("skip federation quarantine: actor is required")
	}
	now := p.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return db.FederationQuarantine{}, fmt.Errorf("begin skip federation quarantine: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	relay, err := d.quarantineRelayBindingTx(ctx, tx, p.ProjectID)
	if err != nil {
		return db.FederationQuarantine{}, err
	}
	q, err := scanFederationQuarantine(tx.QueryRowContext(ctx,
		federationQuarantineSelect+` WHERE id = ? AND project_id = ? AND skipped_at IS NULL`,
		p.ID, p.ProjectID))
	if err != nil {
		return db.FederationQuarantine{}, err
	}
	if relay {
		return db.FederationQuarantine{}, db.ErrRelayQuarantineSkipUnsupported
	}
	switch q.Direction {
	case db.FederationQuarantineDirectionPush:
		if err := db.RecordFederationAcknowledgedEvents(ctx, tx, q.ProjectID, q.EventUIDs); err != nil {
			return db.FederationQuarantine{}, fmt.Errorf("resolve skipped quarantine events: %w", err)
		}
		if err := db.FoldFederationAcknowledgedEvents(ctx, tx, q.ProjectID, d.InstanceUID()); err != nil {
			return db.FederationQuarantine{}, fmt.Errorf("advance quarantine push cursor: %w", err)
		}
	default:
		return db.FederationQuarantine{}, fmt.Errorf("skip federation quarantine: unsupported direction %q", q.Direction)
	}
	reason := strings.TrimSpace(p.Reason)
	if _, err := tx.ExecContext(ctx, `
		UPDATE federation_quarantine
		   SET skipped_at = ?, skipped_by = ?, skip_reason = ?
		 WHERE id = ?
		   AND project_id = ?
		   AND skipped_at IS NULL`,
		now.UTC().Format(sqliteTimeFormat), actor, reason, p.ID, p.ProjectID); err != nil {
		return db.FederationQuarantine{}, fmt.Errorf("mark federation quarantine skipped: %w", err)
	}
	updated, err := scanFederationQuarantine(tx.QueryRowContext(ctx,
		federationQuarantineSelect+` WHERE id = ? AND project_id = ?`, p.ID, p.ProjectID))
	if err != nil {
		return db.FederationQuarantine{}, err
	}
	if err := tx.Commit(); err != nil {
		return db.FederationQuarantine{}, fmt.Errorf("commit skip federation quarantine: %w", err)
	}
	return updated, nil
}

// RetryFederationQuarantine marks a legacy push or negotiated relay quarantine
// resolved without advancing cursors. The same retained events will be sent
// again on the next sync. The existing skipped_* columns are the physical
// resolved marker until a future schema adds explicit resolution columns.
func (d *Store) RetryFederationQuarantine(ctx context.Context, p db.RetryFederationQuarantineParams) (db.FederationQuarantine, error) {
	return retryWrite1(ctx, d, func() (db.FederationQuarantine, error) {
		return d.retryFederationQuarantine(ctx, p)
	})
}

func (d *Store) retryFederationQuarantine(ctx context.Context, p db.RetryFederationQuarantineParams) (db.FederationQuarantine, error) {
	actor := strings.TrimSpace(p.Actor)
	if actor == "" {
		return db.FederationQuarantine{}, fmt.Errorf("retry federation quarantine: actor is required")
	}
	now := p.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return db.FederationQuarantine{}, fmt.Errorf("begin retry federation quarantine: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	relay, err := d.quarantineRelayBindingTx(ctx, tx, p.ProjectID)
	if err != nil {
		return db.FederationQuarantine{}, err
	}
	q, err := scanFederationQuarantine(tx.QueryRowContext(ctx,
		federationQuarantineSelect+` WHERE id = ? AND project_id = ? AND skipped_at IS NULL`,
		p.ID, p.ProjectID))
	if err != nil {
		return db.FederationQuarantine{}, err
	}
	if q.Direction != db.FederationQuarantineDirectionPush && !relay {
		return db.FederationQuarantine{}, fmt.Errorf("%w: %s", db.ErrFederationQuarantineRetryUnsupportedDirection, q.Direction)
	}
	reason := strings.TrimSpace(p.Reason)
	if reason == "" {
		reason = "operator requested retry"
	}
	reason = "retry: " + reason
	if _, err := tx.ExecContext(ctx, `
		UPDATE federation_quarantine
		   SET skipped_at = ?, skipped_by = ?, skip_reason = ?
		 WHERE id = ?
		   AND project_id = ?
		   AND skipped_at IS NULL`,
		now.UTC().Format(sqliteTimeFormat), actor, reason, p.ID, p.ProjectID); err != nil {
		return db.FederationQuarantine{}, fmt.Errorf("mark federation quarantine retried: %w", err)
	}
	updated, err := scanFederationQuarantine(tx.QueryRowContext(ctx,
		federationQuarantineSelect+` WHERE id = ? AND project_id = ?`, p.ID, p.ProjectID))
	if err != nil {
		return db.FederationQuarantine{}, err
	}
	if err := tx.Commit(); err != nil {
		return db.FederationQuarantine{}, fmt.Errorf("commit retry federation quarantine: %w", err)
	}
	return updated, nil
}

func (d *Store) upsertFederationSyncTime(ctx context.Context, projectID int64, column string, at time.Time) error {
	switch column {
	case "last_pull_started_at", "last_pull_success_at",
		"last_push_started_at", "last_push_success_at", "last_reset_at":
	default:
		return fmt.Errorf("unsupported federation sync status column %q", column)
	}
	return d.RetryTransient(ctx, func() error {
		_, err := d.ExecContext(ctx, fmt.Sprintf(`
			INSERT INTO federation_sync_status(project_id, %s)
			SELECT ?, ?
			WHERE EXISTS (SELECT 1 FROM federation_bindings WHERE project_id = ?)
			ON CONFLICT(project_id) DO UPDATE SET
				%s = excluded.%s`, column, column, column),
			projectID, at.UTC().Format(sqliteTimeFormat), projectID)
		if err != nil {
			return fmt.Errorf("record federation sync %s: %w", column, err)
		}
		return nil
	})
}

// UpsertFederationBinding inserts or replaces one local federation binding.
func (d *Store) UpsertFederationBinding(ctx context.Context, b db.FederationBinding) (db.FederationBinding, error) {
	return retryWrite1(ctx, d, func() (db.FederationBinding, error) {
		return d.upsertFederationBinding(ctx, b)
	})
}

func (d *Store) upsertFederationBinding(ctx context.Context, b db.FederationBinding) (db.FederationBinding, error) {
	enabled := 0
	if b.Enabled {
		enabled = 1
	}
	pushEnabled := 0
	if b.PushEnabled {
		pushEnabled = 1
	}
	actor := strings.TrimSpace(b.Actor)
	if b.Role == db.FederationRoleSpoke && b.PushEnabled && actor == "" {
		return db.FederationBinding{}, fmt.Errorf("push-enabled federation spoke binding requires actor")
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return db.FederationBinding{}, err
	}
	defer func() { _ = tx.Rollback() }()

	if b.Role == db.FederationRoleSpoke {
		if err := publications.EnsureNoPending(ctx, tx, b.ProjectID, 0); err != nil {
			return db.FederationBinding{}, err
		}
		if err := rejectIssueSyncedFederationProject(ctx, tx, b.ProjectID); err != nil {
			return db.FederationBinding{}, err
		}
		if b.Enabled && !b.PushEnabled {
			if err := rejectExternalRootFederationProject(ctx, tx, b.ProjectID); err != nil {
				return db.FederationBinding{}, err
			}
		}
	}
	previous, err := federationBindingTransitionState(ctx, tx, b.ProjectID)
	if err != nil {
		return db.FederationBinding{}, err
	}
	if err := feddb.CheckRelayBindingUpdate(previous, b); err != nil {
		return db.FederationBinding{}, err
	}
	joining := previous == nil && b.Role == db.FederationRoleSpoke
	if joining {
		if err := db.PreparePrivateIssuesForShare(ctx, tx, b.ProjectID, true, d.privateIssueWriter(ctx, tx)); err != nil {
			return db.FederationBinding{}, err
		}
	}
	if b.PushEnabled && b.Enabled && b.RelayConfig == nil {
		var prior int64
		if previous != nil {
			prior = previous.PushCursorEventID
		}
		b.PushCursorEventID, err = db.RestoreFederationPushCursor(ctx, tx, b.ProjectID, b.PushCursorEventID, prior)
		if err != nil {
			return db.FederationBinding{}, err
		}
	}
	allowInsecure := 0
	if b.AllowInsecure {
		allowInsecure = 1
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO federation_bindings(
			project_id, role, hub_url, hub_project_id, hub_project_uid,
			replay_horizon_event_id, pull_cursor_event_id, push_enabled,
			push_cursor_event_id, bound_actor, allow_insecure, enabled
		)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(project_id) DO UPDATE SET
			role = excluded.role,
			hub_url = excluded.hub_url,
			hub_project_id = excluded.hub_project_id,
			hub_project_uid = excluded.hub_project_uid,
			replay_horizon_event_id = excluded.replay_horizon_event_id,
			pull_cursor_event_id = excluded.pull_cursor_event_id,
			push_enabled = excluded.push_enabled,
			push_cursor_event_id = excluded.push_cursor_event_id,
			bound_actor = excluded.bound_actor,
			allow_insecure = excluded.allow_insecure,
			enabled = excluded.enabled,
			updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')`,
		b.ProjectID, string(b.Role), b.HubURL, b.HubProjectID, b.HubProjectUID,
		b.ReplayHorizonEventID, b.PullCursorEventID, pushEnabled, b.PushCursorEventID,
		actor, allowInsecure, enabled)
	if err != nil {
		return db.FederationBinding{}, fmt.Errorf("upsert federation binding: %w", err)
	}
	binding, err := federationBindingByProject(ctx, tx, b.ProjectID)
	if err != nil {
		return db.FederationBinding{}, err
	}
	if err := reconcileFederationBindingTransitionLinks(ctx, tx, previous, binding); err != nil {
		return db.FederationBinding{}, err
	}
	if joining {
		returned, err := db.ReturnedPrivateIssues(ctx, tx, b.ProjectID)
		if err != nil {
			return db.FederationBinding{}, err
		}
		if len(returned) > 0 {
			// The rebuild changes visible rows without an event of its own, so
			// move every reader's cursor past the old state.
			project, err := scanProject(tx.QueryRowContext(ctx, projectSelect+` WHERE id = ?`, b.ProjectID))
			if err != nil {
				return db.FederationBinding{}, err
			}
			reset, err := d.insertEventTx(ctx, tx, eventInsert{
				ProjectID: project.ID, ProjectUID: project.UID, ProjectName: project.Name,
				Type: db.ProjectScopeResetEventType, Actor: "system", Payload: "{}", SkipRelay: true,
			})
			if err != nil {
				return db.FederationBinding{}, err
			}
			if err := feddb.RecordFederationProjectUIReset(ctx, tx, project, reset.ID); err != nil {
				return db.FederationBinding{}, err
			}
			if err := d.materializeFederatedProjectScopedTx(ctx, tx, b.ProjectID, federatedMaterializeOptions{issueScope: returned, reconcileLinks: true}); err != nil {
				return db.FederationBinding{}, err
			}
		}
	}
	if !db.PreserveFederationLeaveFenceOnStop(previous, b) {
		if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key=? || (SELECT uid FROM projects WHERE id=?)`, db.FederationLeaveFencePrefix, b.ProjectID); err != nil {
			return db.FederationBinding{}, err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key=? || (SELECT uid FROM projects WHERE id=? AND deleted_at IS NULL)`, db.FederationRetainedProjectPrefix, b.ProjectID); err != nil {
		return db.FederationBinding{}, err
	}
	if err := tx.Commit(); err != nil {
		return db.FederationBinding{}, err
	}
	return binding, nil
}

func rejectExternalRootFederationProject(ctx context.Context, tx *sql.Tx, projectID int64) error {
	var bindingID int64
	err := tx.QueryRowContext(ctx, `SELECT id FROM external_root_bindings
WHERE project_id=? AND active=1 LIMIT 1`, projectID).Scan(&bindingID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check external root federation ownership: %w", err)
	}
	return db.ErrExternalRootFederationConflict
}

// LocallyMovedIssues lists issues that syncing leaves in another local project.
func (d *Store) LocallyMovedIssues(ctx context.Context, projectID int64) ([]db.LocallyMovedIssue, error) {
	tx, err := d.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	return db.ListLocallyMovedIssues(ctx, tx, projectID)
}

// LeaveFederationReplica detaches a spoke project: it deletes the binding,
// sync-status, and quarantine rows and clears claim projection state in one
// transaction, returning the project UID for credential cleanup. It is
// idempotent: a project with no binding returns a zero-role result and no
// error. A hub binding returns db.ErrFederationNotSpoke.
func (d *Store) LeaveFederationReplica(ctx context.Context, projectID int64) (db.LeaveFederationResult, error) {
	return retryWrite1(ctx, d, func() (db.LeaveFederationResult, error) {
		return d.leaveFederationReplica(ctx, projectID, false)
	})
}

// DetachRelayReplicaLocally is LeaveFederationReplica for a relay whose hub
// is gone: it discards the binding's undeliverable hop state instead of
// waiting for delivery. See db.RelayLocalDetacher.
func (d *Store) DetachRelayReplicaLocally(ctx context.Context, projectID int64) (db.LeaveFederationResult, error) {
	return retryWrite1(ctx, d, func() (db.LeaveFederationResult, error) {
		return d.leaveFederationReplica(ctx, projectID, true)
	})
}

func (d *Store) leaveFederationReplica(ctx context.Context, projectID int64, discardRelay bool) (db.LeaveFederationResult, error) {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return db.LeaveFederationResult{}, err
	}
	defer func() { _ = tx.Rollback() }()

	if err := crondb.LockCronProject(ctx, tx, projectID); err != nil {
		return db.LeaveFederationResult{}, err
	}
	uid, err := projectUIDTx(ctx, tx, projectID)
	if err != nil {
		return db.LeaveFederationResult{}, err
	}

	binding, err := federationBindingByProject(ctx, tx, projectID)
	switch {
	case errors.Is(err, db.ErrNotFound):
		if err := tx.Commit(); err != nil {
			return db.LeaveFederationResult{}, err
		}
		return db.LeaveFederationResult{ProjectID: projectID, ProjectUID: uid}, nil
	case err != nil:
		return db.LeaveFederationResult{}, err
	}
	if binding.Role != db.FederationRoleSpoke {
		return db.LeaveFederationResult{}, db.ErrFederationNotSpoke
	}
	if discardRelay {
		err = d.discardRelayHopStateTx(ctx, tx, projectID, binding.RelayConfig)
	} else {
		err = d.validateRelayLifecycleTx(ctx, tx, projectID, true)
		if err == nil && binding.RelayConfig != nil {
			err = deleteRelayBindingStateTx(ctx, tx, binding.RelayConfig.BindingUID)
		}
	}
	if err != nil {
		return db.LeaveFederationResult{}, err
	}
	if err := feddb.ClearDisplacedRelayReceipts(ctx, tx, uid); err != nil {
		return db.LeaveFederationResult{}, err
	}
	if err := feddb.ClearFederationImportMappings(ctx, tx, projectID); err != nil {
		return db.LeaveFederationResult{}, err
	}
	if err := feddb.ClearFederationProjectIdentityDependencies(ctx, tx, uid); err != nil {
		return db.LeaveFederationResult{}, fmt.Errorf("clear former project identity dependencies: %w", err)
	}
	if err := db.RetainFederationHeldCursor(ctx, tx, projectID, uid, d.InstanceUID()); err != nil {
		return db.LeaveFederationResult{}, fmt.Errorf("retain held federation cursor: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key=?`, db.FederationLeaveFencePrefix+uid); err != nil {
		return db.LeaveFederationResult{}, err
	}
	for _, stmt := range []string{
		`DELETE FROM federation_quarantine WHERE project_id = ?`,
		`DELETE FROM federation_sync_status WHERE project_id = ?`,
		`DELETE FROM federation_bindings WHERE project_id = ?`,
	} {
		if _, err := tx.ExecContext(ctx, stmt, projectID); err != nil {
			return db.LeaveFederationResult{}, fmt.Errorf("leave federation replica: %w", err)
		}
	}
	if err := clearProjectClaimStateTx(ctx, tx, projectID); err != nil {
		return db.LeaveFederationResult{}, err
	}
	if err := reconcileFederationBindingTransitionLinks(ctx, tx, &binding, db.FederationBinding{}); err != nil {
		return db.LeaveFederationResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return db.LeaveFederationResult{}, err
	}
	return db.LeaveFederationResult{ProjectID: projectID, ProjectUID: uid, Role: db.FederationRoleSpoke}, nil
}

func (d *Store) boundFederationActorTx(ctx context.Context, tx *sql.Tx, projectID int64) (string, bool, error) {
	var actor string
	err := tx.QueryRowContext(ctx, `
		SELECT bound_actor
		  FROM federation_bindings
		 WHERE project_id = ?
		   AND role = ?
		   AND enabled = 1
		   AND push_enabled = 1
           AND relay_config IS NULL`,
		projectID, string(db.FederationRoleSpoke)).Scan(&actor)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("lookup bound federation actor: %w", err)
	}
	actor = strings.TrimSpace(actor)
	if actor == "" {
		return "", false, nil
	}
	return actor, true, nil
}

func (d *Store) effectiveLocalMutationActorTx(ctx context.Context, tx *sql.Tx, projectID int64, requestedActor string) (string, error) {
	actor, ok, err := d.boundFederationActorTx(ctx, tx, projectID)
	if err != nil {
		return "", err
	}
	if ok {
		return actor, nil
	}
	return requestedActor, nil
}

func (d *Store) effectiveLocalEventActorTx(
	ctx context.Context,
	tx *sql.Tx,
	projectID int64,
	originInstanceUID string,
	requestedActor string,
) (string, error) {
	if originInstanceUID != d.InstanceUID() {
		return requestedActor, nil
	}
	return d.effectiveLocalMutationActorTx(ctx, tx, projectID, requestedActor)
}

// AdvanceFederationPullCursor records the highest hub events.id consumed by a
// spoke binding.
func (d *Store) AdvanceFederationPullCursor(ctx context.Context, projectID, nextCursor int64) error {
	completion, complete := db.FederationBaselineComplete(ctx)
	guard, hasGuard := db.FederationReplayGuardFromContext(ctx)
	return d.RetryTransient(ctx, func() error {
		const updateSQL = `
			UPDATE federation_bindings
			   SET pull_cursor_event_id = MAX(pull_cursor_event_id, ?),
			       last_sync_at = strftime('%Y-%m-%dT%H:%M:%fZ','now'),
			       updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
			 WHERE project_id = ?`
		if !complete && !hasGuard {
			res, err := d.ExecContext(ctx, updateSQL, nextCursor, projectID)
			if err != nil {
				return fmt.Errorf("advance federation pull cursor: %w", err)
			}
			n, err := res.RowsAffected()
			if err != nil {
				return fmt.Errorf("advance federation pull cursor rows affected: %w", err)
			}
			if n == 0 {
				return db.ErrNotFound
			}
			return nil
		}
		tx, err := d.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("begin advance federation pull cursor: %w", err)
		}
		defer func() { _ = tx.Rollback() }()
		var currentHorizon, currentGeneration, currentCursor int64
		if err := tx.QueryRowContext(ctx,
			`SELECT replay_horizon_event_id, replay_generation, pull_cursor_event_id FROM federation_bindings WHERE project_id = ?`,
			projectID).Scan(&currentHorizon, &currentGeneration, &currentCursor); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return db.ErrNotFound
			}
			return fmt.Errorf("read federation binding before cursor advance: %w", err)
		}
		if hasGuard && (currentHorizon != guard.ReplayHorizonEventID || currentGeneration != guard.ReplayGeneration) {
			return db.ErrFederationReplayHorizonChanged
		}
		if complete {
			if currentHorizon != completion.ReplayHorizonEventID || currentGeneration != completion.ReplayGeneration {
				return db.ErrFederationReplayHorizonChanged
			}
			if completion.RequireCursorMatch && currentCursor != completion.ExpectedCursor {
				return db.ErrFederationReplayHorizonChanged
			}
		}
		if _, err := tx.ExecContext(ctx, updateSQL, nextCursor, projectID); err != nil {
			return fmt.Errorf("advance federation pull cursor: %w", err)
		}
		if complete && nextCursor >= currentCursor {
			if err := feddb.CompleteFederationImportMappings(ctx, tx, projectID); err != nil {
				return err
			}
		}
		return tx.Commit()
	})
}

// InsertRemoteEvent appends one hub event to the local log. See InsertRemoteEvents.
func (d *Store) InsertRemoteEvent(ctx context.Context, projectID int64, ev db.RemoteEvent) (bool, error) {
	inserted, err := d.InsertRemoteEvents(ctx, projectID, []db.RemoteEvent{ev})
	if err != nil {
		return false, err
	}
	return inserted[0], nil
}

// InsertRemoteEvents appends a page of hub events to the local log in one
// transaction while preserving every portable field. Only the local events.id
// is assigned by the spoke database. One cron validator serves the whole page,
// so run identity history is read once per page rather than once per event.
// It reports, per event, whether the event was new.
func (d *Store) InsertRemoteEvents(ctx context.Context, projectID int64, events []db.RemoteEvent) ([]bool, error) {
	// Serialize source/proof arrival before event-sequence locks. Serializable
	// retries resolve overlapping snapshots without leaving creation unattached.
	ctx = db.WithAdditionalTransactionFence(ctx, lockProjectAccess)
	return retryWrite1(ctx, d, func() ([]bool, error) {
		return d.insertRemoteEvents(ctx, projectID, events)
	})
}

// ReconcileLocalFederationEcho validates a pulled event whose origin is this
// instance and whose UID may already exist locally. A byte-for-byte echo is a
// no-op. The only accepted hash mismatch is the hub's canonicalized adoption
// snapshot payload, which replaces the local payload so future local folds match
// hub and downstream replica folds.
func (d *Store) ReconcileLocalFederationEcho(
	ctx context.Context,
	projectID int64,
	ev db.RemoteEvent,
) (bool, error) {
	return retryWrite1(ctx, d, func() (bool, error) {
		return d.reconcileLocalFederationEcho(ctx, projectID, ev)
	})
}

func (d *Store) insertRemoteEvents(ctx context.Context, projectID int64, events []db.RemoteEvent) ([]bool, error) {
	payloads := make([]jsontext.Value, len(events))
	createdAts := make([]string, len(events))
	for i, ev := range events {
		payload, createdAt, err := validateRemoteEventContentHash(ev)
		if err != nil {
			return nil, err
		}
		if _, err := db.RemoteEventIssueUID(ev); err != nil {
			return nil, err
		}
		if err := db.ValidateFederationEntries(ev.Type, ev.EventUID, payload); err != nil {
			return nil, err
		}
		payloads[i], createdAts[i] = payload, createdAt
	}

	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin remote event insert: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if guard, ok := db.FederationReplayGuardFromContext(ctx); ok {
		var currentHorizon, currentGeneration int64
		err := tx.QueryRowContext(ctx,
			`SELECT replay_horizon_event_id, replay_generation FROM federation_bindings WHERE project_id = ?`,
			projectID).Scan(&currentHorizon, &currentGeneration)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && (currentHorizon != guard.ReplayHorizonEventID || currentGeneration != guard.ReplayGeneration)) {
			return nil, db.ErrFederationReplayHorizonChanged
		}
		if err != nil {
			return nil, fmt.Errorf("read federation replay guard before insert: %w", err)
		}
	}

	validator := crondb.NewCronReplayValidator(tx, false)
	inserted := make([]bool, len(events))
	for i, ev := range events {
		inserted[i], err = d.insertRemoteEventTx(ctx, tx, projectID, ev, payloads[i], createdAts[i], validator)
		if err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit remote event insert: %w", err)
	}
	return inserted, nil
}

func (d *Store) insertRemoteEventTx(
	ctx context.Context,
	tx *sql.Tx,
	projectID int64,
	ev db.RemoteEvent,
	payload jsontext.Value,
	createdAt string,
	validator *crondb.CronReplayValidator,
) (bool, error) {
	var err error
	projectID, err = db.RemoteIssueEventProject(ctx, tx, projectID, ev)
	if err != nil {
		return false, err
	}

	if strings.HasPrefix(ev.Type, "cron.") {
		if err := crondb.ValidateAcceptedCronEvent(ev); err != nil {
			return false, err
		}
		var targetUID string
		if err = tx.QueryRowContext(ctx, `SELECT uid FROM projects WHERE id=$1`, projectID).Scan(&targetUID); err != nil {
			return false, err
		}
		if targetUID != ev.ProjectUID {
			return false, db.ErrFederationIngestValidation
		}
		if err := validator.Validate(ctx, projectID, ev); err != nil {
			return false, err
		}
	}
	replacedRetainedClose, err := db.ReplaceRetainedClose(ctx, tx, ev)
	if err != nil {
		return false, err
	}
	var existingHash string
	err = tx.QueryRowContext(ctx,
		`SELECT content_hash FROM events WHERE uid = ?`, ev.EventUID).Scan(&existingHash)
	if err == nil {
		if existingHash == ev.ContentHash || db.IsImportedClose(ev.Type, ev.HLCPhysicalMS) {
			return false, nil
		}
		return false, fmt.Errorf("%w: event %s", db.ErrRemoteEventConflict, ev.EventUID)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("check remote event duplicate: %w", err)
	}

	clock := db.EventHLCTimestamp{PhysicalMS: ev.HLCPhysicalMS, Counter: ev.HLCCounter}
	if _, err := d.insertEventTx(ctx, tx, eventInsert{
		ProjectID:         projectID,
		ProjectUID:        ev.ProjectUID,
		ProjectName:       ev.ProjectName,
		IssueUID:          ev.IssueUID,
		RelatedIssueUID:   ev.RelatedIssueUID,
		Type:              ev.Type,
		Actor:             ev.Actor,
		Payload:           string(payload),
		UID:               ev.EventUID,
		OriginInstanceUID: ev.OriginInstanceUID,
		HLC:               &clock,
		CreatedAt:         createdAt,
		ContentHash:       ev.ContentHash,
	}); err != nil {
		return false, err
	}
	if (replacedRetainedClose || db.FederationHubPulled(ctx)) && ev.OriginInstanceUID == d.InstanceUID() && !db.IsImportedClose(ev.Type, ev.HLCPhysicalMS) {
		if err := db.RecordFederationAcknowledgedEvents(ctx, tx, projectID, []string{ev.EventUID}); err != nil {
			return false, err
		}
	}
	return !replacedRetainedClose, nil
}

func (d *Store) reconcileLocalFederationEcho(ctx context.Context, projectID int64, ev db.RemoteEvent) (bool, error) {
	payload, _, err := validateRemoteEventContentHash(ev)
	if err != nil {
		return false, err
	}

	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin local federation echo reconcile: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var id int64
	err = tx.QueryRowContext(ctx,
		`SELECT id FROM events WHERE project_id = ? AND uid = ?`,
		projectID, ev.EventUID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("lookup local federation echo %s: %w", ev.EventUID, err)
	}
	existing, err := scanEvent(tx.QueryRowContext(ctx, eventSelectByID, id))
	if err != nil {
		return false, fmt.Errorf("read local federation echo %s: %w", ev.EventUID, err)
	}
	if existing.ContentHash == ev.ContentHash {
		if err := tx.Commit(); err != nil {
			return false, fmt.Errorf("commit local federation echo no-op: %w", err)
		}
		return true, nil
	}
	matches, err := localEchoMatchesCanonicalSnapshot(existing, ev)
	if err != nil {
		return false, err
	}
	retainedClose := db.IsRetainedCloseEcho(existing, ev)
	if !matches && !retainedClose {
		return true, fmt.Errorf("%w: event %s", db.ErrRemoteEventConflict, ev.EventUID)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE events
		   SET payload = ?,
		       content_hash = ?,
		       hlc_physical_ms = ?
		 WHERE id = ?`,
		string(payload), ev.ContentHash, ev.HLCPhysicalMS, id); err != nil {
		return false, fmt.Errorf("canonicalize local federation echo %s: %w", ev.EventUID, err)
	}
	if retainedClose {
		if err := db.RecordFederationAcknowledgedEvents(ctx, tx, projectID, []string{ev.EventUID}); err != nil {
			return false, fmt.Errorf("acknowledge reconciled close %s: %w", ev.EventUID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit local federation echo canonicalization: %w", err)
	}
	return true, nil
}

func validateRemoteEventContentHash(ev db.RemoteEvent) (jsontext.Value, string, error) {
	return db.ValidateRemoteEventContentHash(ev)
}

func localEchoMatchesCanonicalSnapshot(existing db.Event, ev db.RemoteEvent) (bool, error) {
	return feddb.LocalEchoMatchesCanonicalSnapshot(existing, ev)
}

// EnableProjectFederation marks a local project as a pull hub and writes a
// replay baseline. The project.federation_enabled event is the replay horizon;
// issue.snapshot events immediately after it carry the current issue state.
func (d *Store) EnableProjectFederation(ctx context.Context, projectID int64, actor string) (db.FederationBinding, error) {
	return retryWrite1(ctx, d, func() (db.FederationBinding, error) {
		return d.enableProjectFederation(ctx, projectID, actor)
	})
}

func (d *Store) enableProjectFederation(ctx context.Context, projectID int64, actor string) (db.FederationBinding, error) {
	tx, err := d.BeginTx(ctx, &sql.TxOptions{})
	if err != nil {
		return db.FederationBinding{}, fmt.Errorf("begin federation enable: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	binding, err := d.enableProjectFederationTx(ctx, tx, projectID, actor)
	if err != nil {
		return db.FederationBinding{}, err
	}
	if err := tx.Commit(); err != nil {
		return db.FederationBinding{}, fmt.Errorf("commit federation enable: %w", err)
	}
	return binding, nil
}

func (d *Store) enableProjectFederationTx(
	ctx context.Context,
	tx *sql.Tx,
	projectID int64,
	actor string,
) (db.FederationBinding, error) {
	if err := crondb.LockCronProject(ctx, tx, projectID); err != nil {
		return db.FederationBinding{}, err
	}
	project, err := scanProject(tx.QueryRowContext(ctx,
		projectSelect+` WHERE id = ? AND deleted_at IS NULL`, projectID))
	if err != nil {
		return db.FederationBinding{}, err
	}

	existing, err := scanFederationBinding(tx.QueryRowContext(ctx,
		federationBindingSelect+` WHERE project_id = ?`, projectID))
	if err == nil {
		if existing.Role != db.FederationRoleHub {
			return db.FederationBinding{}, fmt.Errorf("project %d already has %q federation binding", projectID, existing.Role)
		}
		if existing.Enabled {
			groupProjectIDs, err := federationBindingGroupProjectIDs(ctx, tx, existing)
			if err != nil {
				return db.FederationBinding{}, err
			}
			if err := reconcileFederatedLinkGroup(ctx, tx, groupProjectIDs, groupProjectIDs, 0, nil, nil); err != nil {
				return db.FederationBinding{}, err
			}
		}
		return existing, nil
	}
	if !errors.Is(err, db.ErrNotFound) {
		return db.FederationBinding{}, err
	}

	if err := db.PreparePrivateIssuesForShare(ctx, tx, project.ID, false, d.privateIssueWriter(ctx, tx)); err != nil {
		return db.FederationBinding{}, err
	}
	enableEvent, err := d.insertFederationBaselineEventsTx(ctx, tx, project, actor)
	if err != nil {
		return db.FederationBinding{}, err
	}
	pullCursor := max(enableEvent.ID-1, 0)
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO federation_bindings(
			project_id, role, hub_url, hub_project_id, hub_project_uid,
			replay_horizon_event_id, pull_cursor_event_id, enabled
		)
		VALUES(?, ?, '', 0, ?, ?, ?, 1)`,
		project.ID, string(db.FederationRoleHub), project.UID, enableEvent.ID, pullCursor); err != nil {
		return db.FederationBinding{}, fmt.Errorf("insert federation binding: %w", err)
	}

	binding, err := scanFederationBinding(tx.QueryRowContext(ctx,
		federationBindingSelect+` WHERE project_id = ?`, project.ID))
	if err != nil {
		return db.FederationBinding{}, err
	}
	if err := reconcileFederationBindingTransitionLinks(ctx, tx, nil, binding); err != nil {
		return db.FederationBinding{}, err
	}
	return binding, nil
}

// RefreshProjectFederationBaseline writes a fresh replay baseline for an
// already-enabled hub project. It is used after hub-side purge reset boundaries
// so spokes that re-bootstrap do not lose still-live pre-purge issues.
func (d *Store) RefreshProjectFederationBaseline(
	ctx context.Context,
	projectID int64,
	actor string,
) (db.FederationBinding, bool, error) {
	return retryWrite2(ctx, d, func() (db.FederationBinding, bool, error) {
		return d.refreshProjectFederationBaseline(ctx, projectID, actor)
	})
}

func (d *Store) refreshProjectFederationBaseline(
	ctx context.Context,
	projectID int64,
	actor string,
) (db.FederationBinding, bool, error) {
	tx, err := d.BeginTx(ctx, &sql.TxOptions{})
	if err != nil {
		return db.FederationBinding{}, false, fmt.Errorf("begin federation baseline refresh: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	project, err := scanProject(tx.QueryRowContext(ctx,
		projectSelect+` WHERE id = ? AND deleted_at IS NULL`, projectID))
	if err != nil {
		return db.FederationBinding{}, false, err
	}
	existing, err := scanFederationBinding(tx.QueryRowContext(ctx,
		federationBindingSelect+` WHERE project_id = ?`, projectID))
	if errors.Is(err, db.ErrNotFound) {
		if err := tx.Commit(); err != nil {
			return db.FederationBinding{}, false, fmt.Errorf("commit empty federation baseline refresh: %w", err)
		}
		return db.FederationBinding{}, false, nil
	}
	if err != nil {
		return db.FederationBinding{}, false, err
	}
	if existing.Role != db.FederationRoleHub || !existing.Enabled {
		if err := tx.Commit(); err != nil {
			return db.FederationBinding{}, false, fmt.Errorf("commit skipped federation baseline refresh: %w", err)
		}
		return existing, false, nil
	}

	enableEvent, err := d.insertFederationBaselineEventsTx(ctx, tx, project, actor)
	if err != nil {
		return db.FederationBinding{}, false, err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE federation_bindings
		   SET replay_horizon_event_id = ?,
		       pull_cursor_event_id = ?,
		       updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		 WHERE project_id = ?`,
		enableEvent.ID, enableEvent.ID-1, project.ID); err != nil {
		return db.FederationBinding{}, false, fmt.Errorf("update refreshed federation baseline: %w", err)
	}
	binding, err := scanFederationBinding(tx.QueryRowContext(ctx,
		federationBindingSelect+` WHERE project_id = ?`, projectID))
	if err != nil {
		return db.FederationBinding{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return db.FederationBinding{}, false, fmt.Errorf("commit federation baseline refresh: %w", err)
	}
	return binding, true, nil
}

func (d *Store) insertFederationBaselineEventsTx(
	ctx context.Context,
	tx *sql.Tx,
	project db.Project,
	actor string,
) (db.Event, error) {
	enablePayload, err := json.Marshal(struct {
		ProjectUID  string      `json:"project_uid"`
		ProjectName string      `json:"project_name"`
		Metadata    db.JSONBlob `json:"metadata"`
	}{
		ProjectUID:  project.UID,
		ProjectName: project.Name,
		Metadata:    project.Metadata,
	})
	if err != nil {
		return db.Event{}, fmt.Errorf("marshal federation enable payload: %w", err)
	}
	enable := eventInsert{
		ProjectID:   project.ID,
		ProjectUID:  project.UID,
		ProjectName: project.Name,
		Type:        "project.federation_enabled",
		Actor:       actor,
		Payload:     string(enablePayload),
	}
	if feddb.RelayStateCapture(ctx) {
		clock, ok, err := feddb.RelayCaptureProjectClock(ctx, tx, project.ID)
		if err != nil {
			return db.Event{}, err
		}
		if ok {
			enable.HLC = &clock
		}
	}
	enableEvent, err := d.insertEventTx(ctx, tx, enable)
	if err != nil {
		return db.Event{}, err
	}
	boundary := db.EventHLCTimestamp{
		PhysicalMS: enableEvent.HLCPhysicalMS,
		Counter:    enableEvent.HLCCounter,
	}
	baselineCreatedAt := enableEvent.CreatedAt.UTC().Format(sqliteTimeFormat)

	issues, err := federationIssuesForSnapshot(ctx, tx, project.ID)
	if err != nil {
		return db.Event{}, err
	}
	var omitted feddb.RelayOmittedIssueClocks
	var issueClocks map[string]db.EventHLCTimestamp
	if feddb.RelayStateCapture(ctx) {
		omitted, err = relayOmittedIssueClocksTx(ctx, tx, project.ID)
	} else {
		issueClocks, err = feddb.BaselineIssueClocks(ctx, tx, project.ID, d.instanceUID, issues)
	}
	if err != nil {
		return db.Event{}, err
	}
	var (
		baselineCloses        []db.AdoptionClose
		effectiveCloseByIssue map[string]string
	)
	if !feddb.RelayStateCapture(ctx) {
		baselineCloses, effectiveCloseByIssue, err = db.BaselineEffectiveCloses(ctx, tx, project.ID, issues, false)
		if err != nil {
			return db.Event{}, err
		}
	}
	for _, issue := range issues {
		issueClock := issueClocks[issue.UID]
		if feddb.RelayStateCapture(ctx) {
			if issueClock, err = feddb.RelayCaptureIssueClock(ctx, tx, project.ID, issue, omitted); err != nil {
				return db.Event{}, err
			}
		}
		payload, err := d.federationIssueSnapshotPayload(ctx, tx, issue)
		if err != nil {
			return db.Event{}, err
		}
		if !feddb.RelayStateCapture(ctx) && issue.Status == "closed" {
			if closeUID := effectiveCloseByIssue[issue.UID]; closeUID != "" {
				if payload, err = db.WithBaselineEffectiveClose(payload, closeUID); err != nil {
					return db.Event{}, err
				}
			}
		}
		issueUID := issue.UID
		if _, err := d.insertEventTx(ctx, tx, eventInsert{
			ProjectID:   project.ID,
			ProjectUID:  project.UID,
			ProjectName: project.Name,
			IssueID:     &issue.ID,
			IssueUID:    &issueUID,
			Type:        "issue.snapshot",
			Actor:       actor,
			Payload:     payload,
			HLC:         &issueClock,
			CreatedAt:   baselineCreatedAt,
		}); err != nil {
			return db.Event{}, err
		}
	}
	for _, closeEvent := range baselineCloses {
		payload, err := closeEvent.HistoryPayload()
		if err != nil {
			return db.Event{}, err
		}
		if _, err := d.insertEventTx(ctx, tx, eventInsert{
			ProjectID:   project.ID,
			ProjectUID:  project.UID,
			ProjectName: project.Name,
			IssueID:     &closeEvent.IssueID,
			IssueUID:    &closeEvent.IssueUID,
			Type:        "issue.close_history",
			Actor:       actor,
			Payload:     payload,
			HLC:         &boundary,
			CreatedAt:   baselineCreatedAt,
			SkipRelay:   true,
		}); err != nil {
			return db.Event{}, err
		}
	}
	cron, err := crondb.CronDefinitionSnapshots(ctx, tx, project)
	if err != nil {
		return db.Event{}, err
	}
	for _, event := range cron {
		if _, err := d.insertEventTx(ctx, tx, eventInsert{ProjectID: project.ID, ProjectUID: project.UID, ProjectName: project.Name, Type: event.Type, Actor: actor, Payload: event.Payload, HLC: &boundary, CreatedAt: baselineCreatedAt}); err != nil {
			return db.Event{}, err
		}
	}
	return enableEvent, nil
}

func withOwnershipFence(ctx context.Context) context.Context {
	original := ctx
	return db.WithTransactionFence(ctx, func(fenceCtx context.Context, tx db.Transaction) error {
		if err := lockProjectAccess(fenceCtx, tx); err != nil {
			return err
		}
		return db.ApplyTransactionFence(original, tx)
	})
}

// MaterializeFederatedProject rebuilds the local read model for a spoke project
// from its stored remote events. Event rows are retained.
func (d *Store) MaterializeFederatedProject(ctx context.Context, projectID int64) error {
	return d.materializeFederatedProjectAfter(ctx, projectID, nil)
}

// materializeFederatedProjectAfter runs before in the transaction that then
// rebuilds the project, so a change to the event log and the rows built from
// it commit together.
func (d *Store) materializeFederatedProjectAfter(ctx context.Context, projectID int64, before func(context.Context, *sql.Tx) error) error {
	return d.materializeFederatedProjectAfterRematch(ctx, projectID, feddb.FederationPulledEventUIDs(ctx), before)
}

func (d *Store) materializeFederatedProjectAfterRematch(ctx context.Context, projectID int64, rematchEventUIDs []string, before func(context.Context, *sql.Tx) error) error {
	// Ownership can change while retained history is folded. Take the policy
	// writer lock before request fences or project rows to avoid lock upgrades.
	ctx = withOwnershipFence(ctx)
	if before != nil {
		// before changes the event log in the rebuild's transaction, so the
		// fold cannot be prepared ahead of the writer.
		return d.RetryTransient(ctx, func() error {
			return d.withFederationMaterializationRematch(ctx, rematchEventUIDs, func(ctx context.Context, tx *sql.Tx) error {
				if err := before(ctx, tx); err != nil {
					return err
				}
				return d.materializeFederatedProjectTx(ctx, tx, projectID, true, nil, nil)
			})
		})
	}
	return d.retryFederationPreparation(ctx, func(locked bool) error {
		if locked {
			return d.materializeFederatedProjectRematch(ctx, projectID, rematchEventUIDs)
		}
		prepared, err := d.prepareFederationRebuild(ctx, projectID)
		if err != nil {
			return err
		}
		if d.federationIngestPrepared != nil {
			d.federationIngestPrepared()
		}
		return d.applyFederationRebuildRematch(ctx, prepared, rematchEventUIDs)
	})
}

func (d *Store) materializeFederatedProject(ctx context.Context, projectID int64) error {
	return d.materializeFederatedProjectRematch(ctx, projectID, feddb.FederationPulledEventUIDs(ctx))
}

func (d *Store) materializeFederatedProjectRematch(ctx context.Context, projectID int64, rematchEventUIDs []string) error {
	return d.withFederationMaterializationRematch(ctx, rematchEventUIDs, func(ctx context.Context, tx *sql.Tx) error {
		return d.materializeFederatedProjectTx(ctx, tx, projectID, true, nil, nil)
	})
}

// federatedMaterializeOptions configures a single scoped or full-project
// federated materialization pass.
type deferredScopedLinkDest struct {
	projectID int64
	binding   db.FederationBinding
	issueIDs  map[string]int64
	scope     []string
	stale     map[string]int64
}

type federatedMaterializeOptions struct {
	// issueScope limits reconciliation to the listed issue UIDs; empty runs a
	// full project rebuild.
	issueScope          []string
	extraLinkScope      []string
	extraParentChildren []string
	batchEvents         []db.FoldEvent
	reconcileLinks      bool
	reconcileCron       bool
	acceptedEventUIDs   []string
	validator           *crondb.CronReplayValidator
	deferLinksTo        *[]deferredScopedLinkDest
	bumped              map[int64]struct{}
}

// materializeFederatedIssuesAfter runs an issue-scoped materialization that
// can rehome moved or relocated issues under the ownership lock fence without
// rebuilding unrelated issues in the source or destination projects.
func (d *Store) materializeFederatedIssuesAfter(
	ctx context.Context,
	projectID int64,
	opts federatedMaterializeOptions,
	rematchEventUIDs []string,
	before func(context.Context, *sql.Tx) error,
) error {
	ctx = withOwnershipFence(ctx)
	return d.RetryTransient(ctx, func() error {
		return d.withFederationMaterializationRematch(ctx, rematchEventUIDs, func(ctx context.Context, tx *sql.Tx) error {
			if before != nil {
				if err := before(ctx, tx); err != nil {
					return err
				}
			}
			return d.materializeFederatedProjectScopedTx(ctx, tx, projectID, opts)
		})
	})
}

func (d *Store) withFederationMaterialization(ctx context.Context, apply func(context.Context, *sql.Tx) error) error {
	return d.withFederationMaterializationRematch(ctx, feddb.FederationPulledEventUIDs(ctx), apply)
}

func (d *Store) withFederationMaterializationRematch(ctx context.Context, rematchUIDs []string, apply func(context.Context, *sql.Tx) error) error {
	parent := ctx
	ctx, resets := db.WithFederationMoveResetCapture(ctx)
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin federated materialization: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := apply(ctx, tx); err != nil {
		return err
	}
	if err := feddb.RecordFederationCurrentProjectResets(ctx, tx, feddb.FederationPulledEventUIDs(ctx), func(project db.Project) (int64, error) {
		event, err := d.insertEventTx(ctx, tx, eventInsert{ProjectID: project.ID, ProjectUID: project.UID, ProjectName: project.Name, Type: db.ProjectScopeResetEventType, Actor: "system", Payload: "{}", SkipRelay: true})
		return event.ID, err
	}); err != nil {
		return err
	}
	if err := mcpevent.RecordMCPEventsRematch(ctx, tx, rematchUIDs); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit federated materialization: %w", err)
	}
	feddb.CommitFederationMoveResets(parent, resets.Resets)
	return nil
}

// materializeFederatedProjectTx rebuilds the project's projection from its
// event log. reconcileLinks controls the binding-group link pass, whose cost
// scales with every federated project in the group rather than with this
// project; callers that know their events cannot affect link state pass false.
func (d *Store) materializeFederatedProjectTx(
	ctx context.Context,
	tx *sql.Tx,
	projectID int64,
	reconcileLinks bool,
	acceptedEventUIDs []string,
	validator *crondb.CronReplayValidator,
) error {
	return d.materializeFederatedProjectScopedTx(ctx, tx, projectID, federatedMaterializeOptions{
		reconcileLinks:    reconcileLinks,
		acceptedEventUIDs: acceptedEventUIDs,
		validator:         validator,
	})
}

// materializeFederatedProjectScopedTx reconciles either the complete project
// (when opts.issueScope is empty) or only the listed issue UIDs, including move
// rehoming and destination reconciliation scoped to the moved subjects.
func (d *Store) materializeFederatedProjectScopedTx(
	ctx context.Context,
	tx *sql.Tx,
	projectID int64,
	opts federatedMaterializeOptions,
) error {
	// Take this lock before reading anything. Besides serializing cron
	// state, it makes a fresh deferred transaction, such as the one
	// materializeFederatedProject begins, a writer before it reads the event
	// log: a write after those reads fails with SQLITE_BUSY_SNAPSHOT whenever
	// another connection commits in between, which starves spoke pulls under
	// steady local writes. The write queue covers this within one store
	// handle; the lock covers other handles and processes on the same file.
	// Callers whose transaction has already written are writers already.
	if err := crondb.LockCronProject(ctx, tx, projectID); err != nil {
		return err
	}
	binding, err := scanFederationBinding(tx.QueryRowContext(ctx,
		federationBindingSelect+` WHERE project_id = ?`, projectID))
	if err != nil {
		return err
	}

	var events []db.FoldEvent
	if len(opts.issueScope) == 0 {
		events, err = federationFoldEvents(ctx, tx, projectID)
	} else {
		events, err = federationFoldEventsForIssues(ctx, tx, projectID, opts.issueScope)
	}
	if err != nil {
		return err
	}
	if len(opts.issueScope) > 0 && opts.reconcileCron {
		events = slices.DeleteFunc(events, func(event db.FoldEvent) bool {
			return db.EventRequiredFeatures(event.Type) == db.CronEventFeature
		})
		cronEvents, err := federationCronFoldEvents(ctx, tx, projectID)
		if err != nil {
			return err
		}
		events = append(events, cronEvents...)
	}
	for _, event := range events {
		if err := db.ValidateFederationEntries(event.Type, event.UID, event.Payload); err != nil {
			return err
		}
	}
	events, projection, moved, decisions, destinations, err := planFederatedMaterialization(ctx, tx, projectID, events)
	if err != nil {
		return err
	}
	if decisionsNeedMoveApply(projectID, decisions, destinations) {
		opts.reconcileLinks = true
	}
	if err := d.rehomeFederatedMovedIssues(ctx, tx, moved, projection, decisions, opts.acceptedEventUIDs); err != nil {
		return err
	}
	bumped := opts.bumped
	if bumped == nil {
		bumped = map[int64]struct{}{}
	}
	var deferredLinks []deferredScopedLinkDest
	if !db.FollowingMovedProjects(ctx) {
		for _, pid := range destinations {
			if pid == projectID {
				continue
			}
			if len(opts.issueScope) == 0 {
				if err := d.materializeFederatedProjectTx(db.WithMovedProjectPass(ctx), tx, pid, true, opts.acceptedEventUIDs, opts.validator); err != nil {
					return err
				}
				continue
			}
			destScope, err := scopedDestinationIssueUIDs(ctx, tx, pid, decisions, projection)
			if err != nil {
				return err
			}
			if len(destScope) == 0 {
				continue
			}
			// Defer destination link reconciliation until after the source
			// project materializes its rows so a single batch that both moves
			// an issue and rotates parent edges validates the final post-batch
			// graph rather than a transient pre-removal state.
			if err := d.materializeFederatedProjectScopedTx(db.WithMovedProjectPass(ctx), tx, pid, federatedMaterializeOptions{
				issueScope:        destScope,
				extraLinkScope:    destScope,
				reconcileLinks:    true,
				acceptedEventUIDs: opts.acceptedEventUIDs,
				validator:         opts.validator,
				deferLinksTo:      &deferredLinks,
				bumped:            bumped,
			}); err != nil {
				return err
			}
		}
	}
	projectUID, err := projectUIDTx(ctx, tx, projectID)
	if err != nil {
		return err
	}
	db.RestrictFoldProject(&projection, projectUID)
	if err := publications.EnsureProjection(ctx, tx, projectID, projection, opts.issueScope); err != nil {
		return err
	}

	runCron := opts.reconcileCron
	if len(opts.issueScope) == 0 {
		runCron = feddb.CronMaterializationNeeded(events, opts.acceptedEventUIDs)
	}
	if runCron {
		validator := opts.validator
		if validator == nil {
			validator = crondb.NewCronReplayValidator(tx, false)
		}
		if err := crondb.MaterializeCronDefinitions(ctx, tx, projectID, binding.HubProjectUID, projection, validator); err != nil {
			return err
		}
	}
	existingIssues, err := federatedIssueRowsByUID(ctx, tx, projectID, nil, opts.issueScope...)
	if err != nil {
		return err
	}
	issueIDs, err := reconcileFederatedIssuesFromRows(ctx, tx, projectID, projection, existingIssues, bumped)
	if err != nil {
		return err
	}
	if err := reconcileFederatedStatusIntentTx(ctx, tx, projectID, events, opts.acceptedEventUIDs, projection); err != nil {
		return err
	}
	existingComments, err := federatedCommentRowsByUID(ctx, tx, projectID, nil, opts.issueScope...)
	if err != nil {
		return err
	}
	if err := reconcileFederatedCommentsFromRows(ctx, tx, issueIDs, projection, existingComments); err != nil {
		return err
	}
	existingLabels, err := federatedLabelKeys(ctx, tx, projectID, nil, opts.issueScope...)
	if err != nil {
		return err
	}
	if err := reconcileFederatedLabelsFromRows(ctx, tx, issueIDs, projection, existingLabels, bumped); err != nil {
		return err
	}
	var stale map[string]int64
	if len(opts.issueScope) > 0 {
		stale = map[string]int64{}
		for uid, row := range existingIssues {
			if _, ok := issueIDs[uid]; !ok {
				stale[uid] = row.id
			}
		}
	}
	if opts.deferLinksTo != nil && len(opts.issueScope) > 0 {
		scope := append([]string(nil), opts.issueScope...)
		scope = append(scope, opts.extraLinkScope...)
		for uid := range stale {
			scope = append(scope, uid)
		}
		for _, decision := range decisions {
			if decision.IssueUID != "" && decisionNeedsMoveApply(projectID, decision) {
				scope = append(scope, decision.IssueUID)
			}
		}
		*opts.deferLinksTo = append(*opts.deferLinksTo, deferredScopedLinkDest{
			projectID: projectID,
			binding:   binding,
			issueIDs:  issueIDs,
			scope:     scope,
			stale:     stale,
		})
		return nil
	}
	if opts.reconcileLinks || len(stale) > 0 || len(deferredLinks) > 0 {
		if len(opts.issueScope) > 0 {
			extraLinkScope := append([]string(nil), opts.extraLinkScope...)
			for uid := range stale {
				extraLinkScope = append(extraLinkScope, uid)
			}
			for _, decision := range decisions {
				if decision.IssueUID != "" && decisionNeedsMoveApply(projectID, decision) {
					extraLinkScope = append(extraLinkScope, decision.IssueUID)
				}
			}
			var outOfGroupDests []deferredScopedLinkDest
			if len(deferredLinks) > 0 {
				groupIDs, err := federationBindingGroupProjectIDs(ctx, tx, binding)
				if err != nil {
					return err
				}
				for _, dl := range deferredLinks {
					if slices.Contains(groupIDs, dl.projectID) {
						extraLinkScope = append(extraLinkScope, dl.scope...)
					} else {
						outOfGroupDests = append(outOfGroupDests, dl)
					}
				}
			}
			var plan *feddb.ScopedLinkPlan
			if len(opts.batchEvents) > 0 {
				plan = feddb.BuildScopedLinkPlan(opts.issueScope, extraLinkScope, opts.batchEvents, true)
			} else {
				plan = feddb.BuildScopedLinkPlan(opts.issueScope, extraLinkScope, nil, false)
			}
			for _, uid := range opts.extraParentChildren {
				if uid != "" {
					plan.ParentChildren[uid] = struct{}{}
				}
			}
			if err := reconcileFederatedLinksScopedPlan(ctx, tx, binding, projectID, issueIDs, opts.issueScope, plan, bumped); err != nil {
				return err
			}
			for _, dl := range outOfGroupDests {
				destPlan := feddb.BuildScopedLinkPlan(dl.scope, nil, nil, false)
				if err := reconcileFederatedLinksScopedPlan(ctx, tx, dl.binding, dl.projectID, dl.issueIDs, dl.scope, destPlan, bumped); err != nil {
					return err
				}
			}
		} else if err := reconcileFederatedLinksScoped(ctx, tx, binding, projectID, issueIDs, opts.issueScope, bumped); err != nil {
			return err
		}
	}
	if len(opts.issueScope) == 0 {
		if err := pruneFederatedIssues(ctx, tx, projectID, issueIDs); err != nil {
			return err
		}
		return updateFederatedProjectMetadataTx(ctx, tx, projectID, projection.ProjectMetadata[binding.HubProjectUID])
	}
	for _, dl := range deferredLinks {
		if err := deleteUnreferencedFederatedIssues(ctx, tx, dl.stale); err != nil {
			return err
		}
	}
	return deleteUnreferencedFederatedIssues(ctx, tx, stale)
}

func scopedDestinationIssueUIDs(ctx context.Context, tx *sql.Tx, destProjectID int64, decisions []db.FederatedMoveDecision, projection db.FoldProjection) ([]string, error) {
	destUID, err := projectUIDTx(ctx, tx, destProjectID)
	if err != nil {
		return nil, err
	}
	seen := map[string]struct{}{}
	var out []string
	add := func(uid string) {
		if uid == "" {
			return
		}
		if _, ok := seen[uid]; !ok {
			seen[uid] = struct{}{}
			out = append(out, uid)
		}
	}
	for _, decision := range decisions {
		if decision.TargetID == destProjectID {
			add(decision.IssueUID)
		}
	}
	for uid, issue := range projection.Issues {
		if issue.ProjectUID == destUID {
			add(uid)
		}
	}
	return out, nil
}

func decisionNeedsMoveApply(projectID int64, d db.FederatedMoveDecision) bool {
	return !d.Joined || !d.Exists || d.SourceID != d.TargetID || d.TargetID != projectID || d.Park || !d.Active
}

func decisionsNeedMoveApply(projectID int64, decisions []db.FederatedMoveDecision, destinations []int64) bool {
	for _, pid := range destinations {
		if pid != projectID {
			return true
		}
	}
	for _, d := range decisions {
		if decisionNeedsMoveApply(projectID, d) {
			return true
		}
	}
	return false
}

// planFederatedMaterialization folds a project's events and plans its moves.
// A snapshot relocation brings the holding project's history for the issue
// into the fold, so the issue keeps its spoke-local discussion. It returns the
// events it folded.
func planFederatedMaterialization(ctx context.Context, tx *sql.Tx, projectID int64, events []db.FoldEvent) ([]db.FoldEvent, db.FoldProjection, db.FederatedMoveIndex, []db.FederatedMoveDecision, []int64, error) {
	projection := db.FoldEvents(events)
	moved := db.IndexFederatedMoveEvents(events)
	decisions, destinations, err := db.PlanFederatedMovedIssues(ctx, tx, moved, projection, projectID)
	if err != nil {
		return nil, db.FoldProjection{}, db.FederatedMoveIndex{}, nil, nil, err
	}
	events, added, err := db.AppendFederatedRelocationHistory(events, decisions, func(sourceID int64, uids []string) ([]db.FoldEvent, error) {
		return federationFoldEventsForIssues(ctx, tx, sourceID, uids)
	})
	if err != nil || !added {
		return events, projection, moved, decisions, destinations, err
	}
	// The added history covers only issues already being relocated, so one
	// more plan settles the fold.
	projection = db.FoldEvents(events)
	moved = db.IndexFederatedMoveEvents(events)
	decisions, destinations, err = db.PlanFederatedMovedIssues(ctx, tx, moved, projection, projectID)
	return events, projection, moved, decisions, destinations, err
}

func (d *Store) rehomeFederatedMovedIssues(ctx context.Context, tx *sql.Tx, moved db.FederatedMoveIndex, projection db.FoldProjection, decisions []db.FederatedMoveDecision, acceptedEventUIDs []string) error {
	return db.RehomeFederatedMovedIssues(ctx, tx, moved, projection, decisions, func(pid int64, issue db.FoldIssue) (string, error) {
		return resolveFederatedIssueShortID(ctx, tx, pid, issue.UID, issue.ShortID, nil)
	}, func(id, source, target int64) error {
		if err := lockAndRejectFreshExternalRootClaimsForIssueTx(ctx, tx, id, time.Now().UTC().Add(-db.ExternalRootClaimStaleAfter)); err != nil {
			return err
		}
		if err := rejectIssueMoveExternalRootIssueSyncTx(ctx, tx, id, source, target); err != nil {
			return err
		}
		// A pulled move obeys the same publication recovery limits as a local move.
		if err := publications.EnsureNoPending(ctx, tx, source, id); err != nil {
			return err
		}
		if err := publications.EnsureReplayedMoveAllowed(ctx, tx, id, source, target); err != nil {
			return err
		}
		collisions, err := issueMoveImportMappingCollisions(ctx, tx, id, source, target)
		if err != nil {
			return err
		}
		if len(collisions) > 0 {
			return &db.ProjectMergeImportMappingCollisionError{Mappings: collisions}
		}
		var issueUID string
		if err := tx.QueryRowContext(ctx, `SELECT uid FROM issues WHERE id=$1`, id).Scan(&issueUID); err != nil {
			return err
		}
		return crondb.CheckNativeRecurringParentMove(ctx, tx, false, source, issueUID)
	}, func(issueUID, targetProjectUID string) error {
		if err := bumpProjectAccess(ctx, tx); err != nil {
			return err
		}
		return rebindIssueEmbeddingArtifactsTx(ctx, tx, issueUID, targetProjectUID)
	}, func(projectID int64, issue db.FoldIssue, projection db.FoldProjection) error {
		return applyUnjoinedMovedIssue(ctx, tx, projectID, issue, projection)
	}, acceptedEventUIDs, func(project db.Project, reference *db.FederationMovedReference) (int64, error) {
		payload := "{}"
		var issueUID *string
		if reference != nil {
			encoded, err := json.Marshal(reference)
			if err != nil {
				return 0, err
			}
			payload = string(encoded)
			issueUID = &reference.IssueUID
		}
		event, err := d.insertEventTx(ctx, tx, eventInsert{ProjectID: project.ID, ProjectUID: project.UID, ProjectName: project.Name, IssueUID: issueUID, Type: db.ProjectScopeResetEventType, Actor: "system", Payload: payload, SkipRelay: true})
		return event.ID, err
	})
}

func updateFederatedProjectMetadataTx(ctx context.Context, tx *sql.Tx, projectID int64, raw jsontext.Value) error {
	if len(raw) == 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE projects
		    SET metadata = ?, revision = revision + 1
		  WHERE id = ? AND metadata IS NOT ?`,
		string(raw), projectID, string(raw)); err != nil {
		return fmt.Errorf("update federated project metadata: %w", err)
	}
	return nil
}

// ResetFederatedProject clears a spoke project's pulled event/projection state
// and rewinds its binding to the supplied hub horizon cursor.
func (d *Store) ResetFederatedProject(ctx context.Context, projectID, replayHorizonEventID, pullCursorEventID int64) error {
	return d.RetryTransient(ctx, func() error {
		return d.resetFederatedProject(ctx, projectID, replayHorizonEventID, pullCursorEventID)
	})
}

func (d *Store) resetFederatedProject(ctx context.Context, projectID, replayHorizonEventID, pullCursorEventID int64) error {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin federated reset: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := rejectLegacyFederationResetTx(ctx, tx, projectID); err != nil {
		return err
	}
	if err := reserveFederationResetTx(ctx, tx, projectID); err != nil {
		return err
	}
	if err := db.ClearFederatedMovedIssueHistory(ctx, tx, projectID, d.instanceUID, false); err != nil {
		return err
	}
	if err := db.ClearFederatedProjectEvents(ctx, tx, projectID, d.instanceUID, false); err != nil {
		return fmt.Errorf("clear federated events: %w", err)
	}
	if err := clearFederatedProjection(ctx, tx, projectID); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE federation_bindings
		   SET replay_horizon_event_id = ?,
		       replay_generation = replay_generation + 1,
		       pull_cursor_event_id = ?,
		       updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		 WHERE project_id = ?`,
		replayHorizonEventID, pullCursorEventID, projectID)
	if err != nil {
		return fmt.Errorf("update federation reset cursor: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("update federation reset cursor rows affected: %w", err)
	}
	if n == 0 {
		return db.ErrNotFound
	}
	if err := d.restoreRetainedFederationProjection(ctx, tx, projectID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit federated reset: %w", err)
	}
	return nil
}

func (d *Store) restoreRetainedFederationProjection(ctx context.Context, tx *sql.Tx, projectID int64) error {
	kept, err := db.HasKeptFederationEvents(ctx, tx, projectID)
	if err != nil || !kept {
		return err
	}
	return d.materializeFederatedProjectTx(ctx, tx, projectID, true, nil, nil)
}

func rejectLegacyFederationResetTx(ctx context.Context, tx *sql.Tx, projectID int64) error {
	var relayConfig *string
	if err := tx.QueryRowContext(ctx, `SELECT relay_config FROM federation_bindings WHERE project_id=?`, projectID).Scan(&relayConfig); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return db.ErrNotFound
		}
		return err
	}
	if relayConfig != nil {
		return db.ErrRelayResetRequiresRootProof
	}
	var bindingID int64
	err := tx.QueryRowContext(ctx,
		`SELECT id FROM external_root_bindings WHERE project_id = ? LIMIT 1`, projectID).Scan(&bindingID)
	if err == nil {
		return db.ErrFederationResetBlockedByExternalRoot
	}
	if errors.Is(err, sql.ErrNoRows) {
		return feddb.RequireRepresentableWorkflows(ctx, tx, projectID)
	}
	return fmt.Errorf("check federation reset external root history: %w", err)
}

func ensureProjectWritableTx(ctx context.Context, q sqlReader, projectID int64) error {
	var (
		role        string
		enabled     int
		pushEnabled int
	)
	err := q.QueryRowContext(ctx,
		`SELECT role, enabled, push_enabled FROM federation_bindings WHERE project_id = ?`, projectID).
		Scan(&role, &enabled, &pushEnabled)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check federation write gate: %w", err)
	}
	if enabled == 1 && role == string(db.FederationRoleSpoke) && pushEnabled != 1 {
		return db.ErrFederatedReadOnly
	}
	return nil
}

func ensureFederatedSpokeUnsupportedTx(ctx context.Context, q sqlReader, projectID int64) error {
	var role string
	var enabled int
	err := q.QueryRowContext(ctx,
		`SELECT role, enabled FROM federation_bindings WHERE project_id = ?`, projectID).
		Scan(&role, &enabled)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check federated spoke operation gate: %w", err)
	}
	if enabled == 1 && role == string(db.FederationRoleSpoke) {
		return errors.Join(db.ErrFederatedReadOnly, db.ErrFederatedSpokeUnsupported)
	}
	return nil
}

func ensureFederatedMoveAllowedTx(ctx context.Context, q sqlReader, projectIDs ...int64) error {
	if projectIDs == nil || len(projectIDs) != 2 {
		return fmt.Errorf("issue move requires source and target projects, got %d", len(projectIDs))
	}
	return db.CheckFederatedIssueMove(ctx, q, projectIDs[0], projectIDs[1])
}

const federationBindingSelect = `SELECT project_id, role, hub_url, hub_project_id, hub_project_uid,
       replay_horizon_event_id, replay_generation, pull_cursor_event_id, push_enabled, push_cursor_event_id,
       bound_actor, allow_insecure, enabled, created_at, updated_at, last_sync_at, relay_config
  FROM federation_bindings`

func federationBindingByProject(ctx context.Context, q sqlReader, projectID int64) (db.FederationBinding, error) {
	return scanFederationBinding(q.QueryRowContext(ctx,
		federationBindingSelect+` WHERE project_id = ?`, projectID))
}

func scanFederationBinding(r rowScanner) (db.FederationBinding, error) {
	var (
		b             db.FederationBinding
		role          string
		enabled       int
		pushEnabled   int
		allowInsecure int
		lastSyncAt    sql.NullTime
		relayConfig   *string
	)
	err := r.Scan(&b.ProjectID, &role, &b.HubURL, &b.HubProjectID, &b.HubProjectUID,
		&b.ReplayHorizonEventID, &b.ReplayGeneration, &b.PullCursorEventID, &pushEnabled,
		&b.PushCursorEventID, &b.Actor, &allowInsecure, &enabled, &b.CreatedAt, &b.UpdatedAt, &lastSyncAt, &relayConfig)
	if err == nil {
		b.RelayConfig, err = db.DecodeRelayBindingConfig(relayConfig)
		if err != nil {
			return db.FederationBinding{}, err
		}
		b.Role = db.FederationRole(role)
		b.PushEnabled = pushEnabled == 1
		b.AllowInsecure = allowInsecure == 1
		b.Enabled = enabled == 1
		if lastSyncAt.Valid {
			b.LastSyncAt = &lastSyncAt.Time
		}
		return b, nil
	}
	if err == sql.ErrNoRows {
		return db.FederationBinding{}, db.ErrNotFound
	}
	return db.FederationBinding{}, fmt.Errorf("scan federation binding: %w", err)
}

func scanFederationSyncStatus(r rowScanner) (db.FederationSyncStatus, error) {
	var (
		status          db.FederationSyncStatus
		lastPullStarted sql.NullTime
		lastPullSuccess sql.NullTime
		lastPushStarted sql.NullTime
		lastPushSuccess sql.NullTime
		lastErrorAt     sql.NullTime
		lastError       sql.NullString
		lastResetAt     sql.NullTime
	)
	err := r.Scan(&status.ProjectID, &lastPullStarted, &lastPullSuccess,
		&lastPushStarted, &lastPushSuccess, &lastErrorAt, &lastError, &lastResetAt)
	if err == nil {
		if lastPullStarted.Valid {
			status.LastPullStartedAt = &lastPullStarted.Time
		}
		if lastPullSuccess.Valid {
			status.LastPullSuccessAt = &lastPullSuccess.Time
		}
		if lastPushStarted.Valid {
			status.LastPushStartedAt = &lastPushStarted.Time
		}
		if lastPushSuccess.Valid {
			status.LastPushSuccessAt = &lastPushSuccess.Time
		}
		if lastErrorAt.Valid {
			status.LastErrorAt = &lastErrorAt.Time
		}
		if lastError.Valid {
			status.LastError = &lastError.String
		}
		if lastResetAt.Valid {
			status.LastResetAt = &lastResetAt.Time
		}
		return status, nil
	}
	if err == sql.ErrNoRows {
		return db.FederationSyncStatus{}, db.ErrNotFound
	}
	return db.FederationSyncStatus{}, fmt.Errorf("scan federation sync status: %w", err)
}

const federationQuarantineSelect = `SELECT id, project_id, direction, first_event_id, last_event_id,
       event_uids, error, created_at, skipped_at, skipped_by, skip_reason
  FROM federation_quarantine`

func scanFederationQuarantines(rows *sql.Rows) ([]db.FederationQuarantine, error) {
	out := []db.FederationQuarantine{}
	for rows.Next() {
		q, err := scanFederationQuarantine(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, q)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate federation quarantines: %w", err)
	}
	return out, nil
}

func scanFederationQuarantine(r rowScanner) (db.FederationQuarantine, error) {
	var (
		q          db.FederationQuarantine
		direction  string
		eventUIDs  string
		skippedAt  sql.NullTime
		skippedBy  sql.NullString
		skipReason sql.NullString
	)
	err := r.Scan(&q.ID, &q.ProjectID, &direction, &q.FirstEventID, &q.LastEventID,
		&eventUIDs, &q.Error, &q.CreatedAt, &skippedAt, &skippedBy, &skipReason)
	if err == nil {
		q.Direction = db.FederationQuarantineDirection(direction)
		if err := json.Unmarshal([]byte(eventUIDs), &q.EventUIDs); err != nil {
			return db.FederationQuarantine{}, fmt.Errorf("decode federation quarantine event uids: %w", err)
		}
		if q.EventUIDs == nil {
			q.EventUIDs = []string{}
		}
		if skippedAt.Valid {
			q.SkippedAt = &skippedAt.Time
		}
		if skippedBy.Valid {
			q.SkippedBy = &skippedBy.String
		}
		if skipReason.Valid {
			q.SkipReason = &skipReason.String
		}
		return q, nil
	}
	if err == sql.ErrNoRows {
		return db.FederationQuarantine{}, db.ErrNotFound
	}
	return db.FederationQuarantine{}, fmt.Errorf("scan federation quarantine: %w", err)
}

func validateFederationQuarantine(p db.RecordFederationQuarantineParams) error {
	return feddb.ValidateFederationQuarantine(p)
}

func federationIssuesForSnapshot(ctx context.Context, tx *sql.Tx, projectID int64) ([]db.Issue, error) {
	rows, err := tx.QueryContext(ctx,
		issueSelect+` WHERE i.project_id = ? ORDER BY i.id ASC`, projectID)
	if err != nil {
		return nil, fmt.Errorf("list federation snapshot issues: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []db.Issue
	for rows.Next() {
		issue, err := scanIssue(ctx, rows)
		if err != nil {
			return nil, err
		}
		out = append(out, issue)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (d *Store) federationIssueSnapshotPayload(ctx context.Context, tx *sql.Tx, issue db.Issue) (string, error) {
	return d.federationIssueSnapshotPayloadWithLinks(ctx, tx, issue, false)
}

func (d *Store) federationAdoptionIssueSnapshotPayload(ctx context.Context, tx *sql.Tx, issue db.Issue) (string, error) {
	return d.federationIssueSnapshotPayloadWithLinks(ctx, tx, issue, true)
}

func (d *Store) federationIssueSnapshotPayloadWithLinks(ctx context.Context, tx *sql.Tx, issue db.Issue, includeSameProjectIncoming bool) (string, error) {
	labels, err := federationIssueLabels(ctx, tx, issue.ID)
	if err != nil {
		return "", err
	}
	links, err := federationIssueLinks(ctx, tx, issue.ID, includeSameProjectIncoming)
	if err != nil {
		return "", err
	}
	comments, err := federationIssueComments(ctx, tx, issue.ID)
	if err != nil {
		return "", err
	}
	recurrenceUID, err := federationIssueRecurrenceUID(ctx, tx, issue.RecurrenceID)
	if err != nil {
		return "", err
	}
	occurrenceKey := ""
	if issue.OccurrenceKey != nil {
		occurrenceKey = *issue.OccurrenceKey
	}
	return buildIssueCreatedPayload(db.IssueDocumentPayload{
		UID:                 issue.UID,
		ShortID:             issue.ShortID,
		Title:               issue.Title,
		Body:                issue.Body,
		Author:              issue.Author,
		Owner:               issue.Owner,
		AssignmentExpiresOn: formatOptionalSQLiteTime(issue.AssignmentExpiresOn),
		Priority:            issue.Priority,
		Status:              issue.Status,
		ClosedReason:        issue.ClosedReason,
		ClosedAt:            formatOptionalSQLiteTime(issue.ClosedAt),
		DeletedAt:           formatOptionalSQLiteTime(issue.DeletedAt),
		Metadata:            jsontext.Value(issue.Metadata),
		Labels:              labels,
		Links:               links,
		Comments:            comments,
		CreatedAt:           issue.CreatedAt.UTC().Format(sqliteTimeFormat),
		UpdatedAt:           issue.UpdatedAt.UTC().Format(sqliteTimeFormat),
		Revision:            issue.Revision,
		RecurrenceUID:       recurrenceUID,
		OccurrenceKey:       occurrenceKey,
	})
}

func federationIssueLabels(ctx context.Context, tx *sql.Tx, issueID int64) ([]string, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT label FROM issue_labels WHERE issue_id = ? ORDER BY label ASC`, issueID)
	if err != nil {
		return nil, fmt.Errorf("list federation snapshot labels: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var label string
		if err := rows.Scan(&label); err != nil {
			return nil, fmt.Errorf("scan federation snapshot label: %w", err)
		}
		out = append(out, label)
	}
	return out, rows.Err()
}

func federationIssueLinks(ctx context.Context, tx *sql.Tx, issueID int64, includeSameProjectIncoming bool) ([]db.IssueDocumentLink, error) {
	// For adoption and repeated-adoption comparison snapshots, include incoming
	// same-project blocks and related links so a new or newer issue carries
	// links pointing to it from an unchanged peer. Move snapshots keep incoming
	// links cross-project-only so a stale link authored by another user is not
	// embedded without historical proof on the moved issue.
	incomingFilter := `peer.project_id <> (SELECT project_id FROM issues WHERE id = ?)`
	if includeSameProjectIncoming {
		incomingFilter = `(l.type IN ('blocks', 'related') OR ` + incomingFilter + `)`
	}
	//nolint:gosec // Only a fixed SQL predicate is selected; issueID stays bound.
	rows, err := tx.QueryContext(ctx, `
		SELECT l.type, peer.short_id, peer.uid, 0 AS incoming, l.author, CAST(l.created_at AS TEXT)
		  FROM links l
		  JOIN issues peer ON peer.id = l.to_issue_id
		 WHERE l.from_issue_id = ?
		UNION ALL
		SELECT l.type, peer.short_id, peer.uid,
		       CASE WHEN l.type = 'related' THEN 0 ELSE 1 END AS incoming,
		       l.author, CAST(l.created_at AS TEXT)
		  FROM links l
		  JOIN issues peer ON peer.id = l.from_issue_id
		 WHERE l.to_issue_id = ?
		   AND `+incomingFilter+`
		 ORDER BY type ASC, uid ASC, incoming ASC`, issueID, issueID, issueID)
	if err != nil {
		return nil, fmt.Errorf("list federation snapshot links: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []db.IssueDocumentLink
	for rows.Next() {
		var link db.IssueDocumentLink
		var createdAt string
		if err := rows.Scan(&link.Type, &link.ToShortID, &link.ToIssueUID, &link.Incoming, &link.Author, &createdAt); err != nil {
			return nil, fmt.Errorf("scan federation snapshot link: %w", err)
		}
		link.CreatedAt, err = snapshotLinkCreatedAt(createdAt)
		if err != nil {
			return nil, fmt.Errorf("federation snapshot link %s %s: %w", link.Type, link.ToIssueUID, err)
		}
		out = append(out, link)
	}
	return out, rows.Err()
}

// snapshotLinkCreatedAt keeps valid RFC3339 link timestamps verbatim (preserving
// both SQLite's fixed 3-digit millisecond default and nanosecond snapshot dates)
// and normalizes non-RFC3339 SQLite datetime text to RFC3339 UTC. It rejects
// text that parses as neither, so a corrupt row never reaches peers.
func snapshotLinkCreatedAt(raw string) (string, error) {
	if _, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return raw, nil
	}
	parsed, err := db.ParseFederatedTimestamp(raw)
	if err != nil {
		return "", err
	}
	utc := parsed.UTC()
	if utc.Nanosecond()%int(time.Millisecond) == 0 {
		return utc.Format(sqliteTimeFormat), nil
	}
	return utc.Format(time.RFC3339Nano), nil
}

func federationIssueComments(ctx context.Context, tx *sql.Tx, issueID int64) ([]db.IssueDocumentComment, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT uid, author, body, created_at, teammate, reply_to_uid, reply_kind, edited_at
		  FROM comments
		 WHERE issue_id = ?
		 ORDER BY id ASC`, issueID)
	if err != nil {
		return nil, fmt.Errorf("list federation snapshot comments: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []db.IssueDocumentComment
	for rows.Next() {
		var (
			comment            db.IssueDocumentComment
			createdAt          sql.NullTime
			teammate           sql.NullString
			replyTo, replyKind sql.NullString
			editedAt           sql.NullTime
		)
		if err := rows.Scan(&comment.CommentUID, &comment.Author, &comment.Body, &createdAt, &teammate, &replyTo, &replyKind, &editedAt); err != nil {
			return nil, fmt.Errorf("scan federation snapshot comment: %w", err)
		}
		if createdAt.Valid {
			comment.CreatedAt = createdAt.Time.UTC().Format(sqliteCommentTimeFormat)
		}
		comment.Teammate = teammate.String
		comment.ReplyToUID, comment.ReplyKind = replyTo.String, replyKind.String
		if editedAt.Valid {
			comment.EditedAt = editedAt.Time.UTC().Format(sqliteCommentTimeFormat)
		}
		out = append(out, comment)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := db.SnapshotCommentDisplays(ctx, tx.QueryContext, issueID, func(int) string { return "?" }, out); err != nil {
		return nil, err
	}
	return out, nil
}

func federationIssueRecurrenceUID(ctx context.Context, tx *sql.Tx, recurrenceID *int64) (string, error) {
	if recurrenceID == nil {
		return "", nil
	}
	var uid string
	if err := tx.QueryRowContext(ctx,
		`SELECT uid FROM recurrences WHERE id = ?`, *recurrenceID).Scan(&uid); err != nil {
		return "", fmt.Errorf("lookup federation snapshot recurrence uid: %w", err)
	}
	return uid, nil
}

func federationFoldEvents(ctx context.Context, tx *sql.Tx, projectID int64) ([]db.FoldEvent, error) {
	return federationFoldEventsOfTypes(ctx, tx, projectID, nil)
}

// federationFoldEventsOfTypes lists a project's fold events in event order,
// limited to eventTypes when it is non-empty. Restricting the types keeps the
// payload of every irrelevant event out of the query and out of the fold, which
// matters because the caller may run this across a whole binding group.
func federationFoldEventsOfTypes(
	ctx context.Context,
	tx *sql.Tx,
	projectID int64,
	eventTypes []string,
) ([]db.FoldEvent, error) {
	return federationFoldEventsScoped(ctx, tx, projectID, eventTypes, nil)
}

type federationFoldScope struct {
	issueUIDs        []string
	extraHistoryUIDs []string
	extraMovedUIDs   []string
}

func federationFoldEventsForIssues(ctx context.Context, tx *sql.Tx, projectID int64, issueScope []string) ([]db.FoldEvent, error) {
	return federationFoldEventsScoped(ctx, tx, projectID, nil, issueScope)
}

func federationFoldEventsForIssuesWithPending(
	ctx context.Context,
	tx *sql.Tx,
	projectID int64,
	scope federationFoldScope,
	applyMoveBaseline bool,
) ([]db.FoldEvent, error) {
	query, args := federationFoldEventsQueryWithScope(projectID, nil, scope)
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list federated events: %w", err)
	}
	return scanFederationFoldEventsWithBaseline(rows, applyMoveBaseline)
}

func federationFoldEventsScoped(ctx context.Context, tx *sql.Tx, projectID int64, eventTypes, issueScope []string) ([]db.FoldEvent, error) {
	query, args := federationFoldEventsQuery(projectID, eventTypes, issueScope)
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list federated events: %w", err)
	}
	return scanFederationFoldEvents(rows)
}

// federationFoldEventsQuery builds the fold query. Other projects' events join
// an issue's history after a retained move or a recorded snapshot relocation.
func federationFoldEventsQuery(projectID int64, eventTypes, issueScope []string) (string, []any) {
	return federationFoldEventsQueryWithScope(projectID, eventTypes, federationFoldScope{issueUIDs: issueScope})
}

func encodeFederationUIDArray(uids []string) string {
	if len(uids) == 0 {
		return "[]"
	}
	encoded, _ := json.Marshal(uids)
	return string(encoded)
}

func encodeFederationProjectIDArray(projectIDs []int64) string {
	if len(projectIDs) == 0 {
		return "[]"
	}
	encoded, _ := json.Marshal(projectIDs)
	return string(encoded)
}

func federationFoldEventsQueryWithScope(projectID int64, eventTypes []string, scope federationFoldScope) (string, []any) {
	if len(scope.issueUIDs) > 0 {
		return federationFoldEventsScopedQuery(projectID, eventTypes, scope)
	}
	return federationFoldEventsForProjectsQuery([]int64{projectID}, eventTypes, false)
}

func federationFoldEventsForProjects(
	ctx context.Context,
	tx *sql.Tx,
	projectIDs []int64,
) ([]db.FoldEvent, error) {
	if len(projectIDs) == 0 {
		return nil, nil
	}
	query, args := federationFoldEventsForProjectsQuery(projectIDs, nil, true)
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list federated events: %w", err)
	}
	return scanFederationFoldEvents(rows)
}

// Keep document clocks and ownership for move baselines and author rewrites.
// Fetch payloads separately so the history scan can use the covering index.
const linkHistoryPayload = `(SELECT CASE
   WHEN e.type NOT IN ('issue.created','issue.snapshot') THEN payload
   WHEN COALESCE(payload -> 'links', 'null') IN ('null','[]') THEN '{}'
   ELSE json_object('links', payload -> 'links')
 END FROM events WHERE id = e.id)`

// federationFoldEventsForProjectsQuery reads own history for the target
// projects through idx_events_project and external moved/relocated issue
// history through the partial move/reset indexes and idx_events_issue_uid_id,
// avoiding full-table event scans across unrelated projects.
//
// A recorded snapshot relocation joins the issue's history in both of its
// projects, as a retained move does. A project's snapshot stays out when, in
// fold order, a relocation took the issue away from that project before it and
// no accepted relocation brought the issue back in between: only that
// project's own pull may accept it. An issue with a retained move already joins
// every project's history through the moved clause, so this gate never applies
// to it.
func federationFoldEventsForProjectsQuery(projectIDs []int64, eventTypes []string, linksOnly bool) (string, []any) {
	args := []any{encodeFederationProjectIDArray(projectIDs)}
	typeFilter := ""
	if len(eventTypes) > 0 {
		placeholders := make([]string, 0, len(eventTypes))
		for _, eventType := range eventTypes {
			placeholders = append(placeholders, fmt.Sprintf("?%d", len(args)+1))
			args = append(args, eventType)
		}
		//nolint:gosec // G202: generated ? placeholders only; values are bound separately.
		typeFilter = " AND e.type IN (" + strings.Join(placeholders, ",") + ")"
	}
	payload, order := "e.payload", " ORDER BY id ASC"
	external := "events e ON e.issue_uid = u.uid"
	relocation := "events m ON m.uid = json_extract(reset.payload,'$.move_event_uid')"
	if linksOnly {
		payload, order = linkHistoryPayload, "" // FoldEvents sorts by logical clock.
		// SQLite matches the partial index only with literal event types.
		types := " IN (" + feddb.FederationLinkAffectingEventTypesSQL() + ")"
		typeFilter = " AND e.type" + types
		// Seek by issue or event UID, then read clocks past payload from the covering index.
		external = "events h ON h.issue_uid = u.uid CROSS JOIN events e INDEXED BY idx_events_link_history ON e.project_id = h.project_id AND e.id = h.id"
		relocation = "events h ON h.uid = json_extract(reset.payload,'$.move_event_uid') CROSS JOIN events m INDEXED BY idx_events_link_history ON m.project_id = h.project_id AND m.id = h.id AND m.type" + types
	}
	//nolint:gosec // G202: only fixed SQL clauses and bound placeholder indices are concatenated.
	query := `
WITH target_projects(id) AS MATERIALIZED (
       SELECT DISTINCT CAST(value AS INTEGER) FROM json_each(?1)
     ),
     moved_candidates(uid) AS MATERIALIZED (
       SELECT DISTINCT m.issue_uid
         FROM projects pm
         CROSS JOIN events m ON m.project_id = pm.id AND m.type = 'issue.moved'
        WHERE m.issue_uid IS NOT NULL
     ),
     moved_uids(uid) AS MATERIALIZED (
       SELECT c.uid
         FROM moved_candidates c
        WHERE EXISTS(SELECT 1 FROM issues i WHERE i.uid = c.uid AND i.project_id IN (SELECT id FROM target_projects))
           OR EXISTS(SELECT 1 FROM events h WHERE h.issue_uid = c.uid AND h.project_id IN (SELECT id FROM target_projects))
     ),
     reloc_resets(issue_uid, reset_project_id, move_project_id, m_ms, m_cnt, m_orig, m_uid) AS MATERIALIZED (
       SELECT reset.issue_uid, reset.project_id, m.project_id,
              m.hlc_physical_ms, m.hlc_counter, m.origin_instance_uid, m.uid
         FROM events reset
         JOIN ` + relocation + ` AND m.type = 'issue.snapshot'
        WHERE reset.type = 'sync.reset_required'
          AND +reset.issue_uid IS NOT NULL
          AND reset.issue_uid NOT IN (SELECT uid FROM moved_uids)
          AND (EXISTS(SELECT 1 FROM issues i WHERE i.uid = reset.issue_uid AND i.project_id IN (SELECT id FROM target_projects))
            OR EXISTS(SELECT 1 FROM events h WHERE h.issue_uid = reset.issue_uid AND h.project_id IN (SELECT id FROM target_projects)))
     ),
     ext_uids(uid) AS MATERIALIZED (
       SELECT uid FROM moved_uids
       UNION
       SELECT issue_uid FROM reloc_resets
     )
SELECT uid, origin_instance_uid, project_uid, issue_uid, related_issue_uid,
       type, actor, payload, hlc_physical_ms, hlc_counter, created_at
FROM (
  SELECT e.id, e.uid, e.origin_instance_uid, p.uid AS project_uid, e.issue_uid, e.related_issue_uid,
         e.type, e.actor, ` + payload + ` AS payload, e.hlc_physical_ms, e.hlc_counter, e.created_at
    FROM target_projects tp
    CROSS JOIN events e ON e.project_id = tp.id
    JOIN projects p ON p.id = e.project_id
   WHERE 1=1` + typeFilter + `
  UNION ALL
  SELECT e.id, e.uid, e.origin_instance_uid, p.uid AS project_uid, e.issue_uid, e.related_issue_uid,
         e.type, e.actor, ` + payload + ` AS payload, e.hlc_physical_ms, e.hlc_counter, e.created_at
    FROM ext_uids u
    CROSS JOIN ` + external + `
    JOIN projects p ON p.id = e.project_id
   WHERE e.project_id NOT IN (SELECT id FROM target_projects)
     AND (e.issue_uid IN (SELECT uid FROM moved_uids)
       OR (EXISTS(SELECT 1 FROM reloc_resets r WHERE r.issue_uid = e.issue_uid AND (r.move_project_id = e.project_id OR r.reset_project_id = e.project_id))
           AND NOT (e.type = 'issue.snapshot' AND EXISTS(SELECT 1 FROM reloc_resets r
             WHERE r.issue_uid = e.issue_uid AND r.reset_project_id = e.project_id
               AND (e.hlc_physical_ms, e.hlc_counter, e.origin_instance_uid, e.uid) > (r.m_ms, r.m_cnt, r.m_orig, r.m_uid)
               AND NOT EXISTS(SELECT 1 FROM reloc_resets back
                 WHERE back.issue_uid = e.issue_uid AND back.move_project_id = e.project_id
                   AND (back.m_ms, back.m_cnt, back.m_orig, back.m_uid) > (r.m_ms, r.m_cnt, r.m_orig, r.m_uid)
                   AND (back.m_ms, back.m_cnt, back.m_orig, back.m_uid) <= (e.hlc_physical_ms, e.hlc_counter, e.origin_instance_uid, e.uid))))))` + typeFilter + `
)` + order
	return query, args
}

// federationFoldEventsScopedQuery drives issue-scoped history reads from the
// requested UID list via CROSS JOIN so SQLite seeks idx_events_issue_uid_id
// instead of scanning events across unrelated projects.
func federationFoldEventsScopedQuery(projectID int64, eventTypes []string, scope federationFoldScope) (string, []any) {
	args := []any{projectID, encodeFederationUIDArray(scope.issueUIDs)}
	extraHistoryClause := ""
	if len(scope.extraHistoryUIDs) > 0 {
		args = append(args, encodeFederationUIDArray(scope.extraHistoryUIDs))
		extraHistoryClause = fmt.Sprintf("s.uid IN (SELECT value FROM json_each(?%d)) OR ", len(args))
	}
	extraMovedClause := ""
	if len(scope.extraMovedUIDs) > 0 {
		args = append(args, encodeFederationUIDArray(scope.extraMovedUIDs))
		extraMovedClause = fmt.Sprintf("h.uid IN (SELECT value FROM json_each(?%d)) OR ", len(args))
	}
	typeFilter := ""
	if len(eventTypes) > 0 {
		placeholders := make([]string, 0, len(eventTypes))
		for _, eventType := range eventTypes {
			placeholders = append(placeholders, fmt.Sprintf("?%d", len(args)+1))
			args = append(args, eventType)
		}
		//nolint:gosec // G202: generated ? placeholders only; values are bound separately.
		typeFilter = " AND e.type IN (" + strings.Join(placeholders, ",") + ")"
	}
	//nolint:gosec // G202: only fixed SQL clauses and bound placeholder indices are concatenated.
	query := `
WITH scope(uid) AS MATERIALIZED (SELECT DISTINCT value FROM json_each(?2)),
     in_history(uid) AS MATERIALIZED (
       SELECT s.uid FROM scope s
        WHERE ` + extraHistoryClause + `EXISTS(SELECT 1 FROM issues i WHERE i.uid=s.uid AND i.project_id=?1)
           OR EXISTS(SELECT 1 FROM events h WHERE h.issue_uid=s.uid AND h.project_id=?1)
     ),
     moved_uids(uid) AS MATERIALIZED (
       SELECT h.uid FROM in_history h
        WHERE ` + extraMovedClause + `EXISTS(SELECT 1 FROM events m WHERE m.issue_uid=h.uid AND m.type='issue.moved')
     ),
     reloc_resets(issue_uid, reset_project_id, move_project_id, m_ms, m_cnt, m_orig, m_uid) AS MATERIALIZED (
       SELECT reset.issue_uid, reset.project_id, m.project_id,
              m.hlc_physical_ms, m.hlc_counter, m.origin_instance_uid, m.uid
         FROM in_history h
         CROSS JOIN events reset ON reset.issue_uid=h.uid AND reset.type='sync.reset_required'
         JOIN events m ON m.uid = json_extract(reset.payload,'$.move_event_uid') AND m.type='issue.snapshot'
        WHERE h.uid NOT IN (SELECT uid FROM moved_uids)
     )
SELECT uid, origin_instance_uid, project_uid, issue_uid, related_issue_uid,
       type, actor, payload, hlc_physical_ms, hlc_counter, created_at
FROM (
  SELECT e.id, e.uid, e.origin_instance_uid, p.uid AS project_uid, e.issue_uid, e.related_issue_uid,
         e.type, e.actor, e.payload, e.hlc_physical_ms, e.hlc_counter, e.created_at
    FROM events e JOIN projects p ON p.id=e.project_id
   WHERE e.project_id=?1 AND e.type LIKE 'project.%'
     AND (e.issue_uid IS NULL OR e.issue_uid NOT IN (SELECT uid FROM scope))` + typeFilter + `
  UNION ALL
  SELECT e.id, e.uid, e.origin_instance_uid, p.uid AS project_uid, e.issue_uid, e.related_issue_uid,
         e.type, e.actor, e.payload, e.hlc_physical_ms, e.hlc_counter, e.created_at
    FROM scope s
    CROSS JOIN events e ON e.issue_uid = s.uid
    JOIN projects p ON p.id = e.project_id
   WHERE (e.project_id=?1
      OR e.issue_uid IN (SELECT uid FROM moved_uids)
      OR (EXISTS(SELECT 1 FROM reloc_resets r WHERE r.issue_uid=e.issue_uid AND (r.move_project_id=e.project_id OR r.reset_project_id=e.project_id))
          AND NOT (e.type='issue.snapshot' AND EXISTS(SELECT 1 FROM reloc_resets r
            WHERE r.issue_uid=e.issue_uid AND r.reset_project_id=e.project_id
              AND (e.hlc_physical_ms, e.hlc_counter, e.origin_instance_uid, e.uid) > (r.m_ms, r.m_cnt, r.m_orig, r.m_uid)
              AND NOT EXISTS(SELECT 1 FROM reloc_resets back
                WHERE back.issue_uid=e.issue_uid AND back.move_project_id=e.project_id
                  AND (back.m_ms, back.m_cnt, back.m_orig, back.m_uid) > (r.m_ms, r.m_cnt, r.m_orig, r.m_uid)
                  AND (back.m_ms, back.m_cnt, back.m_orig, back.m_uid) <= (e.hlc_physical_ms, e.hlc_counter, e.origin_instance_uid, e.uid))))))` + typeFilter + `
)
ORDER BY id ASC`
	return query, args
}

func scanFederationFoldEvents(rows *sql.Rows) ([]db.FoldEvent, error) {
	return scanFederationFoldEventsWithBaseline(rows, true)
}

func scanFederationFoldEventsWithBaseline(rows *sql.Rows, applyMoveBaseline bool) ([]db.FoldEvent, error) {
	defer func() { _ = rows.Close() }()
	var out []db.FoldEvent
	for rows.Next() {
		var (
			e               db.FoldEvent
			projectUID      string
			payload         string
			issueUID        sql.NullString
			relatedIssueUID sql.NullString
			createdAt       time.Time
		)
		if err := rows.Scan(&e.UID, &e.OriginInstanceUID, &projectUID, &issueUID,
			&relatedIssueUID, &e.Type, &e.Actor, &payload, &e.HLCPhysicalMS,
			&e.HLCCounter, &createdAt); err != nil {
			return nil, fmt.Errorf("scan federated event: %w", err)
		}
		e.ProjectUID = projectUID
		if issueUID.Valid {
			e.IssueUID = issueUID.String
		}
		if relatedIssueUID.Valid {
			e.RelatedIssueUID = relatedIssueUID.String
		}
		e.Payload = jsontext.Value(payload)
		e.CreatedAt = createdAt.UTC().Format(sqliteTimeFormat)
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if applyMoveBaseline {
		return feddb.FederationMoveBaselineEvents(out), nil
	}
	return out, nil
}

func projectUIDTx(ctx context.Context, tx *sql.Tx, projectID int64) (string, error) {
	var uid string
	err := tx.QueryRowContext(ctx,
		`SELECT uid FROM projects WHERE id = ?`, projectID).Scan(&uid)
	if errors.Is(err, sql.ErrNoRows) {
		// Surface the domain not-found sentinel so callers (e.g. the daemon
		// leave route) can map a missing project to 404 via errors.Is.
		return "", db.ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("lookup project uid: %w", err)
	}
	return uid, nil
}

// Reset removes replica evidence with its event provenance after ordinary
// pending-publication and integration guards succeed.
func clearFederatedProjection(ctx context.Context, tx *sql.Tx, projectID int64) error {
	if err := feddb.SaveFederationRecurrences(ctx, tx, projectID); err != nil {
		return err
	}
	if err := feddb.SaveFederationImportMappings(ctx, tx, projectID); err != nil {
		return err
	}
	if err := publications.EnsureNoPending(ctx, tx, projectID, 0); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM cron_runs WHERE project_id=$1`, projectID); err != nil {
		return err
	}
	for _, table := range []string{"cron_jobs", "cron_workflows"} {
		//nolint:gosec // Table comes from the fixed cron table list; project ID is bound.
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE project_id=$1", projectID); err != nil {
			return err
		}
	}

	// Links are project-independent edges (storage v16), so the project scope
	// comes from the endpoints: drop every link touching one of this
	// project's issues before the issues themselves go.
	// Delete terminal requests first so the remaining rows protect their issues.
	stmts := []struct {
		sql  string
		args []any
	}{
		{`DELETE FROM pending_claim_requests WHERE project_id = ? AND (resolved_at IS NOT NULL OR rejected_at IS NOT NULL)`, []any{projectID}},
		{`DELETE FROM issue_claims WHERE project_id = ?`, []any{projectID}},
		{`DELETE FROM issue_labels WHERE issue_id IN (SELECT id FROM issues WHERE project_id = ?)`, []any{projectID}},
		{`DELETE FROM comments WHERE issue_id IN (SELECT id FROM issues WHERE project_id = ?)`, []any{projectID}},
		{`DELETE FROM links
		   WHERE from_issue_id IN (SELECT id FROM issues WHERE project_id = ?)
		      OR to_issue_id   IN (SELECT id FROM issues WHERE project_id = ?)`, []any{projectID, projectID}},
		{`DELETE FROM issues WHERE project_id = ? AND NOT EXISTS (SELECT 1 FROM pending_claim_requests r WHERE r.issue_id = issues.id)`, []any{projectID}},
	}
	for _, stmt := range stmts {
		if _, err := tx.ExecContext(ctx, stmt.sql, stmt.args...); err != nil {
			return fmt.Errorf("clear federated projection: %w", err)
		}
	}
	return feddb.PruneClaimRetainedImportMappings(ctx, tx, projectID)
}

func reconcileFederatedIssues(
	ctx context.Context, tx *sql.Tx, projectID int64, projection db.FoldProjection, bumped map[int64]struct{},
) (map[string]int64, error) {
	existing, err := federatedIssueRowsByUID(ctx, tx, projectID, nil)
	if err != nil {
		return nil, err
	}
	return reconcileFederatedIssuesFromRows(ctx, tx, projectID, projection, existing, bumped)
}

func reconcileFederatedIssuesFromRows(ctx context.Context, tx *sql.Tx, projectID int64, projection db.FoldProjection, existing map[string]federatedIssueRow, bumped map[int64]struct{}) (map[string]int64, error) {
	out := map[string]int64{}
	for _, issue := range projection.SortedIssues() {
		uid := issue.UID
		var existingRow *federatedIssueRow
		if row, ok := existing[uid]; ok {
			existingRow = &row
		}
		shortID, err := resolveFederatedIssueShortID(ctx, tx, projectID, issue.UID, issue.ShortID, existingRow)
		if err != nil {
			return nil, fmt.Errorf("resolve federated issue short_id %s: %w", uid, err)
		}
		issueValues, err := federatedIssueValues(issue, shortID, projection.IssueMetadata[uid])
		if err != nil {
			return nil, err
		}
		if row, ok := existing[uid]; ok {
			if slices.Equal(issueValues, row.values) {
				out[uid] = row.id
				continue
			}
			if err := rejectExternalRootContentMutationTx(
				ctx, tx, row.id,
				issue.Title != row.title || issue.Body != row.body || (issue.DeletedAt != nil) != row.deleted,
			); err != nil {
				if errors.Is(err, db.ErrExternalRootContentOwned) {
					return nil, fmt.Errorf("%w: %w", db.ErrFederationIngestValidation, err)
				}
				return nil, err
			}
			args := append([]any{}, issueValues...)
			args = append(args, issue.Title, issue.Body)
			args = append(args, row.id)
			args = append(args, issueValues...)
			res, err := tx.ExecContext(ctx, `
					UPDATE issues
					   SET short_id = ?,
					       title = ?,
				       body = ?,
				       status = ?,
				       closed_reason = ?,
				       owner = ?,
				       assignment_expires_on = ?,
				       priority = ?,
				       author = ?,
				       created_at = ?,
				       updated_at = ?,
				       closed_at = ?,
					       deleted_at = ?,
					       metadata = ?,
					       revision = revision + 1,
					       content_revision = content_revision + CASE
					           WHEN title IS NOT ? OR body IS NOT ? THEN 1
					           ELSE 0
					       END
					 WHERE id = ?
					   AND (
					       short_id IS NOT ? OR
					       title IS NOT ? OR
					       body IS NOT ? OR
					       status IS NOT ? OR
				       closed_reason IS NOT ? OR
				       owner IS NOT ? OR
				       assignment_expires_on IS NOT ? OR
				       priority IS NOT ? OR
					       author IS NOT ? OR
					       created_at IS NOT ? OR
					       updated_at IS NOT ? OR
					       closed_at IS NOT ? OR
					       deleted_at IS NOT ? OR
					       metadata IS NOT ?
					   )`,
				args...)
			if err != nil {
				return nil, fmt.Errorf("update federated issue %s: %w", uid, err)
			}
			if bumped != nil {
				if affected, aErr := res.RowsAffected(); aErr == nil && affected > 0 {
					bumped[row.id] = struct{}{}
				}
			}
			out[uid] = row.id
			continue
		}
		res, err := tx.ExecContext(ctx, `
			INSERT INTO issues(
				uid, project_id, short_id, title, body, status, closed_reason,
				owner, assignment_expires_on, priority, author, created_at, updated_at, closed_at,
				deleted_at, metadata, revision
			)
			VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1)`,
			append([]any{issue.UID, projectID}, issueValues...)...)
		if err != nil {
			return nil, fmt.Errorf("insert federated issue %s: %w", uid, err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			return nil, err
		}
		if err := feddb.RestoreFederationRecurrence(ctx, tx, projectID, id, issue.UID); err != nil {
			return nil, err
		}
		if bumped != nil {
			bumped[id] = struct{}{}
		}
		out[uid] = id
	}
	return out, nil
}

func resolveFederatedIssueShortID(
	ctx context.Context,
	tx *sql.Tx,
	projectID int64,
	issueUID string,
	preferred string,
	existing *federatedIssueRow,
) (string, error) {
	minLength := shortid.MinLength
	if preferred != "" {
		if !shortid.Valid(preferred) {
			return "", fmt.Errorf("invalid federated short_id %q", preferred)
		}
		derived, err := shortid.Derive(issueUID, len(preferred))
		if err != nil {
			return "", fmt.Errorf("validate federated short_id %q against uid %q: %w", preferred, issueUID, err)
		}
		if preferred != derived {
			return "", fmt.Errorf("federated short_id %q does not match uid %q suffix at length %d (expected %q)",
				preferred, issueUID, len(preferred), derived)
		}
		minLength = len(preferred)
	}
	// The stored ID is the UID's suffix and unique in its project,
	// so the allocator would return it unchanged.
	if existing != nil && (preferred == "" || preferred == existing.shortID) {
		return existing.shortID, nil
	}
	if existing != nil && len(existing.shortID) > minLength {
		minLength = len(existing.shortID)
	}
	shortID, err := assignShortIDIn(ctx, tx, []int64{projectID}, issueUID, minLength)
	if err != nil {
		return "", fmt.Errorf("assign federated short_id: %w", err)
	}
	return shortID, nil
}

type federatedIssueRow struct {
	values  []any
	id      int64
	shortID string
	title   string
	body    string
	deleted bool
}

func federatedIssueValues(issue db.FoldIssue, shortID string, metadata jsontext.Value) ([]any, error) {
	if len(metadata) == 0 {
		metadata = jsontext.Value(`{}`)
	}
	updatedAt := issue.UpdatedAt
	if updatedAt == "" {
		updatedAt = issue.CreatedAt
	}
	values := []any{shortID, issue.Title, issue.Body, nonEmptyStatus(issue.Status), issue.ClosedReason, issue.Owner,
		issue.AssignmentExpiresOn, issue.Priority, nonEmptyAuthor(issue.Author), nonEmptyTime(issue.CreatedAt),
		nonEmptyTime(updatedAt), optionalStringValue(issue.ClosedAt), optionalStringValue(issue.DeletedAt), string(metadata)}
	for i, value := range values {
		var err error
		values[i], err = driver.DefaultParameterConverter.ConvertValue(value)
		if err != nil {
			return nil, err
		}
	}
	return values, nil
}

func federatedIssueRowsByUID(ctx context.Context, tx *sql.Tx, projectID int64, stamp *federationRowHasher, issueScope ...string) (map[string]federatedIssueRow, error) {
	var query string
	var args []any
	if len(issueScope) > 0 {
		query = `WITH scope(uid) AS MATERIALIZED (SELECT DISTINCT value FROM json_each(?))
SELECT i.uid, i.id, i.short_id, i.title, i.body, i.status, i.closed_reason, i.owner,
 CAST(i.assignment_expires_on AS TEXT), i.priority, i.author, CAST(i.created_at AS TEXT),
 CAST(i.updated_at AS TEXT), CAST(i.closed_at AS TEXT), CAST(i.deleted_at AS TEXT), i.metadata
 FROM scope s
 CROSS JOIN issues i ON i.uid = s.uid
 WHERE i.project_id = ?`
		args = []any{encodeFederationUIDArray(issueScope), projectID}
	} else {
		query = `SELECT uid, id, short_id, title, body, status, closed_reason, owner,
 CAST(assignment_expires_on AS TEXT), priority, author, CAST(created_at AS TEXT),
 CAST(updated_at AS TEXT), CAST(closed_at AS TEXT), CAST(deleted_at AS TEXT), metadata
 FROM issues WHERE project_id = ?`
		args = []any{projectID}
	}
	if stamp != nil {
		query += " ORDER BY id"
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list federated issue rows: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]federatedIssueRow{}
	for rows.Next() {
		var uid string
		var row federatedIssueRow
		var status, closedReason, owner, assignmentExpiresOn, priority, author any
		var createdAt, updatedAt, closedAt, deletedAt, metadata any
		if err := rows.Scan(&uid, &row.id, &row.shortID, &row.title, &row.body, &status, &closedReason, &owner,
			&assignmentExpiresOn, &priority, &author, &createdAt, &updatedAt, &closedAt, &deletedAt, &metadata); err != nil {
			return nil, fmt.Errorf("scan federated issue row: %w", err)
		}
		row.deleted = deletedAt != nil
		row.values = []any{row.shortID, row.title, row.body, status, closedReason, owner, assignmentExpiresOn,
			priority, author, createdAt, updatedAt, closedAt, deletedAt, metadata}
		if stamp != nil {
			stamp.write(1, append([]any{uid, row.id}, row.values...)...)
		}
		if stamp == nil || !stamp.only {
			out[uid] = row
		}
	}
	return out, rows.Err()
}

func reconcileFederatedComments(
	ctx context.Context, tx *sql.Tx, projectID int64, issueIDs map[string]int64, projection db.FoldProjection,
) error {
	existing, err := federatedCommentRowsByUID(ctx, tx, projectID, nil)
	if err != nil {
		return err
	}
	return reconcileFederatedCommentsFromRows(ctx, tx, issueIDs, projection, existing)
}

func reconcileFederatedCommentsFromRows(ctx context.Context, tx *sql.Tx, issueIDs map[string]int64, projection db.FoldProjection, existing map[string]federatedCommentRow) error {
	sorted := projection.SortedComments()
	desired := make(map[string]struct{}, len(sorted))
	for _, comment := range sorted {
		desired[comment.UID] = struct{}{}
	}
	for uid, row := range existing {
		if _, ok := desired[uid]; ok {
			continue
		}
		owned, err := federatedExternalCommentOwnedTx(ctx, tx, row.id)
		if err != nil {
			return err
		}
		if owned {
			return fmt.Errorf("%w: %w", db.ErrFederationIngestValidation, db.ErrExternalCommentContentOwned)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM comments WHERE id = ?`, row.id); err != nil {
			return fmt.Errorf("delete stale federated comment %s: %w", uid, err)
		}
	}
	for _, comment := range sorted {
		uid := comment.UID
		issueID, ok := issueIDs[comment.IssueUID]
		if !ok {
			return fmt.Errorf("federated comment %s references unknown issue %s", uid, comment.IssueUID)
		}
		if row, ok := existing[uid]; ok {
			if row.issueID == issueID && row.author == nonEmptyAuthor(comment.Author) &&
				row.body == comment.Body && row.teammate == comment.Teammate &&
				row.createdAt == nonEmptyTime(comment.CreatedAt) && row.sameEditTime(comment.EditedAt) {
				continue
			}
			owned, err := federatedExternalCommentOwnedTx(ctx, tx, row.id)
			if err != nil {
				return err
			}
			if owned {
				if comment.Body != row.body || comment.Teammate != row.teammate {
					return fmt.Errorf("%w: %w", db.ErrFederationIngestValidation, db.ErrExternalCommentContentOwned)
				}
				continue
			}
			if _, err := tx.ExecContext(ctx,
				`UPDATE comments SET issue_id = ?, author = ?, body = ?, created_at = ?, teammate = NULLIF(?, ''), reply_to_uid=NULLIF(?, ''), reply_kind=NULLIF(?, ''), edited_at=NULLIF(?, '') WHERE id = ?`,
				issueID, nonEmptyAuthor(comment.Author), comment.Body, nonEmptyTime(comment.CreatedAt), comment.Teammate, comment.ReplyToUID, comment.ReplyKind, comment.EditedAt, row.id); err != nil {
				return fmt.Errorf("update federated comment %s: %w", uid, err)
			}
			continue
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO comments(uid, issue_id, author, body, created_at, teammate, reply_to_uid, reply_kind, edited_at) VALUES(?, ?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''))`,
			comment.UID, issueID, nonEmptyAuthor(comment.Author), comment.Body, nonEmptyTime(comment.CreatedAt), comment.Teammate, comment.ReplyToUID, comment.ReplyKind, comment.EditedAt); err != nil {
			return fmt.Errorf("insert federated comment %s: %w", uid, err)
		}
	}
	return nil
}

type federatedCommentRow struct {
	id        int64
	issueID   int64
	author    string
	createdAt string
	body      string
	teammate  string
	editedAt  string
}

// sameEditTime reports whether the stored edit time is the folded one. An
// edit can change only this time, when a comment is saved again with the same
// text, so the save paths must not treat equal text as an unchanged row.
// Local writes and federation store the time in different text formats.
func (r federatedCommentRow) sameEditTime(folded string) bool {
	return db.SameFederatedTimestamp(r.editedAt, folded)
}

func federatedExternalCommentOwnedTx(ctx context.Context, tx *sql.Tx, commentID int64) (bool, error) {
	var owners int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*)
		FROM import_mappings m
		JOIN comments c ON c.id = m.comment_id AND c.issue_id = m.issue_id
		JOIN external_root_bindings b
		  ON b.project_id = m.project_id
		 AND b.issue_id = m.issue_id
		 AND m.source = 'connector:' || b.connector_instance || ':binding:' || b.uid
		WHERE m.object_type = 'comment' AND m.comment_id = ? AND b.active = 1`,
		commentID,
	).Scan(&owners); err != nil {
		return false, fmt.Errorf("check federated external comment ownership: %w", err)
	}
	return owners > 0, nil
}

func federatedCommentRowsByUID(ctx context.Context, tx *sql.Tx, projectID int64, stamp *federationRowHasher, issueScope ...string) (map[string]federatedCommentRow, error) {
	var query string
	var args []any
	if len(issueScope) > 0 {
		query = `WITH scope(uid) AS MATERIALIZED (SELECT DISTINCT value FROM json_each(?))
		SELECT c.uid, c.id, c.issue_id, c.author, CAST(c.created_at AS TEXT), c.body, c.teammate, CAST(c.edited_at AS TEXT)
		  FROM scope s
		  CROSS JOIN issues i ON i.uid = s.uid
		  CROSS JOIN comments c ON c.issue_id = i.id
		 WHERE i.project_id = ?`
		args = []any{encodeFederationUIDArray(issueScope), projectID}
	} else {
		query = `
		SELECT c.uid, c.id, c.issue_id, c.author, CAST(c.created_at AS TEXT), c.body, c.teammate, CAST(c.edited_at AS TEXT)
		  FROM comments c
		  JOIN issues i ON i.id = c.issue_id
		 WHERE i.project_id = ?`
		args = []any{projectID}
	}
	if stamp != nil {
		query += " ORDER BY c.id"
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list federated comments: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]federatedCommentRow{}
	for rows.Next() {
		var uid string
		var row federatedCommentRow
		var teammate, editedAt sql.NullString
		if err := rows.Scan(&uid, &row.id, &row.issueID, &row.author, &row.createdAt, &row.body, &teammate, &editedAt); err != nil {
			return nil, fmt.Errorf("scan federated comment: %w", err)
		}
		row.teammate, row.editedAt = teammate.String, editedAt.String
		if stamp != nil {
			stamp.write(2, uid, row.id, row.issueID, row.author, row.createdAt, row.body, teammate, editedAt)
		}
		if stamp == nil || !stamp.only {
			out[uid] = row
		}
	}
	return out, rows.Err()
}

type federatedLabelKey struct {
	issueID int64
	label   string
}

func bumpUnbumpedRevisionsTx(ctx context.Context, tx *sql.Tx, issueIDs []int64, bumped map[int64]struct{}) error {
	if len(issueIDs) == 0 {
		return nil
	}
	var toBump []int64
	for _, id := range issueIDs {
		if _, already := bumped[id]; already {
			continue
		}
		toBump = append(toBump, id)
	}
	if len(toBump) == 0 {
		return nil
	}
	if err := bumpIssueRevisionsTx(ctx, tx, toBump); err != nil {
		return err
	}
	if bumped != nil {
		for _, id := range toBump {
			bumped[id] = struct{}{}
		}
	}
	return nil
}

func reconcileFederatedLabels(
	ctx context.Context, tx *sql.Tx, projectID int64, issueIDs map[string]int64, projection db.FoldProjection, bumped map[int64]struct{},
) error {
	existing, err := federatedLabelKeys(ctx, tx, projectID, nil)
	if err != nil {
		return err
	}
	return reconcileFederatedLabelsFromRows(ctx, tx, issueIDs, projection, existing, bumped)
}

func reconcileFederatedLabelsFromRows(ctx context.Context, tx *sql.Tx, issueIDs map[string]int64, projection db.FoldProjection, existing map[federatedLabelKey]struct{}, bumped map[int64]struct{}) error {
	desired := map[federatedLabelKey]struct{}{}
	for _, key := range projection.PresentLabels() {
		issueID, ok := issueIDs[key.IssueUID]
		if !ok {
			return fmt.Errorf("federated label %s references unknown issue %s", key.Label, key.IssueUID)
		}
		desired[federatedLabelKey{issueID: issueID, label: key.Label}] = struct{}{}
	}
	var changedIssues []int64
	for key := range existing {
		if _, ok := desired[key]; ok {
			continue
		}
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM issue_labels WHERE issue_id = ? AND label = ?`, key.issueID, key.label); err != nil {
			return fmt.Errorf("delete stale federated label %s: %w", key.label, err)
		}
		changedIssues = append(changedIssues, key.issueID)
	}
	for key := range desired {
		if _, ok := existing[key]; ok {
			continue
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO issue_labels(issue_id, label, author) VALUES(?, ?, 'federation')`,
			key.issueID, key.label); err != nil {
			return fmt.Errorf("insert federated label %s: %w", key.label, err)
		}
		changedIssues = append(changedIssues, key.issueID)
	}
	return bumpUnbumpedRevisionsTx(ctx, tx, changedIssues, bumped)
}

func federatedLabelKeys(ctx context.Context, tx *sql.Tx, projectID int64, stamp *federationRowHasher, issueScope ...string) (map[federatedLabelKey]struct{}, error) {
	var query string
	var args []any
	if len(issueScope) > 0 {
		query = `WITH scope(uid) AS MATERIALIZED (SELECT DISTINCT value FROM json_each(?))
		SELECT il.issue_id, il.label
		  FROM scope s
		  CROSS JOIN issues i ON i.uid = s.uid
		  CROSS JOIN issue_labels il ON il.issue_id = i.id
		 WHERE i.project_id = ?`
		args = []any{encodeFederationUIDArray(issueScope), projectID}
	} else {
		query = `
		SELECT il.issue_id, il.label
		  FROM issue_labels il
		  JOIN issues i ON i.id = il.issue_id
		 WHERE i.project_id = ?`
		args = []any{projectID}
	}
	if stamp != nil {
		query += " ORDER BY il.issue_id,il.label"
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list federated labels: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[federatedLabelKey]struct{}{}
	for rows.Next() {
		var key federatedLabelKey
		if err := rows.Scan(&key.issueID, &key.label); err != nil {
			return nil, fmt.Errorf("scan federated label: %w", err)
		}
		if stamp != nil {
			stamp.write(3, key.issueID, key.label)
		}
		if stamp == nil || !stamp.only {
			out[key] = struct{}{}
		}
	}
	return out, rows.Err()
}

type federatedLinkRow struct {
	id        int64
	fromID    int64
	toID      int64
	fromUID   string
	toUID     string
	typ       string
	author    string
	createdAt string
}

func (r federatedLinkRow) key() db.FoldLinkKey {
	return db.FoldLinkKey{FromUID: r.fromUID, ToUID: r.toUID, Type: r.typ}
}

func reconcileFederatedLinks(
	ctx context.Context,
	tx *sql.Tx,
	binding db.FederationBinding,
	currentProjectID int64,
	currentIssueIDs map[string]int64,
	bumped map[int64]struct{},
) error {
	return reconcileFederatedLinksScoped(ctx, tx, binding, currentProjectID, currentIssueIDs, nil, bumped)
}

func reconcileFederatedLinksScoped(
	ctx context.Context,
	tx *sql.Tx,
	binding db.FederationBinding,
	currentProjectID int64,
	currentIssueIDs map[string]int64,
	currentIssueScope []string,
	bumped map[int64]struct{},
) error {
	projectIDs, err := federationBindingGroupProjectIDs(ctx, tx, binding)
	if err != nil {
		return err
	}
	return reconcileFederatedLinkGroupScoped(ctx, tx, projectIDs, projectIDs, currentProjectID, currentIssueIDs, currentIssueScope, bumped)
}

func reconcileFederatedLinkGroup(
	ctx context.Context,
	tx *sql.Tx,
	desiredProjectIDs []int64,
	ownedProjectIDs []int64,
	currentProjectID int64,
	currentIssueIDs map[string]int64,
	bumped map[int64]struct{},
) error {
	return reconcileFederatedLinkGroupScoped(ctx, tx, desiredProjectIDs, ownedProjectIDs, currentProjectID, currentIssueIDs, nil, bumped)
}

func reconcileFederatedLinkGroupScoped(
	ctx context.Context,
	tx *sql.Tx,
	desiredProjectIDs []int64,
	ownedProjectIDs []int64,
	currentProjectID int64,
	currentIssueIDs map[string]int64,
	currentIssueScope []string,
	bumped map[int64]struct{},
) error {
	projection, err := federationGroupFoldProjection(ctx, tx, desiredProjectIDs)
	if err != nil {
		return err
	}
	return reconcileFederatedLinkProjectionScoped(ctx, tx, projection, desiredProjectIDs, ownedProjectIDs, currentProjectID, currentIssueIDs, currentIssueScope, bumped)
}

func reconcileFederatedLinkProjection(
	ctx context.Context, tx *sql.Tx, projection db.FoldProjection,
	desiredProjectIDs, ownedProjectIDs []int64, currentProjectID int64, currentIssueIDs map[string]int64,
	bumped map[int64]struct{},
) error {
	return reconcileFederatedLinkProjectionScoped(ctx, tx, projection, desiredProjectIDs, ownedProjectIDs, currentProjectID, currentIssueIDs, nil, bumped)
}

func reconcileFederatedLinkProjectionScoped(
	ctx context.Context, tx *sql.Tx, projection db.FoldProjection,
	desiredProjectIDs, ownedProjectIDs []int64, currentProjectID int64, currentIssueIDs map[string]int64,
	currentIssueScope []string,
	bumped map[int64]struct{},
) error {
	issueIDs, err := federationGroupIssueIDs(ctx, tx, desiredProjectIDs, currentProjectID, currentIssueIDs, currentIssueScope, nil)
	if err != nil {
		return err
	}
	existing, err := federatedLinkRows(ctx, tx, ownedProjectIDs, nil)
	if err != nil {
		return err
	}
	return reconcileFederatedLinkRows(ctx, tx, projection, issueIDs, existing, bumped)
}

func reconcileFederatedLinkRows(ctx context.Context, tx *sql.Tx, projection db.FoldProjection, issueIDs map[string]int64, existing map[db.FoldLinkKey]federatedLinkRow, bumped map[int64]struct{}) error {
	desired := map[db.FoldLinkKey]federatedLinkRow{}
	for _, edge := range projection.PresentLinks() {
		key, state := edge.Key, edge.State
		fromID, fromOK := issueIDs[key.FromUID]
		toID, toOK := issueIDs[key.ToUID]
		if !fromOK || !toOK {
			// A baseline can arrive over multiple poll pages. Skip incomplete
			// links for this materialization pass; a later pass sees both
			// snapshots and recreates the edge.
			continue
		}
		fromUID, toUID := key.FromUID, key.ToUID
		if key.Type == "related" && fromID > toID {
			fromID, toID = toID, fromID
			fromUID, toUID = toUID, fromUID
		}
		row := federatedLinkRow{
			fromID:    fromID,
			toID:      toID,
			fromUID:   fromUID,
			toUID:     toUID,
			typ:       key.Type,
			author:    state.Author,
			createdAt: state.CreatedAt,
		}
		desired[row.key()] = row
	}
	if err := validateFederatedParentGraph(desired); err != nil {
		return err
	}
	var changedIssues []int64
	for key, row := range existing {
		if _, ok := desired[key]; ok {
			continue
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM links WHERE id = ?`, row.id); err != nil {
			return fmt.Errorf("delete stale federated link %s %s->%s: %w", key.Type, key.FromUID, key.ToUID, err)
		}
		changedIssues = append(changedIssues, row.fromID, row.toID)
	}
	for key, row := range desired {
		if existingRow, ok := existing[key]; ok {
			if existingRow.fromID == row.fromID && existingRow.toID == row.toID && existingRow.author == nonEmptyAuthor(row.author) && (row.createdAt == "" || db.SameFederatedTimestamp(existingRow.createdAt, row.createdAt)) {
				continue
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE links
				   SET from_issue_id = ?, to_issue_id = ?,
				       from_issue_uid = ?, to_issue_uid = ?, type = ?, author = ?,
				       created_at = COALESCE(NULLIF(?, ''), created_at)
				 WHERE id = ?`,
				row.fromID, row.toID, row.fromUID, row.toUID, row.typ, nonEmptyAuthor(row.author), row.createdAt, existingRow.id); err != nil {
				return fmt.Errorf("update federated link %s %s->%s: %w", key.Type, key.FromUID, key.ToUID, err)
			}
			changedIssues = append(changedIssues, existingRow.fromID, existingRow.toID, row.fromID, row.toID)
			continue
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO links(from_issue_id, to_issue_id, from_issue_uid, to_issue_uid, type, author, created_at)
			VALUES(?, ?, ?, ?, ?, ?, COALESCE(NULLIF(?, ''), strftime('%Y-%m-%dT%H:%M:%fZ','now')))`,
			row.fromID, row.toID, row.fromUID, row.toUID, row.typ, nonEmptyAuthor(row.author), row.createdAt); err != nil {
			return fmt.Errorf("insert federated link %s %s->%s: %w", key.Type, key.FromUID, key.ToUID, err)
		}
		changedIssues = append(changedIssues, row.fromID, row.toID)
	}
	return bumpUnbumpedRevisionsTx(ctx, tx, changedIssues, bumped)
}

func validateFederatedParentGraph(desired map[db.FoldLinkKey]federatedLinkRow) error {
	parents := map[string]string{}
	for key := range desired {
		if key.Type != "parent" {
			continue
		}
		if existing, ok := parents[key.FromUID]; ok && existing != key.ToUID {
			return fmt.Errorf("%w: issue %s has multiple parents", db.ErrFederationIngestValidation, key.FromUID)
		}
		parents[key.FromUID] = key.ToUID
	}
	for childUID := range parents {
		current := childUID
		seen := map[string]struct{}{}
		for depth := range db.MaxParentDepth {
			if _, ok := seen[current]; ok {
				return fmt.Errorf("%w: %w", db.ErrFederationIngestValidation, db.ErrParentCycle)
			}
			seen[current] = struct{}{}
			parentUID, ok := parents[current]
			if !ok {
				break
			}
			current = parentUID
			if depth == db.MaxParentDepth-1 {
				return fmt.Errorf("%w: parent chain exceeds depth limit %d",
					db.ErrFederationIngestValidation, db.MaxParentDepth)
			}
		}
	}
	return nil
}

func federationBindingTransitionState(
	ctx context.Context,
	tx *sql.Tx,
	projectID int64,
) (*db.FederationBinding, error) {
	previous, err := scanFederationBinding(tx.QueryRowContext(ctx,
		federationBindingSelect+` WHERE project_id = ?`, projectID))
	if errors.Is(err, db.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &previous, nil
}

func reconcileFederationBindingTransitionLinks(
	ctx context.Context,
	tx *sql.Tx,
	previous *db.FederationBinding,
	current db.FederationBinding,
) error {
	if previous != nil && previous.Enabled {
		remainingProjectIDs, err := federationBindingGroupProjectIDs(ctx, tx, *previous)
		if err != nil {
			return err
		}
		if err := reconcileFederatedLinkGroup(
			ctx, tx, remainingProjectIDs, remainingProjectIDs, 0, nil, nil,
		); err != nil {
			return err
		}
		stillMember := false
		for _, projectID := range remainingProjectIDs {
			stillMember = stillMember || projectID == previous.ProjectID
		}
		if !stillMember {
			if err := removeFederatedBoundaryLinksBetweenProjectAndGroup(
				ctx, tx, previous.ProjectID, remainingProjectIDs,
			); err != nil {
				return err
			}
		}
	}
	if !current.Enabled {
		return nil
	}
	currentProjectIDs, err := federationBindingGroupProjectIDs(ctx, tx, current)
	if err != nil {
		return err
	}
	if err := removeIncompatibleFederatedBoundaryLinks(ctx, tx, current.ProjectID, currentProjectIDs); err != nil {
		return err
	}
	return reconcileFederatedLinkGroup(ctx, tx, currentProjectIDs, currentProjectIDs, 0, nil, nil)
}

func removeFederatedBoundaryLinksBetweenProjectAndGroup(
	ctx context.Context,
	tx *sql.Tx,
	projectID int64,
	groupProjectIDs []int64,
) error {
	if len(groupProjectIDs) == 0 {
		return nil
	}
	placeholders, groupArgs := projectIDPlaceholders(groupProjectIDs)
	args := make([]any, 0, 2+len(groupArgs)*2)
	args = append(args, projectID)
	args = append(args, groupArgs...)
	args = append(args, projectID)
	args = append(args, groupArgs...)
	//nolint:gosec // IN values use generated ? placeholders with separately bound integer IDs.
	rows, err := tx.QueryContext(ctx, `
		DELETE FROM links
		 WHERE id IN (
			SELECT l.id
			  FROM links l
			  JOIN issues f ON f.id = l.from_issue_id
			  JOIN issues t ON t.id = l.to_issue_id
			 WHERE (f.project_id = ? AND t.project_id IN (`+placeholders+`))
			    OR (t.project_id = ? AND f.project_id IN (`+placeholders+`))
		 )
		RETURNING from_issue_id, to_issue_id`, args...)
	if err != nil {
		return fmt.Errorf("remove former federation group boundary links: %w", err)
	}
	var changedIssues []int64
	for rows.Next() {
		var fromID, toID int64
		if err := rows.Scan(&fromID, &toID); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan removed federation group boundary link: %w", err)
		}
		changedIssues = append(changedIssues, fromID, toID)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close removed federation group boundary links: %w", err)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate removed federation group boundary links: %w", err)
	}
	return bumpIssueRevisionsTx(ctx, tx, changedIssues)
}

func removeIncompatibleFederatedBoundaryLinks(
	ctx context.Context,
	tx *sql.Tx,
	projectID int64,
	compatibleProjectIDs []int64,
) error {
	compatible := make(map[int64]struct{}, len(compatibleProjectIDs))
	for _, id := range compatibleProjectIDs {
		compatible[id] = struct{}{}
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT l.id,
		       l.from_issue_id,
		       l.to_issue_id,
		       CASE WHEN f.project_id = ? THEN t.project_id ELSE f.project_id END AS peer_project_id
		  FROM links l
		  JOIN issues f ON f.id = l.from_issue_id
		  JOIN issues t ON t.id = l.to_issue_id
		  JOIN federation_bindings peer_binding
		    ON peer_binding.project_id = CASE
		         WHEN f.project_id = ? THEN t.project_id ELSE f.project_id
		       END
		   AND peer_binding.enabled = 1
		 WHERE f.project_id <> t.project_id
		   AND (f.project_id = ? OR t.project_id = ?)`,
		projectID, projectID, projectID, projectID)
	if err != nil {
		return fmt.Errorf("list incompatible federation boundary links: %w", err)
	}
	var stale []int64
	var changedIssues []int64
	for rows.Next() {
		var linkID, fromID, toID, peerProjectID int64
		if err := rows.Scan(&linkID, &fromID, &toID, &peerProjectID); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan incompatible federation boundary link: %w", err)
		}
		if _, ok := compatible[peerProjectID]; !ok {
			stale = append(stale, linkID)
			changedIssues = append(changedIssues, fromID, toID)
		}
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close incompatible federation boundary links: %w", err)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate incompatible federation boundary links: %w", err)
	}
	for _, linkID := range stale {
		if _, err := tx.ExecContext(ctx, `DELETE FROM links WHERE id = ?`, linkID); err != nil {
			return fmt.Errorf("delete incompatible federation boundary link %d: %w", linkID, err)
		}
	}
	return bumpIssueRevisionsTx(ctx, tx, changedIssues)
}

func normalizedFederationHubOrigin(raw string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Scheme == "" || parsed.Hostname() == "" {
		return "", fmt.Errorf("invalid federation hub URL %q", raw)
	}
	scheme := strings.ToLower(parsed.Scheme)
	port := parsed.Port()
	switch scheme {
	case "http":
		if port == "" {
			port = "80"
		}
	case "https":
		if port == "" {
			port = "443"
		}
	default:
		return "", fmt.Errorf("invalid federation hub URL %q: unsupported scheme %q", raw, parsed.Scheme)
	}
	return scheme + "://" + net.JoinHostPort(strings.ToLower(parsed.Hostname()), port), nil
}

func federationBindingGroupProjectIDs(
	ctx context.Context,
	tx *sql.Tx,
	current db.FederationBinding,
) ([]int64, error) {
	switch current.Role {
	case db.FederationRoleHub:
	case db.FederationRoleSpoke:
	default:
		return nil, fmt.Errorf("unsupported federation group role %q", current.Role)
	}
	currentOrigin := ""
	if current.Role == db.FederationRoleSpoke {
		var err error
		currentOrigin, err = normalizedFederationHubOrigin(current.HubURL)
		if err != nil {
			return nil, err
		}
	}
	rows, err := tx.QueryContext(ctx,
		federationBindingSelect+` WHERE role = ? AND enabled = 1 ORDER BY project_id ASC`,
		string(current.Role))
	if err != nil {
		return nil, fmt.Errorf("list federation group bindings: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var projectIDs []int64
	for rows.Next() {
		candidate, err := scanFederationBinding(rows)
		if err != nil {
			return nil, err
		}
		if current.Role == db.FederationRoleSpoke {
			candidateOrigin, err := normalizedFederationHubOrigin(candidate.HubURL)
			if err != nil {
				if candidate.ProjectID == current.ProjectID {
					return nil, err
				}
				continue
			}
			if candidateOrigin != currentOrigin {
				continue
			}
		}
		projectIDs = append(projectIDs, candidate.ProjectID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate federation group bindings: %w", err)
	}
	return projectIDs, nil
}

func federationGroupFoldProjection(
	ctx context.Context,
	tx *sql.Tx,
	projectIDs []int64,
) (db.FoldProjection, error) {
	// Only Links is read from this projection, so the fold is restricted to the
	// events that can affect it. Reading all group projects in one indexed pass
	// avoids repeating a full-table scan for every project in the group.
	events, err := federationFoldEventsForProjects(ctx, tx, projectIDs)
	if err != nil {
		return db.FoldProjection{}, err
	}
	events, _, err = filterRelayCrossProjectLinkEvents(ctx, tx, projectIDs, events)
	if err != nil {
		return db.FoldProjection{}, err
	}
	return db.FoldEvents(events), nil
}

func federationGroupIssueIDs(
	ctx context.Context,
	tx *sql.Tx,
	projectIDs []int64,
	currentProjectID int64,
	currentIssueIDs map[string]int64,
	currentIssueScope []string,
	stamp *federationRowHasher,
) (map[string]int64, error) {
	if len(projectIDs) == 0 {
		return map[string]int64{}, nil
	}
	placeholders, args := projectIDPlaceholders(projectIDs)
	//nolint:gosec // IN values use generated ? placeholders with separately bound integer IDs.
	rows, err := tx.QueryContext(ctx, `
		SELECT uid, id, project_id
		  FROM issues
		 WHERE project_id IN (`+placeholders+`)
		 ORDER BY project_id, id`, args...)
	if err != nil {
		return nil, fmt.Errorf("list federation group issues: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var scopeSet map[string]struct{}
	if len(currentIssueScope) > 0 {
		scopeSet = make(map[string]struct{}, len(currentIssueScope))
		for _, uid := range currentIssueScope {
			scopeSet[uid] = struct{}{}
		}
	}
	out := map[string]int64{}
	for rows.Next() {
		var (
			uid       string
			issueID   int64
			projectID int64
		)
		if err := rows.Scan(&uid, &issueID, &projectID); err != nil {
			return nil, fmt.Errorf("scan federation group issue: %w", err)
		}
		if stamp != nil {
			stamp.write(4, uid, issueID, projectID)
		}
		if stamp != nil && stamp.only {
			continue
		}
		// A scoped fold only replaces endpoint resolution inside its scope.
		// Untouched issues in this same project still resolve from persisted rows.
		_, inScope := scopeSet[uid]
		if projectID == currentProjectID && (len(scopeSet) == 0 || inScope) {
			currentIssueID, ok := currentIssueIDs[uid]
			if ok {
				out[uid] = currentIssueID
			}
			continue
		}
		out[uid] = issueID
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate federation group issues: %w", err)
	}
	return out, nil
}

// federatedLinkRows returns links whose endpoints are both inside a federation
// group. A group cannot delete a link owned by an event stream that has not
// joined it; binding transitions remove only the departing project's former
// group boundaries through removeFederatedBoundaryLinksBetweenProjectAndGroup.
func federatedLinkRows(ctx context.Context, tx *sql.Tx, projectIDs []int64, stamp *federationRowHasher) (map[db.FoldLinkKey]federatedLinkRow, error) {
	if len(projectIDs) == 0 {
		return map[db.FoldLinkKey]federatedLinkRow{}, nil
	}
	placeholders, args := projectIDPlaceholders(projectIDs)
	queryArgs := make([]any, 0, len(args)*2)
	queryArgs = append(queryArgs, args...)
	queryArgs = append(queryArgs, args...)
	//nolint:gosec // IN values use generated ? placeholders with separately bound integer IDs.
	query := `
		SELECT l.id, l.from_issue_id, l.to_issue_id, l.from_issue_uid, l.to_issue_uid, l.type, l.author, CAST(l.created_at AS TEXT)
		  FROM links l
		  JOIN issues f ON f.id = l.from_issue_id
		  JOIN issues t ON t.id = l.to_issue_id
		 WHERE f.project_id IN (` + placeholders + `)
		   AND t.project_id IN (` + placeholders + `)`
	if stamp != nil {
		query += ` ORDER BY l.id`
	}
	rows, err := tx.QueryContext(ctx, query, queryArgs...)
	if err != nil {
		return nil, fmt.Errorf("list federated links: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[db.FoldLinkKey]federatedLinkRow{}
	for rows.Next() {
		var row federatedLinkRow
		if err := rows.Scan(&row.id, &row.fromID, &row.toID, &row.fromUID, &row.toUID, &row.typ, &row.author, &row.createdAt); err != nil {
			return nil, fmt.Errorf("scan federated link: %w", err)
		}
		if stamp != nil {
			stamp.write(5, row.id, row.fromID, row.toID, row.fromUID, row.toUID, row.typ, row.author, row.createdAt)
		}
		if stamp == nil || !stamp.only {
			out[row.key()] = row
		}
	}
	return out, rows.Err()
}

func pruneFederatedIssues(ctx context.Context, tx *sql.Tx, projectID int64, issueIDs map[string]int64) error {
	rows, err := tx.QueryContext(ctx,
		`SELECT id, uid FROM issues WHERE project_id = ?`, projectID)
	if err != nil {
		return fmt.Errorf("list stale federated issues: %w", err)
	}
	candidates := map[string]int64{}
	for rows.Next() {
		var id int64
		var uid string
		if err := rows.Scan(&id, &uid); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan stale federated issue: %w", err)
		}
		if _, ok := issueIDs[uid]; !ok {
			candidates[uid] = id
		}
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close stale federated issues: %w", err)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate stale federated issues: %w", err)
	}
	return deleteUnreferencedFederatedIssues(ctx, tx, candidates)
}

// deleteUnreferencedFederatedIssues removes stale projection rows, keyed by
// issue UID, that no stored event or claim still references.
func deleteUnreferencedFederatedIssues(ctx context.Context, tx *sql.Tx, candidates map[string]int64) error {
	if len(candidates) == 0 {
		return nil
	}
	encoded, err := json.Marshal(slices.Collect(maps.Values(candidates)))
	if err != nil {
		return fmt.Errorf("encode stale federated issues: %w", err)
	}
	// A reset can replay the issue in a later batch while a claim still references it.
	rows, err := tx.QueryContext(ctx, `
		SELECT i.id, p.id, p.uid, p.name
		  FROM issues i JOIN projects p ON p.id = i.project_id
		 WHERE i.id IN (SELECT value FROM json_each(?))
		   AND NOT EXISTS (SELECT 1 FROM events e WHERE e.issue_id = i.id)
		   AND NOT EXISTS (SELECT 1 FROM events e WHERE e.related_issue_id = i.id)
		   AND NOT EXISTS (
		     SELECT 1 FROM pending_claim_requests r
		      WHERE r.issue_id = i.id AND r.rejected_at IS NULL AND r.resolved_at IS NULL)
		   AND NOT EXISTS (SELECT 1 FROM issue_claims c WHERE c.issue_id = i.id)`, string(encoded))
	if err != nil {
		return fmt.Errorf("list unreferenced federated issues: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var unreferenced []int64
	projects := map[int64]db.Project{}
	for rows.Next() {
		var id int64
		var project db.Project
		if err := rows.Scan(&id, &project.ID, &project.UID, &project.Name); err != nil {
			return fmt.Errorf("scan unreferenced federated issue: %w", err)
		}
		unreferenced = append(unreferenced, id)
		projects[project.ID] = project
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate unreferenced federated issues: %w", err)
	}
	if len(unreferenced) == 0 {
		return nil
	}
	encoded, err = json.Marshal(unreferenced)
	if err != nil {
		return fmt.Errorf("encode unreferenced federated issues: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM pending_claim_requests WHERE issue_id IN (SELECT value FROM json_each(?))`, string(encoded)); err != nil {
		return fmt.Errorf("delete terminal claims for stale federated issues: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM issues WHERE id IN (SELECT value FROM json_each(?))`, string(encoded)); err != nil {
		return fmt.Errorf("delete stale federated issues: %w", err)
	}
	for _, project := range projects {
		cursor, err := reserveEventSequence(ctx, tx, true)
		if err != nil {
			return err
		}
		if err := feddb.RecordFederationProjectUIReset(ctx, tx, project, cursor.Int64); err != nil {
			return err
		}
	}
	return nil
}

func nonEmptyTime(s string) string {
	if s != "" {
		return s
	}
	return "1970-01-01T00:00:00.000Z"
}

func nonEmptyStatus(s string) string {
	if s != "" {
		return s
	}
	return "open"
}

func nonEmptyAuthor(s string) string {
	if strings.TrimSpace(s) != "" {
		return s
	}
	return "federation"
}

func optionalStringValue(s *string) any {
	if s == nil || *s == "" {
		return nil
	}
	return *s
}

// AdoptProjectIntoFederation adopts an existing local project into a hub federation,
// rewriting its UID, emitting a synthetic baseline snapshot, and clearing claim state.
func (d *Store) AdoptProjectIntoFederation(
	ctx context.Context,
	p db.AdoptProjectIntoFederationParams,
) (db.AdoptProjectIntoFederationResult, error) {
	return retryWrite1(ctx, d, func() (db.AdoptProjectIntoFederationResult, error) {
		return d.adoptProjectIntoFederation(ctx, p)
	})
}

func (d *Store) adoptProjectIntoFederation(
	ctx context.Context,
	p db.AdoptProjectIntoFederationParams,
) (db.AdoptProjectIntoFederationResult, error) {
	actor := strings.TrimSpace(p.Actor)
	if actor == "" {
		actor = "federation"
	}
	if !katauid.Valid(p.HubProjectUID) {
		return db.AdoptProjectIntoFederationResult{}, fmt.Errorf("invalid hub project uid %q", p.HubProjectUID)
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return db.AdoptProjectIntoFederationResult{}, fmt.Errorf("begin federation adoption: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockProjectAccess(ctx, tx); err != nil {
		return db.AdoptProjectIntoFederationResult{}, fmt.Errorf("lock project access for federation adoption: %w", err)
	}

	project, err := scanProject(tx.QueryRowContext(ctx,
		projectSelect+` WHERE id = ?`, p.ProjectID))
	if err != nil {
		return db.AdoptProjectIntoFederationResult{}, err
	}
	if project.DeletedAt != nil {
		return db.AdoptProjectIntoFederationResult{}, fmt.Errorf("adopt project into federation: project %d is archived", p.ProjectID)
	}

	if p.RelayProtocolVersion != 0 {
		if p.RelayProtocolVersion != db.RelayProtocolVersion {
			return db.AdoptProjectIntoFederationResult{}, db.ErrFederationIngestValidation
		}
		if !db.ProjectAttributionVisible(ctx, project.UID) {
			return db.AdoptProjectIntoFederationResult{}, db.ErrNotFound
		}
		if err := rejectRelayProjectLinksTx(ctx, tx, project.ID); err != nil {
			return db.AdoptProjectIntoFederationResult{}, err
		}
	}

	existing, err := scanFederationBinding(tx.QueryRowContext(ctx,
		federationBindingSelect+` WHERE project_id = ?`, p.ProjectID))
	if err == nil {
		if existing.Role == db.FederationRoleSpoke && existing.HubProjectUID == p.HubProjectUID {
			if err := tx.Commit(); err != nil {
				return db.AdoptProjectIntoFederationResult{}, fmt.Errorf("commit idempotent federation adoption: %w", err)
			}
			return db.AdoptProjectIntoFederationResult{
				Project: project,
				Binding: existing,
			}, nil
		}
		return db.AdoptProjectIntoFederationResult{}, fmt.Errorf("project %d already has %q federation binding", p.ProjectID, existing.Role)
	}
	if !errors.Is(err, db.ErrNotFound) {
		return db.AdoptProjectIntoFederationResult{}, err
	}
	if err := publications.EnsureNoPending(ctx, tx, p.ProjectID, 0); err != nil {
		return db.AdoptProjectIntoFederationResult{}, err
	}
	if err := rejectIssueSyncedFederationProject(ctx, tx, p.ProjectID); err != nil {
		return db.AdoptProjectIntoFederationResult{}, err
	}
	if err := rejectExternalRootFederationProject(ctx, tx, p.ProjectID); err != nil {
		return db.AdoptProjectIntoFederationResult{}, err
	}
	if err := db.PreparePrivateIssuesForShare(ctx, tx, p.ProjectID, false, d.privateIssueWriter(ctx, tx)); err != nil {
		return db.AdoptProjectIntoFederationResult{}, err
	}
	if project, err = crondb.PrepareCronControlAdoption(ctx, tx, project); err != nil {
		return db.AdoptProjectIntoFederationResult{}, err
	}
	if p.EmptyOnly {
		var metadata map[string]jsontext.Value
		if len(project.Metadata) > 0 {
			if err := json.Unmarshal([]byte(project.Metadata), &metadata); err != nil {
				return db.AdoptProjectIntoFederationResult{}, fmt.Errorf("read project metadata before attachment: %w", err)
			}
		}
		var hasData bool
		if err := tx.QueryRowContext(ctx, `SELECT
			EXISTS(SELECT 1 FROM issues WHERE project_id = ?) OR
			EXISTS(SELECT 1 FROM recurrences WHERE project_id = ?)`, project.ID, project.ID).Scan(&hasData); err != nil {
			return db.AdoptProjectIntoFederationResult{}, fmt.Errorf("check empty federation project: %w", err)
		}
		if hasData || len(metadata) > 0 {
			return db.AdoptProjectIntoFederationResult{}, db.ErrFederationProjectNotEmpty
		}
	}

	if project.UID == p.HubProjectUID {
		if err := db.RetainFederationAdoptedComments(ctx, tx, project.ID, project.UID, d.InstanceUID(), false); err != nil {
			return db.AdoptProjectIntoFederationResult{}, err
		}
	}
	if project.UID != p.HubProjectUID {
		if err := feddb.CheckFederationProjectIdentityRetirement(ctx, tx, project); err != nil {
			return db.AdoptProjectIntoFederationResult{}, err
		}
	}
	cron, err := crondb.PrepareCronAdoption(ctx, tx, project, p.HubProjectUID, p.EmptyOnly)
	if err != nil {
		return db.AdoptProjectIntoFederationResult{}, err
	}
	formerProjects, err := db.AdoptionFormerProjects(ctx, tx, project)
	if err != nil {
		return db.AdoptProjectIntoFederationResult{}, err
	}
	issues, err := federationIssuesForSnapshot(ctx, tx, project.ID)
	if err != nil {
		return db.AdoptProjectIntoFederationResult{}, err
	}

	mappings, err := feddb.AdoptionMappings(ctx, tx, project.ID, p.HubEventFeatures)
	if err != nil {
		return db.AdoptProjectIntoFederationResult{}, err
	}
	if err := db.RequireAdoptionEventFeatures(p.HubEventFeatures, cron); err != nil {
		return db.AdoptProjectIntoFederationResult{}, err
	}

	pushFloor, err := federationAdoptionPushFloor(ctx, tx, project.ID, d.InstanceUID())
	if err != nil {
		return db.AdoptProjectIntoFederationResult{}, err
	}

	if project.UID != p.HubProjectUID {
		if err := replaceProjectUIDTx(ctx, tx, project.ID, p.HubProjectUID); err != nil {
			return db.AdoptProjectIntoFederationResult{}, err
		}
		if err := bumpProjectAccess(ctx, tx); err != nil {
			return db.AdoptProjectIntoFederationResult{}, fmt.Errorf("advance project access revision after federation adoption: %w", err)
		}
		project.UID = p.HubProjectUID
	}
	if err := clearProjectClaimStateTx(ctx, tx, project.ID); err != nil {
		return db.AdoptProjectIntoFederationResult{}, err
	}
	boundary, err := nextEventHLC(ctx, tx, time.Now().UTC())
	if err != nil {
		return db.AdoptProjectIntoFederationResult{}, err
	}
	baselineCreatedAt := time.Now().UTC().Format(sqliteTimeFormat)
	history, err := db.AdoptionCloses(ctx, tx, project.ID, p.HubEventFeatures)
	if err != nil {
		return db.AdoptProjectIntoFederationResult{}, err
	}
	if _, err := tx.ExecContext(ctx, db.MarkAdoptionClosesSQL, project.ID); err != nil {
		return db.AdoptProjectIntoFederationResult{}, err
	}
	rows, err := tx.QueryContext(ctx, db.AdoptionRetainedEventIDsSQL, project.ID)
	if err != nil {
		return db.AdoptProjectIntoFederationResult{}, err
	}
	retained, err := collectEventIDs(rows)
	if err != nil {
		return db.AdoptProjectIntoFederationResult{}, err
	}
	if err := recomputeEventContentHashesTx(ctx, tx, retained); err != nil {
		return db.AdoptProjectIntoFederationResult{}, err
	}
	snapshotPayloads := make([]string, len(issues))
	for i, issue := range issues {
		payload, err := d.federationAdoptionIssueSnapshotPayload(ctx, tx, issue)
		if err != nil {
			return db.AdoptProjectIntoFederationResult{}, err
		}
		snapshotPayloads[i], err = db.AdoptionSnapshotPayload(payload, mappings[issue.ID])
		if err != nil {
			return db.AdoptProjectIntoFederationResult{}, err
		}
	}
	// Old events were hashed with the local UID. Even an empty project's
	// catalog events must be replaced when it takes the hub identity.
	if _, err := tx.ExecContext(ctx, db.DeleteAdoptionEventsSQL, project.ID); err != nil {
		return db.AdoptProjectIntoFederationResult{}, fmt.Errorf("delete pre-adoption local events: %w", err)
	}

	pullCursor := max(p.ReplayHorizonEventID-1, 0)
	allowInsecure := 0
	if p.AllowInsecure {
		allowInsecure = 1
	}
	pushEnabled := 1
	if p.EmptyOnly {
		pushEnabled = 0
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO federation_bindings(
			project_id, role, hub_url, hub_project_id, hub_project_uid,
			replay_horizon_event_id, pull_cursor_event_id, push_enabled,
			push_cursor_event_id, bound_actor, allow_insecure, enabled
		)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1)`,
		project.ID, string(db.FederationRoleSpoke), p.HubURL, p.HubProjectID, p.HubProjectUID,
		p.ReplayHorizonEventID, pullCursor, pushEnabled, pushFloor, actor, allowInsecure); err != nil {
		return db.AdoptProjectIntoFederationResult{}, fmt.Errorf("insert adoption federation binding: %w", err)
	}

	var createdEvent *db.Event
	var resetCursor int64
	emitMetadataBaseline := len(project.Metadata) > 0 && string(project.Metadata) != "{}"
	if !emitMetadataBaseline && len(issues) == 0 {
		emitMetadataBaseline = true
	}
	if emitMetadataBaseline {
		payload, err := db.ProjectMetadataAdoptionPayload(project.Metadata)
		if err != nil {
			return db.AdoptProjectIntoFederationResult{}, err
		}
		event, err := d.insertEventTx(ctx, tx, eventInsert{
			ProjectID:   project.ID,
			ProjectUID:  project.UID,
			ProjectName: project.Name,
			Type:        "project.metadata_updated",
			Actor:       actor,
			Payload:     payload,
			HLC:         &boundary,
			CreatedAt:   baselineCreatedAt,
		})
		if err != nil {
			return db.AdoptProjectIntoFederationResult{}, err
		}
		if p.EmptyOnly {
			// Notify local readers of the new UID without sending local
			// catalog history or empty metadata to the hub.
			createdEvent = &event
			if _, err := tx.ExecContext(ctx, `UPDATE federation_bindings
				SET push_cursor_event_id = ? WHERE project_id = ?`, event.ID, project.ID); err != nil {
				return db.AdoptProjectIntoFederationResult{}, fmt.Errorf("set attachment push cursor: %w", err)
			}
		}
		resetCursor = event.ID
	}

	var snapshotCount int64
	for i, issue := range issues {
		payload := snapshotPayloads[i]
		issueUID := issue.UID
		event, err := d.insertEventTx(ctx, tx, eventInsert{
			ProjectID:   project.ID,
			ProjectUID:  project.UID,
			ProjectName: project.Name,
			IssueID:     &issue.ID,
			IssueUID:    &issueUID,
			Type:        "issue.snapshot",
			Actor:       actor,
			Payload:     payload,
			HLC:         &boundary,
			CreatedAt:   baselineCreatedAt,
		})
		if err != nil {
			return db.AdoptProjectIntoFederationResult{}, err
		}
		resetCursor = event.ID
		snapshotCount++
	}

	for _, close := range history {
		payload, err := close.HistoryPayload()
		if err != nil {
			return db.AdoptProjectIntoFederationResult{}, err
		}
		inserted, err := d.insertEventTx(ctx, tx, eventInsert{ProjectID: project.ID, ProjectUID: project.UID, ProjectName: project.Name, IssueID: &close.IssueID, IssueUID: &close.IssueUID, Type: "issue.close_history", Actor: actor, Payload: payload, HLC: &boundary, CreatedAt: baselineCreatedAt})
		if err != nil {
			return db.AdoptProjectIntoFederationResult{}, err
		}
		resetCursor = inserted.ID
	}
	for _, event := range cron {
		inserted, err := d.insertEventTx(ctx, tx, eventInsert{ProjectID: project.ID, ProjectUID: project.UID, ProjectName: project.Name, Type: event.Type, Actor: actor, Payload: event.Payload, HLC: &boundary, CreatedAt: baselineCreatedAt})
		if err != nil {
			return db.AdoptProjectIntoFederationResult{}, err
		}
		resetCursor = inserted.ID
		snapshotCount++
	}
	if err := db.RecordProjectStreamResets(ctx, tx, append(formerProjects, project.UID), resetCursor); err != nil {
		return db.AdoptProjectIntoFederationResult{}, err
	}
	resetProjects, err := db.ProjectStreamResetProjectIDs(ctx, tx, project.ID, resetCursor)
	if err != nil {
		return db.AdoptProjectIntoFederationResult{}, err
	}
	binding, err := scanFederationBinding(tx.QueryRowContext(ctx,
		federationBindingSelect+` WHERE project_id = ?`, project.ID))
	if err != nil {
		return db.AdoptProjectIntoFederationResult{}, err
	}
	if err := reconcileFederationBindingTransitionLinks(ctx, tx, nil, binding); err != nil {
		return db.AdoptProjectIntoFederationResult{}, err
	}
	project, err = scanProject(tx.QueryRowContext(ctx,
		projectSelect+` WHERE id = ?`, project.ID))
	if err != nil {
		return db.AdoptProjectIntoFederationResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return db.AdoptProjectIntoFederationResult{}, fmt.Errorf("commit federation adoption: %w", err)
	}
	return db.AdoptProjectIntoFederationResult{
		Project:               project,
		Binding:               binding,
		AdoptionSnapshotCount: snapshotCount,
		CreatedEvent:          createdEvent,
		ResetProjectIDs:       resetProjects,
		ResetAfterEventID:     resetCursor,
	}, nil
}

func federationAdoptionPushFloor(ctx context.Context, tx *sql.Tx, projectID int64, originInstanceUID string) (int64, error) {
	var maxID sql.NullInt64
	if err := tx.QueryRowContext(ctx, `
		SELECT MAX(id)
		  FROM events
		 WHERE project_id = ?
		   AND origin_instance_uid = ?
		   AND `+federationPushEventTypeCondition("type"),
		projectID, originInstanceUID).Scan(&maxID); err != nil {
		return 0, fmt.Errorf("capture adoption push cursor floor: %w", err)
	}
	if maxID.Valid {
		return maxID.Int64, nil
	}
	return 0, nil
}

type projectAccessPolicyForAdoption struct {
	projectUID string
	visibility string
	revision   int64
	teamUIDs   []string
}

func takeProjectAccessPolicyForUIDRewriteTx(
	ctx context.Context,
	tx *sql.Tx,
	projectID int64,
) (*projectAccessPolicyForAdoption, error) {
	var policy projectAccessPolicyForAdoption
	err := tx.QueryRowContext(ctx, `
		SELECT p.uid,a.visibility,a.revision
		  FROM projects p
		  JOIN project_access_policies a ON a.project_uid=p.uid
		 WHERE p.id=?`, projectID).Scan(&policy.projectUID, &policy.visibility, &policy.revision)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read adoption project access policy: %w", err)
	}
	rows, err := tx.QueryContext(ctx,
		`SELECT team_uid FROM project_access_teams WHERE project_uid=? ORDER BY team_uid`, policy.projectUID)
	if err != nil {
		return nil, fmt.Errorf("read adoption project access teams: %w", err)
	}
	for rows.Next() {
		var teamUID string
		if err := rows.Scan(&teamUID); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("scan adoption project access team: %w", err)
		}
		policy.teamUIDs = append(policy.teamUIDs, teamUID)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("iterate adoption project access teams: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close adoption project access teams: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM project_access_policies WHERE project_uid=?`, policy.projectUID); err != nil {
		return nil, fmt.Errorf("detach adoption project access policy: %w", err)
	}
	return &policy, nil
}

func restoreProjectAccessPolicyAfterUIDRewriteTx(
	ctx context.Context,
	tx *sql.Tx,
	policy *projectAccessPolicyForAdoption,
	projectUID string,
) error {
	if policy == nil {
		return nil
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO project_access_policies(project_uid,visibility,revision) VALUES(?,?,?)`,
		projectUID, policy.visibility, policy.revision); err != nil {
		return fmt.Errorf("restore adopted project access policy: %w", err)
	}
	for _, teamUID := range policy.teamUIDs {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO project_access_teams(project_uid,team_uid) VALUES(?,?)`, projectUID, teamUID); err != nil {
			return fmt.Errorf("restore adopted project access team: %w", err)
		}
	}
	return nil
}

func replaceProjectUIDTx(ctx context.Context, tx *sql.Tx, projectID int64, uid string) error {
	var oldUID string
	if err := tx.QueryRowContext(ctx, `SELECT uid FROM projects WHERE id = ?`, projectID).Scan(&oldUID); err != nil {
		return fmt.Errorf("read project uid before adoption: %w", err)
	}
	if err := stageArtifactAdoptionTx(ctx, tx, projectID); err != nil {
		return err
	}
	accessPolicy, err := takeProjectAccessPolicyForUIDRewriteTx(ctx, tx, projectID)
	if err != nil {
		return err
	}
	cronPolicy, err := crondb.TakeCronAccessPolicyForUIDRewriteTx(ctx, tx, oldUID)
	if err != nil {
		return err
	}
	if err := retireProjectFederationUIDStateTx(ctx, tx, oldUID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DROP TRIGGER IF EXISTS trg_projects_uid_immutable`); err != nil {
		return fmt.Errorf("drop project uid immutability trigger for adoption: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE projects SET uid = ? WHERE id = ?`, uid, projectID); err != nil {
		return fmt.Errorf("update adopted project uid: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		CREATE TRIGGER trg_projects_uid_immutable
		BEFORE UPDATE OF uid ON projects
		FOR EACH ROW BEGIN
		  SELECT RAISE(ABORT, 'projects.uid is immutable')
		  WHERE NEW.uid <> OLD.uid;
		END`); err != nil {
		return fmt.Errorf("restore project uid immutability trigger after adoption: %w", err)
	}
	if err := restoreProjectAccessPolicyAfterUIDRewriteTx(ctx, tx, accessPolicy, uid); err != nil {
		return err
	}
	if err := crondb.RestoreCronAccessPolicyAfterUIDRewriteTx(ctx, tx, cronPolicy, uid); err != nil {
		return err
	}
	if err := db.ReplacePrivateIssueHome(ctx, tx, oldUID, uid); err != nil {
		return err
	}
	return restoreArtifactAdoptionTx(ctx, tx, uid)
}

func clearProjectClaimStateTx(ctx context.Context, tx *sql.Tx, projectID int64) error {
	for _, stmt := range []string{
		`DELETE FROM pending_claim_requests WHERE project_id = ?`,
		`DELETE FROM issue_claims WHERE project_id = ?`,
	} {
		if _, err := tx.ExecContext(ctx, stmt, projectID); err != nil {
			return fmt.Errorf("clear project claim state: %w", err)
		}
	}
	return nil
}

// Disposition cannot reinterpret a relay hop sequence as a legacy event cursor.
func (d *Store) quarantineRelayBindingTx(ctx context.Context, tx *sql.Tx, projectID int64) (bool, error) {
	if err := lockProjectAccess(ctx, tx); err != nil {
		return false, err
	}
	binding, err := scanFederationBinding(tx.QueryRowContext(ctx, federationBindingSelect+` WHERE project_id=?`, projectID))
	if errors.Is(err, db.ErrNotFound) {
		return false, nil
	}
	return binding.RelayConfig != nil, err
}
