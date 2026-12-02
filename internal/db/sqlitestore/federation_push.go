package sqlitestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"go.kenn.io/kata/internal/db"
)

// KeepFederationEventLocal records a refused old-actor event.
func (d *Store) KeepFederationEventLocal(ctx context.Context, projectID, eventID int64) (bool, error) {
	var kept bool
	err := d.relayTx(ctx, func(tx *sql.Tx) error {
		var err error
		kept, err = db.KeepFederationEventLocalTx(ctx, tx, projectID, eventID, d.InstanceUID())
		return err
	})
	return kept, err
}

// KeepFederationDependentLocal records a hub refusal for local-only history.
func (d *Store) KeepFederationDependentLocal(ctx context.Context, projectID, eventID int64) (bool, error) {
	var kept bool
	err := d.relayTx(ctx, func(tx *sql.Tx) error {
		var err error
		kept, err = db.KeepFederationDependentLocalTx(ctx, tx, projectID, eventID, d.InstanceUID(), false)
		return err
	})
	return kept, err
}

// HasKeptFederationEvents reports whether a project has retained events.
func (d *Store) HasKeptFederationEvents(ctx context.Context, projectID int64) (bool, error) {
	return db.HasKeptFederationEvents(ctx, d, projectID)
}

// KeepFederationCommentDependentLocal retains edits and replies to local comments.
func (d *Store) KeepFederationCommentDependentLocal(ctx context.Context, projectID, eventID int64) (bool, error) {
	var kept bool
	err := d.relayTx(ctx, func(tx *sql.Tx) error {
		var err error
		kept, err = db.KeepFederationCommentDependentLocalTx(ctx, tx, projectID, eventID, d.InstanceUID(), false)
		return err
	})
	return kept, err
}

// FederationKeptIssue reports whether a task's creation is retained locally.
func (d *Store) FederationKeptIssue(ctx context.Context, projectID int64, issueUID string) (bool, error) {
	return db.FederationKeptIssue(ctx, d, projectID, issueUID)
}

// PendingFederationPushEvents returns local-origin events that have not yet
// been acknowledged by the hub for a push-enabled spoke binding.
func (d *Store) PendingFederationPushEvents(
	ctx context.Context,
	projectID int64,
	originInstanceUID string,
	afterID int64,
	limit int,
) ([]db.Event, error) {
	if limit <= 0 {
		limit = 1000
	}
	out, err := d.queryPendingFederationPushEvents(ctx, `
		WHERE e.project_id = ?
		  AND e.origin_instance_uid = ?
		  AND e.id > ?
		  AND `+db.FederationUnresolvedEventSQL("e")+`
		ORDER BY e.id ASC
		LIMIT ?`, projectID, originInstanceUID, afterID, limit)
	if err != nil {
		return nil, err
	}
	if len(out) == limit && len(out) > 0 && db.IsFederationSnapshotEvent(out[len(out)-1].Type) {
		runStartAfterID := afterID
		for _, o := range slices.Backward(out) {
			if !db.IsFederationSnapshotEvent(o.Type) {
				runStartAfterID = o.ID
				break
			}
		}
		extra, err := d.queryPendingFederationPushEvents(ctx, `
			WHERE e.project_id = ?
			  AND e.origin_instance_uid = ?
			  AND e.id > ?
			  AND e.type IN (`+db.FederationSnapshotEventTypesSQL()+`)
			  AND `+db.FederationUnresolvedEventSQL("e")+`
			  AND e.id <= COALESCE((
			    SELECT MIN(barrier.id)
			      FROM events barrier
			     WHERE barrier.project_id = ?
			       AND barrier.origin_instance_uid = ?
			       AND barrier.id > ?
			       AND `+db.FederationUnresolvedEventSQL("barrier")+`
			       AND barrier.type NOT IN (`+db.FederationSnapshotEventTypesSQL()+`)
			  ), 9223372036854775807)
			ORDER BY e.id ASC`, projectID, originInstanceUID, out[len(out)-1].ID, projectID, originInstanceUID, runStartAfterID)
		if err != nil {
			return nil, err
		}
		out = append(out, extra...)
	}
	for i, ev := range out {
		if !db.IsFederationSnapshotEvent(ev.Type) {
			continue
		}
		for j := i + 1; j < len(out); j++ {
			if !db.IsFederationSnapshotEvent(out[j].Type) {
				return out[:j], nil
			}
		}
		break
	}
	return out, nil
}

func (d *Store) queryPendingFederationPushEvents(ctx context.Context, where string, args ...any) ([]db.Event, error) {
	rows, err := d.QueryContext(ctx, `SELECT e.id, e.uid, e.origin_instance_uid, e.project_id, p.uid, e.project_name,
	             e.issue_id, e.issue_uid, i.short_id, e.related_issue_id, e.related_issue_uid, ri.short_id,
	             e.type, e.actor, e.payload, e.hlc_physical_ms, e.hlc_counter, e.content_hash, e.created_at
	      FROM events e
	      JOIN projects p ON p.id = e.project_id
	      LEFT JOIN issues i ON i.id = e.issue_id OR (e.issue_id IS NULL AND e.issue_uid IS NOT NULL AND i.uid = e.issue_uid)
	      LEFT JOIN issues ri ON ri.id = e.related_issue_id OR (e.related_issue_id IS NULL AND e.related_issue_uid IS NOT NULL AND ri.uid = e.related_issue_uid)
	      `+where, args...)
	if err != nil {
		return nil, fmt.Errorf("pending federation push events: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []db.Event{}
	for rows.Next() {
		e, err := scanEvent(rows)
		if err != nil {
			return nil, fmt.Errorf("scan pending federation push event: %w", err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// PendingFederationPushStats returns the pending count and high-water local
// events.id using the same supported-event filter as PendingFederationPushEvents.
func (d *Store) PendingFederationPushStats(
	ctx context.Context,
	projectID int64,
	originInstanceUID string,
	afterID int64,
) (int64, int64, error) {
	if count, highWater, negotiated, err := d.pendingRelayRootStats(ctx, projectID, originInstanceUID); err != nil || negotiated {
		return count, highWater, err
	}

	var count int64
	var maxID sql.NullInt64
	if err := d.QueryRowContext(ctx, `
		SELECT COUNT(*), MAX(e.id)
		  FROM events e
		 WHERE e.project_id = ?
		   AND e.origin_instance_uid = ?
		   AND e.id > ?
		   AND `+db.FederationUnresolvedEventSQL("e"),
		projectID, originInstanceUID, afterID).Scan(&count, &maxID); err != nil {
		return 0, 0, fmt.Errorf("count pending federation push: %w", err)
	}
	if maxID.Valid {
		return count, maxID.Int64, nil
	}
	return count, 0, nil
}

func federationPushEventTypeCondition(column string) string {
	return column + " IN (" + db.FederationPushEventTypesSQL() + ")"
}

// AcknowledgeFederationPush advances the push cursor. When the hub named
// adoption snapshots it did not store, the same transaction deletes them and
// reconciles their issues, so an interruption leaves either the whole batch to
// push again or the finished progress, and the home never shows rows built
// from a snapshot it no longer holds.
func (d *Store) AcknowledgeFederationPush(ctx context.Context, projectID, nextCursor int64, supersededEventUIDs []string) error {
	if len(supersededEventUIDs) == 0 {
		return d.relayTx(ctx, func(tx *sql.Tx) error {
			if err := advanceFederationPushCursor(ctx, tx, projectID, nextCursor); err != nil {
				return err
			}
			return db.FoldFederationAcknowledgedEvents(ctx, tx, projectID, d.InstanceUID())
		})
	}
	original := ctx
	ctx = db.WithTransactionFence(ctx, func(fenceCtx context.Context, tx db.Transaction) error {
		if err := lockProjectAccess(fenceCtx, tx); err != nil {
			return err
		}
		return db.ApplyTransactionFence(original, tx)
	})
	return d.RetryTransient(ctx, func() error {
		return d.withFederationMaterialization(ctx, func(ctx context.Context, tx *sql.Tx) error {
			issueScope, fullScope, err := supersededFederationSnapshotIssueUIDs(ctx, tx, projectID, d.instanceUID, supersededEventUIDs)
			if err != nil {
				return err
			}
			deleted, err := db.AcknowledgeSupersededFederationSnapshots(ctx, tx, projectID, d.instanceUID, supersededEventUIDs)
			if err != nil {
				return err
			}
			if err := advanceFederationPushCursor(ctx, tx, projectID, nextCursor); err != nil {
				return err
			}
			if err := db.FoldFederationAcknowledgedEvents(ctx, tx, projectID, d.InstanceUID()); err != nil {
				return err
			}
			if deleted == 0 {
				return nil
			}
			// The rebuild that follows changes visible rows without a new event of
			// its own. A reset event moves every reader's cursor past the state
			// built from the deleted snapshots.
			var projectUID, projectName string
			if err := tx.QueryRowContext(ctx, `SELECT uid, name FROM projects WHERE id=?`, projectID).Scan(&projectUID, &projectName); err != nil {
				return fmt.Errorf("read project for federation push acknowledgement: %w", err)
			}
			reset, err := d.insertEventTx(ctx, tx, eventInsert{
				ProjectID: projectID, ProjectUID: projectUID, ProjectName: projectName,
				Type: db.ProjectScopeResetEventType, Actor: "system", Payload: "{}", SkipRelay: true,
			})
			if err != nil {
				return err
			}
			// Open stream clients learn of the reset from the caller after commit,
			// and from the stored cursor on their next heartbeat.
			if err := db.RecordFederationProjectUIReset(ctx, tx, db.Project{ID: projectID, UID: projectUID, Name: projectName}, reset.ID); err != nil {
				return err
			}
			if fullScope || len(issueScope) == 0 {
				return d.materializeFederatedProjectTx(ctx, tx, projectID, true, nil, nil)
			}
			return d.materializeFederatedProjectScopedTx(ctx, tx, projectID, issueScope, true, false, nil, nil)
		})
	})
}

func supersededFederationSnapshotIssueUIDs(ctx context.Context, tx *sql.Tx, projectID int64, originInstanceUID string, eventUIDs []string) ([]string, bool, error) {
	seen := map[string]struct{}{}
	var issueUIDs []string
	for chunk := range slices.Chunk(eventUIDs, 500) {
		slots, args := make([]string, len(chunk)), []any{projectID, originInstanceUID}
		for i, uid := range chunk {
			slots[i] = "?"
			args = append(args, uid)
		}
		//nolint:gosec // Only count-derived placeholders enter the IN clause; values stay bound.
		rows, err := tx.QueryContext(ctx, `SELECT DISTINCT issue_uid FROM events
 WHERE project_id=? AND origin_instance_uid=? AND type='issue.snapshot' AND uid IN (`+strings.Join(slots, ",")+`)`, args...)
		if err != nil {
			return nil, false, fmt.Errorf("lookup superseded federation snapshot issues: %w", err)
		}
		for rows.Next() {
			var issueUID sql.NullString
			if err := rows.Scan(&issueUID); err != nil {
				_ = rows.Close()
				return nil, false, fmt.Errorf("scan superseded federation snapshot issue: %w", err)
			}
			uid := strings.TrimSpace(issueUID.String)
			if !issueUID.Valid || uid == "" {
				_ = rows.Close()
				return nil, true, nil
			}
			if _, ok := seen[uid]; !ok {
				seen[uid] = struct{}{}
				issueUIDs = append(issueUIDs, uid)
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, false, fmt.Errorf("iterate superseded federation snapshot issues: %w", err)
		}
		if err := rows.Close(); err != nil {
			return nil, false, fmt.Errorf("close superseded federation snapshot issues: %w", err)
		}
	}
	return issueUIDs, false, nil
}

// AcknowledgeFederationPushEvents records accepted local-origin events out of
// order and folds the monotonic push cursor through any consecutive
// acknowledged prefix without skipping earlier unresolved events.
func (d *Store) AcknowledgeFederationPushEvents(ctx context.Context, projectID int64, eventUIDs []string) error {
	return d.relayTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE federation_bindings
			   SET last_sync_at = strftime('%Y-%m-%dT%H:%M:%fZ','now'),
			       updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
			 WHERE project_id = ?`, projectID)
		if err != nil {
			return fmt.Errorf("touch federation push sync time: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("touch federation push sync time rows affected: %w", err)
		}
		if n == 0 {
			return db.ErrNotFound
		}
		if err := db.RecordFederationAcknowledgedEvents(ctx, tx, projectID, eventUIDs); err != nil {
			return err
		}
		return db.FoldFederationAcknowledgedEvents(ctx, tx, projectID, d.InstanceUID())
	})
}

// IsFederationEventAcknowledged reports whether an event in projectID is
// already accepted on the hub.
func (d *Store) IsFederationEventAcknowledged(ctx context.Context, projectID int64, eventUID string) (bool, error) {
	return db.IsFederationEventAcknowledged(ctx, d, projectID, eventUID, d.InstanceUID())
}

// AdvanceFederationPushCursor records the highest local events.id accepted by
// the hub for a spoke binding.
func (d *Store) AdvanceFederationPushCursor(ctx context.Context, projectID, nextCursor int64) error {
	return d.RetryTransient(ctx, func() error {
		return advanceFederationPushCursor(ctx, d, projectID, nextCursor)
	})
}

func advanceFederationPushCursor(ctx context.Context, exec interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, projectID, nextCursor int64) error {
	res, err := exec.ExecContext(ctx, `
		UPDATE federation_bindings
		   SET push_cursor_event_id = CASE
		         WHEN push_cursor_event_id < ? THEN ?
		         ELSE push_cursor_event_id
		       END,
		       last_sync_at = strftime('%Y-%m-%dT%H:%M:%fZ','now'),
		       updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		 WHERE project_id = ?`,
		nextCursor, nextCursor, projectID)
	if err != nil {
		return fmt.Errorf("advance federation push cursor: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("advance federation push cursor rows affected: %w", err)
	}
	if n == 0 {
		return db.ErrNotFound
	}
	return nil
}

// EnableFederationPush marks an existing spoke binding push-enabled and keeps
// the cursor monotonic across idempotent setup retries.
func (d *Store) EnableFederationPush(ctx context.Context, projectID int64, cursor int64) (db.FederationBinding, error) {
	return retryWrite1(ctx, d, func() (db.FederationBinding, error) {
		return d.enableFederationPush(ctx, projectID, cursor)
	})
}

func (d *Store) enableFederationPush(ctx context.Context, projectID int64, cursor int64) (db.FederationBinding, error) {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return db.FederationBinding{}, fmt.Errorf("begin enable federation push: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := db.LockCronProject(ctx, tx, projectID); err != nil {
		return db.FederationBinding{}, err
	}
	existing, err := scanFederationBinding(tx.QueryRowContext(ctx, federationBindingSelect+` WHERE project_id=?`, projectID))
	if err != nil {
		return db.FederationBinding{}, err
	}
	if strings.TrimSpace(existing.Actor) == "" {
		return db.FederationBinding{}, fmt.Errorf("enable federation push: bound actor is required")
	}
	next := existing
	next.PushEnabled = true
	nextCursor, err := db.RestoreFederationPushCursor(ctx, tx, projectID, max(cursor, existing.PushCursorEventID), existing.PushCursorEventID)
	if err != nil {
		return db.FederationBinding{}, err
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE federation_bindings
		   SET push_enabled = 1,
		       push_cursor_event_id = ?,
		       updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		 WHERE project_id = ?`,
		nextCursor, projectID)
	if err != nil {
		return db.FederationBinding{}, fmt.Errorf("enable federation push: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return db.FederationBinding{}, fmt.Errorf("enable federation push rows affected: %w", err)
	}
	if n == 0 {
		return db.FederationBinding{}, db.ErrNotFound
	}
	binding, err := scanFederationBinding(tx.QueryRowContext(ctx,
		federationBindingSelect+` WHERE project_id = ?`, projectID))
	if err != nil {
		return db.FederationBinding{}, err
	}
	if err := tx.Commit(); err != nil {
		return db.FederationBinding{}, fmt.Errorf("commit enable federation push: %w", err)
	}
	return binding, nil
}

// DisableFederationPushWhenSettled turns push off only while this replica has
// no unaccepted local-origin events, live claims, open claim requests, or
// unfinished cron runs.
// Taking the project write lock first makes the checks and the update one
// decision, so a concurrent local write cannot slip between them.
func (d *Store) DisableFederationPushWhenSettled(ctx context.Context, projectID int64, originInstanceUID string) (db.FederationBinding, error) {
	return retryWrite1(ctx, d, func() (db.FederationBinding, error) {
		return d.disableFederationPushWhenSettled(ctx, projectID, originInstanceUID)
	})
}

func (d *Store) disableFederationPushWhenSettled(ctx context.Context, projectID int64, originInstanceUID string) (db.FederationBinding, error) {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return db.FederationBinding{}, fmt.Errorf("begin disable federation push: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := db.LockCronProject(ctx, tx, projectID); err != nil {
		return db.FederationBinding{}, err
	}
	existing, err := scanFederationBinding(tx.QueryRowContext(ctx, federationBindingSelect+` WHERE project_id=?`, projectID))
	if err != nil {
		return db.FederationBinding{}, err
	}
	if !existing.PushEnabled {
		// A retry after a failed provider release finds push already off
		// while the old credential still forwards claims.
		if err := federationReplicaSettledTx(ctx, tx, existing, originInstanceUID); err != nil {
			return db.FederationBinding{}, err
		}
		return existing, nil
	}
	if existing.Role != db.FederationRoleSpoke || existing.RelayConfig != nil {
		return db.FederationBinding{}, fmt.Errorf("disable federation push: only a direct spoke binding can stop pushing")
	}
	// An enabled read-only spoke cannot own an external root binding, the
	// same rule upsertFederationBinding enforces.
	if existing.Enabled {
		if err := rejectExternalRootFederationProject(ctx, tx, projectID); err != nil {
			return db.FederationBinding{}, err
		}
	}
	if err := federationReplicaSettledTx(ctx, tx, existing, originInstanceUID); err != nil {
		return db.FederationBinding{}, err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE federation_bindings
		   SET push_enabled = 0,
		       updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		 WHERE project_id = ?`, projectID); err != nil {
		return db.FederationBinding{}, fmt.Errorf("disable federation push: %w", err)
	}
	binding, err := scanFederationBinding(tx.QueryRowContext(ctx, federationBindingSelect+` WHERE project_id = ?`, projectID))
	if err != nil {
		return db.FederationBinding{}, err
	}
	if err := tx.Commit(); err != nil {
		return db.FederationBinding{}, fmt.Errorf("commit disable federation push: %w", err)
	}
	return binding, nil
}

// federationReplicaSettledTx refuses while work tied to the binding's actor
// is still open: local changes above the push cursor while push is on, live
// claims or claim requests held through this replica, and cron runs this
// replica's actor has not finished.
func federationReplicaSettledTx(ctx context.Context, tx *sql.Tx, binding db.FederationBinding, originInstanceUID string) error {
	// A destination that still owes a move out of this project needs this
	// project's current credential and actor to deliver it.
	if err := db.CheckFederationMoveSourceLifecycle(ctx, tx, binding.ProjectID, originInstanceUID, false); err != nil {
		return err
	}
	if binding.PushEnabled {
		var pending int
		if err := tx.QueryRowContext(ctx, `
			SELECT EXISTS (
			  SELECT 1 FROM events e
			   WHERE e.project_id = ?
			     AND e.origin_instance_uid = ?
			     AND e.id > ?
			     AND `+db.FederationUnresolvedEventSQL("e")+`)`,
			binding.ProjectID, originInstanceUID, binding.PushCursorEventID).Scan(&pending); err != nil {
			return fmt.Errorf("check pending federation push: %w", err)
		}
		if pending != 0 {
			return db.ErrFederationPushPending
		}
	}
	actor := strings.TrimSpace(binding.Actor)
	var claims int
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (
		  SELECT 1 FROM issue_claims
		   WHERE project_id = ?
		     AND released_at IS NULL
		     AND (claim_kind = 'hard' OR expires_at > strftime('%Y-%m-%dT%H:%M:%fZ','now'))
		     AND holder_instance_uid = ?
		) OR EXISTS (
		  SELECT 1 FROM pending_claim_requests
		   WHERE project_id = ?
		     AND rejected_at IS NULL
		     AND resolved_at IS NULL)`,
		binding.ProjectID, originInstanceUID, binding.ProjectID).Scan(&claims); err != nil {
		return fmt.Errorf("check federation claims: %w", err)
	}
	if claims != 0 {
		return db.ErrFederationClaimsHeld
	}
	var runs int
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (
		  SELECT 1 FROM cron_runs
		   WHERE project_id = ?
		     AND status = 'running'
		     AND actor = ?)`, binding.ProjectID, actor).Scan(&runs); err != nil {
		return fmt.Errorf("check federation cron runs: %w", err)
	}
	if runs != 0 {
		return db.ErrFederationRunsActive
	}
	return nil
}

// ReplaceFederationBoundActorWhenSettled moves a direct spoke binding from
// one bound actor to another only while no work tied to the old actor is
// open, so nothing later presents the old actor to the hub.
func (d *Store) ReplaceFederationBoundActorWhenSettled(ctx context.Context, projectID int64, originInstanceUID, fromActor, toActor string) (db.FederationBinding, error) {
	return retryWrite1(ctx, d, func() (db.FederationBinding, error) {
		return d.replaceFederationBoundActorWhenSettled(ctx, projectID, originInstanceUID, fromActor, toActor)
	})
}

func (d *Store) replaceFederationBoundActorWhenSettled(ctx context.Context, projectID int64, originInstanceUID, fromActor, toActor string) (db.FederationBinding, error) {
	fromActor, toActor = strings.TrimSpace(fromActor), strings.TrimSpace(toActor)
	if fromActor == "" || toActor == "" {
		return db.FederationBinding{}, fmt.Errorf("replace federation bound actor: both actors are required")
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return db.FederationBinding{}, fmt.Errorf("begin replace federation bound actor: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := db.LockCronProject(ctx, tx, projectID); err != nil {
		return db.FederationBinding{}, err
	}
	existing, err := scanFederationBinding(tx.QueryRowContext(ctx, federationBindingSelect+` WHERE project_id=?`, projectID))
	if err != nil {
		return db.FederationBinding{}, err
	}
	switch strings.TrimSpace(existing.Actor) {
	case toActor:
		return existing, nil
	case fromActor:
	default:
		return db.FederationBinding{}, db.ErrFederationBoundActorChanged
	}
	if existing.Role != db.FederationRoleSpoke || existing.RelayConfig != nil {
		return db.FederationBinding{}, fmt.Errorf("replace federation bound actor: only a direct spoke binding has a replaceable actor")
	}
	if err := federationReplicaSettledTx(ctx, tx, existing, originInstanceUID); err != nil {
		return db.FederationBinding{}, err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE federation_bindings
		   SET bound_actor = ?,
		       updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		 WHERE project_id = ?`, toActor, projectID); err != nil {
		return db.FederationBinding{}, fmt.Errorf("replace federation bound actor: %w", err)
	}
	binding, err := scanFederationBinding(tx.QueryRowContext(ctx, federationBindingSelect+` WHERE project_id = ?`, projectID))
	if err != nil {
		return db.FederationBinding{}, err
	}
	if err := tx.Commit(); err != nil {
		return db.FederationBinding{}, fmt.Errorf("commit replace federation bound actor: %w", err)
	}
	return binding, nil
}

// ResetFederatedProjectIfNoPendingPush retains pending events for issues in
// another project and refuses a reset that would delete other pending events.
// The guarded UPDATE takes SQLite's write lock before deleting the projection
// and events, so a concurrent local write
// cannot slip between the pending check and reset cleanup.
func (d *Store) ResetFederatedProjectIfNoPendingPush(
	ctx context.Context,
	projectID, replayHorizonEventID, pullCursorEventID int64,
	originInstanceUID string,
	pushCursorEventID int64,
) error {
	return d.RetryTransient(ctx, func() error {
		return d.resetFederatedProjectIfNoPendingPush(ctx, projectID, replayHorizonEventID, pullCursorEventID, originInstanceUID, pushCursorEventID)
	})
}

func (d *Store) resetFederatedProjectIfNoPendingPush(
	ctx context.Context,
	projectID, replayHorizonEventID, pullCursorEventID int64,
	originInstanceUID string,
	pushCursorEventID int64,
) error {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin guarded federated reset: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := rejectLegacyFederationResetTx(ctx, tx, projectID); err != nil {
		return err
	}

	res, err := tx.ExecContext(ctx, `
		UPDATE federation_bindings
		   SET replay_horizon_event_id = ?,
		       pull_cursor_event_id = ?,
		       updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		 WHERE project_id = ?
		   AND NOT EXISTS (
		       SELECT 1
		         FROM events e
		        WHERE e.project_id = ?
		          AND e.origin_instance_uid = ?
		          AND e.id > ?
		          AND `+db.FederationResetOwedEventSQL("e", false)+`
		   )
		   AND NOT EXISTS (
		       SELECT 1
		         FROM federation_quarantine
		        WHERE project_id = ?
		          AND skipped_at IS NULL
		   )`,
		replayHorizonEventID, pullCursorEventID, projectID,
		projectID, originInstanceUID, pushCursorEventID,
		projectID)
	if err != nil {
		return fmt.Errorf("guard federation reset cursor: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("guard federation reset cursor rows affected: %w", err)
	}
	if n == 0 {
		var exists int
		if err := tx.QueryRowContext(ctx,
			`SELECT 1 FROM federation_bindings WHERE project_id = ?`, projectID).Scan(&exists); errors.Is(err, sql.ErrNoRows) {
			return db.ErrNotFound
		} else if err != nil {
			return fmt.Errorf("lookup guarded federation reset binding: %w", err)
		}
		var activeQuarantine int
		if err := tx.QueryRowContext(ctx,
			`SELECT 1 FROM federation_quarantine WHERE project_id = ? AND skipped_at IS NULL LIMIT 1`,
			projectID).Scan(&activeQuarantine); err == nil {
			return db.ErrFederationResetBlockedByQuarantine
		} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("lookup guarded federation reset quarantine: %w", err)
		}
		return db.ErrFederationResetBlockedByPendingPush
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
	if err := d.restoreRetainedFederationProjection(ctx, tx, projectID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit guarded federated reset: %w", err)
	}
	return nil
}
