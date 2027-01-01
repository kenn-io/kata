package pgstore

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/crondb"
	"go.kenn.io/kata/internal/db/feddb"
	katauid "go.kenn.io/kata/internal/uid"
)

// AdoptProjectIntoFederation adopts an existing local project into a hub
// federation and replaces its local event history with one portable baseline.
func (s *Store) AdoptProjectIntoFederation(
	ctx context.Context,
	params db.AdoptProjectIntoFederationParams,
) (db.AdoptProjectIntoFederationResult, error) {
	actor := strings.TrimSpace(params.Actor)
	if actor == "" {
		actor = "federation"
	}
	if !katauid.Valid(params.HubProjectUID) {
		return db.AdoptProjectIntoFederationResult{},
			fmt.Errorf("invalid hub project uid %q", params.HubProjectUID)
	}

	var output db.AdoptProjectIntoFederationResult
	err := s.withSerializableTx(ctx, func(tx *sql.Tx) error {
		output = db.AdoptProjectIntoFederationResult{}
		if err := lockProjectAccess(ctx, tx); err != nil {
			return fmt.Errorf("lock project access for federation adoption: %w", mapSQLError(err, nil))
		}
		project, err := scanProject(tx.QueryRowContext(ctx,
			projectSelect+` WHERE id=$1 FOR UPDATE`, params.ProjectID))
		if err != nil {
			return err
		}
		if project.DeletedAt != nil {
			return fmt.Errorf("adopt project into federation: project %d is archived", params.ProjectID)
		}
		if params.RelayProtocolVersion != 0 {
			if params.RelayProtocolVersion != db.RelayProtocolVersion {
				return db.ErrFederationIngestValidation
			}
			if !db.ProjectAttributionVisible(ctx, project.UID) {
				return db.ErrNotFound
			}
			if err := rejectRelayProjectLinksTx(ctx, tx, project.ID); err != nil {
				return err
			}
		}
		existing, err := scanFederationBinding(tx.QueryRowContext(ctx,
			federationBindingSelect+` WHERE project_id=$1 FOR UPDATE`, params.ProjectID))
		if err == nil {
			if existing.Role == db.FederationRoleSpoke && existing.HubProjectUID == params.HubProjectUID {
				project, err = attachLocalInbox(ctx, tx, project, nil)
				if err != nil {
					return err
				}
				output = db.AdoptProjectIntoFederationResult{Project: project, Binding: existing}
				return nil
			}
			return fmt.Errorf("project %d already has %q federation binding", params.ProjectID, existing.Role)
		}
		if !errors.Is(err, db.ErrNotFound) {
			return err
		}
		if err := rejectFederationSpokeProjectConflicts(ctx, tx, params.ProjectID); err != nil {
			return err
		}
		if err := db.PreparePrivateIssuesForShare(ctx, tx, params.ProjectID, false, s.privateIssueWriter(ctx, tx)); err != nil {
			return mapSQLError(err, nil)
		}
		if project, err = crondb.PrepareCronControlAdoption(ctx, tx, project); err != nil {
			return err
		}
		if params.EmptyOnly {
			fedMeta, err := db.FederatedProjectMetadata(project.Metadata)
			if err != nil {
				return fmt.Errorf("read project metadata before attachment: %w", err)
			}
			var metadata map[string]jsontext.Value
			if len(fedMeta) > 0 {
				if err := json.Unmarshal([]byte(fedMeta), &metadata); err != nil {
					return fmt.Errorf("read project metadata before attachment: %w", err)
				}
			}
			var hasData bool
			if err := tx.QueryRowContext(ctx, `SELECT
				EXISTS(SELECT 1 FROM issues WHERE project_id=$1) OR
				EXISTS(SELECT 1 FROM recurrences WHERE project_id=$1)`, project.ID).Scan(&hasData); err != nil {
				return fmt.Errorf("check empty federation project: %w", err)
			}
			if hasData || len(metadata) > 0 {
				return db.ErrFederationProjectNotEmpty
			}
		}

		if project.UID == params.HubProjectUID {
			if err := db.RetainFederationAdoptedComments(ctx, tx, project.ID, project.UID, s.InstanceUID(), true); err != nil {
				return err
			}
		}
		if project.UID != params.HubProjectUID {
			if err := feddb.CheckFederationProjectIdentityRetirement(ctx, tx, project); err != nil {
				return err
			}
		}
		cron, err := crondb.PrepareCronAdoption(ctx, tx, project, params.HubProjectUID, params.EmptyOnly)
		if err != nil {
			return err
		}
		formerProjects, err := db.AdoptionFormerProjects(ctx, tx, project)
		if err != nil {
			return err
		}
		issues, err := federationIssuesForSnapshot(ctx, tx, project.ID)
		if err != nil {
			return err
		}
		mappings, err := feddb.AdoptionMappings(ctx, tx, project.ID, params.HubEventFeatures)
		if err != nil {
			return err
		}
		if err := db.RequireAdoptionEventFeatures(params.HubEventFeatures, cron); err != nil {
			return err
		}

		pushFloor, err := federationAdoptionPushFloor(ctx, tx, project.ID, s.InstanceUID())
		if err != nil {
			return err
		}
		if err := lockEventSequenceTx(ctx, tx); err != nil {
			return err
		}
		boundary, err := s.nextEventHLCTx(ctx, tx, time.Now().UTC())
		if err != nil {
			return err
		}
		baselineCreatedAt := nowStoredTimestamp()

		if db.ProjectHasInboxRole(project.Metadata) {
			curInboxUID, err := db.EffectiveInboxProjectUID(ctx, tx, true)
			if err != nil {
				return mapSQLError(err, nil)
			}
			if err := db.EnsureInboxProjectUIDInitializedTx(ctx, tx, curInboxUID); err != nil {
				return mapSQLError(err, nil)
			}
		}
		if project.UID != params.HubProjectUID {
			if err := replaceProjectUIDTx(ctx, tx, project.ID, params.HubProjectUID); err != nil {
				return err
			}
			if err := bumpProjectAccess(ctx, tx); err != nil {
				return fmt.Errorf("advance project access revision after federation adoption: %w", mapSQLError(err, nil))
			}
			project.UID = params.HubProjectUID
		}
		if err := clearProjectClaimStateTx(ctx, tx, project.ID); err != nil {
			return err
		}
		history, err := db.AdoptionCloses(ctx, tx, project.ID, params.HubEventFeatures)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, db.MarkAdoptionClosesSQL, project.ID); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, db.AdoptionRetainedEventIDsSQL, project.ID)
		if err != nil {
			return err
		}
		retained, err := collectEventIDs(rows)
		if err != nil {
			return err
		}
		if err := recomputeEventContentHashesTx(ctx, tx, retained); err != nil {
			return err
		}
		snapshotPayloads := make([]string, len(issues))
		for i, issue := range issues {
			payload, err := federationAdoptionIssueSnapshotPayload(ctx, tx, issue)
			if err != nil {
				return err
			}
			snapshotPayloads[i], err = db.AdoptionSnapshotPayload(payload, mappings[issue.ID])
			if err != nil {
				return err
			}
		}
		// Old catalog events also carry a hash made with the local UID.
		if _, err := tx.ExecContext(ctx, db.DeleteAdoptionEventsSQL, project.ID); err != nil {
			return fmt.Errorf("delete pre-adoption local events: %w", mapSQLError(err, nil))
		}

		pullCursor := max(params.ReplayHorizonEventID-1, 0)
		allowInsecure := 0
		if params.AllowInsecure {
			allowInsecure = 1
		}
		pushEnabled := 1
		if params.EmptyOnly {
			pushEnabled = 0
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO federation_bindings(
project_id,role,hub_url,hub_project_id,hub_project_uid,
replay_horizon_event_id,pull_cursor_event_id,push_enabled,
push_cursor_event_id,bound_actor,allow_insecure,enabled
) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,1)`,
			project.ID, string(db.FederationRoleSpoke), params.HubURL, params.HubProjectID,
			params.HubProjectUID, params.ReplayHorizonEventID, pullCursor, pushEnabled, pushFloor,
			actor, allowInsecure); err != nil {
			return fmt.Errorf("insert adoption federation binding: %w", mapSQLError(err, nil))
		}

		emitMetadataBaseline := len(project.Metadata) > 0 && string(project.Metadata) != "{}"
		if !emitMetadataBaseline && len(issues) == 0 {
			emitMetadataBaseline = true
		}
		if emitMetadataBaseline {
			payload, err := db.ProjectMetadataAdoptionPayload(project.Metadata)
			if err != nil {
				return err
			}
			event, err := s.insertEventTx(ctx, tx, eventInsert{
				ProjectID: project.ID, ProjectUID: project.UID, ProjectName: project.Name,
				Type: "project.metadata_updated", Actor: actor, Payload: payload,
				HLC: &boundary, CreatedAt: baselineCreatedAt,
			})
			if err != nil {
				return err
			}
			if params.EmptyOnly {
				// Keep this local catalog notification out of federation push.
				output.CreatedEvent = &event
				if _, err := tx.ExecContext(ctx, `UPDATE federation_bindings
					SET push_cursor_event_id=$1 WHERE project_id=$2`, event.ID, project.ID); err != nil {
					return fmt.Errorf("set attachment push cursor: %w", err)
				}
			}
			output.ResetAfterEventID = event.ID
		}

		for i, issue := range issues {
			payload := snapshotPayloads[i]
			issueUID := issue.UID
			event, err := s.insertEventTx(ctx, tx, eventInsert{
				ProjectID: project.ID, ProjectUID: project.UID, ProjectName: project.Name,
				IssueID: &issue.ID, IssueUID: &issueUID, Type: "issue.snapshot",
				Actor: actor, Payload: payload, HLC: &boundary, CreatedAt: baselineCreatedAt,
			})
			if err != nil {
				return err
			}
			output.ResetAfterEventID = event.ID
			output.AdoptionSnapshotCount++
		}

		for _, close := range history {
			payload, err := close.HistoryPayload()
			if err != nil {
				return err
			}
			inserted, err := s.insertEventTx(ctx, tx, eventInsert{ProjectID: project.ID, ProjectUID: project.UID, ProjectName: project.Name, IssueID: &close.IssueID, IssueUID: &close.IssueUID, Type: "issue.close_history", Actor: actor, Payload: payload, HLC: &boundary, CreatedAt: baselineCreatedAt})
			if err != nil {
				return err
			}
			output.ResetAfterEventID = inserted.ID
		}
		for _, event := range cron {
			inserted, err := s.insertEventTx(ctx, tx, eventInsert{ProjectID: project.ID, ProjectUID: project.UID, ProjectName: project.Name, Type: event.Type, Actor: actor, Payload: event.Payload, HLC: &boundary, CreatedAt: baselineCreatedAt})
			if err != nil {
				return err
			}
			output.ResetAfterEventID = inserted.ID
			output.AdoptionSnapshotCount++
		}
		if err := db.RecordProjectStreamResets(ctx, tx, append(formerProjects, project.UID), output.ResetAfterEventID); err != nil {
			return err
		}
		output.ResetProjectIDs, err = db.ProjectStreamResetProjectIDs(ctx, tx, project.ID, output.ResetAfterEventID)
		if err != nil {
			return err
		}
		binding, err := scanFederationBinding(tx.QueryRowContext(ctx,
			federationBindingSelect+` WHERE project_id=$1`, project.ID))
		if err != nil {
			return err
		}
		if err := reconcileFederationBindingTransitionLinks(ctx, tx, nil, binding); err != nil {
			return err
		}
		project, err = scanProject(tx.QueryRowContext(ctx,
			projectSelect+` WHERE id=$1`, project.ID))
		if err != nil {
			return err
		}
		project, err = attachLocalInbox(ctx, tx, project, nil)
		if err != nil {
			return err
		}
		output.Project = project
		output.Binding = binding
		return nil
	})
	return output, err
}

func federationAdoptionPushFloor(
	ctx context.Context,
	tx *sql.Tx,
	projectID int64,
	originInstanceUID string,
) (int64, error) {
	var maxID sql.NullInt64
	err := tx.QueryRowContext(ctx, `SELECT MAX(id) FROM events
WHERE project_id=$1 AND origin_instance_uid=$2 AND `+pgFederationPushEventTypeCondition("type"),
		projectID, originInstanceUID).Scan(&maxID)
	if err != nil {
		return 0, fmt.Errorf("capture adoption push cursor floor: %w", mapSQLError(err, nil))
	}
	return maxID.Int64, nil
}

func replaceProjectUIDTx(ctx context.Context, tx *sql.Tx, projectID int64, projectUID string) error {
	var oldUID string
	if err := tx.QueryRowContext(ctx, `SELECT uid FROM projects WHERE id=$1`, projectID).Scan(&oldUID); err != nil {
		return fmt.Errorf("read project uid before adoption: %w", mapSQLError(err, nil))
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
	if _, err := tx.ExecContext(ctx,
		`SELECT rewrite_project_uid_for_adoption($1, $2)`, projectID, projectUID); err != nil {
		return fmt.Errorf("rewrite project uid for adoption: %w", mapSQLError(err, nil))
	}
	if err := restoreProjectAccessPolicyAfterUIDRewriteTx(ctx, tx, accessPolicy, projectUID); err != nil {
		return err
	}
	if err := crondb.RestoreCronAccessPolicyAfterUIDRewriteTx(ctx, tx, cronPolicy, projectUID); err != nil {
		return err
	}
	if err := db.ReplacePrivateIssueHome(ctx, tx, oldUID, projectUID); err != nil {
		return mapSQLError(err, nil)
	}
	if err := db.ReplaceInboxProjectUIDTx(ctx, tx, oldUID, projectUID); err != nil {
		return mapSQLError(err, nil)
	}
	return restoreArtifactAdoptionTx(ctx, tx, projectUID)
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
		 WHERE p.id=$1`, projectID).Scan(&policy.projectUID, &policy.visibility, &policy.revision)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read adoption project access policy: %w", mapSQLError(err, nil))
	}
	rows, err := tx.QueryContext(ctx,
		`SELECT team_uid FROM project_access_teams WHERE project_uid=$1 ORDER BY team_uid`, policy.projectUID)
	if err != nil {
		return nil, fmt.Errorf("read adoption project access teams: %w", mapSQLError(err, nil))
	}
	for rows.Next() {
		var teamUID string
		if err := rows.Scan(&teamUID); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("scan adoption project access team: %w", mapSQLError(err, nil))
		}
		policy.teamUIDs = append(policy.teamUIDs, teamUID)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("iterate adoption project access teams: %w", mapSQLError(err, nil))
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close adoption project access teams: %w", mapSQLError(err, nil))
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM project_access_policies WHERE project_uid=$1`, policy.projectUID); err != nil {
		return nil, fmt.Errorf("detach adoption project access policy: %w", mapSQLError(err, nil))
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
		`INSERT INTO project_access_policies(project_uid,visibility,revision) VALUES($1,$2,$3)`,
		projectUID, policy.visibility, policy.revision); err != nil {
		return fmt.Errorf("restore adopted project access policy: %w", mapSQLError(err, nil))
	}
	for _, teamUID := range policy.teamUIDs {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO project_access_teams(project_uid,team_uid) VALUES($1,$2)`, projectUID, teamUID); err != nil {
			return fmt.Errorf("restore adopted project access team: %w", mapSQLError(err, nil))
		}
	}
	return nil
}

func clearProjectClaimStateTx(ctx context.Context, tx *sql.Tx, projectID int64) error {
	for _, statement := range []string{
		`DELETE FROM pending_claim_requests WHERE project_id=$1`,
		`DELETE FROM issue_claims WHERE project_id=$1`,
	} {
		if _, err := tx.ExecContext(ctx, statement, projectID); err != nil {
			return fmt.Errorf("clear project claim state: %w", mapSQLError(err, nil))
		}
	}
	return nil
}

func rejectIssueSyncedFederationProject(ctx context.Context, tx *sql.Tx, projectID int64) error {
	var id int64
	err := tx.QueryRowContext(ctx, `SELECT project_id FROM issue_sync_bindings
WHERE project_id=$1 AND enabled=1 FOR UPDATE`, projectID).Scan(&id)
	if err == nil {
		return db.ErrIssueSyncFederationBinding
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	return fmt.Errorf("check federation issue sync binding: %w", mapSQLError(err, nil))
}

func rejectFederationSpokeProjectConflicts(ctx context.Context, tx *sql.Tx, projectID int64) error {
	if err := publications.EnsureNoPending(ctx, tx, projectID, 0); err != nil {
		return err
	}
	if err := rejectIssueSyncedFederationProject(ctx, tx, projectID); err != nil {
		return err
	}
	var id int64
	err := tx.QueryRowContext(ctx, `SELECT id FROM external_root_bindings
WHERE project_id=$1 AND active=1 LIMIT 1 FOR UPDATE`, projectID).Scan(&id)
	if err == nil {
		return db.ErrExternalRootFederationConflict
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	return fmt.Errorf("check federation external root binding: %w", mapSQLError(err, nil))
}
