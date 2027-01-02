package pgstore

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/crondb"
	"go.kenn.io/kata/internal/metadata"
)

type metadataKeyDiffPayload struct {
	From jsontext.Value `json:"from"`
	To   jsontext.Value `json:"to"`
}

type metadataTxRunner func(context.Context, transactionFunc) error

// PatchIssueMetadata applies a validated per-key patch under the issue's
// revision gate and emits the replayable diff in the same transaction.
func (s *Store) PatchIssueMetadata(ctx context.Context, input db.PatchIssueMetadataIn) (db.PatchIssueMetadataOut, error) {
	return s.patchIssueMetadata(ctx, input, s.withSerializableTx)
}

func (s *Store) patchIssueMetadata(
	ctx context.Context,
	input db.PatchIssueMetadataIn,
	run metadataTxRunner,
) (db.PatchIssueMetadataOut, error) {
	var output db.PatchIssueMetadataOut
	if err := crondb.CheckRecurringMetadataWrite(ctx, input.Patch); err != nil {
		return output, err
	}
	for key, raw := range input.Patch {
		if err := metadata.Validate(metadata.IssueRegistry, key, raw); err != nil {
			return output, fmt.Errorf("validate %q: %w", key, err)
		}
	}
	err := run(ctx, func(tx *sql.Tx) error {
		output = db.PatchIssueMetadataOut{}
		current, project, err := lockedIssueTx(ctx, tx, input.IssueID, false)
		if err != nil {
			return err
		}
		if err := ensureProjectWritableTx(ctx, tx, project.ID); err != nil {
			return err
		}
		if input.IfMatchRev != nil && *input.IfMatchRev != current.Revision {
			return &db.RevisionConflictError{CurrentRevision: current.Revision}
		}
		patch, err := db.ResolveMetadataPatch(ctx, tx, current, input.Patch)
		if err != nil {
			return err
		}
		if err := crondb.CheckRecurringMetadataWrite(ctx, patch); err != nil {
			return err
		}
		for key, raw := range patch {
			if err := metadata.Validate(metadata.IssueRegistry, key, raw); err != nil {
				return fmt.Errorf("validate %q: %w", key, err)
			}
		}
		if err := db.CheckMetadataPatchGuard(jsontext.Value(current.Metadata), patch, input.Guard); err != nil {
			return err
		}
		updated, diff, err := patchAndDiffMetadata(current.Metadata, patch)
		if err != nil {
			return err
		}
		if len(diff) == 0 {
			output.Issue = current
			output.NewRevision = current.Revision
			return nil
		}
		updatedAt := mutationTimestamp()
		newRevision := current.Revision + 1
		if _, err := tx.ExecContext(ctx, `UPDATE issues
SET metadata = $1, revision = $2, updated_at = $3 WHERE id = $4`,
			string(updated), newRevision, updatedAt, current.ID); err != nil {
			return mapSQLError(err, nil)
		}
		payload, err := db.MarshalIssueMetadataUpdatePayload(diff, newRevision, updatedAt)
		if err != nil {
			return fmt.Errorf("marshal issue metadata event: %w", err)
		}
		output.Event, err = s.insertEventTx(ctx, tx,
			issueEventInput(current, project, "issue.metadata_updated", input.Actor, string(payload)))
		if err != nil {
			return err
		}
		output.Issue, err = scanIssue(ctx, tx.QueryRowContext(ctx, issueSelect+` WHERE i.id = $1`, current.ID))
		output.Changed = true
		output.NewRevision = newRevision
		return err
	})
	return output, err
}

// PatchProjectMetadata applies a validated per-key patch under the project's
// revision gate and emits the replayable diff in the same transaction.
func (s *Store) PatchProjectMetadata(ctx context.Context, input db.PatchProjectMetadataIn) (db.PatchProjectMetadataOut, error) {
	return s.patchProjectMetadata(ctx, input, s.withSerializableTx)
}

func (s *Store) patchProjectMetadata(
	ctx context.Context,
	input db.PatchProjectMetadataIn,
	run metadataTxRunner,
) (db.PatchProjectMetadataOut, error) {
	var output db.PatchProjectMetadataOut
	if err := crondb.CheckCronProjectMetadataWrite(input.Patch); err != nil {
		return output, err
	}
	for key, raw := range input.Patch {
		if err := metadata.Validate(metadata.ProjectRegistry, key, raw); err != nil {
			return output, fmt.Errorf("validate %q: %w", key, err)
		}
	}
	err := run(ctx, func(tx *sql.Tx) error {
		output = db.PatchProjectMetadataOut{}
		current, err := scanProject(tx.QueryRowContext(ctx,
			projectSelect+` WHERE id = $1 AND deleted_at IS NULL FOR UPDATE`, input.ProjectID))
		if err != nil {
			return err
		}
		curInboxUID, err := db.EffectiveInboxProjectUID(ctx, tx, true)
		if err != nil {
			return err
		}
		isCurrentInbox := curInboxUID != "" && curInboxUID == current.UID
		roleRaw, hasRole := input.Patch[db.ProjectInboxRoleMetadataKey]
		setInbox := hasRole && db.IsProjectInboxRoleValue(roleRaw)
		clearRole := hasRole && (len(roleRaw) == 0 || roleRaw.Kind() == jsontext.KindNull)
		clearInbox := isCurrentInbox && hasRole && !setInbox
		localOnly := (setInbox || (isCurrentInbox && clearRole)) && len(input.Patch) == 1

		if input.RejectCombinedInbox && (setInbox || clearInbox) && len(input.Patch) != 1 {
			return db.ErrInvalidInboxDesignation
		}
		authorizedProjects, restricted := db.AuthorizedProjects(ctx)
		if (setInbox || clearInbox) && restricted && !slices.Contains(authorizedProjects, current.UID) {
			return db.ErrNotFound
		}
		if !localOnly {
			if err := ensureProjectWritableTx(ctx, tx, current.ID); err != nil {
				return err
			}
		}
		if _, producerChange := input.Patch[db.ProjectEmbeddingMetadataKey]; producerChange {
			var role string
			err := tx.QueryRowContext(ctx, `SELECT role FROM federation_bindings WHERE project_id=$1`, current.ID).Scan(&role)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if role == string(db.FederationRoleSpoke) {
				return errors.Join(db.ErrFederatedReadOnly, db.ErrFederatedSpokeUnsupported)
			}
		}
		if input.IfMatchRev != nil && *input.IfMatchRev != current.Revision {
			return &db.RevisionConflictError{CurrentRevision: current.Revision}
		}
		baseShared, hadLegacyInbox, err := db.StripLegacyInboxRole(current.Metadata)
		if err != nil {
			return err
		}
		sharedPatch := make(map[string]jsontext.Value, len(input.Patch))
		for k, v := range input.Patch {
			if k == db.ProjectInboxRoleMetadataKey && (setInbox || (isCurrentInbox && clearRole)) {
				continue
			}
			sharedPatch[k] = v
		}
		updated, diff, err := patchedMetadata(baseShared, sharedPatch)
		if err != nil {
			return err
		}
		if _, changed := sharedPatch[db.ProjectEmbeddingMetadataKey]; changed {
			if _, err := db.ProjectEmbeddingProducerFromMetadata(db.JSONBlob(string(updated))); err != nil {
				return fmt.Errorf("%w: invalid embedding producer configuration", metadata.ErrInvalidValue)
			}
		}
		inboxChanged := (setInbox && !isCurrentInbox) || clearInbox
		if len(diff) == 0 && !inboxChanged {
			db.OverlayLocalInboxMetadata(&current, curInboxUID)
			output.Project = current
			output.NewRevision = current.Revision
			return nil
		}
		newRevision := current.Revision + 1
		finalInboxUID := curInboxUID
		if setInbox {
			if !isCurrentInbox && curInboxUID != "" {
				prev, err := scanProject(tx.QueryRowContext(ctx,
					projectSelect+` WHERE uid = $1 FOR UPDATE`, curInboxUID))
				if err != nil && !errors.Is(err, db.ErrNotFound) {
					return err
				}
				if err == nil {
					if restricted && !slices.Contains(authorizedProjects, prev.UID) {
						return db.ErrNotFound
					}
					prevCleaned, _, err := db.StripLegacyInboxRole(prev.Metadata)
					if err != nil {
						return fmt.Errorf("decode previous inbox %d metadata: %w", prev.ID, err)
					}
					prevNewRev := prev.Revision + 1
					if _, err := tx.ExecContext(ctx,
						`UPDATE projects SET metadata = $1, revision = $2 WHERE id = $3`,
						string(prevCleaned), prevNewRev, prev.ID); err != nil {
						return mapSQLError(err, nil)
					}
					prevPayload, err := db.MarshalProjectInboxDiffPayload(jsontext.Value(`"inbox"`), jsontext.Value("null"), prevNewRev)
					if err != nil {
						return err
					}
					if _, err := s.insertEventTx(ctx, tx, eventInsert{
						ProjectID: prev.ID, ProjectUID: prev.UID, ProjectName: prev.Name,
						Type: db.ProjectInboxUpdatedEventType, Actor: input.Actor, Payload: prevPayload, SkipRelay: true,
					}); err != nil {
						return err
					}
				}
			}
			if err := db.SetInboxProjectUIDTx(ctx, tx, current.UID); err != nil {
				return mapSQLError(err, nil)
			}
			finalInboxUID = current.UID
		} else if clearInbox {
			if err := db.SetInboxProjectUIDTx(ctx, tx, ""); err != nil {
				return mapSQLError(err, nil)
			}
			finalInboxUID = ""
		} else if hadLegacyInbox {
			if err := db.EnsureInboxProjectUIDInitializedTx(ctx, tx, curInboxUID); err != nil {
				return mapSQLError(err, nil)
			}
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE projects SET metadata = $1, revision = $2 WHERE id = $3`,
			string(updated), newRevision, current.ID); err != nil {
			return mapSQLError(err, nil)
		}
		var inboxEv *db.Event
		if inboxChanged {
			fromVal, toVal := jsontext.Value("null"), jsontext.Value(`"inbox"`)
			if clearInbox {
				fromVal, toVal = jsontext.Value(`"inbox"`), jsontext.Value("null")
			}
			inboxPayload, err := db.MarshalProjectInboxDiffPayload(fromVal, toVal, newRevision)
			if err != nil {
				return err
			}
			ev, err := s.insertEventTx(ctx, tx, eventInsert{
				ProjectID: current.ID, ProjectUID: current.UID, ProjectName: current.Name,
				Type: db.ProjectInboxUpdatedEventType, Actor: input.Actor, Payload: inboxPayload, SkipRelay: true,
			})
			if err != nil {
				return err
			}
			inboxEv = &ev
		}
		if len(diff) > 0 {
			payload, err := json.Marshal(struct {
				Diff        map[string]metadataKeyDiffPayload `json:"diff"`
				RevisionNew int64                             `json:"revision_new"`
			}{Diff: diff, RevisionNew: newRevision})
			if err != nil {
				return fmt.Errorf("marshal project metadata event: %w", err)
			}
			output.Event, err = s.insertEventTx(ctx, tx, eventInsert{
				ProjectID: current.ID, ProjectUID: current.UID, ProjectName: current.Name,
				Type: "project.metadata_updated", Actor: input.Actor, Payload: string(payload),
			})
			if err != nil {
				return err
			}
			output.InboxEvent = inboxEv
		} else if inboxEv != nil {
			output.Event = *inboxEv
		}
		output.Project, err = scanProject(tx.QueryRowContext(ctx, projectSelect+` WHERE id = $1`, current.ID))
		if err != nil {
			return err
		}
		db.OverlayLocalInboxMetadata(&output.Project, finalInboxUID)
		output.Changed = true
		output.NewRevision = newRevision
		return nil
	})
	return output, err
}

// DesignateInboxProject assigns the daemon-local Inbox role to one active
// project and clears it from every other project in one serializable
// transaction, including archived ones.
func (s *Store) DesignateInboxProject(ctx context.Context, input db.DesignateInboxProjectIn) (db.DesignateInboxProjectOut, error) {
	var output db.DesignateInboxProjectOut
	err := s.withSerializableTx(ctx, func(tx *sql.Tx) error {
		output = db.DesignateInboxProjectOut{}
		rows, err := tx.QueryContext(ctx, projectSelect+` ORDER BY id FOR UPDATE`)
		if err != nil {
			return err
		}
		var projects []db.Project
		for rows.Next() {
			project, err := scanProject(rows)
			if err != nil {
				_ = rows.Close()
				return err
			}
			projects = append(projects, project)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := rows.Err(); err != nil {
			return err
		}

		var target *db.Project
		for index := range projects {
			if projects[index].ID == input.ProjectID {
				target = &projects[index]
				break
			}
		}
		if target == nil || target.DeletedAt != nil {
			return db.ErrNotFound
		}
		if input.IfMatchRev != nil && *input.IfMatchRev != target.Revision {
			return &db.RevisionConflictError{CurrentRevision: target.Revision}
		}

		curInboxUID, err := db.EffectiveInboxProjectUID(ctx, tx, true)
		if err != nil {
			return err
		}
		authorizedProjects, restricted := db.AuthorizedProjects(ctx)
		var affected []db.Project
		for _, project := range projects {
			isTarget := project.ID == input.ProjectID
			wasInbox := curInboxUID != "" && project.UID == curInboxUID
			if !isTarget && !wasInbox {
				continue
			}
			if restricted && !slices.Contains(authorizedProjects, project.UID) {
				return db.ErrNotFound
			}
			if isTarget && curInboxUID == project.UID {
				continue
			}
			affected = append(affected, project)
		}

		for _, project := range affected {
			isTarget := project.ID == input.ProjectID
			cleaned, _, err := db.StripLegacyInboxRole(project.Metadata)
			if err != nil {
				return fmt.Errorf("decode project %d metadata: %w", project.ID, err)
			}
			newRevision := project.Revision + 1
			if _, err := tx.ExecContext(ctx,
				`UPDATE projects SET metadata = $1, revision = $2 WHERE id = $3`,
				string(cleaned), newRevision, project.ID); err != nil {
				return mapSQLError(err, nil)
			}
			fromVal, toVal := jsontext.Value(`"inbox"`), jsontext.Value("null")
			if isTarget {
				fromVal, toVal = jsontext.Value("null"), jsontext.Value(`"inbox"`)
			}
			payload, err := db.MarshalProjectInboxDiffPayload(fromVal, toVal, newRevision)
			if err != nil {
				return err
			}
			event, err := s.insertEventTx(ctx, tx, eventInsert{
				ProjectID: project.ID, ProjectUID: project.UID, ProjectName: project.Name,
				Type: db.ProjectInboxUpdatedEventType, Actor: input.Actor, Payload: payload, SkipRelay: true,
			})
			if err != nil {
				return err
			}
			output.Events = append(output.Events, event)
		}

		if len(affected) > 0 {
			if err := db.SetInboxProjectUIDTx(ctx, tx, target.UID); err != nil {
				return mapSQLError(err, nil)
			}
		}

		output.Project, err = scanProject(tx.QueryRowContext(ctx,
			projectSelect+` WHERE id = $1`, input.ProjectID))
		if err != nil {
			return err
		}
		db.OverlayLocalInboxMetadata(&output.Project, target.UID)
		output.NewRevision = output.Project.Revision
		output.Changed = len(output.Events) > 0
		return nil
	})
	return output, err
}

func patchAndDiffMetadata(
	current db.JSONBlob,
	patch map[string]jsontext.Value,
) (jsontext.Value, map[string]metadata.KeyDiff, error) {
	updated, err := db.ApplyMetadataPatch(jsontext.Value(current), patch)
	if err != nil {
		return nil, nil, fmt.Errorf("apply metadata patch: %w", err)
	}
	diff, err := metadata.Diff(jsontext.Value(current), updated)
	if err != nil {
		return nil, nil, fmt.Errorf("compute metadata diff: %w", err)
	}
	return updated, diff, nil
}

func patchedMetadata(current db.JSONBlob, patch map[string]jsontext.Value) (jsontext.Value, map[string]metadataKeyDiffPayload, error) {
	updated, diff, err := patchAndDiffMetadata(current, patch)
	if err != nil {
		return nil, nil, err
	}
	payload := make(map[string]metadataKeyDiffPayload, len(diff))
	for key, value := range diff {
		payload[key] = metadataKeyDiffPayload{From: value.From, To: value.To}
	}
	return updated, payload, nil
}
