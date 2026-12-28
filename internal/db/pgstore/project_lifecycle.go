package pgstore

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"time"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/crondb"
	"go.kenn.io/kata/internal/db/feddb"
	katauid "go.kenn.io/kata/internal/uid"
)

// CountOpenIssues returns the number of visible open issues in a project.
func (s *Store) CountOpenIssues(ctx context.Context, projectID int64) (int64, error) {
	var count int64
	err := s.QueryRowContext(ctx, `SELECT COUNT(*) FROM issues
      WHERE project_id = $1 AND status = 'open' AND deleted_at IS NULL`, projectID).Scan(&count)
	return count, mapSQLError(err, nil)
}

// RemoveProject archives a project, drops its aliases, and emits one event.
func (s *Store) RemoveProject(ctx context.Context, params db.RemoveProjectParams) (db.Project, *db.Event, error) {
	var project db.Project
	var event db.Event
	err := s.withSerializableTx(ctx, func(tx *sql.Tx) error {
		var err error
		project, err = scanProject(tx.QueryRowContext(ctx, projectSelect+` WHERE id = $1 FOR UPDATE`, params.ProjectID))
		if err != nil {
			return err
		}
		if err := publications.EnsureNoPending(ctx, tx, project.ID, 0); err != nil {
			return err
		}
		if project.Name == db.SystemProjectName || project.UID == db.SystemProjectUID {
			return db.ErrNotFound
		}
		if project.DeletedAt != nil {
			return db.ErrProjectAlreadyArchived
		}
		if err := s.validateRelayLifecycleTx(ctx, tx, project.ID, false); err != nil {
			return err
		}
		var openIssues, aliasCount int64
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM issues
          WHERE project_id = $1 AND status = 'open' AND deleted_at IS NULL`, project.ID).Scan(&openIssues); err != nil {
			return mapSQLError(err, nil)
		}
		if openIssues > 0 && !params.Force {
			return &db.ProjectHasOpenIssuesError{OpenIssues: openIssues}
		}
		staleBefore := time.Now().UTC().Add(-db.ExternalRootClaimStaleAfter)
		if err := lockAndRejectFreshExternalRootClaimsForProjectTx(ctx, tx, project.ID, staleBefore); err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM project_aliases WHERE project_id = $1`, project.ID).Scan(&aliasCount); err != nil {
			return mapSQLError(err, nil)
		}
		archivedAt := nowStoredTimestamp()
		if _, err := tx.ExecContext(ctx, `UPDATE projects SET deleted_at = $1 WHERE id = $2`, archivedAt, project.ID); err != nil {
			return mapSQLError(err, nil)
		}
		if err := bumpProjectAccess(ctx, tx); err != nil {
			return fmt.Errorf("advance project access revision after project archive: %w", err)
		}
		rows, err := tx.QueryContext(ctx, issueSyncBindingSelect+` WHERE b.project_id=$1 FOR UPDATE`, project.ID)
		if err != nil {
			return err
		}
		bindings, err := scanIssueSyncBindings(rows)
		if err != nil {
			return err
		}
		for _, binding := range bindings {
			updatedAt := storedTime(db.NextIssueSyncBindingUpdatedAt(binding.UpdatedAt, time.Now()))
			if _, err := tx.ExecContext(ctx, `UPDATE issue_sync_bindings SET enabled = 0, updated_at = $1 WHERE id = $2`, updatedAt, binding.ID); err != nil {
				return mapSQLError(err, nil)
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE external_root_bindings
		     SET enabled = 0,
		         paused_reason = CASE WHEN enabled = 1 THEN 'project_archived' ELSE paused_reason END,
		         claim_token = '',
		         claim_started_at = NULL, updated_at = $1
		   WHERE project_id = $2 AND active = 1`, archivedAt, project.ID); err != nil {
			return mapSQLError(err, nil)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM project_aliases WHERE project_id = $1`, project.ID); err != nil {
			return mapSQLError(err, nil)
		}
		payload, err := json.Marshal(struct {
			AliasCount int64 `json:"alias_count"`
			OpenIssues int64 `json:"open_issues"`
			Force      bool  `json:"force,omitzero"`
		}{AliasCount: aliasCount, OpenIssues: openIssues, Force: params.Force})
		if err != nil {
			return err
		}
		event, err = s.insertEventTx(ctx, tx, eventInsert{
			ProjectID: project.ID, ProjectUID: project.UID, ProjectName: project.Name,
			Type: "project.removed", Actor: params.Actor, Payload: string(payload), SkipRelay: params.SkipFederationRelay,
		})
		if err != nil {
			return err
		}
		project, err = scanProject(tx.QueryRowContext(ctx, projectSelect+` WHERE id = $1`, project.ID))
		return err
	})
	if err != nil {
		return db.Project{}, nil, err
	}
	return project, &event, nil
}

// RestoreProject makes an archived project active again.
func (s *Store) RestoreProject(ctx context.Context, projectID int64, actor string) (db.Project, *db.Event, bool, error) {
	return s.restoreProject(ctx, projectID, actor, s.withSerializableTx)
}

func (s *Store) restoreProject(
	ctx context.Context,
	projectID int64,
	actor string,
	runTx func(context.Context, transactionFunc) error,
) (db.Project, *db.Event, bool, error) {
	var project db.Project
	var event *db.Event
	var changed bool
	err := runTx(ctx, func(tx *sql.Tx) error {
		project, event, changed = db.Project{}, nil, false
		var err error
		project, err = scanProject(tx.QueryRowContext(ctx, projectSelect+` WHERE id = $1 FOR UPDATE`, projectID))
		if err != nil {
			return err
		}
		if project.Name == db.SystemProjectName || project.UID == db.SystemProjectUID {
			return db.ErrNotFound
		}
		if project.DeletedAt == nil {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE projects SET deleted_at = NULL WHERE id = $1`, project.ID); err != nil {
			return mapSQLError(err, nil)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key = $1 AND EXISTS (SELECT 1 FROM federation_bindings WHERE project_id = $2)`, db.FederationRetainedProjectPrefix+project.UID, project.ID); err != nil {
			return err
		}
		created, err := s.insertEventTx(ctx, tx, eventInsert{
			ProjectID: project.ID, ProjectUID: project.UID, ProjectName: project.Name,
			Type: "project.restored", Actor: actor, Payload: `{}`,
		})
		if err != nil {
			return err
		}
		if err := bumpProjectAccess(ctx, tx); err != nil {
			return fmt.Errorf("advance project access revision after project restore: %w", err)
		}
		event = &created
		changed = true
		project, err = scanProject(tx.QueryRowContext(ctx, projectSelect+` WHERE id = $1`, project.ID))
		return err
	})
	return project, event, changed, err
}

// DetachProjectAlias removes one project-scoped alias and records the change.
func (s *Store) DetachProjectAlias(ctx context.Context, params db.DetachAliasParams) (db.ProjectAlias, *db.Event, error) {
	var alias db.ProjectAlias
	var event db.Event
	err := s.withSerializableTx(ctx, func(tx *sql.Tx) error {
		var err error
		alias, err = scanAlias(tx.QueryRowContext(ctx,
			aliasSelect+` WHERE id = $1 AND project_id = $2 FOR UPDATE`, params.AliasID, params.ProjectID))
		if err != nil {
			return err
		}
		project, err := scanProject(tx.QueryRowContext(ctx, projectSelect+` WHERE id = $1 FOR SHARE`, alias.ProjectID))
		if err != nil {
			return err
		}
		var siblings int64
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM project_aliases WHERE project_id = $1`, alias.ProjectID).Scan(&siblings); err != nil {
			return mapSQLError(err, nil)
		}
		if siblings <= 1 && !params.Force {
			return db.ErrAliasIsLast
		}
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM project_aliases WHERE id = $1 AND project_id = $2`, alias.ID, alias.ProjectID); err != nil {
			return mapSQLError(err, nil)
		}
		payload, err := db.AliasRemovedPayload(alias, siblings <= 1, params.Force)
		if err != nil {
			return err
		}
		event, err = s.insertEventTx(ctx, tx, eventInsert{
			ProjectID: project.ID, ProjectUID: project.UID, ProjectName: project.Name,
			Type: "project.alias_removed", Actor: params.Actor, Payload: payload,
		})
		return err
	})
	if err != nil {
		return db.ProjectAlias{}, nil, err
	}
	return alias, &event, nil
}

// AttachProjectAlias attaches an alias to a project, moving it only off the
// project the caller allows, and records the change.
func (s *Store) AttachProjectAlias(ctx context.Context, params db.AttachProjectAliasParams) (db.ProjectAlias, []db.Event, bool, error) {
	var alias db.ProjectAlias
	var events []db.Event
	var changed bool
	err := s.withSerializableTx(ctx, func(tx *sql.Tx) error {
		alias, events, changed = db.ProjectAlias{}, nil, false
		existing, err := scanAlias(tx.QueryRowContext(ctx,
			aliasSelect+` WHERE alias_identity = $1 FOR UPDATE`, params.Identity))
		attached := err == nil
		if err != nil && !errors.Is(err, db.ErrNotFound) {
			return err
		}
		project, err := scanProject(tx.QueryRowContext(ctx, projectSelect+` WHERE id = $1 FOR SHARE`, params.ProjectID))
		if err != nil {
			return err
		}
		if project.DeletedAt != nil {
			return db.ErrNotFound
		}
		switch {
		case attached && existing.ProjectID == project.ID:
			alias = existing
			return nil
		case attached && existing.ProjectID != params.FromProjectID:
			return db.ErrAliasExists
		case attached:
			source, err := scanProject(tx.QueryRowContext(ctx, projectSelect+` WHERE id = $1 FOR SHARE`, existing.ProjectID))
			if err != nil {
				return err
			}
			var siblings int64
			if err := tx.QueryRowContext(ctx,
				`SELECT COUNT(*) FROM project_aliases WHERE project_id = $1`, source.ID).Scan(&siblings); err != nil {
				return mapSQLError(err, nil)
			}
			if _, err := tx.ExecContext(ctx,
				`UPDATE project_aliases SET project_id = $1 WHERE id = $2`, project.ID, existing.ID); err != nil {
				return mapSQLError(err, nil)
			}
			alias = existing
			alias.ProjectID = project.ID
			payload, err := db.AliasRemovedPayload(existing, siblings <= 1, false)
			if err != nil {
				return err
			}
			removed, err := s.insertEventTx(ctx, tx, eventInsert{
				ProjectID: source.ID, ProjectUID: source.UID, ProjectName: source.Name,
				Type: "project.alias_removed", Actor: params.Actor, Payload: payload,
			})
			if err != nil {
				return err
			}
			events = append(events, removed)
		default:
			alias, err = scanAlias(tx.QueryRowContext(ctx,
				`INSERT INTO project_aliases(project_id, alias_identity, alias_kind) VALUES($1, $2, $3) `+
					`RETURNING id, project_id, alias_identity, alias_kind, created_at`,
				project.ID, params.Identity, params.Kind))
			if err != nil {
				return mapSQLError(err, map[string]error{
					"project_aliases_alias_identity_key": db.ErrAliasExists,
				})
			}
		}
		payload, err := db.AliasAttachedPayload(alias)
		if err != nil {
			return err
		}
		event, err := s.insertEventTx(ctx, tx, eventInsert{
			ProjectID: project.ID, ProjectUID: project.UID, ProjectName: project.Name,
			Type: "project.alias_attached", Actor: params.Actor, Payload: payload,
		})
		if err != nil {
			return err
		}
		events, changed = append(events, event), true
		return nil
	})
	if err != nil {
		return db.ProjectAlias{}, nil, false, err
	}
	return alias, events, changed, nil
}

const batchProjectStatsSQL = `
SELECT
  p.id,
  (SELECT count(*) FROM issues i WHERE i.project_id = p.id AND i.status = 'open' AND i.deleted_at IS NULL),
  (SELECT count(*) FROM issues i WHERE i.project_id = p.id AND i.status = 'closed' AND i.deleted_at IS NULL),
  (SELECT e.created_at FROM events e WHERE e.id = (SELECT max(m.id) FROM events m WHERE m.project_id = p.id))
FROM projects p
WHERE p.deleted_at IS NULL AND p.name <> $1
ORDER BY p.id`

// BatchProjectStats returns active-project issue counts and event timestamps.
// Correlated per-project subqueries cannot multiply rows (spec §6.1).
// LastEventAt follows the newest event by id, as in readUIProjectStats.
func (s *Store) BatchProjectStats(ctx context.Context) (map[int64]db.ProjectStats, error) {
	rows, err := s.QueryContext(ctx, batchProjectStatsSQL, db.SystemProjectName)
	if err != nil {
		return nil, mapSQLError(err, nil)
	}
	defer func() { _ = rows.Close() }()
	result := make(map[int64]db.ProjectStats)
	for rows.Next() {
		var id int64
		var stats db.ProjectStats
		var lastEvent sql.NullString
		if err := rows.Scan(&id, &stats.Open, &stats.Closed, &lastEvent); err != nil {
			return nil, mapSQLError(err, nil)
		}
		if lastEvent.Valid {
			value, err := parseStoredTime(lastEvent.String)
			if err != nil {
				return nil, err
			}
			value = value.UTC()
			stats.LastEventAt = &value
		}
		result[id] = stats
	}
	return result, mapSQLError(rows.Err(), nil)
}

type projectPurgeCounts struct {
	issues, events, aliases, comments, links, labels, claims, pendingClaims int64
	minEventID, maxEventID                                                  sql.NullInt64
}

// PurgeProject removes an archived project and leaves a durable audit row.
func (s *Store) PurgeProject(ctx context.Context, params db.PurgeProjectParams) (db.ProjectPurgeLog, error) {
	var result db.ProjectPurgeLog
	err := s.withSerializableTx(ctx, func(tx *sql.Tx) error {
		// Keep the lock order used by named enrollment creation, and prevent
		// a concurrent rename from restoring a label for a purged enrollment.
		if err := lockSpokeNames(ctx, tx); err != nil {
			return err
		}
		project, err := scanProject(tx.QueryRowContext(ctx, projectSelect+` WHERE id = $1 FOR UPDATE`, params.ProjectID))
		if err != nil {
			return err
		}
		if err := publications.EnsureNoPending(ctx, tx, project.ID, 0); err != nil {
			return err
		}
		if project.Name == db.SystemProjectName || project.UID == db.SystemProjectUID {
			return db.ErrNotFound
		}
		if project.DeletedAt == nil {
			return db.ErrProjectNotArchived
		}
		var role string
		err = tx.QueryRowContext(ctx, `SELECT role FROM federation_bindings WHERE project_id = $1`, project.ID).Scan(&role)
		retireHub := err == nil && params.RetireHubBinding && role == string(db.FederationRoleHub)
		if err == nil && !retireHub {
			return &db.ProjectFederatedError{Role: db.FederationRole(role)}
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return mapSQLError(err, nil)
		}
		if err := feddb.CheckFederationProjectIdentityRetirement(ctx, tx, project); err != nil {
			return err
		}
		if err := feddb.ClearFederationRetainedProject(ctx, tx, project.UID); err != nil {
			return err
		}
		if err := rejectActiveExternalRootProjectPurge(ctx, tx, project.ID); err != nil {
			return err
		}
		if retireHub {
			// The project is archived, so no spoke can sync it. Its enrollments
			// go with the project rows below.
			if _, err := tx.ExecContext(ctx, `DELETE FROM federation_bindings WHERE project_id = $1`, project.ID); err != nil {
				return mapSQLError(err, nil)
			}
		}

		counts, err := countProjectPurgeTx(ctx, tx, project.ID)
		if err != nil {
			return err
		}
		if err := s.insertProjectIssuePurgeLogsTx(ctx, tx, project, params.Actor, params.Reason); err != nil {
			return err
		}
		unlinkedProjects, err := db.PurgeUnlinkedProjects(ctx, tx, project.ID, 0)
		if err != nil {
			return mapSQLError(err, nil)
		}
		if err := deleteProjectScopedTx(ctx, tx, project); err != nil {
			return err
		}
		var resetCursor sql.NullInt64
		if err := lockEventSequenceTx(ctx, tx); err != nil {
			return err
		}
		value, err := s.reserveIdentityValue(ctx, tx, "events", "id")
		if err != nil {
			return err
		}
		resetCursor = sql.NullInt64{Int64: value, Valid: true}
		if err := db.RecordProjectUnlinkResets(ctx, tx, unlinkedProjects, value); err != nil {
			return mapSQLError(err, nil)
		}
		purgeID, err := s.insertProjectPurgeLogTx(ctx, tx, project, counts, resetCursor,
			params.Actor, params.Reason)
		if err != nil {
			return err
		}
		result, err = scanProjectPurgeLog(tx.QueryRowContext(ctx,
			`SELECT id, uid, origin_instance_uid, project_id, project_uid, project_name,
               issue_count, event_count, alias_count, comment_count, link_count, label_count,
               claim_count, pending_claim_request_count, events_deleted_min_id, events_deleted_max_id,
               purge_reset_after_event_id, actor, reason, purged_at
             FROM project_purge_log WHERE id = $1`, purgeID))
		if err != nil {
			return err
		}
		result.ResetProjectIDs, err = db.ProjectStreamResetProjectIDs(ctx, tx, project.ID, value)
		return mapSQLError(err, nil)
	})
	return result, err
}

func (s *Store) insertProjectPurgeLogTx(ctx context.Context, tx *sql.Tx, project db.Project,
	counts projectPurgeCounts, resetCursor sql.NullInt64, actor string, reason *string,
) (int64, error) {
	purgeUID, err := katauid.New()
	if err != nil {
		return 0, err
	}
	var purgeID int64
	err = tx.QueryRowContext(ctx, `INSERT INTO project_purge_log(
      uid, origin_instance_uid, project_id, project_uid, project_name,
      issue_count, event_count, alias_count, comment_count, link_count, label_count,
      claim_count, pending_claim_request_count, events_deleted_min_id, events_deleted_max_id,
      purge_reset_after_event_id, actor, reason
    ) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18) RETURNING id`,
		purgeUID, s.instanceUID, project.ID, project.UID, project.Name,
		counts.issues, counts.events, counts.aliases, counts.comments, counts.links, counts.labels,
		counts.claims, counts.pendingClaims, counts.minEventID, counts.maxEventID, resetCursor,
		actor, reason,
	).Scan(&purgeID)
	if err != nil {
		return 0, mapSQLError(err, nil)
	}
	return purgeID, nil
}

type projectIssuePurgeSnapshot struct {
	id                      int64
	uid, shortID, author    string
	comments, links, labels int64
	events                  int64
	minEventID, maxEventID  sql.NullInt64
}

// insertProjectIssuePurgeLogsTx retains per-issue identity for references that
// survive the aggregate project purge. The existing purge_log record kind is
// already portable through JSONL, so project purge needs no new schema. Nothing
// reads the titles, so they are left out and do not outlive the project.
func (s *Store) insertProjectIssuePurgeLogsTx(ctx context.Context, tx *sql.Tx, project db.Project,
	actor string, reason *string,
) error {
	rows, err := tx.QueryContext(ctx, `SELECT i.id, i.uid, i.short_id, i.author,
       (SELECT COUNT(*) FROM comments c WHERE c.issue_id = i.id),
       (SELECT COUNT(*) FROM links l WHERE l.from_issue_id = i.id OR l.to_issue_id = i.id),
       (SELECT COUNT(*) FROM issue_labels l WHERE l.issue_id = i.id),
       (SELECT COUNT(*) FROM events e WHERE e.project_id = i.project_id AND (e.issue_id = i.id OR e.related_issue_id = i.id)),
       (SELECT MIN(e.id) FROM events e WHERE e.project_id = i.project_id AND (e.issue_id = i.id OR e.related_issue_id = i.id)),
       (SELECT MAX(e.id) FROM events e WHERE e.project_id = i.project_id AND (e.issue_id = i.id OR e.related_issue_id = i.id))
  FROM issues i WHERE i.project_id = $1 ORDER BY i.id`, project.ID)
	if err != nil {
		return mapSQLError(err, nil)
	}
	snapshots := make([]projectIssuePurgeSnapshot, 0)
	for rows.Next() {
		var snapshot projectIssuePurgeSnapshot
		if err := rows.Scan(&snapshot.id, &snapshot.uid, &snapshot.shortID, &snapshot.author,
			&snapshot.comments, &snapshot.links, &snapshot.labels, &snapshot.events,
			&snapshot.minEventID, &snapshot.maxEventID); err != nil {
			_ = rows.Close()
			return mapSQLError(err, nil)
		}
		snapshots = append(snapshots, snapshot)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return mapSQLError(err, nil)
	}
	for _, snapshot := range snapshots {
		purgeUID, err := katauid.New()
		if err != nil {
			return fmt.Errorf("generate project issue purge uid: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO purge_log(
      uid, origin_instance_uid, project_id, purged_issue_id, issue_uid, project_uid,
      project_name, short_id, issue_title, issue_author, comment_count, link_count, label_count,
      event_count, events_deleted_min_id, events_deleted_max_id, actor, reason
    ) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18)`,
			purgeUID, s.instanceUID, project.ID, snapshot.id, snapshot.uid, project.UID,
			project.Name, snapshot.shortID, "", snapshot.author, snapshot.comments,
			snapshot.links, snapshot.labels, snapshot.events, snapshot.minEventID, snapshot.maxEventID,
			actor, reason); err != nil {
			return mapSQLError(err, nil)
		}
	}
	return nil
}

func (s *Store) hardDeleteProject(ctx context.Context, projectID int64) (int64, error) {
	var resetID int64
	err := s.withSerializableTx(ctx, func(tx *sql.Tx) error {
		resetID = 0
		project, err := scanProject(tx.QueryRowContext(ctx,
			projectSelect+` WHERE id = $1 FOR UPDATE`, projectID))
		if err != nil {
			return err
		}
		if err := publications.EnsureNoPending(ctx, tx, project.ID, 0); err != nil {
			return err
		}
		if project.Name == db.SystemProjectName || project.UID == db.SystemProjectUID {
			return db.ErrNotFound
		}
		counts, err := countProjectPurgeTx(ctx, tx, project.ID)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM events WHERE project_id = $1`, project.ID); err != nil {
			return mapSQLError(err, nil)
		}
		if err := deleteProjectRelayMetadataTx(ctx, tx, project.UID); err != nil {
			return err
		}
		var resetCursor sql.NullInt64
		if counts.minEventID.Valid {
			if err := lockEventSequenceTx(ctx, tx); err != nil {
				return err
			}
			value, err := s.reserveIdentityValue(ctx, tx, "events", "id")
			if err != nil {
				return err
			}
			resetCursor = sql.NullInt64{Int64: value, Valid: true}
			resetID = value
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM projects WHERE id = $1`, project.ID); err != nil {
			return mapSQLError(err, nil)
		}
		reason := "initialization orphan cleanup"
		_, err = s.insertProjectPurgeLogTx(ctx, tx, project, counts, resetCursor, "system", &reason)
		return err
	})
	return resetID, err
}

func countProjectPurgeTx(ctx context.Context, tx *sql.Tx, projectID int64) (projectPurgeCounts, error) {
	var counts projectPurgeCounts
	destinations := []*int64{&counts.issues, &counts.events, &counts.aliases, &counts.comments,
		&counts.links, &counts.labels, &counts.claims, &counts.pendingClaims}
	queries := []string{
		`SELECT COUNT(*) FROM issues WHERE project_id = $1`,
		`SELECT COUNT(*) FROM events WHERE project_id = $1`,
		`SELECT COUNT(*) FROM project_aliases WHERE project_id = $1`,
		`SELECT COUNT(*) FROM comments WHERE issue_id IN (SELECT id FROM issues WHERE project_id = $1)`,
		`SELECT COUNT(*) FROM links WHERE from_issue_id IN (SELECT id FROM issues WHERE project_id = $1) OR to_issue_id IN (SELECT id FROM issues WHERE project_id = $1)`,
		`SELECT COUNT(*) FROM issue_labels WHERE issue_id IN (SELECT id FROM issues WHERE project_id = $1)`,
		`SELECT COUNT(*) FROM issue_claims WHERE project_id = $1 OR issue_id IN (SELECT id FROM issues WHERE project_id = $1)`,
		`SELECT COUNT(*) FROM pending_claim_requests WHERE project_id = $1 OR issue_id IN (SELECT id FROM issues WHERE project_id = $1)`,
	}
	for index, query := range queries {
		if err := tx.QueryRowContext(ctx, query, projectID).Scan(destinations[index]); err != nil {
			return projectPurgeCounts{}, mapSQLError(err, nil)
		}
	}
	if err := tx.QueryRowContext(ctx,
		`SELECT MIN(id), MAX(id) FROM events WHERE project_id = $1`, projectID,
	).Scan(&counts.minEventID, &counts.maxEventID); err != nil {
		return projectPurgeCounts{}, mapSQLError(err, nil)
	}
	return counts, nil
}

func deleteProjectScopedTx(ctx context.Context, tx *sql.Tx, project db.Project) error {
	if err := deleteProjectRelayMetadataTx(ctx, tx, project.UID); err != nil {
		return err
	}
	projectID := project.ID
	if err := crondb.DeleteCronProject(ctx, tx, projectID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM events WHERE project_id = $1`, projectID); err != nil {
		return mapSQLError(err, nil)
	}
	for _, statement := range []string{
		`UPDATE events SET issue_id = NULL WHERE issue_id IN (SELECT id FROM issues WHERE project_id = $1)`,
		`UPDATE events SET related_issue_id = NULL WHERE related_issue_id IN (SELECT id FROM issues WHERE project_id = $1)`,
	} {
		if _, err := tx.ExecContext(ctx, statement, projectID); err != nil {
			return mapSQLError(err, nil)
		}
	}
	statements := []string{
		`DELETE FROM comments WHERE issue_id IN (SELECT id FROM issues WHERE project_id = $1)`,
		`DELETE FROM links WHERE from_issue_id IN (SELECT id FROM issues WHERE project_id = $1) OR to_issue_id IN (SELECT id FROM issues WHERE project_id = $1)`,
		`DELETE FROM issue_labels WHERE issue_id IN (SELECT id FROM issues WHERE project_id = $1)`,
		`DELETE FROM issue_claims WHERE project_id = $1 OR issue_id IN (SELECT id FROM issues WHERE project_id = $1)`,
		`DELETE FROM pending_claim_requests WHERE project_id = $1 OR issue_id IN (SELECT id FROM issues WHERE project_id = $1)`,
		`DELETE FROM issues WHERE project_id = $1`,
		`DELETE FROM project_aliases WHERE project_id = $1`,
		`DELETE FROM federation_sync_status WHERE project_id = $1`,
		`DELETE FROM federation_quarantine WHERE project_id = $1`,
		`DELETE FROM federation_enrollments WHERE project_id = $1`,
		`DELETE FROM projects WHERE id = $1`,
	}
	for _, statement := range statements {
		if _, err := tx.ExecContext(ctx, statement, projectID); err != nil {
			return mapSQLError(err, nil)
		}
	}
	// Retain the hub-local label while another project still enrolls this peer.
	_, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE substr(key,1,$1)=$2 AND NOT EXISTS (SELECT 1 FROM federation_enrollments e WHERE meta.key=$2||e.spoke_instance_uid)`, len(db.FederationSpokeNamePrefix), db.FederationSpokeNamePrefix)
	return mapSQLError(err, nil)
}

func scanProjectPurgeLog(row rowScanner) (db.ProjectPurgeLog, error) {
	var result db.ProjectPurgeLog
	var purgedAt string
	err := row.Scan(
		&result.ID, &result.UID, &result.OriginInstanceUID, &result.ProjectID, &result.ProjectUID,
		&result.ProjectName, &result.IssueCount, &result.EventCount, &result.AliasCount,
		&result.CommentCount, &result.LinkCount, &result.LabelCount, &result.ClaimCount,
		&result.PendingClaimRequestCount, &result.EventsDeletedMinID, &result.EventsDeletedMaxID,
		&result.PurgeResetAfterEventID, &result.Actor, &result.Reason, &purgedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return db.ProjectPurgeLog{}, db.ErrNotFound
	}
	if err != nil {
		return db.ProjectPurgeLog{}, mapSQLError(err, nil)
	}
	result.PurgedAt, err = parseStoredTime(purgedAt)
	if err != nil {
		return db.ProjectPurgeLog{}, fmt.Errorf("parse project purge timestamp: %w", err)
	}
	return result, nil
}
