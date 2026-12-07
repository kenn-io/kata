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
	if err := db.CheckRecurringMetadataWrite(ctx, input.Patch); err != nil {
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
		if err := db.CheckRecurringMetadataWrite(ctx, patch); err != nil {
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
		updated, diff, err := patchedMetadata(current.Metadata, patch)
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
		payload, err := json.Marshal(struct {
			Diff        map[string]metadataKeyDiffPayload `json:"diff"`
			RevisionNew int64                             `json:"revision_new"`
			UpdatedAt   string                            `json:"updated_at"`
		}{Diff: diff, RevisionNew: newRevision, UpdatedAt: updatedAt})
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
	publicTx := func(ctx context.Context, operation transactionFunc) error {
		return s.withSerializableTx(ctx, func(tx *sql.Tx) error {
			var current db.JSONBlob
			if err := tx.QueryRowContext(ctx, `SELECT metadata FROM projects WHERE id=$1 AND deleted_at IS NULL FOR UPDATE`, input.ProjectID).Scan(&current); err != nil {
				return err
			}
			if err := db.ValidateProjectCronTallyPatch(ctx, tx, input.ProjectID, current, input.Patch); err != nil {
				return err
			}
			return operation(tx)
		})
	}
	return s.patchProjectMetadata(ctx, input, publicTx, false)
}

// Adoption may need a replay correction although the root row is unchanged.
func (s *Store) patchProjectMetadata(ctx context.Context, input db.PatchProjectMetadataIn, run metadataTxRunner, reassertTallies bool) (db.PatchProjectMetadataOut, error) {
	var output db.PatchProjectMetadataOut
	if err := db.CheckCronProjectMetadataWrite(input.Patch); err != nil {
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
		if err := ensureProjectWritableTx(ctx, tx, current.ID); err != nil {
			return err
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
		updated, diff, err := patchedMetadata(current.Metadata, input.Patch)
		if err != nil {
			return err
		}
		if _, changed := input.Patch[db.ProjectEmbeddingMetadataKey]; changed {
			if _, err := db.ProjectEmbeddingProducerFromMetadata(db.JSONBlob(string(updated))); err != nil {
				return fmt.Errorf("%w: invalid embedding producer configuration", metadata.ErrInvalidValue)
			}
		}
		nullRemovals, err := db.ClearedNullCronTallyKeys(current.Metadata, input.Patch)
		if err != nil {
			return err
		}
		for _, key := range nullRemovals {
			diff[key] = metadataKeyDiffPayload{}
		}
		if reassertTallies {
			for key, value := range input.Patch {
				// A non-null scalar source selects whole-value replacement in both folds.
				// This lets adoption reassert the exact tally, including null members.
				diff[key] = metadataKeyDiffPayload{From: jsontext.Value(`false`), To: value}
			}
		}
		if len(diff) == 0 {
			output.Project = current
			output.NewRevision = current.Revision
			return nil
		}
		newRevision := current.Revision + 1
		if _, err := tx.ExecContext(ctx,
			`UPDATE projects SET metadata = $1, revision = $2 WHERE id = $3`,
			string(updated), newRevision, current.ID); err != nil {
			return mapSQLError(err, nil)
		}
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
		output.Project, err = scanProject(tx.QueryRowContext(ctx, projectSelect+` WHERE id = $1`, current.ID))
		output.Changed = true
		output.NewRevision = newRevision
		return err
	})
	return output, err
}

// DesignateInboxProject assigns the Inbox role to one active project and clears
// it from every other project in one serializable transaction, including archived ones.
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

		authorizedProjects, restricted := db.AuthorizedProjects(ctx)
		for _, project := range projects {
			role := jsontext.Value(`null`)
			if project.ID == input.ProjectID {
				role = jsontext.Value(`"inbox"`)
			} else {
				var current map[string]jsontext.Value
				if err := json.Unmarshal([]byte(project.Metadata), &current); err != nil {
					return fmt.Errorf("decode project %d metadata: %w", project.ID, err)
				}
				if string(current["role"]) != `"inbox"` {
					continue
				}
			}
			if restricted && !slices.Contains(authorizedProjects, project.UID) {
				return db.ErrNotFound
			}
			if err := ensureProjectWritableTx(ctx, tx, project.ID); err != nil {
				return err
			}
			updated, diff, err := patchedMetadata(project.Metadata,
				map[string]jsontext.Value{"role": role})
			if err != nil {
				return err
			}
			if len(diff) == 0 {
				continue
			}
			newRevision := project.Revision + 1
			if _, err := tx.ExecContext(ctx,
				`UPDATE projects SET metadata = $1, revision = $2 WHERE id = $3`,
				string(updated), newRevision, project.ID); err != nil {
				return mapSQLError(err, nil)
			}
			payload, err := json.Marshal(struct {
				Diff        map[string]metadataKeyDiffPayload `json:"diff"`
				RevisionNew int64                             `json:"revision_new"`
			}{Diff: diff, RevisionNew: newRevision})
			if err != nil {
				return err
			}
			event, err := s.insertEventTx(ctx, tx, eventInsert{
				ProjectID: project.ID, ProjectUID: project.UID, ProjectName: project.Name,
				Type: "project.metadata_updated", Actor: input.Actor, Payload: string(payload),
			})
			if err != nil {
				return err
			}
			output.Events = append(output.Events, event)
		}

		output.Project, err = scanProject(tx.QueryRowContext(ctx,
			projectSelect+` WHERE id = $1`, input.ProjectID))
		if err != nil {
			return err
		}
		output.NewRevision = output.Project.Revision
		output.Changed = len(output.Events) > 0
		return nil
	})
	return output, err
}

func patchedMetadata(
	current db.JSONBlob,
	patch map[string]jsontext.Value,
) (jsontext.Value, map[string]metadataKeyDiffPayload, error) {
	updated, err := db.ApplyMetadataPatch(jsontext.Value(current), patch)
	if err != nil {
		return nil, nil, fmt.Errorf("apply metadata patch: %w", err)
	}
	diff, err := metadata.Diff(jsontext.Value(current), updated)
	if err != nil {
		return nil, nil, fmt.Errorf("compute metadata diff: %w", err)
	}
	payload := make(map[string]metadataKeyDiffPayload, len(diff))
	for key, value := range diff {
		payload[key] = metadataKeyDiffPayload{From: value.From, To: value.To}
	}
	return updated, payload, nil
}
