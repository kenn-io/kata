package sqlitestore

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.kenn.io/kata/internal/db"
)

// RemoveProject archives a project: sets projects.deleted_at, hard-deletes
// every project_aliases row, and emits one project.removed event. Refuses
// with ErrProjectHasOpenIssues when the project still has open, non-deleted
// issues unless Force=true. The project row stays so events/issues keep a
// valid FK target; subsequent ListProjects / ProjectByName calls exclude
// it from the active surface.
func (d *Store) RemoveProject(ctx context.Context, p db.RemoveProjectParams) (db.Project, *db.Event, error) {
	return retryWrite2(ctx, d, func() (db.Project, *db.Event, error) {
		return d.removeProject(ctx, p)
	})
}

func (d *Store) removeProject(ctx context.Context, p db.RemoveProjectParams) (db.Project, *db.Event, error) {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return db.Project{}, nil, fmt.Errorf("begin remove project: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	project, err := scanProject(tx.QueryRowContext(ctx, projectSelect+` WHERE id = ?`, p.ProjectID))
	if err != nil {
		return db.Project{}, nil, err
	}
	if err := publications.EnsureNoPending(ctx, tx, project.ID, 0); err != nil {
		return db.Project{}, nil, err
	}
	if isSystemProject(project) {
		return db.Project{}, nil, db.ErrNotFound
	}
	if project.DeletedAt != nil {
		return db.Project{}, nil, db.ErrProjectAlreadyArchived
	}

	if err := d.validateRelayLifecycleTx(ctx, tx, project.ID, false); err != nil {
		return db.Project{}, nil, err
	}
	openIssues, err := countOpenIssues(ctx, tx, project.ID)
	if err != nil {
		return db.Project{}, nil, err
	}
	if openIssues > 0 && !p.Force {
		return db.Project{}, nil, &db.ProjectHasOpenIssuesError{OpenIssues: openIssues}
	}
	staleBefore := time.Now().UTC().Add(-db.ExternalRootClaimStaleAfter)
	if err := lockAndRejectFreshExternalRootClaimsForProjectTx(ctx, tx, project.ID, staleBefore); err != nil {
		return db.Project{}, nil, err
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE projects SET deleted_at = strftime('%Y-%m-%dT%H:%M:%fZ','now') WHERE id = ?`,
		project.ID); err != nil {
		return db.Project{}, nil, fmt.Errorf("archive project: %w", err)
	}
	if err := bumpProjectAccess(ctx, tx); err != nil {
		return db.Project{}, nil, fmt.Errorf("advance project access revision after project archive: %w", err)
	}
	rows, err := tx.QueryContext(ctx, issueSyncBindingSelect+` WHERE b.project_id=?`, project.ID)
	if err != nil {
		return db.Project{}, nil, err
	}
	bindings, err := scanIssueSyncBindings(rows)
	if err != nil {
		return db.Project{}, nil, err
	}
	for _, binding := range bindings {
		updatedAt := db.NextIssueSyncBindingUpdatedAt(binding.UpdatedAt, time.Now()).Format(sqliteTimeFormat)
		if _, err := tx.ExecContext(ctx, `UPDATE issue_sync_bindings SET enabled = 0, updated_at = ? WHERE id = ?`, updatedAt, binding.ID); err != nil {
			return db.Project{}, nil, fmt.Errorf("disable issue sync for archived project: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE external_root_bindings
		   SET enabled = 0,
		       paused_reason = CASE WHEN enabled = 1 THEN 'project_archived' ELSE paused_reason END,
		       claim_token = '',
		       claim_started_at = NULL,
		       updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		 WHERE project_id = ? AND active = 1`, project.ID); err != nil {
		return db.Project{}, nil, fmt.Errorf("pause external roots for archived project: %w", err)
	}

	aliasCount, err := deleteAllAliasesForProject(ctx, tx, project.ID)
	if err != nil {
		return db.Project{}, nil, err
	}

	payload, err := json.Marshal(struct {
		AliasCount int64 `json:"alias_count"`
		OpenIssues int64 `json:"open_issues"`
		Force      bool  `json:"force,omitzero"`
	}{AliasCount: aliasCount, OpenIssues: openIssues, Force: p.Force})
	if err != nil {
		return db.Project{}, nil, fmt.Errorf("marshal project.removed payload: %w", err)
	}
	evt, err := d.insertEventTx(ctx, tx, eventInsert{
		ProjectID:   project.ID,
		ProjectName: project.Name,
		Type:        "project.removed",
		Actor:       p.Actor,
		Payload:     string(payload),
		SkipRelay:   p.SkipFederationRelay,
	})
	if err != nil {
		return db.Project{}, nil, err
	}

	updated, err := scanProject(tx.QueryRowContext(ctx, projectSelect+` WHERE id = ?`, project.ID))
	if err != nil {
		return db.Project{}, nil, err
	}
	if err := tx.Commit(); err != nil {
		return db.Project{}, nil, fmt.Errorf("commit remove project: %w", err)
	}
	return updated, &evt, nil
}

// RestoreProject clears projects.deleted_at and emits one project.restored
// event. Active projects return a retry-safe no-op envelope: the project row,
// nil event, and changed=false. Unknown projects return ErrNotFound.
func (d *Store) RestoreProject(ctx context.Context, projectID int64, actor string) (db.Project, *db.Event, bool, error) {
	return retryWrite3(ctx, d, func() (db.Project, *db.Event, bool, error) {
		return d.restoreProject(ctx, projectID, actor)
	})
}

func (d *Store) restoreProject(ctx context.Context, projectID int64, actor string) (db.Project, *db.Event, bool, error) {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return db.Project{}, nil, false, fmt.Errorf("begin restore project: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	project, err := scanProject(tx.QueryRowContext(ctx, projectSelect+` WHERE id = ?`, projectID))
	if err != nil {
		return db.Project{}, nil, false, err
	}
	if isSystemProject(project) {
		return db.Project{}, nil, false, db.ErrNotFound
	}
	if project.DeletedAt == nil {
		if err := tx.Commit(); err != nil {
			return db.Project{}, nil, false, fmt.Errorf("commit restore project noop: %w", err)
		}
		return project, nil, false, nil
	}

	res, err := tx.ExecContext(ctx,
		`UPDATE projects SET deleted_at = NULL WHERE id = ? AND deleted_at IS NOT NULL`,
		project.ID)
	if err != nil {
		return db.Project{}, nil, false, fmt.Errorf("restore project: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return db.Project{}, nil, false, fmt.Errorf("restore project rows affected: %w", err)
	}
	if n == 0 {
		updated, err := projectByIDTx(ctx, tx, project.ID)
		if err != nil {
			return db.Project{}, nil, false, err
		}
		if err := tx.Commit(); err != nil {
			return db.Project{}, nil, false, fmt.Errorf("commit restore project race noop: %w", err)
		}
		return updated, nil, false, nil
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key = ? AND EXISTS (SELECT 1 FROM federation_bindings WHERE project_id = ?)`, db.FederationRetainedProjectPrefix+project.UID, project.ID); err != nil {
		return db.Project{}, nil, false, err
	}

	evt, err := d.insertEventTx(ctx, tx, eventInsert{
		ProjectID:   project.ID,
		ProjectName: project.Name,
		Type:        "project.restored",
		Actor:       actor,
		Payload:     "{}",
	})
	if err != nil {
		return db.Project{}, nil, false, err
	}
	if err := bumpProjectAccess(ctx, tx); err != nil {
		return db.Project{}, nil, false, fmt.Errorf("advance project access revision after project restore: %w", err)
	}
	updated, err := scanProject(tx.QueryRowContext(ctx, projectSelect+` WHERE id = ?`, project.ID))
	if err != nil {
		return db.Project{}, nil, false, err
	}
	if err := tx.Commit(); err != nil {
		return db.Project{}, nil, false, fmt.Errorf("commit restore project: %w", err)
	}
	return updated, &evt, true, nil
}

// DetachProjectAlias deletes one project_aliases row and emits a
// project.alias_removed event. Refuses with ErrAliasIsLast when this is the
// only alias for its project unless Force=true — the last alias is what
// connects a workspace path to a project, so dropping it without intent
// orphans the project from the filesystem.
//
// Lookup is keyed on (project_id, alias_id) inside the transaction so a
// reassignment between handler preflight and this call cannot drop an
// alias from a different project than the request named.
func (d *Store) DetachProjectAlias(ctx context.Context, p db.DetachAliasParams) (db.ProjectAlias, *db.Event, error) {
	return retryWrite2(ctx, d, func() (db.ProjectAlias, *db.Event, error) {
		return d.detachProjectAlias(ctx, p)
	})
}

func (d *Store) detachProjectAlias(ctx context.Context, p db.DetachAliasParams) (db.ProjectAlias, *db.Event, error) {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return db.ProjectAlias{}, nil, fmt.Errorf("begin detach alias: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	alias, err := scanAlias(tx.QueryRowContext(ctx,
		aliasSelect+` WHERE id = ? AND project_id = ?`, p.AliasID, p.ProjectID))
	if err != nil {
		return db.ProjectAlias{}, nil, err
	}
	project, err := scanProject(tx.QueryRowContext(ctx, projectSelect+` WHERE id = ?`, alias.ProjectID))
	if err != nil {
		return db.ProjectAlias{}, nil, err
	}

	var siblingCount int64
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM project_aliases WHERE project_id = ?`, alias.ProjectID).Scan(&siblingCount); err != nil {
		return db.ProjectAlias{}, nil, fmt.Errorf("count sibling aliases: %w", err)
	}
	if siblingCount <= 1 && !p.Force {
		return db.ProjectAlias{}, nil, db.ErrAliasIsLast
	}

	if _, err := tx.ExecContext(ctx,
		`DELETE FROM project_aliases WHERE id = ? AND project_id = ?`,
		alias.ID, alias.ProjectID); err != nil {
		return db.ProjectAlias{}, nil, fmt.Errorf("delete alias: %w", err)
	}

	payload, err := db.AliasRemovedPayload(alias, siblingCount <= 1, p.Force)
	if err != nil {
		return db.ProjectAlias{}, nil, err
	}
	evt, err := d.insertEventTx(ctx, tx, eventInsert{
		ProjectID:   project.ID,
		ProjectName: project.Name,
		Type:        "project.alias_removed",
		Actor:       p.Actor,
		Payload:     payload,
	})
	if err != nil {
		return db.ProjectAlias{}, nil, err
	}
	if err := tx.Commit(); err != nil {
		return db.ProjectAlias{}, nil, fmt.Errorf("commit detach alias: %w", err)
	}
	return alias, &evt, nil
}

// AttachProjectAlias attaches an alias to a project, moving it only off the
// project the caller allows, and records the change.
func (d *Store) AttachProjectAlias(ctx context.Context, p db.AttachProjectAliasParams) (db.ProjectAlias, []db.Event, bool, error) {
	return retryWrite3(ctx, d, func() (db.ProjectAlias, []db.Event, bool, error) {
		return d.attachProjectAlias(ctx, p)
	})
}

func (d *Store) attachProjectAlias(ctx context.Context, p db.AttachProjectAliasParams) (db.ProjectAlias, []db.Event, bool, error) {
	fail := func(err error) (db.ProjectAlias, []db.Event, bool, error) {
		return db.ProjectAlias{}, nil, false, err
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return fail(fmt.Errorf("begin attach alias: %w", err))
	}
	defer func() { _ = tx.Rollback() }()

	alias, err := scanAlias(tx.QueryRowContext(ctx, aliasSelect+` WHERE alias_identity = ?`, p.Identity))
	attached := err == nil
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		return fail(err)
	}
	project, err := scanProject(tx.QueryRowContext(ctx, projectSelect+` WHERE id = ?`, p.ProjectID))
	if err != nil {
		return fail(err)
	}
	if project.DeletedAt != nil {
		return fail(db.ErrNotFound)
	}

	var events []db.Event
	switch {
	case attached && alias.ProjectID == project.ID:
		return alias, nil, false, nil
	case attached && alias.ProjectID != p.FromProjectID:
		return fail(db.ErrAliasExists)
	case attached:
		source, err := scanProject(tx.QueryRowContext(ctx, projectSelect+` WHERE id = ?`, alias.ProjectID))
		if err != nil {
			return fail(err)
		}
		var siblingCount int64
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM project_aliases WHERE project_id = ?`, source.ID).Scan(&siblingCount); err != nil {
			return fail(fmt.Errorf("count sibling aliases: %w", err))
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE project_aliases SET project_id = ? WHERE id = ?`, project.ID, alias.ID); err != nil {
			return fail(fmt.Errorf("move alias: %w", err))
		}
		payload, err := db.AliasRemovedPayload(alias, siblingCount <= 1, false)
		if err != nil {
			return fail(err)
		}
		removed, err := d.insertEventTx(ctx, tx, eventInsert{
			ProjectID: source.ID, ProjectName: source.Name,
			Type: "project.alias_removed", Actor: p.Actor, Payload: payload,
		})
		if err != nil {
			return fail(err)
		}
		events = append(events, removed)
		alias.ProjectID = project.ID
	default:
		res, err := tx.ExecContext(ctx,
			`INSERT INTO project_aliases(project_id, alias_identity, alias_kind) VALUES(?, ?, ?)`,
			project.ID, p.Identity, p.Kind)
		if err != nil {
			if strings.Contains(err.Error(), "UNIQUE constraint failed: project_aliases.alias_identity") {
				return fail(db.ErrAliasExists)
			}
			return fail(fmt.Errorf("insert alias: %w", err))
		}
		id, err := res.LastInsertId()
		if err != nil {
			return fail(err)
		}
		if alias, err = aliasByIDTx(ctx, tx, id); err != nil {
			return fail(err)
		}
	}
	payload, err := db.AliasAttachedPayload(alias)
	if err != nil {
		return fail(err)
	}
	event, err := d.insertEventTx(ctx, tx, eventInsert{
		ProjectID: project.ID, ProjectName: project.Name,
		Type: "project.alias_attached", Actor: p.Actor, Payload: payload,
	})
	if err != nil {
		return fail(err)
	}
	if err := tx.Commit(); err != nil {
		return fail(fmt.Errorf("commit attach alias: %w", err))
	}
	return alias, append(events, event), true, nil
}

// CountOpenIssues returns the number of open, non-deleted issues for one
// project without mutating state. It is the non-transactional sibling of the
// refusal check inside RemoveProject, used by preflight callers such as the
// federation leave route.
func (d *Store) CountOpenIssues(ctx context.Context, projectID int64) (int64, error) {
	return countOpenIssues(ctx, d, projectID)
}

// countOpenIssues returns the number of open, non-deleted issues belonging
// to projectID. Used by RemoveProject's refusal check and the CountOpenIssues
// preflight; it reads through any sqlReader (a *sql.Tx or the Store itself).
func countOpenIssues(ctx context.Context, q sqlReader, projectID int64) (int64, error) {
	var n int64
	if err := q.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM issues
		 WHERE project_id = ? AND status = 'open' AND deleted_at IS NULL`,
		projectID).Scan(&n); err != nil {
		return 0, fmt.Errorf("count open issues: %w", err)
	}
	return n, nil
}

// deleteAllAliasesForProject hard-deletes every project_aliases row for the
// project and returns the count for the audit event payload.
func deleteAllAliasesForProject(ctx context.Context, tx *sql.Tx, projectID int64) (int64, error) {
	var n int64
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM project_aliases WHERE project_id = ?`, projectID).Scan(&n); err != nil {
		return 0, fmt.Errorf("count aliases for archive: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM project_aliases WHERE project_id = ?`, projectID); err != nil {
		return 0, fmt.Errorf("delete aliases for archive: %w", err)
	}
	return n, nil
}
