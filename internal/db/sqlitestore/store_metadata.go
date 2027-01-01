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
	"go.kenn.io/kata/internal/db/crondb"
	"go.kenn.io/kata/internal/metadata"
)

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
	if err := crondb.CheckRecurringMetadataWrite(ctx, in.Patch); err != nil {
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
	if err := crondb.CheckRecurringMetadataWrite(ctx, in.Patch); err != nil {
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

	payload, err := db.MarshalIssueMetadataUpdatePayload(diff, newRev, ts)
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
	var out db.PatchProjectMetadataOut
	if err := crondb.CheckCronProjectMetadataWrite(in.Patch); err != nil {
		return out, err
	}

	// Validate all patch keys before opening a tx. A bad key/value never starts a tx.
	for key, raw := range in.Patch {
		if err := metadata.Validate(metadata.ProjectRegistry, key, raw); err != nil {
			return out, fmt.Errorf("validate %q: %w", key, err)
		}
	}

	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return out, err
	}
	defer func() { _ = tx.Rollback() }()

	var (
		curMetadata string
		curRevision int64
		projectUID  string
		projectName string
	)
	err = tx.QueryRowContext(ctx, `
		SELECT metadata, revision, uid, name
		  FROM projects
		 WHERE id = ? AND deleted_at IS NULL`,
		in.ProjectID,
	).Scan(&curMetadata, &curRevision, &projectUID, &projectName)
	if errors.Is(err, sql.ErrNoRows) {
		return out, fmt.Errorf("project %d not found", in.ProjectID)
	}
	if err != nil {
		return out, err
	}
	curInboxUID, err := db.EffectiveInboxProjectUID(ctx, tx, false)
	if err != nil {
		return out, err
	}
	isCurrentInbox := curInboxUID != "" && curInboxUID == projectUID
	roleRaw, hasRole := in.Patch[db.ProjectInboxRoleMetadataKey]
	setInbox := hasRole && db.IsProjectInboxRoleValue(roleRaw)
	clearRole := hasRole && (len(roleRaw) == 0 || roleRaw.Kind() == jsontext.KindNull)
	clearInbox := isCurrentInbox && hasRole && !setInbox
	localOnly := (setInbox || (isCurrentInbox && clearRole)) && len(in.Patch) == 1

	if in.RejectCombinedInbox && (setInbox || clearInbox) && len(in.Patch) != 1 {
		return out, db.ErrInvalidInboxDesignation
	}
	authorizedProjects, restricted := db.AuthorizedProjects(ctx)
	if (setInbox || clearInbox) && restricted && !slices.Contains(authorizedProjects, projectUID) {
		return out, db.ErrNotFound
	}
	if !localOnly {
		if err := ensureProjectWritableTx(ctx, tx, in.ProjectID); err != nil {
			return out, err
		}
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

	baseShared, hadLegacyInbox, err := db.StripLegacyInboxRole(db.JSONBlob(curMetadata))
	if err != nil {
		return out, err
	}
	sharedPatch := make(map[string]jsontext.Value, len(in.Patch))
	for k, v := range in.Patch {
		if k == db.ProjectInboxRoleMetadataKey && (setInbox || (isCurrentInbox && clearRole)) {
			continue
		}
		sharedPatch[k] = v
	}

	// Apply the shared patch onto the stored shared metadata to produce the new
	// blob, then diff old vs new to detect no-ops and build the event payload.
	newBlob, err := db.ApplyMetadataPatch(jsontext.Value(baseShared), sharedPatch)
	if err != nil {
		return out, fmt.Errorf("apply patch: %w", err)
	}

	if _, changed := sharedPatch[db.ProjectEmbeddingMetadataKey]; changed {
		if _, err := db.ProjectEmbeddingProducerFromMetadata(db.JSONBlob(string(newBlob))); err != nil {
			return out, fmt.Errorf("%w: invalid embedding producer configuration", metadata.ErrInvalidValue)
		}
	}

	diff, err := metadata.Diff(jsontext.Value(baseShared), newBlob)
	if err != nil {
		return out, fmt.Errorf("compute diff: %w", err)
	}
	inboxChanged := (setInbox && !isCurrentInbox) || clearInbox

	if len(diff) == 0 && !inboxChanged {
		// No-op: commit (no writes) and return Changed=false. Revision unchanged.
		project, err := projectByIDTx(ctx, tx, in.ProjectID)
		if err != nil {
			return out, err
		}
		db.OverlayLocalInboxMetadata(&project, curInboxUID)
		if err := tx.Commit(); err != nil {
			return out, err
		}
		out.Project = project
		out.Changed = false
		out.NewRevision = curRevision
		return out, nil
	}

	newRev := curRevision + 1
	finalInboxUID := curInboxUID
	if setInbox {
		if !isCurrentInbox && curInboxUID != "" {
			var prev struct {
				id       int64
				uid      string
				name     string
				metadata string
				revision int64
			}
			err := tx.QueryRowContext(ctx, `
				SELECT id, uid, name, metadata, revision
				  FROM projects
				 WHERE uid = ?`, curInboxUID).Scan(&prev.id, &prev.uid, &prev.name, &prev.metadata, &prev.revision)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return out, err
			}
			if err == nil {
				if restricted && !slices.Contains(authorizedProjects, prev.uid) {
					return out, db.ErrNotFound
				}
				prevCleaned, _, err := db.StripLegacyInboxRole(db.JSONBlob(prev.metadata))
				if err != nil {
					return out, fmt.Errorf("decode previous inbox %d metadata: %w", prev.id, err)
				}
				prevNewRev := prev.revision + 1
				if _, err := tx.ExecContext(ctx,
					`UPDATE projects SET metadata = ?, revision = ? WHERE id = ?`,
					string(prevCleaned), prevNewRev, prev.id); err != nil {
					return out, fmt.Errorf("clear previous inbox metadata: %w", err)
				}
				prevPayload, err := db.MarshalProjectInboxDiffPayload(jsontext.Value(`"inbox"`), jsontext.Value("null"), prevNewRev)
				if err != nil {
					return out, err
				}
				if _, err := d.insertEventTx(ctx, tx, eventInsert{
					ProjectID: prev.id, ProjectName: prev.name, Type: db.ProjectInboxUpdatedEventType,
					Actor: in.Actor, Payload: prevPayload, SkipRelay: true,
				}); err != nil {
					return out, err
				}
			}
		}
		if err := db.SetInboxProjectUIDTx(ctx, tx, projectUID); err != nil {
			return out, err
		}
		finalInboxUID = projectUID
	} else if clearInbox {
		if err := db.SetInboxProjectUIDTx(ctx, tx, ""); err != nil {
			return out, err
		}
		finalInboxUID = ""
	} else if hadLegacyInbox {
		if err := db.EnsureInboxProjectUIDInitializedTx(ctx, tx, curInboxUID); err != nil {
			return out, err
		}
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE projects
		   SET metadata = ?,
		       revision = ?
		 WHERE id = ?`,
		string(newBlob), newRev, in.ProjectID,
	); err != nil {
		return out, fmt.Errorf("update project metadata: %w", err)
	}

	var inboxEv *db.Event
	if inboxChanged {
		fromVal, toVal := jsontext.Value("null"), jsontext.Value(`"inbox"`)
		if clearInbox {
			fromVal, toVal = jsontext.Value(`"inbox"`), jsontext.Value("null")
		}
		inboxPayload, err := db.MarshalProjectInboxDiffPayload(fromVal, toVal, newRev)
		if err != nil {
			return out, err
		}
		ev, err := d.insertEventTx(ctx, tx, eventInsert{
			ProjectID:   in.ProjectID,
			ProjectName: projectName,
			Type:        db.ProjectInboxUpdatedEventType,
			Actor:       in.Actor,
			Payload:     inboxPayload,
			SkipRelay:   true,
		})
		if err != nil {
			return out, err
		}
		inboxEv = &ev
	}

	if len(diff) > 0 {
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
		out.Event = ev
		out.InboxEvent = inboxEv
	} else if inboxEv != nil {
		out.Event = *inboxEv
	}

	project, err := projectByIDTx(ctx, tx, in.ProjectID)
	if err != nil {
		return out, err
	}
	db.OverlayLocalInboxMetadata(&project, finalInboxUID)
	if err := tx.Commit(); err != nil {
		return out, err
	}
	out.Project = project
	out.Changed = true
	out.NewRevision = newRev
	return out, nil
}

// DesignateInboxProject assigns the daemon-local Inbox role to one active
// project and clears it from every other project in the same transaction,
// including archived ones.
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

	curInboxUID, err := db.EffectiveInboxProjectUID(ctx, tx, false)
	if err != nil {
		return out, err
	}
	authorizedProjects, restricted := db.AuthorizedProjects(ctx)

	var affected []projectState
	for _, project := range projects {
		isTarget := project.id == in.ProjectID
		wasInbox := curInboxUID != "" && project.uid == curInboxUID
		if !isTarget && !wasInbox {
			continue
		}
		if restricted && !slices.Contains(authorizedProjects, project.uid) {
			// Reassignment also clears the old Inbox project. Keep hidden
			// projects indistinguishable from missing ones.
			return out, db.ErrNotFound
		}
		if isTarget && curInboxUID == project.uid {
			continue
		}
		affected = append(affected, project)
	}

	for _, project := range affected {
		isTarget := project.id == in.ProjectID
		cleaned, _, err := db.StripLegacyInboxRole(db.JSONBlob(project.metadata))
		if err != nil {
			return out, fmt.Errorf("decode project %d metadata: %w", project.id, err)
		}
		newRevision := project.revision + 1
		if _, err := tx.ExecContext(ctx,
			`UPDATE projects SET metadata = ?, revision = ? WHERE id = ?`,
			string(cleaned), newRevision, project.id); err != nil {
			return out, fmt.Errorf("update project metadata: %w", err)
		}
		fromVal, toVal := jsontext.Value(`"inbox"`), jsontext.Value("null")
		if isTarget {
			fromVal, toVal = jsontext.Value("null"), jsontext.Value(`"inbox"`)
		}
		payload, err := db.MarshalProjectInboxDiffPayload(fromVal, toVal, newRevision)
		if err != nil {
			return out, err
		}
		event, err := d.insertEventTx(ctx, tx, eventInsert{
			ProjectID: project.id, ProjectName: project.name, Type: db.ProjectInboxUpdatedEventType,
			Actor: in.Actor, Payload: payload, SkipRelay: true,
		})
		if err != nil {
			return out, err
		}
		out.Events = append(out.Events, event)
	}

	if len(affected) > 0 {
		if err := db.SetInboxProjectUIDTx(ctx, tx, target.uid); err != nil {
			return out, err
		}
	}

	out.Project, err = projectByIDTx(ctx, tx, in.ProjectID)
	if err != nil {
		return out, err
	}
	db.OverlayLocalInboxMetadata(&out.Project, target.uid)
	out.NewRevision = out.Project.Revision
	out.Changed = len(out.Events) > 0
	if err := tx.Commit(); err != nil {
		return out, err
	}
	return out, nil
}
