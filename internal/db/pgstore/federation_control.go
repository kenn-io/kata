package pgstore

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/crondb"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/db/mcpevent"
)

const federationBindingSelect = `SELECT project_id, role, hub_url, hub_project_id,
       hub_project_uid, replay_horizon_event_id, replay_generation, pull_cursor_event_id, push_enabled,
       push_cursor_event_id, bound_actor, allow_insecure, enabled, created_at,
       updated_at, last_sync_at, relay_config FROM federation_bindings`

const federationSyncStatusSelect = `SELECT project_id, last_pull_started_at,
       last_pull_success_at, last_push_started_at, last_push_success_at,
       last_error_at, last_error, last_reset_at FROM federation_sync_status`

const federationEnrollmentSelect = `SELECT id, token_hash, spoke_instance_uid,
       project_id, capabilities, bound_actor, allow_adoption_snapshot_authors,
       adoption_baseline_open, adoption_baseline_next_source_event_id,
       adoption_baseline_end_source_event_id, created_at, updated_at, revoked_at, relay_binding_uid, relay_protocol_version, parent_token_id, relay_reset_epoch, relay_serve_downstream
  FROM federation_enrollments`

// ListFederationBindings returns every configured binding in project order.
func (s *Store) ListFederationBindings(ctx context.Context) ([]db.FederationBinding, error) {
	rows, err := s.QueryContext(ctx, federationBindingSelect+` ORDER BY project_id ASC`)
	if err != nil {
		return nil, mapSQLError(err, nil)
	}
	defer func() { _ = rows.Close() }()
	output := []db.FederationBinding{}
	for rows.Next() {
		binding, err := scanFederationBinding(rows)
		if err != nil {
			return nil, err
		}
		output = append(output, binding)
	}
	return output, mapSQLError(rows.Err(), nil)
}

// FederationBindingByProject returns one project's binding.
func (s *Store) FederationBindingByProject(ctx context.Context, projectID int64) (db.FederationBinding, error) {
	return scanFederationBinding(s.QueryRowContext(ctx, federationBindingSelect+` WHERE project_id=$1`, projectID))
}

// RebindFederationBinding conditionally updates one spoke endpoint without
// rewriting its cursor, push, actor, identity, or sync fields.
func (s *Store) RebindFederationBinding(
	ctx context.Context,
	p db.RebindFederationBindingParams,
) (db.FederationBinding, error) {
	var output db.FederationBinding
	err := s.withSerializableTx(ctx, func(tx *sql.Tx) error {
		output = db.FederationBinding{}
		if err := crondb.LockCronProject(ctx, tx, p.ProjectID); err != nil {
			return err
		}
		current, err := scanFederationBinding(tx.QueryRowContext(ctx,
			federationBindingSelect+` WHERE project_id=$1 FOR UPDATE`, p.ProjectID))
		if err != nil {
			return err
		}
		if current.Role != db.FederationRoleSpoke {
			return db.ErrFederationNotSpoke
		}
		if current.HubProjectID != p.HubProjectID || current.HubProjectUID != p.HubProjectUID {
			return db.ErrFederationRebindConflict
		}
		converged := current.HubURL == p.TargetHubURL && !current.AllowInsecure
		if !converged && (current.HubURL != p.ExpectedHubURL || current.AllowInsecure != p.ExpectedAllowInsecure) {
			return db.ErrFederationRebindConflict
		}
		if converged {
			output = current
			return nil
		}
		result, err := tx.ExecContext(ctx, `UPDATE federation_bindings
SET hub_url=$1, allow_insecure=0,
    updated_at=to_char(now() AT TIME ZONE 'UTC','YYYY-MM-DD"T"HH24:MI:SS.MS"Z"')
WHERE project_id=$2 AND role=$3 AND hub_project_id=$4 AND hub_project_uid=$5
  AND hub_url=$6 AND allow_insecure=$7`,
			p.TargetHubURL, p.ProjectID, string(db.FederationRoleSpoke),
			p.HubProjectID, p.HubProjectUID, p.ExpectedHubURL,
			storedBool(p.ExpectedAllowInsecure))
		if err != nil {
			return mapSQLError(err, nil)
		}
		count, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if count == 0 {
			return db.ErrFederationRebindConflict
		}
		output, err = scanFederationBinding(tx.QueryRowContext(ctx,
			federationBindingSelect+` WHERE project_id=$1`, p.ProjectID))
		return err
	})
	return output, err
}

// UpsertFederationBinding creates or replaces one local binding.
func (s *Store) UpsertFederationBinding(ctx context.Context, input db.FederationBinding) (db.FederationBinding, error) {
	actor := strings.TrimSpace(input.Actor)
	if input.Role == db.FederationRoleSpoke && input.PushEnabled && actor == "" {
		return db.FederationBinding{}, fmt.Errorf("push-enabled federation spoke binding requires actor")
	}
	var output db.FederationBinding
	err := s.withSerializableTx(ctx, func(tx *sql.Tx) error {
		output = db.FederationBinding{}
		if _, err := scanProject(tx.QueryRowContext(ctx, projectSelect+` WHERE id=$1 FOR UPDATE`, input.ProjectID)); err != nil {
			return err
		}
		if input.Role == db.FederationRoleSpoke {
			if err := publications.EnsureNoPending(ctx, tx, input.ProjectID, 0); err != nil {
				return err
			}
			var issueSyncProjectID int64
			err := tx.QueryRowContext(ctx, `SELECT project_id FROM issue_sync_bindings
WHERE project_id=$1 AND enabled=1`, input.ProjectID).Scan(&issueSyncProjectID)
			if err == nil {
				return db.ErrIssueSyncFederationBinding
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return mapSQLError(err, nil)
			}
			if input.Enabled && !input.PushEnabled {
				var externalRootBindingID int64
				err = tx.QueryRowContext(ctx, `SELECT id FROM external_root_bindings
WHERE project_id=$1 AND active=1 LIMIT 1`, input.ProjectID).Scan(&externalRootBindingID)
				if err == nil {
					return db.ErrExternalRootFederationConflict
				}
				if !errors.Is(err, sql.ErrNoRows) {
					return mapSQLError(err, nil)
				}
			}
		}
		previous, err := federationBindingTransitionState(ctx, tx, input.ProjectID)
		if err != nil {
			return err
		}
		if err := feddb.CheckRelayBindingUpdate(previous, input); err != nil {
			return err
		}
		joining := previous == nil && input.Role == db.FederationRoleSpoke
		if joining {
			if err := db.PreparePrivateIssuesForShare(ctx, tx, input.ProjectID, true, s.privateIssueWriter(ctx, tx)); err != nil {
				return mapSQLError(err, nil)
			}
		}
		if input.PushEnabled && input.Enabled && input.RelayConfig == nil {
			var prior int64
			if previous != nil {
				prior = previous.PushCursorEventID
			}
			input.PushCursorEventID, err = db.RestoreFederationPushCursor(ctx, tx, input.ProjectID, input.PushCursorEventID, prior)
			if err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO federation_bindings(
  project_id, role, hub_url, hub_project_id, hub_project_uid,
  replay_horizon_event_id, pull_cursor_event_id, push_enabled,
  push_cursor_event_id, bound_actor, allow_insecure, enabled
) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)
ON CONFLICT(project_id) DO UPDATE SET role=EXCLUDED.role, hub_url=EXCLUDED.hub_url,
hub_project_id=EXCLUDED.hub_project_id, hub_project_uid=EXCLUDED.hub_project_uid,
replay_horizon_event_id=EXCLUDED.replay_horizon_event_id,
pull_cursor_event_id=EXCLUDED.pull_cursor_event_id, push_enabled=EXCLUDED.push_enabled,
push_cursor_event_id=EXCLUDED.push_cursor_event_id, bound_actor=EXCLUDED.bound_actor,
allow_insecure=EXCLUDED.allow_insecure, enabled=EXCLUDED.enabled,
updated_at=to_char(now() AT TIME ZONE 'UTC','YYYY-MM-DD"T"HH24:MI:SS.MS"Z"')`,
			input.ProjectID, string(input.Role), input.HubURL, input.HubProjectID,
			input.HubProjectUID, input.ReplayHorizonEventID, input.PullCursorEventID,
			storedBool(input.PushEnabled), input.PushCursorEventID, actor,
			storedBool(input.AllowInsecure), storedBool(input.Enabled))
		if err != nil {
			return mapSQLError(err, nil)
		}
		output, err = scanFederationBinding(tx.QueryRowContext(ctx,
			federationBindingSelect+` WHERE project_id=$1`, input.ProjectID))
		if err != nil {
			return err
		}
		if err := reconcileFederationBindingTransitionLinks(ctx, tx, previous, output); err != nil {
			return err
		}
		if joining {
			returned, err := db.ReturnedPrivateIssues(ctx, tx, input.ProjectID)
			if err != nil {
				return mapSQLError(err, nil)
			}
			if len(returned) > 0 {
				// The rebuild changes visible rows without an event of its own, so
				// move every reader's cursor past the old state.
				project, err := scanProject(tx.QueryRowContext(ctx, projectSelect+` WHERE id=$1`, input.ProjectID))
				if err != nil {
					return err
				}
				reset, err := s.insertEventTx(ctx, tx, eventInsert{
					ProjectID: project.ID, ProjectUID: project.UID, ProjectName: project.Name,
					Type: db.ProjectScopeResetEventType, Actor: "system", Payload: "{}", SkipRelay: true,
				})
				if err != nil {
					return err
				}
				if err := feddb.RecordFederationProjectUIReset(ctx, tx, project, reset.ID); err != nil {
					return err
				}
				if err := s.materializeFederatedProjectScopedTx(ctx, tx, input.ProjectID, federatedMaterializeOptions{issueScope: returned, reconcileLinks: true}); err != nil {
					return err
				}
			}
		}
		if !db.PreserveFederationLeaveFenceOnStop(previous, input) {
			if _, err = tx.ExecContext(ctx, `DELETE FROM meta WHERE key=$1 || (SELECT uid FROM projects WHERE id=$2)`, db.FederationLeaveFencePrefix, input.ProjectID); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM meta WHERE key=$1 || (SELECT uid FROM projects WHERE id=$2 AND deleted_at IS NULL)`, db.FederationRetainedProjectPrefix, input.ProjectID)
		return err
	})
	return output, err
}

// KeepFederationEventLocal records a refused old-actor event.
func (s *Store) KeepFederationEventLocal(ctx context.Context, projectID, eventID int64) (bool, error) {
	var kept bool
	err := s.withSerializableTx(ctx, func(tx *sql.Tx) error {
		var err error
		kept, err = db.KeepFederationEventLocalTx(ctx, tx, projectID, eventID, s.InstanceUID())
		return err
	})
	return kept, err
}

// KeepFederationDependentLocal records a hub refusal for local-only history.
func (s *Store) KeepFederationDependentLocal(ctx context.Context, projectID, eventID int64) (bool, error) {
	var kept bool
	err := s.withSerializableTx(ctx, func(tx *sql.Tx) error {
		var err error
		kept, err = db.KeepFederationDependentLocalTx(ctx, tx, projectID, eventID, s.InstanceUID(), true)
		return err
	})
	return kept, err
}

// HasKeptFederationEvents reports whether a project has retained events.
func (s *Store) HasKeptFederationEvents(ctx context.Context, projectID int64) (bool, error) {
	return db.HasKeptFederationEvents(ctx, s, projectID)
}

// KeepFederationCommentDependentLocal retains edits and replies to local comments.
func (s *Store) KeepFederationCommentDependentLocal(ctx context.Context, projectID, eventID int64) (bool, error) {
	var kept bool
	err := s.withSerializableTx(ctx, func(tx *sql.Tx) error {
		var err error
		kept, err = db.KeepFederationCommentDependentLocalTx(ctx, tx, projectID, eventID, s.InstanceUID(), true)
		return err
	})
	return kept, err
}

// FederationKeptIssue reports whether a task's creation is retained locally.
func (s *Store) FederationKeptIssue(ctx context.Context, projectID int64, issueUID string) (bool, error) {
	return db.FederationKeptIssue(ctx, s, projectID, issueUID)
}

// AdvanceFederationPullCursor records the highest consumed hub event id.
func (s *Store) AdvanceFederationPullCursor(ctx context.Context, projectID, nextCursor int64) error {
	completion, complete := db.FederationBaselineComplete(ctx)
	guard, hasGuard := db.FederationReplayGuardFromContext(ctx)
	if !complete && !hasGuard {
		return s.updateFederationCursor(ctx, projectID, nextCursor, false)
	}
	return s.withSerializableTx(ctx, func(tx *sql.Tx) error {
		var currentHorizon, currentGeneration, currentCursor int64
		if err := tx.QueryRowContext(ctx,
			`SELECT replay_horizon_event_id, replay_generation, pull_cursor_event_id FROM federation_bindings WHERE project_id=$1 FOR UPDATE`,
			projectID).Scan(&currentHorizon, &currentGeneration, &currentCursor); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return db.ErrNotFound
			}
			return mapSQLError(err, nil)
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
		if err := updateFederationCursor(ctx, tx, projectID, nextCursor, false); err != nil {
			return mapSQLError(err, nil)
		}
		if complete && nextCursor >= currentCursor {
			return mapSQLError(feddb.CompleteFederationImportMappings(ctx, tx, projectID), nil)
		}
		return nil
	})
}

// AcknowledgeFederationPush advances the push cursor. When the hub named
// adoption snapshots it did not store, the same transaction deletes them and
// reconciles their issues, so an interruption leaves either the whole batch to
// push again or the finished progress, and the home never shows rows built
// from a snapshot it no longer holds.
func (s *Store) AcknowledgeFederationPush(ctx context.Context, projectID, nextCursor int64, supersededEventUIDs []string) error {
	if len(supersededEventUIDs) == 0 {
		return s.withSerializableTx(ctx, func(tx *sql.Tx) error {
			if err := updateFederationCursor(ctx, tx, projectID, nextCursor, true); err != nil {
				return err
			}
			return db.FoldFederationAcknowledgedEvents(ctx, tx, projectID, s.InstanceUID())
		})
	}
	original := ctx
	runCtx := withProjectAccessFence(original, true)
	var resets *db.FederationMoveResetCapture
	err := s.withSerializableTx(runCtx, func(tx *sql.Tx) error {
		var applyCtx context.Context
		applyCtx, resets = db.WithFederationMoveResetCapture(runCtx)
		ack, err := feddb.AcknowledgeSupersededFederationSnapshots(applyCtx, tx, projectID, s.instanceUID, supersededEventUIDs)
		if err != nil {
			return err
		}
		if err := updateFederationCursor(applyCtx, tx, projectID, nextCursor, true); err != nil {
			return err
		}
		if err := db.FoldFederationAcknowledgedEvents(applyCtx, tx, projectID, s.InstanceUID()); err != nil {
			return err
		}
		if ack.Deleted == 0 {
			return nil
		}
		// The rebuild that follows changes visible rows without a new event of
		// its own. A reset event moves every reader's cursor past the state
		// built from the deleted snapshots.
		var projectUID, projectName string
		if err := tx.QueryRowContext(applyCtx, `SELECT uid, name FROM projects WHERE id=$1`, projectID).Scan(&projectUID, &projectName); err != nil {
			return fmt.Errorf("read project for federation push acknowledgement: %w", err)
		}
		reset, err := s.insertEventTx(applyCtx, tx, eventInsert{
			ProjectID: projectID, ProjectUID: projectUID, ProjectName: projectName,
			Type: db.ProjectScopeResetEventType, Actor: "system", Payload: "{}", SkipRelay: true,
		})
		if err != nil {
			return err
		}
		// Open stream clients learn of the reset from the caller after commit,
		// and from the stored cursor on their next heartbeat.
		if err := feddb.RecordFederationProjectUIReset(applyCtx, tx, db.Project{ID: projectID, UID: projectUID, Name: projectName}, reset.ID); err != nil {
			return err
		}
		if ack.FullScope || len(ack.IssueUIDs) == 0 {
			if err := s.materializeFederatedProjectTx(applyCtx, tx, projectID, true, nil, nil); err != nil {
				return err
			}
		} else {
			if err := s.materializeFederatedProjectScopedTx(applyCtx, tx, projectID, federatedMaterializeOptions{
				issueScope:          ack.IssueUIDs,
				extraParentChildren: ack.ParentChildUIDs,
				reconcileLinks:      true,
			}); err != nil {
				return err
			}
		}
		if err := feddb.RecordFederationCurrentProjectResets(applyCtx, tx, feddb.FederationPulledEventUIDs(applyCtx), func(project db.Project) (int64, error) {
			event, err := s.insertEventTx(applyCtx, tx, eventInsert{ProjectID: project.ID, ProjectUID: project.UID, ProjectName: project.Name, Type: db.ProjectScopeResetEventType, Actor: "system", Payload: "{}", SkipRelay: true})
			return event.ID, err
		}); err != nil {
			return err
		}
		return mcpevent.RecordMCPEventsRematch(applyCtx, tx, feddb.FederationPulledEventUIDs(applyCtx))
	})
	if err == nil && resets != nil {
		feddb.CommitFederationMoveResets(original, resets.Resets)
	}
	return err
}

// AcknowledgeFederationPushEvents records accepted local-origin events out of
// order and folds the monotonic push cursor through any consecutive
// acknowledged prefix without skipping earlier unresolved events.
func (s *Store) AcknowledgeFederationPushEvents(ctx context.Context, projectID int64, eventUIDs []string) error {
	return s.withSerializableTx(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `UPDATE federation_bindings SET
last_sync_at=to_char(now() AT TIME ZONE 'UTC','YYYY-MM-DD"T"HH24:MI:SS.MS"Z"'),
updated_at=to_char(now() AT TIME ZONE 'UTC','YYYY-MM-DD"T"HH24:MI:SS.MS"Z"')
WHERE project_id=$1`, projectID)
		if err != nil {
			return mapSQLError(err, nil)
		}
		count, err := result.RowsAffected()
		if err != nil {
			return mapSQLError(err, nil)
		}
		if count == 0 {
			return db.ErrNotFound
		}
		if err := db.RecordFederationAcknowledgedEvents(ctx, tx, projectID, eventUIDs); err != nil {
			return mapSQLError(err, nil)
		}
		return mapSQLError(db.FoldFederationAcknowledgedEvents(ctx, tx, projectID, s.InstanceUID()), nil)
	})
}

// IsFederationEventAcknowledged reports whether an event in projectID is
// already accepted on the hub.
func (s *Store) IsFederationEventAcknowledged(ctx context.Context, projectID int64, eventUID string) (bool, error) {
	acknowledged, err := db.IsFederationEventAcknowledged(ctx, s, projectID, eventUID, s.InstanceUID())
	return acknowledged, mapSQLError(err, nil)
}

// AdvanceFederationPushCursor advances the acknowledged local event id monotonically.
func (s *Store) AdvanceFederationPushCursor(ctx context.Context, projectID, nextCursor int64) error {
	return s.updateFederationCursor(ctx, projectID, nextCursor, true)
}

func (s *Store) updateFederationCursor(ctx context.Context, projectID, nextCursor int64, push bool) error {
	return mapSQLError(updateFederationCursor(ctx, s, projectID, nextCursor, push), nil)
}

func updateFederationCursor(ctx context.Context, exec interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, projectID, nextCursor int64, push bool) error {
	column := "pull_cursor_event_id"
	if push {
		column = "push_cursor_event_id"
	}
	expression := `GREATEST(` + column + `,$1)`
	//nolint:gosec // column and expression are selected from the fixed cases above.
	query := `UPDATE federation_bindings SET ` + column + `=` + expression + `,
last_sync_at=to_char(now() AT TIME ZONE 'UTC','YYYY-MM-DD"T"HH24:MI:SS.MS"Z"'),
updated_at=to_char(now() AT TIME ZONE 'UTC','YYYY-MM-DD"T"HH24:MI:SS.MS"Z"')
WHERE project_id=$2`
	result, err := exec.ExecContext(ctx, query, nextCursor, projectID)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count == 0 {
		return db.ErrNotFound
	}
	return nil
}

// EnableFederationPush marks an existing binding push-enabled without moving its cursor backward.
func (s *Store) EnableFederationPush(ctx context.Context, projectID int64, cursor int64) (db.FederationBinding, error) {
	var output db.FederationBinding
	err := s.withSerializableTx(ctx, func(tx *sql.Tx) error {
		output = db.FederationBinding{}
		if err := crondb.LockCronProject(ctx, tx, projectID); err != nil {
			return err
		}
		binding, err := scanFederationBinding(tx.QueryRowContext(ctx,
			federationBindingSelect+` WHERE project_id=$1 FOR UPDATE`, projectID))
		if err != nil {
			return err
		}
		if strings.TrimSpace(binding.Actor) == "" {
			return fmt.Errorf("enable federation push: bound actor is required")
		}
		next := binding
		next.PushEnabled = true
		cursor, err = db.RestoreFederationPushCursor(ctx, tx, projectID, max(cursor, binding.PushCursorEventID), binding.PushCursorEventID)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE federation_bindings SET push_enabled=1,
push_cursor_event_id=GREATEST(push_cursor_event_id,$1),
updated_at=to_char(now() AT TIME ZONE 'UTC','YYYY-MM-DD"T"HH24:MI:SS.MS"Z"')
WHERE project_id=$2`, cursor, projectID); err != nil {
			return mapSQLError(err, nil)
		}
		output, err = scanFederationBinding(tx.QueryRowContext(ctx,
			federationBindingSelect+` WHERE project_id=$1`, projectID))
		return err
	})
	return output, err
}

// DisableFederationPushWhenSettled turns push off only while this replica has
// no unaccepted local-origin events, live claims, open claim requests, or
// unfinished cron runs. The
// serializable transaction makes the checks and the update one decision.
func (s *Store) DisableFederationPushWhenSettled(ctx context.Context, projectID int64, originInstanceUID string) (db.FederationBinding, error) {
	var output db.FederationBinding
	err := s.withSerializableTx(ctx, func(tx *sql.Tx) error {
		output = db.FederationBinding{}
		if err := crondb.LockCronProject(ctx, tx, projectID); err != nil {
			return err
		}
		binding, err := scanFederationBinding(tx.QueryRowContext(ctx,
			federationBindingSelect+` WHERE project_id=$1 FOR UPDATE`, projectID))
		if err != nil {
			return err
		}
		if !binding.PushEnabled {
			// A retry after a failed provider release finds push already
			// off while the old credential still forwards claims.
			if err := pgFederationReplicaSettledTx(ctx, tx, binding, originInstanceUID); err != nil {
				return err
			}
			output = binding
			return nil
		}
		if binding.Role != db.FederationRoleSpoke || binding.RelayConfig != nil {
			return fmt.Errorf("disable federation push: only a direct spoke binding can stop pushing")
		}
		// An enabled read-only spoke cannot own an external root binding,
		// the same rule UpsertFederationBinding enforces.
		if binding.Enabled {
			var externalRootBindingID int64
			err := tx.QueryRowContext(ctx, `SELECT id FROM external_root_bindings
WHERE project_id=$1 AND active=1 LIMIT 1 FOR UPDATE`, projectID).Scan(&externalRootBindingID)
			if err == nil {
				return db.ErrExternalRootFederationConflict
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return mapSQLError(err, nil)
			}
		}
		if err := pgFederationReplicaSettledTx(ctx, tx, binding, originInstanceUID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE federation_bindings SET push_enabled=0,
updated_at=to_char(now() AT TIME ZONE 'UTC','YYYY-MM-DD"T"HH24:MI:SS.MS"Z"')
WHERE project_id=$1`, projectID); err != nil {
			return mapSQLError(err, nil)
		}
		output, err = scanFederationBinding(tx.QueryRowContext(ctx,
			federationBindingSelect+` WHERE project_id=$1`, projectID))
		return err
	})
	return output, err
}

// pgFederationReplicaSettledTx refuses while work tied to the binding's actor
// is still open: local changes above the push cursor while push is on, live
// claims or claim requests held through this replica, and cron runs this
// replica's actor has not finished.
func pgFederationReplicaSettledTx(ctx context.Context, tx *sql.Tx, binding db.FederationBinding, originInstanceUID string) error {
	// A destination that still owes a move out of this project needs this
	// project's current credential and actor to deliver it.
	if err := db.CheckFederationMoveSourceLifecycle(ctx, tx, binding.ProjectID, originInstanceUID, false); err != nil {
		return err
	}
	if binding.PushEnabled {
		var pending bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM events e
WHERE e.project_id=$1 AND e.origin_instance_uid=$2 AND e.id>$3 AND `+db.FederationUnresolvedEventSQL("e")+`)`,
			binding.ProjectID, originInstanceUID, binding.PushCursorEventID).Scan(&pending); err != nil {
			return mapSQLError(err, nil)
		}
		if pending {
			return db.ErrFederationPushPending
		}
	}
	actor := strings.TrimSpace(binding.Actor)
	var claims bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM issue_claims
WHERE project_id=$1 AND released_at IS NULL
  AND (claim_kind='hard' OR expires_at > $2)
  AND holder_instance_uid=$3)
OR EXISTS (SELECT 1 FROM pending_claim_requests
WHERE project_id=$1 AND rejected_at IS NULL AND resolved_at IS NULL)`,
		binding.ProjectID, storedTime(time.Now()), originInstanceUID).Scan(&claims); err != nil {
		return mapSQLError(err, nil)
	}
	if claims {
		return db.ErrFederationClaimsHeld
	}
	var runs bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM cron_runs
WHERE project_id=$1 AND status='running' AND actor=$2)`, binding.ProjectID, actor).Scan(&runs); err != nil {
		return mapSQLError(err, nil)
	}
	if runs {
		return db.ErrFederationRunsActive
	}
	return nil
}

// ReplaceFederationBoundActorWhenSettled moves a direct spoke binding from
// one bound actor to another only while no work tied to the old actor is
// open, so nothing later presents the old actor to the hub.
func (s *Store) ReplaceFederationBoundActorWhenSettled(ctx context.Context, projectID int64, originInstanceUID, fromActor, toActor string) (db.FederationBinding, error) {
	fromActor, toActor = strings.TrimSpace(fromActor), strings.TrimSpace(toActor)
	if fromActor == "" || toActor == "" {
		return db.FederationBinding{}, fmt.Errorf("replace federation bound actor: both actors are required")
	}
	var output db.FederationBinding
	err := s.withSerializableTx(ctx, func(tx *sql.Tx) error {
		output = db.FederationBinding{}
		if err := crondb.LockCronProject(ctx, tx, projectID); err != nil {
			return err
		}
		binding, err := scanFederationBinding(tx.QueryRowContext(ctx,
			federationBindingSelect+` WHERE project_id=$1 FOR UPDATE`, projectID))
		if err != nil {
			return err
		}
		switch strings.TrimSpace(binding.Actor) {
		case toActor:
			output = binding
			return nil
		case fromActor:
		default:
			return db.ErrFederationBoundActorChanged
		}
		if binding.Role != db.FederationRoleSpoke || binding.RelayConfig != nil {
			return fmt.Errorf("replace federation bound actor: only a direct spoke binding has a replaceable actor")
		}
		if err := pgFederationReplicaSettledTx(ctx, tx, binding, originInstanceUID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE federation_bindings SET bound_actor=$1,
updated_at=to_char(now() AT TIME ZONE 'UTC','YYYY-MM-DD"T"HH24:MI:SS.MS"Z"')
WHERE project_id=$2`, toActor, projectID); err != nil {
			return mapSQLError(err, nil)
		}
		output, err = scanFederationBinding(tx.QueryRowContext(ctx,
			federationBindingSelect+` WHERE project_id=$1`, projectID))
		return err
	})
	return output, err
}

// FederationSyncStatusByProject returns one binding's persisted worker status.
func (s *Store) FederationSyncStatusByProject(ctx context.Context, projectID int64) (db.FederationSyncStatus, error) {
	return scanFederationSyncStatus(s.QueryRowContext(ctx,
		federationSyncStatusSelect+` WHERE project_id=$1`, projectID))
}

// RecordFederationSyncPullStarted records the start after any held-poll success.
func (s *Store) RecordFederationSyncPullStarted(ctx context.Context, projectID int64, at time.Time) error {
	_, err := s.ExecContext(ctx, `INSERT INTO federation_sync_status(project_id,last_pull_started_at)
SELECT $1,$2 WHERE EXISTS(SELECT 1 FROM federation_bindings WHERE project_id=$1)
ON CONFLICT(project_id) DO UPDATE SET last_pull_started_at=to_char(
GREATEST(EXCLUDED.last_pull_started_at::timestamptz,
COALESCE(federation_sync_status.last_pull_started_at::timestamptz + interval '1 millisecond', EXCLUDED.last_pull_started_at::timestamptz),
COALESCE(federation_sync_status.last_pull_success_at::timestamptz + interval '1 millisecond', EXCLUDED.last_pull_started_at::timestamptz))
AT TIME ZONE 'UTC','YYYY-MM-DD"T"HH24:MI:SS.MS"Z"')`, projectID, storedTime(at))
	return mapSQLError(err, nil)
}

// RecordFederationSyncPullSuccess records a successful pull.
func (s *Store) RecordFederationSyncPullSuccess(ctx context.Context, projectID int64, at time.Time) error {
	return s.upsertFederationSyncTime(ctx, projectID, "last_pull_success_at", at)
}

// RecordFederationHeldPullSuccess records an idle poll without hiding an unfinished pull.
func (s *Store) RecordFederationHeldPullSuccess(ctx context.Context, projectID int64, at time.Time) error {
	completion, complete := db.FederationBaselineComplete(ctx)
	if !complete {
		_, err := s.ExecContext(ctx, `INSERT INTO federation_sync_status(project_id,last_pull_success_at)
SELECT $1,$2 WHERE EXISTS(SELECT 1 FROM federation_bindings WHERE project_id=$1)
ON CONFLICT(project_id) DO UPDATE SET last_pull_success_at=EXCLUDED.last_pull_success_at
WHERE (federation_sync_status.last_pull_started_at IS NULL OR (federation_sync_status.last_pull_success_at IS NOT NULL AND federation_sync_status.last_pull_started_at <= federation_sync_status.last_pull_success_at))
AND (federation_sync_status.last_pull_success_at IS NULL OR federation_sync_status.last_pull_success_at < EXCLUDED.last_pull_success_at)`, projectID, storedTime(at))
		return mapSQLError(err, nil)
	}
	return s.withSerializableTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO federation_sync_status(project_id,last_pull_success_at)
SELECT $1,$2 WHERE EXISTS(SELECT 1 FROM federation_bindings WHERE project_id=$1)
ON CONFLICT(project_id) DO UPDATE SET last_pull_success_at=EXCLUDED.last_pull_success_at
WHERE (federation_sync_status.last_pull_started_at IS NULL OR (federation_sync_status.last_pull_success_at IS NOT NULL AND federation_sync_status.last_pull_started_at <= federation_sync_status.last_pull_success_at))
AND (federation_sync_status.last_pull_success_at IS NULL OR federation_sync_status.last_pull_success_at < EXCLUDED.last_pull_success_at)`, projectID, storedTime(at)); err != nil {
			return mapSQLError(err, nil)
		}
		var currentHorizon, currentGeneration, currentCursor int64
		err := tx.QueryRowContext(ctx,
			`SELECT replay_horizon_event_id, replay_generation, pull_cursor_event_id FROM federation_bindings WHERE project_id=$1 FOR UPDATE`,
			projectID).Scan(&currentHorizon, &currentGeneration, &currentCursor)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return mapSQLError(err, nil)
		}
		if currentHorizon != completion.ReplayHorizonEventID || currentGeneration != completion.ReplayGeneration || (completion.RequireCursorMatch && currentCursor != completion.ExpectedCursor) {
			return nil
		}
		var interrupted bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
			SELECT 1 FROM federation_sync_status
			 WHERE project_id = $1
			   AND last_pull_started_at IS NOT NULL
			   AND (last_pull_success_at IS NULL OR last_pull_started_at > last_pull_success_at)
		)`, projectID).Scan(&interrupted); err != nil {
			return mapSQLError(err, nil)
		}
		if !interrupted {
			return mapSQLError(feddb.CompleteFederationImportMappings(ctx, tx, projectID), nil)
		}
		return nil
	})
}

// RecordFederationSyncPushStarted records the start of a push attempt.
func (s *Store) RecordFederationSyncPushStarted(ctx context.Context, projectID int64, at time.Time) error {
	return s.upsertFederationSyncTime(ctx, projectID, "last_push_started_at", at)
}

// RecordFederationSyncPushSuccess records a successful push.
func (s *Store) RecordFederationSyncPushSuccess(ctx context.Context, projectID int64, at time.Time) error {
	return s.upsertFederationSyncTime(ctx, projectID, "last_push_success_at", at)
}

// RecordFederationSyncReset records completion of a projection reset.
func (s *Store) RecordFederationSyncReset(ctx context.Context, projectID int64, at time.Time) error {
	return s.upsertFederationSyncTime(ctx, projectID, "last_reset_at", at)
}

func (s *Store) upsertFederationSyncTime(ctx context.Context, projectID int64, column string, at time.Time) error {
	switch column {
	case "last_pull_started_at", "last_pull_success_at", "last_push_started_at", "last_push_success_at", "last_reset_at":
	default:
		return fmt.Errorf("unsupported federation sync status column %q", column)
	}
	//nolint:gosec // column is restricted to the fixed allowlist above.
	query := fmt.Sprintf(`INSERT INTO federation_sync_status(project_id,%s)
SELECT $1,$2 WHERE EXISTS(SELECT 1 FROM federation_bindings WHERE project_id=$1)
ON CONFLICT(project_id) DO UPDATE SET %s=EXCLUDED.%s`, column, column, column)
	_, err := s.ExecContext(ctx, query, projectID, storedTime(at))
	return mapSQLError(err, nil)
}

// RecordFederationSyncError stores the latest worker failure.
func (s *Store) RecordFederationSyncError(ctx context.Context, projectID int64, syncErr error, at time.Time) error {
	message := ""
	if syncErr != nil {
		message = syncErr.Error()
	}
	_, err := s.ExecContext(ctx, `INSERT INTO federation_sync_status(project_id,last_error_at,last_error)
SELECT $1,$2,$3 WHERE EXISTS(SELECT 1 FROM federation_bindings WHERE project_id=$1)
ON CONFLICT(project_id) DO UPDATE SET last_error_at=EXCLUDED.last_error_at,last_error=EXCLUDED.last_error`,
		projectID, storedTime(at), message)
	return mapSQLError(err, nil)
}

// ClearFederationSyncError clears the project-level worker error.
func (s *Store) ClearFederationSyncError(ctx context.Context, projectID int64) error {
	_, err := s.ExecContext(ctx, `INSERT INTO federation_sync_status(project_id,last_error_at,last_error)
SELECT $1,NULL,NULL WHERE EXISTS(SELECT 1 FROM federation_bindings WHERE project_id=$1)
ON CONFLICT(project_id) DO UPDATE SET last_error_at=NULL,last_error=NULL`, projectID)
	return mapSQLError(err, nil)
}

// CreateFederationEnrollment creates an active enrollment and returns its secret once.
func (s *Store) CreateFederationEnrollment(
	ctx context.Context,
	input db.CreateFederationEnrollmentParams,
) (db.CreatedFederationEnrollment, error) {
	prepared, err := feddb.PrepareFederationEnrollmentParams(input)
	if err != nil {
		return db.CreatedFederationEnrollment{}, err
	}
	var output db.CreatedFederationEnrollment
	err = s.withSerializableTx(ctx, func(tx *sql.Tx) error {
		output = db.CreatedFederationEnrollment{}
		var err error
		output, err = createFederationEnrollmentTx(ctx, tx, prepared)
		return err
	})
	return output, err
}

// CreateProjectFederationEnrollment enables one hub project and creates its
// scoped enrollment in the same transaction.
func (s *Store) CreateProjectFederationEnrollment(
	ctx context.Context,
	input db.CreateFederationEnrollmentParams,
) (db.CreatedFederationEnrollment, error) {
	prepared, err := feddb.PrepareFederationEnrollmentParams(input)
	if err != nil {
		return db.CreatedFederationEnrollment{}, err
	}
	if prepared.Params.ProjectID == nil || *prepared.Params.ProjectID <= 0 {
		return db.CreatedFederationEnrollment{}, fmt.Errorf("project-scoped federation enrollment requires project id")
	}
	var output db.CreatedFederationEnrollment
	err = s.withSerializableTx(ctx, func(tx *sql.Tx) error {
		output = db.CreatedFederationEnrollment{}
		p := prepared.Params
		// Exact replay returns retained state without enabling an archived project.
		if prepared.ExplicitToken {
			existing, err := scanFederationEnrollment(tx.QueryRowContext(ctx,
				federationEnrollmentSelect+` WHERE token_hash = $1`, db.FederationTokenHash(p.Token)))
			if err == nil {
				if !feddb.FederationEnrollmentMatchesCreate(existing, p) {
					return db.ErrFederationEnrollmentTokenConflict
				}
				output = db.CreatedFederationEnrollment{Enrollment: existing, Token: p.Token}
				return nil
			}
			if !errors.Is(err, db.ErrNotFound) {
				return err
			}
		}
		if _, err := s.enableProjectFederationTx(ctx, tx, *p.ProjectID, p.Actor); err != nil {
			return err
		}
		var err error
		output, err = createFederationEnrollmentTx(ctx, tx, prepared)
		return err
	})
	return output, err
}

// RotateFederationEnrollment replaces active grants for one spoke and project
// atomically with the caller-supplied credential.
func (s *Store) RotateFederationEnrollment(
	ctx context.Context,
	input db.CreateFederationEnrollmentParams,
) (db.CreatedFederationEnrollment, error) {
	if input.Token == "" {
		return db.CreatedFederationEnrollment{}, fmt.Errorf("federation enrollment rotation requires replacement token")
	}
	prepared, err := feddb.PrepareFederationEnrollmentParams(input)
	if err != nil {
		return db.CreatedFederationEnrollment{}, err
	}
	if prepared.Params.ProjectID == nil || *prepared.Params.ProjectID <= 0 {
		return db.CreatedFederationEnrollment{}, fmt.Errorf(
			"federation enrollment rotation requires project id",
		)
	}
	var output db.CreatedFederationEnrollment
	err = s.withSerializableTx(ctx, func(tx *sql.Tx) error {
		output = db.CreatedFederationEnrollment{}
		p := prepared.Params
		// Legacy rotation cannot revoke or downgrade a negotiated relay.
		if err := lockProjectAccess(ctx, tx); err != nil {
			return err
		}
		var relay bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM federation_enrollments WHERE spoke_instance_uid=$1 AND project_id=$2 AND revoked_at IS NULL AND relay_protocol_version<>0)`, p.SpokeInstanceUID, *p.ProjectID).Scan(&relay); err != nil {
			return err
		}
		if relay {
			return db.ErrFederationEnrollmentTokenConflict
		}
		existing, err := scanFederationEnrollment(tx.QueryRowContext(ctx,
			federationEnrollmentSelect+` WHERE token_hash=$1`, db.FederationTokenHash(p.Token)))
		matched := err == nil
		if matched {
			if !feddb.FederationEnrollmentMatchesCreate(existing, p) {
				return db.ErrFederationEnrollmentTokenConflict
			}
		} else if !errors.Is(err, db.ErrNotFound) {
			return err
		} else if s.rotationStage != nil {
			if err := s.rotationStage(ctx); err != nil {
				return err
			}
		}

		if _, err := tx.ExecContext(ctx, `UPDATE federation_enrollments SET
revoked_at=to_char(now() AT TIME ZONE 'UTC','YYYY-MM-DD"T"HH24:MI:SS.MS"Z"'),
updated_at=to_char(now() AT TIME ZONE 'UTC','YYYY-MM-DD"T"HH24:MI:SS.MS"Z"')
WHERE revoked_at IS NULL AND spoke_instance_uid=$1 AND project_id=$2 AND token_hash<>$3`,
			p.SpokeInstanceUID, *p.ProjectID, db.FederationTokenHash(p.Token)); err != nil {
			return mapSQLError(err, nil)
		}
		if matched {
			output = db.CreatedFederationEnrollment{Enrollment: existing, Token: p.Token}
			return nil
		}
		output, err = createFederationEnrollmentTx(ctx, tx, prepared)
		return err
	})
	return output, err
}

func createFederationEnrollmentTx(ctx context.Context, tx *sql.Tx, prepared feddb.PreparedFederationEnrollment) (db.CreatedFederationEnrollment, error) {
	if prepared.Params.SpokeName != "" {
		if err := lockSpokeNames(ctx, tx); err != nil {
			return db.CreatedFederationEnrollment{}, err
		}
	}
	created, err := insertFederationEnrollmentTx(ctx, tx, prepared)
	if err != nil {
		return db.CreatedFederationEnrollment{}, err
	}
	if prepared.Params.SpokeName != "" {
		if err := db.WriteFederationSpokeName(ctx, tx, prepared.Params.SpokeInstanceUID, prepared.Params.SpokeName); err != nil {
			return db.CreatedFederationEnrollment{}, err
		}
	}
	return created, nil
}

func insertFederationEnrollmentTx(
	ctx context.Context,
	tx *sql.Tx,
	prepared feddb.PreparedFederationEnrollment,
) (db.CreatedFederationEnrollment, error) {
	input := prepared.Params
	var projectID any
	if input.ProjectID != nil {
		projectID = *input.ProjectID
	}
	var id int64
	err := tx.QueryRowContext(ctx, `INSERT INTO federation_enrollments(
  token_hash,spoke_instance_uid,project_id,capabilities,bound_actor,
  allow_adoption_snapshot_authors
) VALUES($1,$2,$3,$4,$5,$6)
ON CONFLICT(token_hash) DO NOTHING
RETURNING id`, db.FederationTokenHash(input.Token),
		input.SpokeInstanceUID, projectID, input.Capabilities, input.Actor,
		storedBool(input.AllowAdoptionSnapshotAuthors)).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		if !prepared.ExplicitToken {
			return db.CreatedFederationEnrollment{}, fmt.Errorf("create federation enrollment: generated token collision")
		}
		enrollment, selectErr := scanFederationEnrollment(tx.QueryRowContext(ctx,
			federationEnrollmentSelect+` WHERE token_hash=$1`, db.FederationTokenHash(input.Token)))
		if selectErr != nil {
			return db.CreatedFederationEnrollment{}, selectErr
		}
		if !feddb.FederationEnrollmentMatchesCreate(enrollment, input) {
			return db.CreatedFederationEnrollment{}, db.ErrFederationEnrollmentTokenConflict
		}
		return db.CreatedFederationEnrollment{Enrollment: enrollment, Token: input.Token}, nil
	}
	if err != nil {
		return db.CreatedFederationEnrollment{}, mapSQLError(err, nil)
	}
	enrollment, err := federationEnrollmentByIDTx(ctx, tx, id, false)
	if err != nil {
		return db.CreatedFederationEnrollment{}, err
	}
	return db.CreatedFederationEnrollment{Enrollment: enrollment, Token: input.Token}, nil
}

// ListFederationEnrollments returns enrollment history in identity order.
func (s *Store) ListFederationEnrollments(ctx context.Context) ([]db.FederationEnrollment, error) {
	rows, err := s.QueryContext(ctx, federationEnrollmentSelect+` ORDER BY id ASC`)
	if err != nil {
		return nil, mapSQLError(err, nil)
	}
	defer func() { _ = rows.Close() }()
	output := []db.FederationEnrollment{}
	for rows.Next() {
		enrollment, err := scanFederationEnrollment(rows)
		if err != nil {
			return nil, err
		}
		output = append(output, enrollment)
	}
	return output, mapSQLError(rows.Err(), nil)
}

// ListProjectFederationEnrollments returns one project's enrollment rows in
// the same id order the global list emits, revoked rows included. The
// project_id predicate already excludes instance-scoped (NULL) enrollments;
// revoked_at stays out of the WHERE clause so retained history is visible.
func (s *Store) ListProjectFederationEnrollments(
	ctx context.Context, projectID int64,
) ([]db.FederationEnrollment, error) {
	rows, err := s.QueryContext(ctx,
		federationEnrollmentSelect+` WHERE project_id=$1 ORDER BY id ASC`, projectID)
	if err != nil {
		return nil, mapSQLError(err, nil)
	}
	defer func() { _ = rows.Close() }()
	output := []db.FederationEnrollment{}
	for rows.Next() {
		enrollment, err := scanFederationEnrollment(rows)
		if err != nil {
			return nil, err
		}
		output = append(output, enrollment)
	}
	return output, mapSQLError(rows.Err(), nil)
}

// FindActiveFederationEnrollment returns the newest active enrollment whose
// public correlation fields exactly match the request.
func (s *Store) FindActiveFederationEnrollment(
	ctx context.Context,
	p db.ActiveFederationEnrollmentParams,
) (db.FederationEnrollment, error) {
	return scanFederationEnrollment(s.QueryRowContext(ctx, federationEnrollmentSelect+`
WHERE project_id=$1
  AND spoke_instance_uid=$2
  AND capabilities=$3
  AND bound_actor=$4
  AND allow_adoption_snapshot_authors=$5
  AND revoked_at IS NULL AND relay_protocol_version=0
ORDER BY id DESC
LIMIT 1`,
		p.ProjectID, p.SpokeInstanceUID, p.Capabilities, p.Actor,
		storedBool(p.AllowAdoptionSnapshotAuthors)))
}

// RevokeFederationEnrollment marks an enrollment inactive without changing its
// first revocation time. A relay grant's delivery rows go with its authority
// in the same transaction.
func (s *Store) RevokeFederationEnrollment(ctx context.Context, id int64) error {
	return s.relayTx(ctx, func(tx *sql.Tx) error {
		var bindingUID sql.NullString
		err := tx.QueryRowContext(ctx, `UPDATE federation_enrollments SET
revoked_at=COALESCE(revoked_at,to_char(now() AT TIME ZONE 'UTC','YYYY-MM-DD"T"HH24:MI:SS.MS"Z"')),
updated_at=to_char(now() AT TIME ZONE 'UTC','YYYY-MM-DD"T"HH24:MI:SS.MS"Z"') WHERE id=$1
RETURNING relay_binding_uid`, id).Scan(&bindingUID)
		if errors.Is(err, sql.ErrNoRows) {
			return db.ErrNotFound
		}
		if err != nil {
			return mapSQLError(err, nil)
		}
		if !bindingUID.Valid || bindingUID.String == "" {
			return nil
		}
		return deleteRelayBindingStateTx(ctx, tx, bindingUID.String)
	})
}

// AuthorizeFederationToken validates scope, capability, and the target hub binding.
func (s *Store) AuthorizeFederationToken(
	ctx context.Context,
	token string,
	projectID int64,
	capability string,
) (db.FederationEnrollment, error) {
	capability = strings.TrimSpace(capability)
	if token == "" || !db.IsSupportedFederationCapability(capability) {
		return db.FederationEnrollment{}, db.ErrNotFound
	}
	enrollment, err := scanFederationEnrollment(s.QueryRowContext(ctx, federationEnrollmentSelect+`
WHERE token_hash=$1 AND revoked_at IS NULL
  AND (',' || capabilities || ',') LIKE ('%,' || $2 || ',%')
  AND (project_id=$3 OR project_id IS NULL)
  AND EXISTS(SELECT 1 FROM federation_bindings b JOIN projects p ON p.id=b.project_id
             WHERE b.project_id=$3 AND p.deleted_at IS NULL AND (b.role='hub' OR federation_enrollments.relay_protocol_version=1) AND b.enabled=1)`,
		db.FederationTokenHash(token), capability, projectID))
	if err != nil {
		return db.FederationEnrollment{}, err
	}
	if enrollment.RelayProtocolVersion != 0 {
		err = s.relayReadAuthority(ctx, enrollment, projectID)
		if err != nil {
			return db.FederationEnrollment{}, err
		}
	}
	if enrollment.ProjectID == nil {
		enrollment.AllowAdoptionSnapshotAuthors = false
		enrollment.AdoptionBaselineOpen = false
		enrollment.AdoptionBaselineNextSourceEventID = 0
		enrollment.AdoptionBaselineEndSourceEventID = 0
	}
	return enrollment, nil
}

// FederationEnrollmentTransactionFence rechecks native credential authority
// in the same transaction as the protected mutation.
//
// The binding is locked before the enrollment on purpose: federation ingest
// (requireFederationIngestHub, then consumeFederationAdoptionSnapshotAuthorMarker)
// and the other binding-first writers take federation_bindings before
// federation_enrollments. Acquiring the same two rows in the opposite order
// deadlocks two concurrent transactions, and the losing fenced request
// surfaces as an unrelated 503.
func (s *Store) FederationEnrollmentTransactionFence(
	admitted db.FederationEnrollment,
	projectID int64,
	capability string,
) db.TransactionFence {
	return func(ctx context.Context, transaction db.Transaction) error {
		if admitted.RelayProtocolVersion != 0 {
			if err := lockProjectAccess(ctx, transaction); err != nil {
				return err
			}
		}
		_, _, err := s.relayServingBindingTx(ctx, transaction, projectID, admitted.RelayProtocolVersion)
		if err != nil {
			return err
		}
		current, err := scanFederationEnrollment(transaction.QueryRowContext(ctx,
			federationEnrollmentSelect+` WHERE id=$1 FOR SHARE`, admitted.ID))
		if err != nil {
			return err
		}
		if !db.FederationEnrollmentAuthorizationMatches(current, admitted, projectID, capability) {
			return db.ErrNotFound
		}
		return s.checkRelayParentTx(ctx, transaction, current, projectID)
	}
}

// CountActiveFederationEnrollments returns active project and wildcard enrollments.
func (s *Store) CountActiveFederationEnrollments(ctx context.Context, projectID int64) (int64, error) {
	var count int64
	err := s.QueryRowContext(ctx, `SELECT COUNT(*) FROM federation_enrollments
WHERE revoked_at IS NULL AND (project_id=$1 OR project_id IS NULL)`, projectID).Scan(&count)
	return count, mapSQLError(err, nil)
}

func scanFederationBinding(row rowScanner) (db.FederationBinding, error) {
	var binding db.FederationBinding
	var role string
	var lastSyncAt storedNullTime
	var relayConfig *string
	err := row.Scan(&binding.ProjectID, &role, &binding.HubURL, &binding.HubProjectID,
		&binding.HubProjectUID, &binding.ReplayHorizonEventID, &binding.ReplayGeneration, &binding.PullCursorEventID,
		(*storedBool)(&binding.PushEnabled), &binding.PushCursorEventID, &binding.Actor,
		(*storedBool)(&binding.AllowInsecure), (*storedBool)(&binding.Enabled),
		(*storedTime)(&binding.CreatedAt), (*storedTime)(&binding.UpdatedAt), &lastSyncAt, &relayConfig)
	if errors.Is(err, sql.ErrNoRows) {
		return db.FederationBinding{}, db.ErrNotFound
	}
	if err != nil {
		return db.FederationBinding{}, mapSQLError(err, nil)
	}
	binding.RelayConfig, err = db.DecodeRelayBindingConfig(relayConfig)
	if err != nil {
		return db.FederationBinding{}, err
	}
	binding.Role = db.FederationRole(role)
	binding.LastSyncAt = lastSyncAt.Time
	return binding, nil
}

func scanFederationSyncStatus(row rowScanner) (db.FederationSyncStatus, error) {
	var status db.FederationSyncStatus
	var pullStarted, pullSuccess, pushStarted, pushSuccess storedNullTime
	var lastErrorAt, lastResetAt storedNullTime
	var lastError sql.NullString
	err := row.Scan(&status.ProjectID, &pullStarted, &pullSuccess, &pushStarted,
		&pushSuccess, &lastErrorAt, &lastError, &lastResetAt)
	if errors.Is(err, sql.ErrNoRows) {
		return db.FederationSyncStatus{}, db.ErrNotFound
	}
	if err != nil {
		return db.FederationSyncStatus{}, mapSQLError(err, nil)
	}
	status.LastPullStartedAt = pullStarted.Time
	status.LastPullSuccessAt = pullSuccess.Time
	status.LastPushStartedAt = pushStarted.Time
	status.LastPushSuccessAt = pushSuccess.Time
	status.LastErrorAt = lastErrorAt.Time
	status.LastResetAt = lastResetAt.Time
	if lastError.Valid {
		status.LastError = &lastError.String
	}
	return status, nil
}

func federationEnrollmentByIDTx(
	ctx context.Context,
	queryer claimQueryer,
	id int64,
	lock bool,
) (db.FederationEnrollment, error) {
	query := federationEnrollmentSelect + ` WHERE id=$1`
	if lock {
		query += ` FOR UPDATE`
	}
	return scanFederationEnrollment(queryer.QueryRowContext(ctx, query, id))
}

func scanFederationEnrollment(row rowScanner) (db.FederationEnrollment, error) {
	var enrollment db.FederationEnrollment
	var projectID sql.NullInt64
	var parentID sql.NullInt64
	var bindingUID sql.NullString
	var revokedAt storedNullTime
	err := row.Scan(&enrollment.ID, &enrollment.TokenHash, &enrollment.SpokeInstanceUID,
		&projectID, &enrollment.Capabilities, &enrollment.Actor,
		(*storedBool)(&enrollment.AllowAdoptionSnapshotAuthors),
		(*storedBool)(&enrollment.AdoptionBaselineOpen),
		&enrollment.AdoptionBaselineNextSourceEventID,
		&enrollment.AdoptionBaselineEndSourceEventID,
		(*storedTime)(&enrollment.CreatedAt), (*storedTime)(&enrollment.UpdatedAt),
		&revokedAt, &bindingUID, &enrollment.RelayProtocolVersion, &parentID, &enrollment.RelayResetEpoch, (*storedBool)(&enrollment.RelayServeDownstream))
	if errors.Is(err, sql.ErrNoRows) {
		return db.FederationEnrollment{}, db.ErrNotFound
	}
	if err != nil {
		return db.FederationEnrollment{}, mapSQLError(err, nil)
	}
	if projectID.Valid {
		enrollment.ProjectID = &projectID.Int64
	}
	enrollment.RelayBindingUID = bindingUID.String
	if parentID.Valid {
		enrollment.ParentTokenID = &parentID.Int64
	}
	enrollment.RevokedAt = revokedAt.Time
	return enrollment, nil
}

func encodeStringList(values []string) (string, error) {
	if values == nil {
		values = []string{}
	}
	encoded, err := json.Marshal(values)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}
