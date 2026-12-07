package sqlitestore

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

type issueMetadataUpdatePayload struct {
	Diff        map[string]metadataKeyDiffPayload `json:"diff"`
	RevisionNew int64                             `json:"revision_new"`
	UpdatedAt   string                            `json:"updated_at"`
}

func marshalIssueMetadataUpdatePayload(
	diff map[string]metadata.KeyDiff,
	revision int64,
	updatedAt string,
) ([]byte, error) {
	payloadDiff := make(map[string]metadataKeyDiffPayload, len(diff))
	for key, value := range diff {
		payloadDiff[key] = metadataKeyDiffPayload{From: value.From, To: value.To}
	}
	return json.Marshal(issueMetadataUpdatePayload{
		Diff: payloadDiff, RevisionNew: revision, UpdatedAt: updatedAt,
	})
}

// PatchIssueMetadata applies a per-key patch to issues.metadata inside a single
// transaction. It validates all patch keys against metadata.IssueRegistry before
// opening a transaction, enforces If-Match (revision gate), and emits an
// issue.metadata_updated event whose payload carries the per-key diff plus
// revision_new. No event is emitted and the revision is not bumped when the
// patch produces no actual change (empty diff).
func (d *Store) PatchIssueMetadata(ctx context.Context, in db.PatchIssueMetadataIn) (db.PatchIssueMetadataOut, error) {
	return retryWrite1(ctx, d, func() (db.PatchIssueMetadataOut, error) {
		return d.patchIssueMetadata(ctx, in)
	})
}

func (d *Store) patchIssueMetadata(ctx context.Context, in db.PatchIssueMetadataIn) (db.PatchIssueMetadataOut, error) {
	var out db.PatchIssueMetadataOut
	if err := db.CheckRecurringMetadataWrite(ctx, in.Patch); err != nil {
		return out, err
	}

	// Validate all patch keys before opening a tx. A bad key/value never starts a tx.
	for key, raw := range in.Patch {
		if err := metadata.Validate(metadata.IssueRegistry, key, raw); err != nil {
			return out, fmt.Errorf("validate %q: %w", key, err)
		}
	}

	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return out, err
	}
	defer func() { _ = tx.Rollback() }()

	out, err = d.patchIssueMetadataTx(ctx, tx, in)
	if err != nil {
		return out, err
	}
	if err = tx.Commit(); err != nil {
		return db.PatchIssueMetadataOut{}, err
	}
	return out, nil
}

func (d *Store) patchIssueMetadataTx(ctx context.Context, tx *sql.Tx, in db.PatchIssueMetadataIn) (db.PatchIssueMetadataOut, error) {
	var out db.PatchIssueMetadataOut

	var (
		curMetadata string
		curRevision int64
		projectID   int64
		projectUID  string
		projectName string
	)
	err := tx.QueryRowContext(ctx, `
		SELECT i.metadata, i.revision, i.project_id, p.uid, p.name
		  FROM issues i JOIN projects p ON p.id = i.project_id
		 WHERE i.id = ? AND i.deleted_at IS NULL AND p.deleted_at IS NULL`,
		in.IssueID,
	).Scan(&curMetadata, &curRevision, &projectID, &projectUID, &projectName)
	if errors.Is(err, sql.ErrNoRows) {
		return out, fmt.Errorf("issue %d not found: %w", in.IssueID, db.ErrNotFound)
	}
	if err != nil {
		return out, err
	}
	if err := db.CheckProjectAccessTransaction(ctx, tx, projectUID); err != nil {
		return out, err
	}
	if err := ensureProjectWritableTx(ctx, tx, projectID); err != nil {
		return out, err
	}

	// nil IfMatchRev = unconditional last-write-wins; the gate only applies
	// when the caller opted into optimistic concurrency.
	if in.IfMatchRev != nil && *in.IfMatchRev != curRevision {
		return out, &db.RevisionConflictError{CurrentRevision: curRevision}
	}
	current, err := issueByIDTx(ctx, tx, in.IssueID)
	if err != nil {
		return out, err
	}
	in.Patch, err = db.ResolveMetadataPatch(ctx, tx, current, in.Patch)
	if err != nil {
		return out, err
	}
	if err := db.CheckRecurringMetadataWrite(ctx, in.Patch); err != nil {
		return out, err
	}
	for key, raw := range in.Patch {
		if err := metadata.Validate(metadata.IssueRegistry, key, raw); err != nil {
			return out, fmt.Errorf("validate %q: %w", key, err)
		}
	}
	if err := db.CheckMetadataPatchGuard(jsontext.Value(curMetadata), in.Patch, in.Guard); err != nil {
		return out, err
	}

	// Apply the patch onto the current metadata to produce the new blob,
	// then diff old vs new to detect no-ops and build the event payload.
	newBlob, err := db.ApplyMetadataPatch(jsontext.Value(curMetadata), in.Patch)
	if err != nil {
		return out, fmt.Errorf("apply patch: %w", err)
	}

	diff, err := metadata.Diff(jsontext.Value(curMetadata), newBlob)
	if err != nil {
		return out, fmt.Errorf("compute diff: %w", err)
	}

	if len(diff) == 0 {
		// No-op: commit (no writes) and return Changed=false. Revision unchanged.
		issue, err := issueByIDTx(ctx, tx, in.IssueID)
		if err != nil {
			return out, err
		}
		out.Issue = issue
		out.Changed = false
		out.NewRevision = curRevision
		return out, nil
	}

	newRev := curRevision + 1
	ts := nowTimestamp()
	if _, err := tx.ExecContext(ctx, `
		UPDATE issues
		   SET metadata   = ?,
		       revision   = ?,
		       updated_at = ?
		 WHERE id = ?`,
		string(newBlob), newRev, ts, in.IssueID,
	); err != nil {
		return out, fmt.Errorf("update issue metadata: %w", err)
	}

	payload, err := marshalIssueMetadataUpdatePayload(diff, newRev, ts)
	if err != nil {
		return out, fmt.Errorf("marshal event payload: %w", err)
	}

	ev, err := d.insertEventTx(ctx, tx, eventInsert{
		ProjectID:   projectID,
		ProjectName: projectName,
		IssueID:     &in.IssueID,
		Type:        "issue.metadata_updated",
		Actor:       in.Actor,
		Payload:     string(payload),
	})
	if err != nil {
		return out, err
	}

	issue, err := issueByIDTx(ctx, tx, in.IssueID)
	if err != nil {
		return out, err
	}
	out.Issue = issue
	out.Event = ev
	out.Changed = true
	out.NewRevision = newRev
	return out, nil
}

// PatchProjectMetadata applies a per-key patch to projects.metadata inside a
// single transaction. It validates all patch keys against metadata.ProjectRegistry
// before opening a transaction, enforces If-Match (revision gate), and emits a
// project.metadata_updated event whose payload carries the per-key diff plus
// revision_new. No event is emitted and the revision is not bumped when the
// patch produces no actual change (empty diff). Soft-deleted projects are rejected.
func (d *Store) PatchProjectMetadata(ctx context.Context, in db.PatchProjectMetadataIn) (db.PatchProjectMetadataOut, error) {
	return retryWrite1(ctx, d, func() (db.PatchProjectMetadataOut, error) {
		return d.patchProjectMetadata(ctx, in)
	})
}

func (d *Store) patchProjectMetadata(ctx context.Context, in db.PatchProjectMetadataIn) (db.PatchProjectMetadataOut, error) {
	if err := db.CheckCronProjectMetadataWrite(in.Patch); err != nil {
		return db.PatchProjectMetadataOut{}, err
	}
	// Validate public patches before opening a transaction.
	for key, raw := range in.Patch {
		if err := metadata.Validate(metadata.ProjectRegistry, key, raw); err != nil {
			return db.PatchProjectMetadataOut{}, fmt.Errorf("validate %q: %w", key, err)
		}
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return db.PatchProjectMetadataOut{}, err
	}
	defer func() { _ = tx.Rollback() }()
	var current db.JSONBlob
	if err := tx.QueryRowContext(ctx, `SELECT metadata FROM projects WHERE id=? AND deleted_at IS NULL`, in.ProjectID).Scan(&current); err != nil {
		return db.PatchProjectMetadataOut{}, err
	}
	if err := db.ValidateProjectCronTallyPatch(ctx, tx, in.ProjectID, current, in.Patch); err != nil {
		return db.PatchProjectMetadataOut{}, err
	}
	out, err := d.patchProjectMetadataTx(ctx, tx, in)
	if err != nil {
		return db.PatchProjectMetadataOut{}, err
	}
	if err := tx.Commit(); err != nil {
		return db.PatchProjectMetadataOut{}, err
	}
	return out, nil
}

// patchProjectMetadataTx is an internal lifecycle writer. Public callers must
// pass through PatchProjectMetadata's reserved-namespace guard.
func (d *Store) patchProjectMetadataTx(ctx context.Context, tx *sql.Tx, in db.PatchProjectMetadataIn) (db.PatchProjectMetadataOut, error) {
	return d.patchProjectMetadataTxReassert(ctx, tx, in, false)
}

// Adoption may need a replay correction although the root row is unchanged.
func (d *Store) patchProjectMetadataTxReassert(ctx context.Context, tx *sql.Tx, in db.PatchProjectMetadataIn, reassertTallies bool) (db.PatchProjectMetadataOut, error) {
	var out db.PatchProjectMetadataOut
	var (
		curMetadata string
		curRevision int64
		projectName string
	)
	err := tx.QueryRowContext(ctx, `
		SELECT metadata, revision, name
		  FROM projects
		 WHERE id = ? AND deleted_at IS NULL`,
		in.ProjectID,
	).Scan(&curMetadata, &curRevision, &projectName)
	if errors.Is(err, sql.ErrNoRows) {
		return out, fmt.Errorf("project %d not found", in.ProjectID)
	}
	if err != nil {
		return out, err
	}
	if err := ensureProjectWritableTx(ctx, tx, in.ProjectID); err != nil {
		return out, err
	}
	if _, producerChange := in.Patch[db.ProjectEmbeddingMetadataKey]; producerChange {
		var role string
		err := tx.QueryRowContext(ctx, `SELECT role FROM federation_bindings WHERE project_id=?`, in.ProjectID).Scan(&role)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return out, err
		}
		if role == string(db.FederationRoleSpoke) {
			return out, errors.Join(db.ErrFederatedReadOnly, db.ErrFederatedSpokeUnsupported)
		}
	}

	// nil IfMatchRev = unconditional last-write-wins, as on the issue path.
	if in.IfMatchRev != nil && *in.IfMatchRev != curRevision {
		return out, &db.RevisionConflictError{CurrentRevision: curRevision}
	}

	// Apply the patch onto the current metadata to produce the new blob,
	// then diff old vs new to detect no-ops and build the event payload.
	newBlob, err := db.ApplyMetadataPatch(jsontext.Value(curMetadata), in.Patch)
	if err != nil {
		return out, fmt.Errorf("apply patch: %w", err)
	}

	if _, changed := in.Patch[db.ProjectEmbeddingMetadataKey]; changed {
		if _, err := db.ProjectEmbeddingProducerFromMetadata(db.JSONBlob(string(newBlob))); err != nil {
			return out, fmt.Errorf("%w: invalid embedding producer configuration", metadata.ErrInvalidValue)
		}
	}

	diff, err := metadata.Diff(jsontext.Value(curMetadata), newBlob)
	if err != nil {
		return out, fmt.Errorf("compute diff: %w", err)
	}

	nullRemovals, err := db.ClearedNullCronTallyKeys(db.JSONBlob(curMetadata), in.Patch)
	if err != nil {
		return out, err
	}
	for _, key := range nullRemovals {
		diff[key] = metadata.KeyDiff{}
	}
	if reassertTallies {
		for key, value := range in.Patch {
			// A non-null scalar source selects whole-value replacement in both folds.
			// This lets adoption reassert the exact tally, including null members.
			diff[key] = metadata.KeyDiff{From: jsontext.Value(`false`), To: value}
		}
	}
	if len(diff) == 0 {
		// No-op: commit (no writes) and return Changed=false. Revision unchanged.
		project, err := projectByIDTx(ctx, tx, in.ProjectID)
		if err != nil {
			return out, err
		}
		out.Project = project
		out.Changed = false
		out.NewRevision = curRevision
		return out, nil
	}

	newRev := curRevision + 1
	if _, err := tx.ExecContext(ctx, `
		UPDATE projects
		   SET metadata = ?,
		       revision = ?
		 WHERE id = ?`,
		string(newBlob), newRev, in.ProjectID,
	); err != nil {
		return out, fmt.Errorf("update project metadata: %w", err)
	}

	// Build a serializable diff for the event payload: {key: {from, to}}.
	type keyDiffPayload struct {
		From jsontext.Value `json:"from"`
		To   jsontext.Value `json:"to"`
	}
	diffPayload := make(map[string]keyDiffPayload, len(diff))
	for k, kd := range diff {
		diffPayload[k] = keyDiffPayload{From: kd.From, To: kd.To}
	}
	payload, err := json.Marshal(struct {
		Diff        map[string]keyDiffPayload `json:"diff"`
		RevisionNew int64                     `json:"revision_new"`
	}{diffPayload, newRev})
	if err != nil {
		return out, fmt.Errorf("marshal event payload: %w", err)
	}

	ev, err := d.insertEventTx(ctx, tx, eventInsert{
		ProjectID:   in.ProjectID,
		ProjectName: projectName,
		Type:        "project.metadata_updated",
		Actor:       in.Actor,
		Payload:     string(payload),
	})
	if err != nil {
		return out, err
	}

	project, err := projectByIDTx(ctx, tx, in.ProjectID)
	if err != nil {
		return out, err
	}
	out.Project = project
	out.Event = ev
	out.Changed = true
	out.NewRevision = newRev
	return out, nil
}

// DesignateInboxProject assigns the Inbox role to one active project and clears
// it from every other project in the same transaction, including archived ones.
func (d *Store) DesignateInboxProject(ctx context.Context, in db.DesignateInboxProjectIn) (db.DesignateInboxProjectOut, error) {
	return retryWrite1(ctx, d, func() (db.DesignateInboxProjectOut, error) {
		return d.designateInboxProject(ctx, in)
	})
}

func (d *Store) designateInboxProject(ctx context.Context, in db.DesignateInboxProjectIn) (db.DesignateInboxProjectOut, error) {
	var out db.DesignateInboxProjectOut
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return out, err
	}
	defer func() { _ = tx.Rollback() }()

	type projectState struct {
		id       int64
		uid      string
		name     string
		metadata string
		revision int64
		deleted  sql.NullString
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT id, uid, name, metadata, revision, deleted_at
		  FROM projects
		 ORDER BY id`)
	if err != nil {
		return out, err
	}
	var projects []projectState
	for rows.Next() {
		var project projectState
		if err := rows.Scan(
			&project.id, &project.uid, &project.name, &project.metadata, &project.revision, &project.deleted,
		); err != nil {
			_ = rows.Close()
			return out, err
		}
		projects = append(projects, project)
	}
	if err := rows.Close(); err != nil {
		return out, err
	}
	if err := rows.Err(); err != nil {
		return out, err
	}

	var target *projectState
	for index := range projects {
		if projects[index].id == in.ProjectID {
			target = &projects[index]
			break
		}
	}
	if target == nil || target.deleted.Valid {
		return out, fmt.Errorf("project %d not found", in.ProjectID)
	}
	if in.IfMatchRev != nil && *in.IfMatchRev != target.revision {
		return out, &db.RevisionConflictError{CurrentRevision: target.revision}
	}

	roleInbox := jsontext.Value(`"inbox"`)
	roleClear := jsontext.Value(`null`)
	authorizedProjects, restricted := db.AuthorizedProjects(ctx)
	for _, project := range projects {
		role := roleClear
		if project.id == in.ProjectID {
			role = roleInbox
		} else {
			var current map[string]jsontext.Value
			if err := json.Unmarshal([]byte(project.metadata), &current); err != nil {
				return out, fmt.Errorf("decode project %d metadata: %w", project.id, err)
			}
			if string(current["role"]) != `"inbox"` {
				continue
			}
		}
		if restricted && !slices.Contains(authorizedProjects, project.uid) {
			// Reassignment also clears the old Inbox project. Keep hidden
			// projects indistinguishable from missing ones.
			return out, db.ErrNotFound
		}
		if err := ensureProjectWritableTx(ctx, tx, project.id); err != nil {
			return out, err
		}
		currentMetadata := jsontext.Value(project.metadata)
		updated, err := db.ApplyMetadataPatch(currentMetadata, map[string]jsontext.Value{"role": role})
		if err != nil {
			return out, err
		}
		diff, err := metadata.Diff(currentMetadata, updated)
		if err != nil {
			return out, err
		}
		if len(diff) == 0 {
			continue
		}
		newRevision := project.revision + 1
		if _, err := tx.ExecContext(ctx,
			`UPDATE projects SET metadata = ?, revision = ? WHERE id = ?`,
			string(updated), newRevision, project.id); err != nil {
			return out, fmt.Errorf("update project metadata: %w", err)
		}
		type keyDiffPayload struct {
			From jsontext.Value `json:"from"`
			To   jsontext.Value `json:"to"`
		}
		diffPayload := make(map[string]keyDiffPayload, len(diff))
		for key, value := range diff {
			diffPayload[key] = keyDiffPayload{From: value.From, To: value.To}
		}
		payload, err := json.Marshal(struct {
			Diff        map[string]keyDiffPayload `json:"diff"`
			RevisionNew int64                     `json:"revision_new"`
		}{Diff: diffPayload, RevisionNew: newRevision})
		if err != nil {
			return out, err
		}
		event, err := d.insertEventTx(ctx, tx, eventInsert{
			ProjectID: project.id, ProjectName: project.name, Type: "project.metadata_updated",
			Actor: in.Actor, Payload: string(payload),
		})
		if err != nil {
			return out, err
		}
		out.Events = append(out.Events, event)
	}

	out.Project, err = projectByIDTx(ctx, tx, in.ProjectID)
	if err != nil {
		return out, err
	}
	out.NewRevision = out.Project.Revision
	out.Changed = len(out.Events) > 0
	if err := tx.Commit(); err != nil {
		return out, err
	}
	return out, nil
}
