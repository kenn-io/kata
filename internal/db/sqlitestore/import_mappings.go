package sqlitestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"go.kenn.io/kata/internal/db"
)

// UpsertImportMapping inserts or updates a source identity mapping.
func (d *Store) UpsertImportMapping(ctx context.Context, p db.ImportMappingParams) (db.ImportMapping, error) {
	return retryWrite1(ctx, d, func() (db.ImportMapping, error) {
		tx, err := d.BeginTx(ctx, nil)
		if err != nil {
			return db.ImportMapping{}, err
		}
		defer func() { _ = tx.Rollback() }()

		if err := publications.EnsureMappingAllowed(ctx, tx, p); err != nil {
			return db.ImportMapping{}, err
		}
		mapping, err := upsertImportMapping(ctx, tx, p)
		if err != nil {
			return db.ImportMapping{}, err
		}
		if err := tx.Commit(); err != nil {
			return db.ImportMapping{}, err
		}
		return mapping, nil
	})
}

func upsertImportMapping(ctx context.Context, e execQuerier, p db.ImportMappingParams) (db.ImportMapping, error) {
	return upsertImportMappingWithExternalRootAccess(ctx, e, p, false)
}

func upsertExternalRootImportMapping(ctx context.Context, e execQuerier, p db.ImportMappingParams) (db.ImportMapping, error) {
	return upsertImportMappingWithExternalRootAccess(ctx, e, p, true)
}

func upsertImportMappingWithExternalRootAccess(
	ctx context.Context,
	e execQuerier,
	p db.ImportMappingParams,
	allowExternalRootUpdate bool,
) (db.ImportMapping, error) {
	if err := validateImportMappingAccess(ctx, e, p, allowExternalRootUpdate); err != nil {
		return db.ImportMapping{}, err
	}
	_, err := e.ExecContext(ctx, `INSERT INTO import_mappings(
		source, external_id, object_type, project_id, issue_id, comment_id, link_id, label, source_updated_at
	) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT(source, external_id, object_type, project_id) DO UPDATE SET
		observed_status=CASE WHEN import_mappings.issue_id IS excluded.issue_id AND import_mappings.comment_id IS excluded.comment_id AND import_mappings.link_id IS excluded.link_id AND import_mappings.label IS excluded.label THEN import_mappings.observed_status ELSE NULL END,
		observed_status_at=CASE WHEN import_mappings.issue_id IS excluded.issue_id AND import_mappings.comment_id IS excluded.comment_id AND import_mappings.link_id IS excluded.link_id AND import_mappings.label IS excluded.label THEN import_mappings.observed_status_at ELSE NULL END,
		observed_effective_status=CASE WHEN import_mappings.issue_id IS excluded.issue_id AND import_mappings.comment_id IS excluded.comment_id AND import_mappings.link_id IS excluded.link_id AND import_mappings.label IS excluded.label THEN import_mappings.observed_effective_status ELSE NULL END,
		pending_event_uid=CASE WHEN import_mappings.issue_id IS excluded.issue_id AND import_mappings.comment_id IS excluded.comment_id AND import_mappings.link_id IS excluded.link_id AND import_mappings.label IS excluded.label THEN import_mappings.pending_event_uid ELSE NULL END,
		remote_locator=CASE WHEN import_mappings.issue_id IS excluded.issue_id AND import_mappings.comment_id IS excluded.comment_id AND import_mappings.link_id IS excluded.link_id AND import_mappings.label IS excluded.label THEN import_mappings.remote_locator ELSE NULL END,
		issue_id=excluded.issue_id,
		comment_id=excluded.comment_id,
		link_id=excluded.link_id,
		label=excluded.label,
		source_updated_at=excluded.source_updated_at,
		imported_at=strftime('%Y-%m-%dT%H:%M:%fZ','now')`,
		p.Source, p.ExternalID, p.ObjectType, p.ProjectID, p.IssueID, p.CommentID, p.LinkID, p.Label, p.SourceUpdatedAt)
	if err != nil {
		return db.ImportMapping{}, fmt.Errorf("upsert import mapping: %w", err)
	}
	return importMappingBySource(ctx, e, p.ProjectID, p.Source, p.ObjectType, p.ExternalID)
}

func validateImportMappingAccess(ctx context.Context, e execQuerier, p db.ImportMappingParams, allowExternalRootUpdate bool) error {
	if err := validateBindingScopedCommentMapping(ctx, e, p); err != nil {
		return err
	}
	if p.ObjectType == "issue" {
		var boundIssueID int64
		err := e.QueryRowContext(ctx, `SELECT b.issue_id
  FROM external_root_bindings b
  JOIN import_mappings m ON m.id = b.root_mapping_id
 WHERE m.source = ? AND m.external_id = ? AND m.object_type = ? AND m.project_id = ?
 LIMIT 1`, p.Source, p.ExternalID, p.ObjectType, p.ProjectID).Scan(&boundIssueID)
		if err == nil && (p.IssueID == nil || boundIssueID != *p.IssueID) {
			return fmt.Errorf("%w: external root mapping cannot be retargeted", db.ErrExternalRootAlreadyBound)
		}
		if err == nil && (p.CommentID != nil || p.LinkID != nil || p.Label != nil) {
			return fmt.Errorf("%w: external root mapping target must be its bound issue", db.ErrExternalRootValidation)
		}
		if err == nil && !allowExternalRootUpdate {
			return fmt.Errorf("%w: external root mapping can only be updated by its connector", db.ErrExternalRootAlreadyBound)
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("check external root mapping target: %w", err)
		}
		if p.IssueID != nil {
			var bindingID int64
			err = e.QueryRowContext(ctx, `SELECT b.id
  FROM issue_sync_bindings s
  JOIN external_root_bindings b
    ON b.project_id = s.project_id AND b.issue_id = ? AND b.active = 1
 WHERE s.project_id = ? AND s.source_key = ?
 LIMIT 1`, *p.IssueID, p.ProjectID, p.Source).Scan(&bindingID)
			if err == nil {
				return db.ErrExternalRootIssueSyncConflict
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("check import mapping external root ownership: %w", err)
			}
		}
	}
	return nil
}

func validateBindingScopedCommentMapping(ctx context.Context, e execQuerier, p db.ImportMappingParams) error {
	if p.ObjectType != "comment" {
		return nil
	}
	var bindingIssueID int64
	err := e.QueryRowContext(ctx, `SELECT issue_id
		FROM external_root_bindings
		WHERE project_id = ?
		  AND ? = 'connector:' || connector_instance || ':binding:' || uid
		LIMIT 1`, p.ProjectID, p.Source).Scan(&bindingIssueID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check external comment mapping binding: %w", err)
	}
	if p.IssueID == nil || p.CommentID == nil || *p.IssueID != bindingIssueID {
		return fmt.Errorf("%w: external comment mapping must target its binding issue", db.ErrExternalRootValidation)
	}
	var commentIssueID int64
	if err := e.QueryRowContext(ctx, `SELECT issue_id FROM comments WHERE id = ?`, *p.CommentID).Scan(&commentIssueID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: external comment mapping must target a comment on its binding issue", db.ErrExternalRootValidation)
		}
		return fmt.Errorf("check external comment mapping comment: %w", err)
	}
	if commentIssueID != bindingIssueID {
		return fmt.Errorf("%w: external comment mapping must target a comment on its binding issue", db.ErrExternalRootValidation)
	}
	return nil
}

// adoptImportMapping resolves the mapping for externalID, adopting a mapping
// stored under one of legacyExternalIDs when none exists under the canonical
// key. A prior version may have keyed the same object differently (e.g. GitHub
// import keyed issues by node_id before the REST id became canonical); on a
// legacy hit the row is re-keyed onto externalID so future syncs upsert
// idempotently rather than inserting a duplicate. found is false only when no
// canonical or legacy mapping exists.
func adoptImportMapping(ctx context.Context, e execQuerier, projectID int64, source, objectType, externalID string, legacyExternalIDs []string) (db.ImportMapping, bool, error) {
	mapping, err := importMappingBySource(ctx, e, projectID, source, objectType, externalID)
	if err == nil {
		return mapping, true, nil
	}
	if !errors.Is(err, db.ErrNotFound) {
		return db.ImportMapping{}, false, err
	}
	for _, legacy := range legacyExternalIDs {
		if legacy == "" || legacy == externalID {
			continue
		}
		legacyMapping, err := importMappingBySource(ctx, e, projectID, source, objectType, legacy)
		if errors.Is(err, db.ErrNotFound) {
			continue
		}
		if err != nil {
			return db.ImportMapping{}, false, err
		}
		if _, err := e.ExecContext(ctx, `UPDATE import_mappings SET id = id WHERE id = ?`, legacyMapping.ID); err != nil {
			return db.ImportMapping{}, false, fmt.Errorf("lock legacy import mapping: %w", err)
		}
		var bindingID int64
		bindingErr := e.QueryRowContext(ctx,
			`SELECT id FROM external_root_bindings WHERE root_mapping_id = ? LIMIT 1`,
			legacyMapping.ID,
		).Scan(&bindingID)
		if bindingErr == nil {
			return db.ImportMapping{}, false, fmt.Errorf(
				"%w: external root mapping identity cannot be changed", db.ErrExternalRootAlreadyBound,
			)
		}
		if !errors.Is(bindingErr, sql.ErrNoRows) {
			return db.ImportMapping{}, false, fmt.Errorf("check external root binding: %w", bindingErr)
		}
		if _, err := e.ExecContext(ctx, `UPDATE import_mappings SET external_id = ? WHERE id = ?`, externalID, legacyMapping.ID); err != nil {
			return db.ImportMapping{}, false, fmt.Errorf("adopt legacy import mapping: %w", err)
		}
		legacyMapping.ExternalID = externalID
		return legacyMapping, true, nil
	}
	return db.ImportMapping{}, false, nil
}

// ImportMappingBySource fetches one mapping by source identity.
func (d *Store) ImportMappingBySource(ctx context.Context, projectID int64, source, objectType, externalID string) (db.ImportMapping, error) {
	return importMappingBySource(ctx, d, projectID, source, objectType, externalID)
}

func importMappingBySource(ctx context.Context, q queryer, projectID int64, source, objectType, externalID string) (db.ImportMapping, error) {
	row := q.QueryRowContext(ctx, importMappingSelect+` WHERE project_id = ? AND source = ? AND object_type = ? AND external_id = ?`,
		projectID, source, objectType, externalID)
	return scanImportMapping(row)
}

// ImportMappingsByProjectSource returns every mapping for a project/source pair.
func (d *Store) ImportMappingsByProjectSource(ctx context.Context, projectID int64, source string) ([]db.ImportMapping, error) {
	rows, err := d.QueryContext(ctx, importMappingSelect+` WHERE project_id = ? AND source = ? ORDER BY id ASC`, projectID, source)
	if err != nil {
		return nil, fmt.Errorf("list import mappings: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []db.ImportMapping
	for rows.Next() {
		m, err := scanImportMapping(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ImportCommentMappingsByIssue lists comment mappings for one issue.
func (d *Store) ImportCommentMappingsByIssue(ctx context.Context, issueID int64) ([]db.ImportMapping, error) {
	rows, err := d.QueryContext(ctx, importMappingSelect+`
 WHERE issue_id = ? AND object_type = 'comment' AND comment_id IS NOT NULL ORDER BY id ASC`, issueID)
	if err != nil {
		return nil, fmt.Errorf("list issue comment import mappings: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []db.ImportMapping
	for rows.Next() {
		mapping, err := scanImportMapping(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, mapping)
	}
	return out, rows.Err()
}

const importMappingSelect = `SELECT id, source, external_id, object_type, project_id, issue_id, comment_id, link_id, label, source_updated_at, imported_at FROM import_mappings`

type queryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type execQuerier interface {
	queryer
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func scanImportMapping(r rowScanner) (db.ImportMapping, error) {
	var m db.ImportMapping
	var issueID, commentID, linkID sql.NullInt64
	var label sql.NullString
	var sourceUpdated sql.NullTime
	err := r.Scan(&m.ID, &m.Source, &m.ExternalID, &m.ObjectType, &m.ProjectID,
		&issueID, &commentID, &linkID, &label, &sourceUpdated, &m.ImportedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return db.ImportMapping{}, db.ErrNotFound
	}
	if err != nil {
		return db.ImportMapping{}, fmt.Errorf("scan import mapping: %w", err)
	}
	if issueID.Valid {
		m.IssueID = &issueID.Int64
	}
	if commentID.Valid {
		m.CommentID = &commentID.Int64
	}
	if linkID.Valid {
		m.LinkID = &linkID.Int64
	}
	if label.Valid {
		m.Label = &label.String
	}
	if sourceUpdated.Valid {
		m.SourceUpdatedAt = &sourceUpdated.Time
	}
	return m, nil
}
