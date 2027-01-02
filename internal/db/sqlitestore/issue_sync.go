package sqlitestore

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.kenn.io/kata/internal/db"
)

// UpsertIssueSyncBinding creates or re-enables the issue sync binding for a
// project and provider, retaining its immutable source identity.
func (d *Store) UpsertIssueSyncBinding(ctx context.Context, p db.UpsertIssueSyncBindingParams) (db.IssueSyncBinding, error) {
	if err := validateIssueSyncBindingParams(p); err != nil {
		return db.IssueSyncBinding{}, err
	}
	return retryWrite1(ctx, d, func() (db.IssueSyncBinding, error) {
		tx, err := d.BeginTx(ctx, nil)
		if err != nil {
			return db.IssueSyncBinding{}, fmt.Errorf("begin issue sync upsert: %w", err)
		}
		defer func() { _ = tx.Rollback() }()

		if err := requireActiveProject(ctx, tx, p.ProjectID); err != nil {
			return db.IssueSyncBinding{}, err
		}
		if err := rejectFederationSpokeIssueSyncProject(ctx, tx, p.ProjectID); err != nil {
			return db.IssueSyncBinding{}, err
		}
		if err := rejectExternalRootIssueSyncSourceTx(ctx, tx, p.ProjectID, p.SourceKey); err != nil {
			return db.IssueSyncBinding{}, err
		}

		existing, err := issueSyncBindingByProjectProvider(ctx, tx, p.ProjectID, p.Provider)
		if expected := p.ExpectedBinding; expected != nil && (err == nil || errors.Is(err, db.ErrNotFound)) {
			matches := false
			if err == nil && expected.ID != 0 {
				var matchErr error
				matches, matchErr = db.IssueSyncConfigMatches(existing.Config, expected.Config)
				if matchErr != nil {
					return db.IssueSyncBinding{}, matchErr
				}
			}
			if (expected.ID == 0 && err == nil) || (expected.ID != 0 && (err != nil || existing.ID != expected.ID || !matches || existing.IntervalSeconds != expected.IntervalSeconds)) {
				return db.IssueSyncBinding{}, db.ErrIssueSyncBindingChanged
			}
		}
		if err == nil {
			if existing.SourceKey != p.SourceKey || existing.RemoteID != p.RemoteID {
				pending, err := publications.Pending(ctx, tx, p.ProjectID, true)
				if err != nil {
					return db.IssueSyncBinding{}, err
				}
				if pending != nil && pending.BindingID == existing.ID {
					if err := publications.EnsureNoPending(ctx, tx, p.ProjectID, 0); err != nil {
						return db.IssueSyncBinding{}, err
					}
				}
				return db.IssueSyncBinding{}, db.ErrIssueSyncProjectAlreadyBound
			}
			oldMode, err := db.IssueStatusMode(existing.Config)
			if err != nil {
				return db.IssueSyncBinding{}, err
			}
			config, err := db.PreserveIssueStatusScanConfig(existing.Config, p.Config)
			if err != nil {
				return db.IssueSyncBinding{}, err
			}
			nextMode, err := db.IssueStatusMode(config)
			if err != nil {
				return db.IssueSyncBinding{}, err
			}
			if oldMode == "two-way" && nextMode == "one-way" {
				if _, err := tx.ExecContext(ctx, `UPDATE import_mappings SET pending_event_uid=NULL WHERE project_id=$1 AND source=$2`, existing.ProjectID, existing.SourceKey); err != nil {
					return db.IssueSyncBinding{}, err
				}
				if err := publications.ClearStatusIntent(ctx, tx, existing); err != nil {
					return db.IssueSyncBinding{}, err
				}
			}
			matches, err := db.IssueSyncContentConfigMatches(existing.Config, config)
			if err != nil {
				return db.IssueSyncBinding{}, err
			}

			if _, err := tx.ExecContext(ctx, `
				UPDATE issue_sync_bindings
				   SET display_name = ?,
				       last_cursor_at = CASE WHEN ? THEN NULL ELSE last_cursor_at END,
				       config_json = ?,
				       enabled = 1, interval_seconds = ?,
				       updated_at = ?
				 WHERE id = ?`,
				p.DisplayName, !matches, string(config), p.IntervalSeconds, db.NextIssueSyncBindingUpdatedAt(existing.UpdatedAt, time.Now()).Format(sqliteTimeFormat), existing.ID); err != nil {
				return db.IssueSyncBinding{}, fmt.Errorf("update issue sync binding: %w", err)
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO issue_sync_status(binding_id, project_id)
				VALUES(?, ?)
				ON CONFLICT(binding_id) DO NOTHING`, existing.ID, existing.ProjectID); err != nil {
				return db.IssueSyncBinding{}, fmt.Errorf("ensure issue sync status: %w", err)
			}

			updated, err := issueSyncBindingByID(ctx, tx, existing.ID)
			if err != nil {
				return db.IssueSyncBinding{}, err
			}
			if err := tx.Commit(); err != nil {
				return db.IssueSyncBinding{}, fmt.Errorf("commit issue sync upsert: %w", err)
			}
			return updated, nil
		}
		if !errors.Is(err, db.ErrNotFound) {
			return db.IssueSyncBinding{}, err
		}

		insertConfig, err := db.PublicIssueSyncConfig(p.Config)
		if err != nil {
			return db.IssueSyncBinding{}, err
		}
		res, err := tx.ExecContext(ctx, `
			INSERT INTO issue_sync_bindings(
				project_id, provider, source_key, remote_id, display_name,
				config_json, enabled, interval_seconds
			) VALUES(?, ?, ?, ?, ?, ?, 1, ?)`,
			p.ProjectID, p.Provider, p.SourceKey, p.RemoteID, p.DisplayName,
			string(insertConfig), p.IntervalSeconds)
		if err != nil {
			return db.IssueSyncBinding{}, issueSyncBindingInsertError(err, p.SourceKey)
		}
		id, err := res.LastInsertId()
		if err != nil {
			return db.IssueSyncBinding{}, fmt.Errorf("read issue sync binding id: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO issue_sync_status(binding_id, project_id)
			VALUES(?, ?)`, id, p.ProjectID); err != nil {
			return db.IssueSyncBinding{}, fmt.Errorf("insert issue sync status: %w", err)
		}
		binding, err := issueSyncBindingByID(ctx, tx, id)
		if err != nil {
			return db.IssueSyncBinding{}, err
		}
		if err := tx.Commit(); err != nil {
			return db.IssueSyncBinding{}, fmt.Errorf("commit issue sync upsert: %w", err)
		}
		return binding, nil
	})
}

func rejectExternalRootIssueSyncSourceTx(
	ctx context.Context,
	tx *sql.Tx,
	projectID int64,
	sourceKey string,
) error {
	if _, err := tx.ExecContext(ctx, `UPDATE projects SET created_at=created_at WHERE id=?`, projectID); err != nil {
		return fmt.Errorf("lock issue sync project: %w", err)
	}
	var bindingID int64
	err := tx.QueryRowContext(ctx, `SELECT b.id
		FROM import_mappings m
		JOIN external_root_bindings b ON b.issue_id=m.issue_id AND b.active=1
		WHERE m.project_id=? AND m.source=? AND m.object_type='issue'
		LIMIT 1`, projectID, strings.TrimSpace(sourceKey)).Scan(&bindingID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check issue sync external root ownership: %w", err)
	}
	return db.ErrExternalRootIssueSyncConflict
}

// issueSyncBindingInsertError maps the binding uniqueness rules to their errors
// and names the source key when another binding on the project already has it.
func issueSyncBindingInsertError(err error, sourceKey string) error {
	if err == nil {
		return nil
	}
	if strings.Contains(err.Error(), "UNIQUE constraint failed: issue_sync_bindings.project_id, issue_sync_bindings.source_key") {
		return fmt.Errorf("%w: %s", db.ErrIssueSyncSourceInUse, sourceKey)
	}
	if strings.Contains(err.Error(), "UNIQUE constraint failed: issue_sync_bindings.project_id, issue_sync_bindings.provider") {
		return db.ErrIssueSyncProjectAlreadyBound
	}
	return fmt.Errorf("insert issue sync binding: %w", err)
}

// IssueSyncBindingByProjectProvider returns a project's binding for one provider.
func (d *Store) IssueSyncBindingByProjectProvider(ctx context.Context, projectID int64, provider string) (db.IssueSyncBinding, error) {
	return issueSyncBindingByProjectProvider(ctx, d, projectID, provider)
}

// scanIssueSyncBindings consumes and closes rows before callers issue writes.
func scanIssueSyncBindings(rows *sql.Rows) ([]db.IssueSyncBinding, error) {
	bindings := []db.IssueSyncBinding{}
	for rows.Next() {
		binding, err := scanIssueSyncBinding(rows)
		if err != nil {
			_ = rows.Close()
			return nil, err
		}
		bindings = append(bindings, binding)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	return bindings, nil
}

// IssueSyncStatusByBinding returns the runner status for one binding.
func (d *Store) IssueSyncStatusByBinding(ctx context.Context, bindingID int64) (db.IssueSyncStatus, error) {
	return issueSyncStatusByBinding(ctx, d, bindingID)
}

// DisableIssueSyncBindingByID disables one binding while preserving its status.
func (d *Store) DisableIssueSyncBindingByID(ctx context.Context, bindingID int64) (db.IssueSyncBinding, error) {
	return retryWrite1(ctx, d, func() (db.IssueSyncBinding, error) {
		tx, err := d.BeginTx(ctx, nil)
		if err != nil {
			return db.IssueSyncBinding{}, err
		}
		defer func() { _ = tx.Rollback() }()
		binding, err := issueSyncBindingByID(ctx, tx, bindingID)
		if errors.Is(err, db.ErrNotFound) {
			return db.IssueSyncBinding{}, db.ErrIssueSyncNotEnabled
		}
		if err != nil {
			return db.IssueSyncBinding{}, err
		}
		_, err = tx.ExecContext(ctx, `UPDATE issue_sync_bindings SET enabled=0, updated_at=? WHERE id=?`, db.NextIssueSyncBindingUpdatedAt(binding.UpdatedAt, time.Now()).Format(sqliteTimeFormat), binding.ID)
		if err != nil {
			return db.IssueSyncBinding{}, err
		}
		binding, err = issueSyncBindingByID(ctx, tx, binding.ID)
		if err != nil {
			return db.IssueSyncBinding{}, err
		}
		if err = tx.Commit(); err != nil {
			return db.IssueSyncBinding{}, err
		}
		return binding, nil
	})
}

// IssueSyncBindingByID returns one binding by row id.
func (d *Store) IssueSyncBindingByID(ctx context.Context, bindingID int64) (db.IssueSyncBinding, error) {
	return issueSyncBindingByID(ctx, d, bindingID)
}

// NextIssueSyncDue returns the earliest claimable deadline, or zero when idle.
func (d *Store) NextIssueSyncDue(ctx context.Context, provider string, staleBefore time.Time) (time.Time, error) {
	var millis sql.NullInt64
	err := d.QueryRowContext(ctx, `SELECT CAST(MIN(COALESCE(round(unixepoch(s.last_attempt_at, 'subsec') * 1000) + b.interval_seconds * 1000, 0)) AS INTEGER)
		  FROM issue_sync_bindings b
		  JOIN issue_sync_status s ON s.binding_id = b.id
		  JOIN projects p ON p.id = b.project_id
		 WHERE b.provider = ? AND b.enabled = 1 AND p.deleted_at IS NULL
		   AND (s.sync_started_at IS NULL OR (s.sync_started_at < ? AND COALESCE(s.last_attempt_at, '') < ?))`,
		provider, staleBefore.UTC().Format(sqliteTimeFormat), staleBefore.UTC().Format(sqliteTimeFormat)).Scan(&millis)
	if err != nil {
		return time.Time{}, fmt.Errorf("next issue sync deadline: %w", err)
	}
	if !millis.Valid {
		return time.Time{}, nil
	}
	return time.UnixMilli(millis.Int64).UTC(), nil
}

// ListDueIssueSyncBindings returns enabled, non-archived provider bindings whose
// attempt interval has elapsed and whose in-flight claim is either absent or
// stale enough for recovery.
func (d *Store) ListDueIssueSyncBindings(ctx context.Context, provider string, now, staleBefore time.Time, limit int) ([]db.IssueSyncBinding, error) {
	out := []db.IssueSyncBinding{}
	if limit <= 0 {
		return out, nil
	}
	provider = strings.TrimSpace(provider)
	if provider == "" {
		return nil, fmt.Errorf("%w: issue sync provider is required", db.ErrImportValidation)
	}
	rows, err := d.QueryContext(ctx, issueSyncBindingSelect+`
		  JOIN issue_sync_status s ON s.binding_id = b.id
		  JOIN projects p ON p.id = b.project_id
		 WHERE b.provider = ?
		   AND b.enabled = 1
		   AND p.deleted_at IS NULL
		   AND (s.sync_started_at IS NULL OR (s.sync_started_at < ? AND COALESCE(s.last_attempt_at, '') < ?))
		   AND (
		       s.last_attempt_at IS NULL
		       OR round(unixepoch(?, 'subsec') * 1000) >= round(unixepoch(s.last_attempt_at, 'subsec') * 1000) + b.interval_seconds * 1000
		   )
		 ORDER BY COALESCE(s.last_attempt_at, ''), b.id
		 LIMIT ?`, provider, staleBefore.UTC().Format(sqliteTimeFormat), staleBefore.UTC().Format(sqliteTimeFormat), now.UTC().Format(sqliteTimeFormat), limit)
	if err != nil {
		return nil, fmt.Errorf("list due issue sync bindings: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		binding, err := scanIssueSyncBinding(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, binding)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate due issue sync bindings: %w", err)
	}
	return out, nil
}

// ClaimIssueSyncBinding marks a provider binding in-flight unless a non-stale
// run is already active.
func (d *Store) ClaimIssueSyncBinding(ctx context.Context, bindingID int64, provider string, now, staleBefore time.Time) (db.IssueSyncBinding, bool, error) {
	return retryWrite2(ctx, d, func() (db.IssueSyncBinding, bool, error) {
		provider = strings.TrimSpace(provider)
		if provider == "" {
			return db.IssueSyncBinding{}, false, fmt.Errorf("%w: issue sync provider is required", db.ErrImportValidation)
		}
		tx, err := d.BeginTx(ctx, nil)
		if err != nil {
			return db.IssueSyncBinding{}, false, fmt.Errorf("begin issue sync claim: %w", err)
		}
		defer func() { _ = tx.Rollback() }()

		binding, err := issueSyncBindingByID(ctx, tx, bindingID)
		if err != nil {
			return db.IssueSyncBinding{}, false, err
		}
		res, err := tx.ExecContext(ctx, `
			UPDATE issue_sync_status
			   SET sync_started_at = ?, last_attempt_at = ?
			 WHERE binding_id = ?
			   AND EXISTS (
			       SELECT 1
			         FROM issue_sync_bindings gb
			         JOIN projects p ON p.id = gb.project_id
			        WHERE gb.id = issue_sync_status.binding_id
			          AND gb.provider = ?
			          AND gb.enabled = 1
			          AND p.deleted_at IS NULL
			   )
			   AND (sync_started_at IS NULL OR (sync_started_at < ? AND COALESCE(last_attempt_at, '') < ?))`,
			now.UTC().Format(sqliteTimeFormat), now.UTC().Format(sqliteTimeFormat),
			binding.ID, provider, staleBefore.UTC().Format(sqliteTimeFormat), staleBefore.UTC().Format(sqliteTimeFormat))
		if err != nil {
			return db.IssueSyncBinding{}, false, fmt.Errorf("claim issue sync binding: %w", err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return db.IssueSyncBinding{}, false, fmt.Errorf("read issue sync claim affected rows: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return db.IssueSyncBinding{}, false, fmt.Errorf("commit issue sync claim: %w", err)
		}
		return binding, affected > 0, nil
	})
}

// RenewIssueSyncClaim extends a claim whose run made progress. The start time
// stays the claim's identity, so renewal keeps every guard of the run valid.
func (d *Store) RenewIssueSyncClaim(ctx context.Context, bindingID int64, startedAt, now time.Time) error {
	return d.RetryTransient(ctx, func() error {
		res, err := d.ExecContext(ctx, `
			UPDATE issue_sync_status
			   SET last_attempt_at = ?
			 WHERE binding_id = ?
			   AND sync_started_at = ?`,
			now.UTC().Format(sqliteTimeFormat), bindingID, startedAt.UTC().Format(sqliteTimeFormat))
		if err != nil {
			return fmt.Errorf("renew issue sync claim: %w", err)
		}
		if affected, err := res.RowsAffected(); err != nil {
			return fmt.Errorf("read issue sync renewal affected rows: %w", err)
		} else if affected == 0 {
			return db.ErrIssueSyncAlreadyRunning
		}
		return nil
	})
}

// RecordIssueSyncSuccess clears in-flight state, advances the cursor, and
// records result counts.
func (d *Store) RecordIssueSyncSuccess(ctx context.Context, p db.IssueSyncSuccessParams) (db.IssueSyncStatus, error) {
	return retryWrite1(ctx, d, func() (db.IssueSyncStatus, error) {
		tx, err := d.BeginTx(ctx, nil)
		if err != nil {
			return db.IssueSyncStatus{}, fmt.Errorf("begin issue sync success: %w", err)
		}
		defer func() { _ = tx.Rollback() }()

		binding, err := issueSyncBindingByID(ctx, tx, p.BindingID)
		if err != nil {
			return db.IssueSyncStatus{}, err
		}
		if p.BindingUpdatedAt != nil && !binding.UpdatedAt.Equal(*p.BindingUpdatedAt) {
			return db.IssueSyncStatus{}, db.ErrIssueSyncBindingChanged
		}
		res, err := tx.ExecContext(ctx, `
			UPDATE issue_sync_status
			   SET sync_started_at = CASE WHEN ? THEN sync_started_at ELSE NULL END,
			       last_attempt_at = sync_started_at,
			       last_success_at = CASE WHEN ? = '' THEN ? ELSE last_success_at END,
			       last_error_at = CASE WHEN ? = '' THEN NULL ELSE ? END,
			       last_error = NULLIF(?, ''),
			       last_created = CASE WHEN ? = '' THEN ? ELSE last_created END,
			       last_updated = CASE WHEN ? = '' THEN ? ELSE last_updated END,
			       last_unchanged = CASE WHEN ? = '' THEN ? ELSE last_unchanged END,
			       last_comments = CASE WHEN ? = '' THEN ? ELSE last_comments END
			 WHERE binding_id = ?
			   AND sync_started_at = ?`,
			p.RetainClaim, p.StatusError, p.At.UTC().Format(sqliteTimeFormat),
			p.StatusError, p.At.UTC().Format(sqliteTimeFormat), p.StatusError,
			p.StatusError, p.LastCreated, p.StatusError, p.LastUpdated,
			p.StatusError, p.LastUnchanged, p.StatusError, p.LastComments, p.BindingID,
			p.StartedAt.UTC().Format(sqliteTimeFormat))
		if err != nil {
			return db.IssueSyncStatus{}, fmt.Errorf("record issue sync success: %w", err)
		}
		if affected, err := res.RowsAffected(); err != nil {
			return db.IssueSyncStatus{}, fmt.Errorf("read issue sync success affected rows: %w", err)
		} else if affected == 0 {
			return db.IssueSyncStatus{}, db.ErrIssueSyncAlreadyRunning
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE issue_sync_bindings
			   SET last_cursor_at = ?, updated_at = ?
			 WHERE id = ?`,
			p.CursorAt.UTC().Format(sqliteTimeFormat), db.NextIssueSyncBindingUpdatedAt(binding.UpdatedAt, time.Now()).Format(sqliteTimeFormat), p.BindingID); err != nil {
			return db.IssueSyncStatus{}, fmt.Errorf("advance issue sync cursor: %w", err)
		}
		status, err := issueSyncStatusByBinding(ctx, tx, p.BindingID)
		if err != nil {
			return db.IssueSyncStatus{}, err
		}
		if err := tx.Commit(); err != nil {
			return db.IssueSyncStatus{}, fmt.Errorf("commit issue sync success: %w", err)
		}
		return status, nil
	})
}

// RecordIssueSyncError clears in-flight state and records the latest failure.
func (d *Store) RecordIssueSyncError(ctx context.Context, p db.IssueSyncErrorParams) (db.IssueSyncStatus, error) {
	return retryWrite1(ctx, d, func() (db.IssueSyncStatus, error) {
		tx, err := d.BeginTx(ctx, nil)
		if err != nil {
			return db.IssueSyncStatus{}, fmt.Errorf("begin issue sync error: %w", err)
		}
		defer func() { _ = tx.Rollback() }()

		if _, err := issueSyncBindingByID(ctx, tx, p.BindingID); err != nil {
			return db.IssueSyncStatus{}, err
		}
		res, err := tx.ExecContext(ctx, `
			UPDATE issue_sync_status
			   SET sync_started_at = CASE WHEN ? THEN sync_started_at ELSE NULL END,
			       last_attempt_at = sync_started_at,
			       last_error_at = ?,
			       last_error = ?
			 WHERE binding_id = ?
			   AND sync_started_at = ?`,
			p.RetainClaim, p.At.UTC().Format(sqliteTimeFormat), p.Error, p.BindingID,
			p.StartedAt.UTC().Format(sqliteTimeFormat))
		if err != nil {
			return db.IssueSyncStatus{}, fmt.Errorf("record issue sync error: %w", err)
		}
		if affected, err := res.RowsAffected(); err != nil {
			return db.IssueSyncStatus{}, fmt.Errorf("read issue sync error affected rows: %w", err)
		} else if affected == 0 {
			return db.IssueSyncStatus{}, db.ErrIssueSyncAlreadyRunning
		}
		status, err := issueSyncStatusByBinding(ctx, tx, p.BindingID)
		if err != nil {
			return db.IssueSyncStatus{}, err
		}
		if err := tx.Commit(); err != nil {
			return db.IssueSyncStatus{}, fmt.Errorf("commit issue sync error: %w", err)
		}
		return status, nil
	})
}

// RefreshIssueSyncBinding updates mutable provider display/config metadata.
func (d *Store) RefreshIssueSyncBinding(ctx context.Context, p db.IssueSyncBindingUpdateParams) (db.IssueSyncBinding, error) {
	if strings.TrimSpace(p.DisplayName) == "" || !jsontext.Value(p.Config).IsValid() {
		return db.IssueSyncBinding{}, fmt.Errorf("%w: issue sync binding requires display name and valid config JSON", db.ErrImportValidation)
	}
	return retryWrite1(ctx, d, func() (db.IssueSyncBinding, error) {
		tx, err := d.BeginTx(ctx, nil)
		if err != nil {
			return db.IssueSyncBinding{}, fmt.Errorf("begin issue sync binding refresh: %w", err)
		}
		defer func() { _ = tx.Rollback() }()

		previous, err := issueSyncBindingByID(ctx, tx, p.BindingID)
		if err != nil {
			return db.IssueSyncBinding{}, err
		}
		if p.BindingUpdatedAt != nil && !previous.UpdatedAt.Equal(*p.BindingUpdatedAt) {
			return db.IssueSyncBinding{}, db.ErrIssueSyncBindingChanged
		}
		config, err := db.RefreshIssueSyncConfig(previous, p)
		if err != nil {
			return db.IssueSyncBinding{}, err
		}
		var startedAt any
		if p.StartedAt != nil {
			startedAt = p.StartedAt.UTC().Format(sqliteTimeFormat)
		}
		res, err := tx.ExecContext(ctx, `
			UPDATE issue_sync_bindings
			   SET display_name = ?, config_json = ?,
			       updated_at = ?
			 WHERE id = ?
			 AND (? IS NULL OR (enabled = 1 AND EXISTS (SELECT 1 FROM issue_sync_status WHERE binding_id = issue_sync_bindings.id AND sync_started_at = ?)))`,
			p.DisplayName, string(config), db.NextIssueSyncBindingUpdatedAt(previous.UpdatedAt, time.Now()).Format(sqliteTimeFormat), p.BindingID, startedAt, startedAt)
		if err != nil {
			return db.IssueSyncBinding{}, fmt.Errorf("refresh issue sync binding: %w", err)
		}
		if affected, err := res.RowsAffected(); err != nil {
			return db.IssueSyncBinding{}, fmt.Errorf("read issue sync refresh affected rows: %w", err)
		} else if affected == 0 {
			if p.StartedAt != nil {
				return db.IssueSyncBinding{}, db.ErrIssueSyncAlreadyRunning
			}
			return db.IssueSyncBinding{}, db.ErrNotFound
		}
		binding, err := issueSyncBindingByID(ctx, tx, p.BindingID)
		if err != nil {
			return db.IssueSyncBinding{}, err
		}
		if err := tx.Commit(); err != nil {
			return db.IssueSyncBinding{}, fmt.Errorf("commit issue sync binding refresh: %w", err)
		}
		return binding, nil
	})
}

func validateIssueSyncBindingParams(p db.UpsertIssueSyncBindingParams) error {
	if p.ProjectID <= 0 ||
		strings.TrimSpace(p.Provider) == "" ||
		strings.TrimSpace(p.SourceKey) == "" ||
		strings.TrimSpace(p.RemoteID) == "" ||
		strings.TrimSpace(p.DisplayName) == "" ||
		p.IntervalSeconds <= 0 ||
		!jsontext.Value(p.Config).IsValid() {
		return fmt.Errorf("%w: invalid issue sync binding", db.ErrImportValidation)
	}
	return nil
}

func requireActiveProject(ctx context.Context, q queryer, projectID int64) error {
	var id int64
	err := q.QueryRowContext(ctx, `SELECT id FROM projects WHERE id = ? AND deleted_at IS NULL`, projectID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return db.ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("read issue sync project: %w", err)
	}
	return nil
}

func rejectFederationSpokeIssueSyncProject(ctx context.Context, q queryer, projectID int64) error {
	var id int64
	err := q.QueryRowContext(ctx, `SELECT project_id FROM federation_bindings WHERE project_id = ? AND role = ? AND enabled = 1`,
		projectID, string(db.FederationRoleSpoke)).Scan(&id)
	if err == nil {
		return db.ErrIssueSyncFederationBinding
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	return fmt.Errorf("check issue sync federation binding: %w", err)
}

func rejectIssueSyncedFederationProject(ctx context.Context, q queryer, projectID int64) error {
	var id int64
	err := q.QueryRowContext(ctx, `SELECT project_id FROM issue_sync_bindings WHERE project_id = ? AND enabled = 1`, projectID).Scan(&id)
	if err == nil {
		return db.ErrIssueSyncFederationBinding
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	return fmt.Errorf("check federation issue sync binding: %w", err)
}

func issueSyncBindingByProjectProvider(ctx context.Context, q queryer, projectID int64, provider string) (db.IssueSyncBinding, error) {
	return scanIssueSyncBinding(q.QueryRowContext(ctx, issueSyncBindingSelect+` WHERE b.project_id = ? AND b.provider = ?`, projectID, provider))
}

func issueSyncBindingByID(ctx context.Context, q queryer, bindingID int64) (db.IssueSyncBinding, error) {
	return scanIssueSyncBinding(q.QueryRowContext(ctx, issueSyncBindingSelect+` WHERE b.id = ?`, bindingID))
}

const issueSyncBindingSelect = `SELECT b.id, b.project_id, b.provider, b.source_key,
       b.remote_id, b.display_name, b.config_json, b.enabled, b.interval_seconds, b.last_cursor_at,
       b.created_at, b.updated_at
  FROM issue_sync_bindings b`

func scanIssueSyncBinding(r rowScanner) (db.IssueSyncBinding, error) {
	var (
		binding      db.IssueSyncBinding
		enabled      int
		lastCursorAt sql.NullTime
		config       string
	)
	err := r.Scan(&binding.ID, &binding.ProjectID, &binding.Provider, &binding.SourceKey,
		&binding.RemoteID, &binding.DisplayName, &config,
		&enabled, &binding.IntervalSeconds, &lastCursorAt,
		&binding.CreatedAt, &binding.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return db.IssueSyncBinding{}, db.ErrNotFound
	}
	if err != nil {
		return db.IssueSyncBinding{}, fmt.Errorf("scan issue sync binding: %w", err)
	}
	binding.Config = jsontext.Value(config)
	binding.Enabled = enabled == 1
	if lastCursorAt.Valid {
		binding.LastCursorAt = &lastCursorAt.Time
	}
	return binding, nil
}

func issueSyncStatusByBinding(ctx context.Context, q queryer, bindingID int64) (db.IssueSyncStatus, error) {
	return scanIssueSyncStatus(q.QueryRowContext(ctx, issueSyncStatusSelect+` WHERE binding_id = ?`, bindingID))
}

const issueSyncStatusSelect = `SELECT binding_id, project_id, sync_started_at, last_attempt_at,
       last_success_at, last_error_at, last_error, last_created,
       last_updated, last_unchanged, last_comments
  FROM issue_sync_status`

func scanIssueSyncStatus(r rowScanner) (db.IssueSyncStatus, error) {
	var (
		status      db.IssueSyncStatus
		syncStarted sql.NullTime
		lastAttempt sql.NullTime
		lastSuccess sql.NullTime
		lastErrorAt sql.NullTime
		lastError   sql.NullString
	)
	err := r.Scan(&status.BindingID, &status.ProjectID, &syncStarted, &lastAttempt,
		&lastSuccess, &lastErrorAt, &lastError, &status.LastCreated,
		&status.LastUpdated, &status.LastUnchanged, &status.LastComments)
	if errors.Is(err, sql.ErrNoRows) {
		return db.IssueSyncStatus{}, db.ErrNotFound
	}
	if err != nil {
		return db.IssueSyncStatus{}, fmt.Errorf("scan issue sync status: %w", err)
	}
	if syncStarted.Valid {
		status.SyncStartedAt = &syncStarted.Time
	}
	if lastAttempt.Valid {
		status.LastAttemptAt = &lastAttempt.Time
	}
	if lastSuccess.Valid {
		status.LastSuccessAt = &lastSuccess.Time
	}
	if lastErrorAt.Valid {
		status.LastErrorAt = &lastErrorAt.Time
	}
	if lastError.Valid {
		status.LastError = lastError.String
	}
	return status, nil
}
