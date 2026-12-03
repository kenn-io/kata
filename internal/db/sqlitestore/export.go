package sqlitestore

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"iter"
	"strings"

	"go.kenn.io/kata/internal/db"
)

// streamRows runs query against readQ and yields each row scanned via scan.
// label is the entity name used in query-error and rows.Err wraps ("export
// <label>"); the scan callback is responsible for wrapping its own errors.
// Closing the row set and propagating rows.Err live here so every Export*
// method shares one loop discipline instead of 18 hand-rolled copies.
func streamRows[T any](
	ctx context.Context,
	readQ readQuerier,
	label string,
	query string,
	args []any,
	scan func(*sql.Rows) (T, error),
) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		var zero T
		rows, err := readQ.QueryContext(ctx, query, args...)
		if err != nil {
			yield(zero, fmt.Errorf("export %s: %w", label, err))
			return
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			rec, err := scan(rows)
			if err != nil {
				yield(zero, err)
				return
			}
			if !yield(rec, nil) {
				return
			}
		}
		if err := rows.Err(); err != nil {
			yield(zero, fmt.Errorf("export %s: %w", label, err))
		}
	}
}

// exportScopeClauses builds the standard "project scope + soft-delete" clauses
// for a table alias, mirroring the old issueExportWhere.
func exportScopeClauses(table string, f db.ExportFilter) []string {
	var clauses []string
	if f.ProjectID != nil {
		clauses = append(clauses, table+`.project_id = ?`)
	}
	if !f.IncludeDeleted {
		clauses = append(clauses, table+`.deleted_at IS NULL`)
	}
	return clauses
}

// exportWhere assembles a WHERE clause from exportScopeClauses.
func exportWhere(table string, f db.ExportFilter) string {
	clauses := exportScopeClauses(table, f)
	if len(clauses) == 0 {
		return ""
	}
	return " WHERE " + strings.Join(clauses, " AND ")
}

// exportArgs returns the args for the WHERE clause built by exportWhere.
func exportArgs(f db.ExportFilter) []any {
	if f.ProjectID != nil {
		return []any{*f.ProjectID}
	}
	return nil
}

// withProjectIDFilter appends `WHERE <col> = ?` to query when f scopes by
// project_id, returning the new query and the matching args slice. Used by
// iterators that only support the project filter (no soft-delete logic).
func withProjectIDFilter(query string, f db.ExportFilter, col string) (string, []any) {
	if f.ProjectID == nil {
		return query, nil
	}
	return query + ` WHERE ` + col + ` = ?`, []any{*f.ProjectID}
}

// joinClauses concatenates clauses with " AND " and prefixes " WHERE ".
// Returns "" for an empty slice.
func joinClauses(clauses []string) string {
	if len(clauses) == 0 {
		return ""
	}
	return " WHERE " + strings.Join(clauses, " AND ")
}

// scanError wraps a Scan failure with the canonical "scan <entity>:" prefix.
func scanError(entity string, err error) error {
	return fmt.Errorf("scan %s: %w", entity, err)
}

// invalidJSONErr is the canonical error returned when a stored JSON payload
// fails json.Valid at export time. Preserved from the original exporter; the
// schema CHECK constraints normally prevent this.
func invalidJSONErr(entity string, id int64, field string) error {
	return fmt.Errorf("%s %d %s is invalid JSON", entity, id, field)
}

// ExportMeta streams every meta row ordered by key.
func (d *Store) ExportMeta(ctx context.Context) iter.Seq2[db.MetaKV, error] {
	return streamRows(ctx, d.readQ, "meta",
		`SELECT key, value FROM meta ORDER BY key ASC`, nil,
		func(rows *sql.Rows) (db.MetaKV, error) {
			var rec db.MetaKV
			if err := rows.Scan(&rec.Key, &rec.Value); err != nil {
				return db.MetaKV{}, scanError("meta", err)
			}
			return rec, nil
		})
}

// ExportIssues streams issues ordered by id, scoped and filtered by f.
func (d *Store) ExportIssues(ctx context.Context, f db.ExportFilter) iter.Seq2[db.IssueExport, error] {
	query := `SELECT i.id, i.uid, i.project_id, i.short_id, i.title, i.body,
	                 i.status, i.closed_reason, i.owner, CAST(i.assignment_expires_on AS TEXT), i.priority, i.author,
	                 CAST(i.created_at AS TEXT), CAST(i.updated_at AS TEXT),
	                 CAST(i.closed_at AS TEXT), CAST(i.deleted_at AS TEXT),
	                 i.metadata, i.revision, i.content_revision,
	                 i.recurrence_id, r.uid, i.occurrence_key
	          FROM issues i
	          LEFT JOIN recurrences r ON r.id = i.recurrence_id` +
		exportWhere("i", f) + ` ORDER BY i.id ASC`
	return streamRows(ctx, d.readQ, "issues", query, exportArgs(f),
		func(rows *sql.Rows) (db.IssueExport, error) {
			var rec db.IssueExport
			var metadata string
			if err := rows.Scan(&rec.ID, &rec.UID, &rec.ProjectID, &rec.ShortID, &rec.Title, &rec.Body,
				&rec.Status, &rec.ClosedReason, &rec.Owner, &rec.AssignmentExpiresOn, &rec.Priority, &rec.Author, &rec.CreatedAt,
				&rec.UpdatedAt, &rec.ClosedAt, &rec.DeletedAt, &metadata, &rec.Revision, &rec.ContentRevision,
				&rec.RecurrenceID, &rec.RecurrenceUID, &rec.OccurrenceKey); err != nil {
				return db.IssueExport{}, scanError("issue", err)
			}
			if !jsontext.Value([]byte(metadata)).IsValid() {
				return db.IssueExport{}, invalidJSONErr("issue", rec.ID, "metadata")
			}
			rec.Metadata = jsontext.Value(metadata)
			return rec, nil
		})
}

// ExportRecurrences streams recurrences ordered by id, scoped to f.ProjectID
// when set. Deleted recurrences that are still referenced by a live issue stay
// in live-only exports.
func (d *Store) ExportRecurrences(ctx context.Context, f db.ExportFilter) iter.Seq2[db.RecurrenceExport, error] {
	query := `SELECT id, uid, project_id, rrule, dtstart, timezone,
	                 template_title, template_body, template_owner, template_priority,
	                 template_labels, template_metadata,
	                 next_occurrence_key, last_materialized_uid,
	                 author, revision,
	                 CAST(created_at AS TEXT), CAST(updated_at AS TEXT),
	                 CAST(deleted_at AS TEXT)
	          FROM recurrences`
	var clauses []string
	var args []any
	if f.ProjectID != nil {
		clauses = append(clauses, `project_id = ?`)
		args = append(args, *f.ProjectID)
	}
	if !f.IncludeDeleted {
		clauses = append(clauses, `(deleted_at IS NULL
		                        OR id IN (SELECT DISTINCT recurrence_id FROM issues
		                                   WHERE recurrence_id IS NOT NULL
		                                     AND deleted_at IS NULL))`)
	}
	query += joinClauses(clauses) + ` ORDER BY id ASC`
	return streamRows(ctx, d.readQ, "recurrences", query, args,
		func(rows *sql.Rows) (db.RecurrenceExport, error) {
			var rec db.RecurrenceExport
			var labels, metadata string
			if err := rows.Scan(&rec.ID, &rec.UID, &rec.ProjectID, &rec.RRule, &rec.DTStart,
				&rec.Timezone, &rec.TemplateTitle, &rec.TemplateBody,
				&rec.TemplateOwner, &rec.TemplatePriority,
				&labels, &metadata,
				&rec.NextOccurrenceKey, &rec.LastMaterializedUID,
				&rec.Author, &rec.Revision,
				&rec.CreatedAt, &rec.UpdatedAt, &rec.DeletedAt); err != nil {
				return db.RecurrenceExport{}, scanError("recurrence", err)
			}
			if !jsontext.Value([]byte(labels)).IsValid() {
				return db.RecurrenceExport{}, invalidJSONErr("recurrence", rec.ID, "template_labels")
			}
			if !jsontext.Value([]byte(metadata)).IsValid() {
				return db.RecurrenceExport{}, invalidJSONErr("recurrence", rec.ID, "template_metadata")
			}
			rec.TemplateLabels = jsontext.Value(labels)
			rec.TemplateMetadata = jsontext.Value(metadata)
			return rec, nil
		})
}

// ExportLinks streams links ordered by id. Links are project-independent edges
// (storage v16), so a scoped export (f.ProjectID set) includes any link that
// touches the project on either endpoint. Soft-deleted endpoints (either side)
// drop the link unless IncludeDeleted is true.
func (d *Store) ExportLinks(ctx context.Context, f db.ExportFilter) iter.Seq2[db.LinkExport, error] {
	query := `SELECT links.id, links.from_issue_id, links.from_issue_uid,
	                 links.to_issue_id, links.to_issue_uid,
	                 links.type, links.author, CAST(links.created_at AS TEXT)
	          FROM links
	          JOIN issues AS from_issues ON from_issues.id = links.from_issue_id
	          JOIN issues AS to_issues ON to_issues.id = links.to_issue_id`
	var clauses []string
	var args []any
	if f.ProjectID != nil {
		clauses = append(clauses, `(from_issues.project_id = ? OR to_issues.project_id = ?)`)
		args = append(args, *f.ProjectID, *f.ProjectID)
	}
	if !f.IncludeDeleted {
		clauses = append(clauses, `from_issues.deleted_at IS NULL`, `to_issues.deleted_at IS NULL`)
	}
	query += joinClauses(clauses) + ` ORDER BY links.id ASC`
	return streamRows(ctx, d.readQ, "links", query, args,
		func(rows *sql.Rows) (db.LinkExport, error) {
			var rec db.LinkExport
			if err := rows.Scan(&rec.ID, &rec.FromIssueID, &rec.FromIssueUID,
				&rec.ToIssueID, &rec.ToIssueUID, &rec.Type, &rec.Author, &rec.CreatedAt); err != nil {
				return db.LinkExport{}, scanError("link", err)
			}
			return rec, nil
		})
}

// ExportProjectAliases streams aliases ordered by id, scoped to f.ProjectID
// when set. There is no soft-delete clause.
func (d *Store) ExportProjectAliases(ctx context.Context, f db.ExportFilter) iter.Seq2[db.AliasExport, error] {
	query := `SELECT id, project_id, alias_identity, alias_kind,
	                 CAST(created_at AS TEXT)
	          FROM project_aliases`
	query, args := withProjectIDFilter(query, f, "project_id")
	query += ` ORDER BY id ASC`
	return streamRows(ctx, d.readQ, "project_aliases", query, args,
		func(rows *sql.Rows) (db.AliasExport, error) {
			var rec db.AliasExport
			if err := rows.Scan(&rec.ID, &rec.ProjectID, &rec.AliasIdentity, &rec.AliasKind,
				&rec.CreatedAt); err != nil {
				return db.AliasExport{}, scanError("project_alias", err)
			}
			return rec, nil
		})
}

// ExportIssueSyncBindings streams issue_sync_bindings ordered by id, scoped
// to f.ProjectID when set.
func (d *Store) ExportIssueSyncBindings(ctx context.Context, f db.ExportFilter) iter.Seq2[db.IssueSyncBindingExport, error] {
	query := `SELECT id, project_id, provider, source_key, remote_id,
	                 display_name, config_json, enabled, interval_seconds,
	                 CAST(last_cursor_at AS TEXT),
	                 CAST(created_at AS TEXT), CAST(updated_at AS TEXT)
	          FROM issue_sync_bindings`
	query, args := withProjectIDFilter(query, f, "project_id")
	query += ` ORDER BY id ASC`
	return streamRows(ctx, d.readQ, "issue_sync_bindings", query, args,
		func(rows *sql.Rows) (db.IssueSyncBindingExport, error) {
			var rec db.IssueSyncBindingExport
			var enabled int
			var config string
			if err := rows.Scan(&rec.ID, &rec.ProjectID, &rec.Provider, &rec.SourceKey,
				&rec.RemoteID, &rec.DisplayName, &config, &enabled, &rec.IntervalSeconds,
				&rec.LastCursorAt, &rec.CreatedAt, &rec.UpdatedAt); err != nil {
				return db.IssueSyncBindingExport{}, scanError("issue_sync_binding", err)
			}
			rec.Config = jsontext.Value(config)
			rec.Enabled = enabled == 1
			return rec, nil
		})
}

// ExportIssueSyncStatus streams issue_sync_status rows ordered by binding_id,
// scoped to f.ProjectID when set.
func (d *Store) ExportIssueSyncStatus(ctx context.Context, f db.ExportFilter) iter.Seq2[db.IssueSyncStatusExport, error] {
	query := `SELECT binding_id, project_id,
	                 CAST(sync_started_at AS TEXT), CAST(last_attempt_at AS TEXT),
	                 CAST(last_success_at AS TEXT), CAST(last_error_at AS TEXT),
	                 last_error, last_created, last_updated, last_unchanged,
	                 last_comments
	            FROM issue_sync_status`
	query, args := withProjectIDFilter(query, f, "project_id")
	query += ` ORDER BY binding_id ASC`
	return streamRows(ctx, d.readQ, "issue_sync_status", query, args,
		func(rows *sql.Rows) (db.IssueSyncStatusExport, error) {
			var rec db.IssueSyncStatusExport
			if err := rows.Scan(&rec.BindingID, &rec.ProjectID, &rec.SyncStartedAt,
				&rec.LastAttemptAt, &rec.LastSuccessAt, &rec.LastErrorAt,
				&rec.LastError, &rec.LastCreated, &rec.LastUpdated,
				&rec.LastUnchanged, &rec.LastComments); err != nil {
				return db.IssueSyncStatusExport{}, scanError("issue_sync_status", err)
			}
			return rec, nil
		})
}

// ExportComments streams comments ordered by id, scoped via the parent issue
// (project + soft-delete rides on issues).
func (d *Store) ExportComments(ctx context.Context, f db.ExportFilter) iter.Seq2[db.CommentExport, error] {
	return func(yield func(db.CommentExport, error) bool) {
		var zero db.CommentExport
		const batchSize = 128
		filterWhere := exportWhere("issues", f)
		maximumRows, err := d.readQ.QueryContext(ctx, `SELECT comments.issue_id, MAX(comments.id)
		          FROM comments JOIN issues ON issues.id = comments.issue_id`+filterWhere+`
		          GROUP BY comments.issue_id`, exportArgs(f)...)
		if err != nil {
			yield(zero, fmt.Errorf("export comments: %w", err))
			return
		}
		maximumIDByIssue := make(map[int64]int64)
		for maximumRows.Next() {
			var issueID, maximumID int64
			if err := maximumRows.Scan(&issueID, &maximumID); err != nil {
				_ = maximumRows.Close()
				yield(zero, scanError("comment issue", err))
				return
			}
			maximumIDByIssue[issueID] = maximumID
		}
		if err := maximumRows.Err(); err != nil {
			_ = maximumRows.Close()
			yield(zero, fmt.Errorf("export comments: %w", err))
			return
		}
		_ = maximumRows.Close()

		displayByIssue := make(map[int64]map[string]string)
		var lastID int64
		hasLastID := false
		for {
			where := filterWhere
			args := exportArgs(f)
			if hasLastID {
				if where == "" {
					where = " WHERE comments.id > ?"
				} else {
					where += " AND comments.id > ?"
				}
				args = append(args, lastID)
			}
			args = append(args, batchSize)
			rows, err := d.readQ.QueryContext(ctx, `SELECT comments.id, comments.uid, comments.issue_id, comments.author, comments.body,
			       CAST(comments.created_at AS TEXT), comments.teammate, comments.reply_to_uid, comments.reply_kind, CAST(comments.edited_at AS TEXT)
		          FROM comments JOIN issues ON issues.id = comments.issue_id`+where+` ORDER BY comments.id ASC LIMIT ?`, args...)
			if err != nil {
				yield(zero, fmt.Errorf("export comments: %w", err))
				return
			}
			records := make([]db.CommentExport, 0, batchSize)
			for rows.Next() {
				var record db.CommentExport
				var teammate, replyTo, replyKind, editedAt sql.NullString
				if err := rows.Scan(&record.ID, &record.UID, &record.IssueID, &record.Author,
					&record.Body, &record.CreatedAt, &teammate, &replyTo, &replyKind, &editedAt); err != nil {
					_ = rows.Close()
					yield(zero, scanError("comment", err))
					return
				}
				record.Teammate = teammate.String
				record.ReplyToUID, record.ReplyKind, record.EditedAt = replyTo.String, replyKind.String, editedAt.String
				records = append(records, record)
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				yield(zero, fmt.Errorf("export comments: %w", err))
				return
			}
			_ = rows.Close()

			for i := range records {
				display, ok := displayByIssue[records[i].IssueID]
				if !ok {
					display, err = db.CommentDisplayContributions(ctx, d.readQ.QueryContext, records[i].IssueID, func(int) string { return "?" }, db.CommentDisplaySQLite)
					if err != nil {
						yield(zero, fmt.Errorf("export comments: comment issue %d display: %w", records[i].IssueID, err))
						return
					}
					displayByIssue[records[i].IssueID] = display
				}
				value, ok := display[db.CommentLookupKey(records[i].UID)]
				if !ok {
					value = db.CommentDisplayContribution(nil, records[i].Teammate)
				}
				records[i].AttributedTeammate = &value
			}
			for i := range records {
				if !yield(records[i], nil) {
					return
				}
				lastID = records[i].ID
				hasLastID = true
				if maximumIDByIssue[records[i].IssueID] == lastID {
					delete(displayByIssue, records[i].IssueID)
				}
			}
			if len(records) < batchSize {
				return
			}
		}
	}
}

// ExportIssueLabels streams labels ordered by (issue_id, label), scoped via
// the parent issue.
func (d *Store) ExportIssueLabels(ctx context.Context, f db.ExportFilter) iter.Seq2[db.IssueLabelExport, error] {
	query := `SELECT issue_labels.issue_id, issue_labels.label, issue_labels.author, CAST(issue_labels.created_at AS TEXT)
	          FROM issue_labels
	          JOIN issues ON issues.id = issue_labels.issue_id` +
		exportWhere("issues", f) + ` ORDER BY issue_labels.issue_id ASC, issue_labels.label ASC`
	return streamRows(ctx, d.readQ, "issue_labels", query, exportArgs(f),
		func(rows *sql.Rows) (db.IssueLabelExport, error) {
			var rec db.IssueLabelExport
			if err := rows.Scan(&rec.IssueID, &rec.Label, &rec.Author, &rec.CreatedAt); err != nil {
				return db.IssueLabelExport{}, scanError("issue_label", err)
			}
			return rec, nil
		})
}

// ExportImportMappings streams import_mappings ordered by id, scoped to
// f.ProjectID when set. Soft-deleted mappings (via the underlying issue/link)
// drop unless IncludeDeleted is true.
func (d *Store) ExportImportMappings(ctx context.Context, f db.ExportFilter) iter.Seq2[db.ImportMappingExport, error] {
	query := `SELECT id, source, external_id, object_type, project_id, issue_id, comment_id, link_id, label,
	                 CAST(source_updated_at AS TEXT), CAST(imported_at AS TEXT), observed_status, CAST(observed_status_at AS TEXT), pending_event_uid, remote_locator
	          FROM import_mappings`
	var clauses []string
	var args []any
	if f.ProjectID != nil {
		clauses = append(clauses, `project_id = ?`)
		args = append(args, *f.ProjectID)
	}
	if !f.IncludeDeleted {
		clauses = append(clauses,
			`(object_type NOT IN ('issue', 'comment', 'label') OR EXISTS (SELECT 1 FROM issues WHERE issues.id = import_mappings.issue_id AND issues.deleted_at IS NULL))`,
			`(object_type != 'link' OR EXISTS (
				SELECT 1
				FROM links
				JOIN issues AS from_issues ON from_issues.id = links.from_issue_id
				JOIN issues AS to_issues ON to_issues.id = links.to_issue_id
				WHERE links.id = import_mappings.link_id
				  AND from_issues.deleted_at IS NULL
				  AND to_issues.deleted_at IS NULL
			))`,
		)
	}
	query += joinClauses(clauses) + ` ORDER BY id ASC`
	return streamRows(ctx, d.readQ, "import_mappings", query, args,
		func(rows *sql.Rows) (db.ImportMappingExport, error) {
			var rec db.ImportMappingExport
			if err := rows.Scan(&rec.ID, &rec.Source, &rec.ExternalID, &rec.ObjectType, &rec.ProjectID,
				&rec.IssueID, &rec.CommentID, &rec.LinkID, &rec.Label, &rec.SourceUpdatedAt, &rec.ImportedAt, &rec.ObservedStatus, &rec.ObservedStatusAt, &rec.PendingEventUID, &rec.RemoteLocator); err != nil {
				return db.ImportMappingExport{}, scanError("import_mapping", err)
			}
			return db.NormalizeIssueStatusExport(rec)
		})
}

// ExportExternalFieldMappings streams global mapping revisions. A project
// export carries active mappings for connector instances bound in that project
// plus historical mappings referenced by its field state; a full export retains
// all mapping history.
func (d *Store) ExportExternalFieldMappings(ctx context.Context, f db.ExportFilter) iter.Seq2[db.ExternalFieldMappingExport, error] {
	query := `SELECT m.connector_instance, m.kata_field, m.external_field_id,
	                 m.external_field_name, m.accepted_kinds_json, m.nullable,
	                 m.writable, m.schema_revision, m.active,
	                 m.created_at, m.updated_at
	          FROM external_field_mappings m`
	var args []any
	if f.ProjectID != nil {
		query += ` WHERE (m.active = 1 AND EXISTS (
			SELECT 1 FROM external_root_bindings b
			JOIN issues i ON i.id = b.issue_id
			WHERE b.connector_instance = m.connector_instance AND b.project_id = ?`
		args = append(args, *f.ProjectID)
		if !f.IncludeDeleted {
			query += ` AND i.deleted_at IS NULL`
		}
		query += `)) OR EXISTS (
			SELECT 1 FROM external_field_states s
			JOIN external_root_bindings b ON b.id = s.binding_id
			JOIN issues i ON i.id = b.issue_id
			WHERE s.mapping_id = m.id AND b.project_id = ?`
		args = append(args, *f.ProjectID)
		if !f.IncludeDeleted {
			query += ` AND i.deleted_at IS NULL`
		}
		query += `)`
	}
	query += ` ORDER BY m.id ASC`
	return streamRows(ctx, d.readQ, "external_field_mappings", query, args,
		func(rows *sql.Rows) (db.ExternalFieldMappingExport, error) {
			var rec db.ExternalFieldMappingExport
			var accepted string
			var nullable, writable, active int
			if err := rows.Scan(&rec.ConnectorInstance, &rec.KataField, &rec.ExternalFieldID,
				&rec.ExternalFieldName, &accepted, &nullable, &writable,
				&rec.SchemaRevision, &active, &rec.CreatedAt, &rec.UpdatedAt); err != nil {
				return db.ExternalFieldMappingExport{}, scanError("external_field_mapping", err)
			}
			if err := json.Unmarshal([]byte(accepted), &rec.AcceptedKinds); err != nil {
				return db.ExternalFieldMappingExport{}, fmt.Errorf("external field mapping accepted kinds: %w", err)
			}
			rec.Nullable, rec.Writable, rec.Active = nullable != 0, writable != 0, active != 0
			return rec, nil
		})
}

// ExportExternalRootBindings streams portable binding state without live
// claim coordination or connector process configuration.
func (d *Store) ExportExternalRootBindings(ctx context.Context, f db.ExportFilter) iter.Seq2[db.ExternalRootBindingExport, error] {
	query := `SELECT b.uid, p.uid, i.uid, rm.source, rm.external_id,
	                 b.connector_instance, b.external_root_key, b.external_account_key,
	                 b.active, b.enabled, b.receive_comments, b.publish_comments,
	                 b.complete_external, b.paused_reason, b.last_external_state,
	                 b.last_external_revision, b.receive_comments_after,
	                 b.publish_comments_after, b.pending_comment_uid,
	                 b.pending_comment_started_at, b.last_attempt_at, b.last_success_at,
	                 b.last_error_at, b.last_error, b.consecutive_failures,
	                 b.next_attempt_at, b.created_at, b.updated_at, b.unbound_at
	          FROM external_root_bindings b
	          JOIN projects p ON p.id = b.project_id
	          JOIN issues i ON i.id = b.issue_id
	          JOIN import_mappings rm ON rm.id = b.root_mapping_id`
	var clauses []string
	var args []any
	if f.ProjectID != nil {
		clauses = append(clauses, `b.project_id = ?`)
		args = append(args, *f.ProjectID)
	}
	if !f.IncludeDeleted {
		clauses = append(clauses, `i.deleted_at IS NULL`)
	}
	query += joinClauses(clauses) + ` ORDER BY b.id ASC`
	return streamRows(ctx, d.readQ, "external_root_bindings", query, args,
		func(rows *sql.Rows) (db.ExternalRootBindingExport, error) {
			var rec db.ExternalRootBindingExport
			var active, enabled, receive, publish, complete int
			if err := rows.Scan(&rec.UID, &rec.ProjectUID, &rec.IssueUID,
				&rec.RootMappingSource, &rec.RootMappingExternalID,
				&rec.ConnectorInstance, &rec.ExternalRootKey, &rec.ExternalAccountKey,
				&active, &enabled, &receive, &publish, &complete, &rec.PausedReason,
				&rec.LastExternalState, &rec.LastExternalRevision,
				&rec.ReceiveCommentsAfter, &rec.PublishCommentsAfter,
				&rec.PendingCommentUID, &rec.PendingCommentStartedAt,
				&rec.LastAttemptAt, &rec.LastSuccessAt, &rec.LastErrorAt, &rec.LastError,
				&rec.ConsecutiveFailures, &rec.NextAttemptAt, &rec.CreatedAt,
				&rec.UpdatedAt, &rec.UnboundAt); err != nil {
				return db.ExternalRootBindingExport{}, scanError("external_root_binding", err)
			}
			rec.Active, rec.Enabled = active != 0, enabled != 0
			rec.ReceiveComments, rec.PublishComments = receive != 0, publish != 0
			rec.CompleteExternal = complete != 0
			return rec, nil
		})
}

// ExportExternalFieldStates streams merge baselines and conflicts using the
// stable binding UID and mapping descriptor identity.
func (d *Store) ExportExternalFieldStates(ctx context.Context, f db.ExportFilter) iter.Seq2[db.ExternalFieldStateExport, error] {
	query := `SELECT b.uid, m.connector_instance, m.kata_field,
	                 m.external_field_id, m.schema_revision, m.created_at,
	                 s.baseline_json, s.conflict_kata, s.conflict_external,
	                 s.conflicted, s.conflict_at, s.updated_at
	          FROM external_field_states s
	          JOIN external_root_bindings b ON b.id = s.binding_id
	          JOIN external_field_mappings m ON m.id = s.mapping_id
	          JOIN issues i ON i.id = b.issue_id`
	var clauses []string
	var args []any
	if f.ProjectID != nil {
		clauses = append(clauses, `b.project_id = ?`)
		args = append(args, *f.ProjectID)
	}
	if !f.IncludeDeleted {
		clauses = append(clauses, `i.deleted_at IS NULL`)
	}
	query += joinClauses(clauses) + ` ORDER BY b.id ASC, m.id ASC`
	return streamRows(ctx, d.readQ, "external_field_states", query, args,
		func(rows *sql.Rows) (db.ExternalFieldStateExport, error) {
			var rec db.ExternalFieldStateExport
			var baseline, conflictKata, conflictExternal sql.NullString
			var conflicted int
			if err := rows.Scan(&rec.BindingUID, &rec.MappingConnectorInstance,
				&rec.MappingKataField, &rec.MappingExternalFieldID,
				&rec.MappingSchemaRevision, &rec.MappingCreatedAt,
				&baseline, &conflictKata, &conflictExternal, &conflicted,
				&rec.ConflictAt, &rec.UpdatedAt); err != nil {
				return db.ExternalFieldStateExport{}, scanError("external_field_state", err)
			}
			if baseline.Valid {
				rec.Baseline = jsontext.Value(baseline.String)
			}
			if conflictKata.Valid {
				rec.ConflictKata = jsontext.Value(conflictKata.String)
			}
			if conflictExternal.Valid {
				rec.ConflictExternal = jsontext.Value(conflictExternal.String)
			}
			rec.Conflicted = conflicted != 0
			return rec, nil
		})
}

// ExportFederationBindings streams federation_bindings ordered by project_id,
// scoped to f.ProjectID when set.
func (d *Store) ExportFederationBindings(ctx context.Context, f db.ExportFilter) iter.Seq2[db.FederationBindingExport, error] {
	query := `SELECT project_id, role, hub_url, hub_project_id, hub_project_uid,
	                 replay_horizon_event_id, pull_cursor_event_id, push_enabled,
	                 push_cursor_event_id, bound_actor, allow_insecure, enabled,
	                 CAST(created_at AS TEXT), CAST(updated_at AS TEXT),
	                 CAST(last_sync_at AS TEXT), relay_config
	          FROM federation_bindings`
	query, args := withProjectIDFilter(query, f, "project_id")
	query += ` ORDER BY project_id ASC`
	return streamRows(ctx, d.readQ, "federation_bindings", query, args,
		func(rows *sql.Rows) (db.FederationBindingExport, error) {
			var rec db.FederationBindingExport
			var relayConfig *string
			var enabled, pushEnabled, allowInsecure int
			if err := rows.Scan(&rec.ProjectID, &rec.Role, &rec.HubURL, &rec.HubProjectID,
				&rec.HubProjectUID, &rec.ReplayHorizonEventID, &rec.PullCursorEventID,
				&pushEnabled, &rec.PushCursorEventID, &rec.Actor, &allowInsecure, &enabled,
				&rec.CreatedAt, &rec.UpdatedAt, &rec.LastSyncAt, &relayConfig); err != nil {
				return db.FederationBindingExport{}, scanError("federation_binding", err)
			}
			var err error
			rec.RelayConfig, err = db.DecodeRelayBindingConfig(relayConfig)
			if err != nil {
				return db.FederationBindingExport{}, err
			}
			if f.ProjectID != nil {
				rec.RelayConfig = nil
			}
			rec.PushEnabled = pushEnabled == 1
			rec.AllowInsecure = allowInsecure == 1
			rec.Enabled = enabled == 1
			return rec, nil
		})
}

// ExportFederationSyncStatus streams federation_sync_status ordered by project_id.
func (d *Store) ExportFederationSyncStatus(ctx context.Context, f db.ExportFilter) iter.Seq2[db.FederationSyncStatusExport, error] {
	query := `SELECT project_id,
	                 CAST(last_pull_started_at AS TEXT), CAST(last_pull_success_at AS TEXT),
	                 CAST(last_push_started_at AS TEXT), CAST(last_push_success_at AS TEXT),
	                 CAST(last_error_at AS TEXT), last_error, CAST(last_reset_at AS TEXT)
	            FROM federation_sync_status`
	query, args := withProjectIDFilter(query, f, "project_id")
	query += ` ORDER BY project_id ASC`
	return streamRows(ctx, d.readQ, "federation_sync_status", query, args,
		func(rows *sql.Rows) (db.FederationSyncStatusExport, error) {
			var rec db.FederationSyncStatusExport
			if err := rows.Scan(&rec.ProjectID, &rec.LastPullStartedAt, &rec.LastPullSuccessAt,
				&rec.LastPushStartedAt, &rec.LastPushSuccessAt, &rec.LastErrorAt,
				&rec.LastError, &rec.LastResetAt); err != nil {
				return db.FederationSyncStatusExport{}, scanError("federation_sync_status", err)
			}
			return rec, nil
		})
}

// ExportFederationQuarantine streams federation_quarantine rows ordered by id.
func (d *Store) ExportFederationQuarantine(ctx context.Context, f db.ExportFilter) iter.Seq2[db.FederationQuarantineExport, error] {
	query := `SELECT id, project_id, direction, first_event_id, last_event_id,
	                 event_uids, error, CAST(created_at AS TEXT),
	                 CAST(skipped_at AS TEXT), skipped_by, skip_reason
	            FROM federation_quarantine`
	query, args := withProjectIDFilter(query, f, "project_id")
	query += ` ORDER BY id ASC`
	return streamRows(ctx, d.readQ, "federation_quarantine", query, args,
		func(rows *sql.Rows) (db.FederationQuarantineExport, error) {
			var rec db.FederationQuarantineExport
			var eventUIDs string
			if err := rows.Scan(&rec.ID, &rec.ProjectID, &rec.Direction, &rec.FirstEventID,
				&rec.LastEventID, &eventUIDs, &rec.Error, &rec.CreatedAt,
				&rec.SkippedAt, &rec.SkippedBy, &rec.SkipReason); err != nil {
				return db.FederationQuarantineExport{}, scanError("federation_quarantine", err)
			}
			if !jsontext.Value([]byte(eventUIDs)).IsValid() {
				return db.FederationQuarantineExport{}, fmt.Errorf("federation quarantine %d event_uids is invalid JSON", rec.ID)
			}
			rec.EventUIDs = jsontext.Value(eventUIDs)
			return rec, nil
		})
}

// ExportFederationEnrollments streams federation_enrollments rows ordered by id.
func (d *Store) ExportFederationEnrollments(ctx context.Context, f db.ExportFilter) iter.Seq2[db.FederationEnrollmentExport, error] {
	query := `SELECT id, token_hash, spoke_instance_uid, project_id, capabilities, bound_actor,
	                 allow_adoption_snapshot_authors,
	                 adoption_baseline_open, adoption_baseline_next_source_event_id,
	                 adoption_baseline_end_source_event_id,
	                 CAST(created_at AS TEXT), CAST(updated_at AS TEXT), CAST(revoked_at AS TEXT),relay_binding_uid,relay_protocol_version,parent_token_id,relay_reset_epoch,relay_serve_downstream
	          FROM federation_enrollments`
	query, args := withProjectIDFilter(query, f, "project_id")
	if f.ProjectID != nil {
		query += ` AND relay_protocol_version=0 AND parent_token_id IS NULL AND relay_binding_uid IS NULL`
	}
	query += ` ORDER BY id ASC`
	return streamRows(ctx, d.readQ, "federation_enrollments", query, args,
		func(rows *sql.Rows) (db.FederationEnrollmentExport, error) {
			var rec db.FederationEnrollmentExport
			var allow int
			var baselineOpen, serveDownstream int
			if err := rows.Scan(&rec.ID, &rec.TokenHash, &rec.SpokeInstanceUID, &rec.ProjectID,
				&rec.Capabilities, &rec.Actor, &allow, &baselineOpen,
				&rec.AdoptionBaselineNextSourceEventID, &rec.AdoptionBaselineEndSourceEventID,
				&rec.CreatedAt, &rec.UpdatedAt, &rec.RevokedAt, &rec.RelayBindingUID, &rec.RelayProtocolVersion, &rec.ParentTokenID, &rec.RelayResetEpoch, &serveDownstream); err != nil {
				return db.FederationEnrollmentExport{}, scanError("federation_enrollment", err)
			}
			rec.AllowAdoptionSnapshotAuthors = allow != 0
			rec.AdoptionBaselineOpen = baselineOpen != 0
			rec.RelayServeDownstream = serveDownstream != 0
			return rec, nil
		})
}

// ExportIssueClaims streams issue_claims rows ordered by id, scoped via the
// parent issue (project + soft-delete rides on issues).
func (d *Store) ExportIssueClaims(ctx context.Context, f db.ExportFilter) iter.Seq2[db.IssueClaimExport, error] {
	query := `SELECT issue_claims.id, issue_claims.claim_uid, issue_claims.project_id,
	                 issue_claims.issue_id, issue_claims.issue_uid, issue_claims.holder,
	                 issue_claims.holder_instance_uid, issue_claims.client_kind,
	                 issue_claims.purpose, issue_claims.claim_kind,
	                 CAST(issue_claims.acquired_at AS TEXT),
	                 CAST(issue_claims.expires_at AS TEXT),
	                 CAST(issue_claims.released_at AS TEXT),
	                 issue_claims.release_reason, issue_claims.revision,
	                 CAST(issue_claims.updated_at AS TEXT)
	          FROM issue_claims
	          JOIN issues ON issues.id = issue_claims.issue_id` +
		exportWhere("issues", f) + ` ORDER BY issue_claims.id ASC`
	return streamRows(ctx, d.readQ, "issue_claims", query, exportArgs(f),
		func(rows *sql.Rows) (db.IssueClaimExport, error) {
			var rec db.IssueClaimExport
			if err := rows.Scan(&rec.ID, &rec.ClaimUID, &rec.ProjectID, &rec.IssueID,
				&rec.IssueUID, &rec.Holder, &rec.HolderInstanceUID, &rec.ClientKind,
				&rec.Purpose, &rec.ClaimKind, &rec.AcquiredAt, &rec.ExpiresAt,
				&rec.ReleasedAt, &rec.ReleaseReason, &rec.Revision, &rec.UpdatedAt); err != nil {
				return db.IssueClaimExport{}, scanError("issue_claim", err)
			}
			return rec, nil
		})
}

// ExportPendingClaimRequests streams pending_claim_requests rows ordered by id,
// scoped via the parent issue.
func (d *Store) ExportPendingClaimRequests(ctx context.Context, f db.ExportFilter) iter.Seq2[db.PendingClaimRequestExport, error] {
	query := `SELECT pending_claim_requests.id, pending_claim_requests.request_uid,
	                 pending_claim_requests.project_id, pending_claim_requests.issue_id,
	                 pending_claim_requests.issue_uid, pending_claim_requests.holder,
	                 pending_claim_requests.holder_instance_uid, pending_claim_requests.client_kind,
	                 pending_claim_requests.claim_kind, pending_claim_requests.ttl_seconds,
	                 pending_claim_requests.purpose,
	                 CAST(pending_claim_requests.requested_at AS TEXT),
	                 CAST(pending_claim_requests.last_attempt_at AS TEXT),
	                 pending_claim_requests.last_error,
	                 CAST(pending_claim_requests.rejected_at AS TEXT),
	                 CAST(pending_claim_requests.resolved_at AS TEXT)
	          FROM pending_claim_requests
	          JOIN issues ON issues.id = pending_claim_requests.issue_id` +
		exportWhere("issues", f) + ` ORDER BY pending_claim_requests.id ASC`
	return streamRows(ctx, d.readQ, "pending_claim_requests", query, exportArgs(f),
		func(rows *sql.Rows) (db.PendingClaimRequestExport, error) {
			var rec db.PendingClaimRequestExport
			if err := rows.Scan(&rec.ID, &rec.RequestUID, &rec.ProjectID, &rec.IssueID,
				&rec.IssueUID, &rec.Holder, &rec.HolderInstanceUID, &rec.ClientKind,
				&rec.ClaimKind, &rec.TTLSeconds, &rec.Purpose, &rec.RequestedAt, &rec.LastAttemptAt, &rec.LastError,
				&rec.RejectedAt, &rec.ResolvedAt); err != nil {
				return db.PendingClaimRequestExport{}, scanError("pending_claim_request", err)
			}
			return rec, nil
		})
}

// ExportSequences streams sqlite_sequence rows ordered by name. SQLite-only.
func (d *Store) ExportSequences(ctx context.Context) iter.Seq2[db.SequenceExport, error] {
	return streamRows(ctx, d.readQ, "sqlite_sequence",
		`SELECT name, seq FROM sqlite_sequence ORDER BY name ASC`, nil,
		func(rows *sql.Rows) (db.SequenceExport, error) {
			var rec db.SequenceExport
			if err := rows.Scan(&rec.Name, &rec.Seq); err != nil {
				return db.SequenceExport{}, scanError("sqlite_sequence", err)
			}
			return rec, nil
		})
}

// ExportPurgeLog streams purge_log rows ordered by id, scoped to f.ProjectID
// when set. There is no soft-delete clause on purge_log.
func (d *Store) ExportPurgeLog(ctx context.Context, f db.ExportFilter) iter.Seq2[db.PurgeLogExport, error] {
	query := `SELECT purge_log.id, purge_log.uid, purge_log.origin_instance_uid, purge_log.project_id, purged_issue_id, issue_uid, project_uid,
	                 purge_log.project_name, short_id, issue_title,
	                 issue_author, comment_count, link_count, label_count, event_count,
	                 events_deleted_min_id, events_deleted_max_id, purge_reset_after_event_id,
	                 actor, reason, CAST(purged_at AS TEXT)
	          FROM purge_log`
	query, args := withProjectIDFilter(query, f, "purge_log.project_id")
	query += ` ORDER BY purge_log.id ASC`
	return streamRows(ctx, d.readQ, "purge_log", query, args,
		func(rows *sql.Rows) (db.PurgeLogExport, error) {
			var rec db.PurgeLogExport
			if err := rows.Scan(&rec.ID, &rec.UID, &rec.OriginInstanceUID, &rec.ProjectID, &rec.PurgedIssueID, &rec.IssueUID,
				&rec.ProjectUID, &rec.ProjectName, &rec.ShortID, &rec.IssueTitle, &rec.IssueAuthor, &rec.CommentCount,
				&rec.LinkCount, &rec.LabelCount, &rec.EventCount, &rec.EventsDeletedMinID,
				&rec.EventsDeletedMaxID, &rec.PurgeResetAfterEventID, &rec.Actor, &rec.Reason,
				&rec.PurgedAt); err != nil {
				return db.PurgeLogExport{}, scanError("purge_log", err)
			}
			return rec, nil
		})
}

// ExportProjectPurgeLog streams project_purge_log rows ordered by id, scoped to
// f.ProjectID when set. There is no soft-delete clause on project_purge_log.
func (d *Store) ExportProjectPurgeLog(ctx context.Context, f db.ExportFilter) iter.Seq2[db.ProjectPurgeLogExport, error] {
	query := `SELECT project_purge_log.id, project_purge_log.uid, project_purge_log.origin_instance_uid,
	                 project_purge_log.project_id, project_uid, project_purge_log.project_name,
	                 issue_count, event_count, alias_count, comment_count, link_count, label_count,
	                 claim_count, pending_claim_request_count,
	                 events_deleted_min_id, events_deleted_max_id, purge_reset_after_event_id,
	                 actor, reason, CAST(purged_at AS TEXT)
	          FROM project_purge_log`
	query, args := withProjectIDFilter(query, f, "project_purge_log.project_id")
	query += ` ORDER BY project_purge_log.id ASC`
	return streamRows(ctx, d.readQ, "project_purge_log", query, args,
		func(rows *sql.Rows) (db.ProjectPurgeLogExport, error) {
			var rec db.ProjectPurgeLogExport
			if err := rows.Scan(&rec.ID, &rec.UID, &rec.OriginInstanceUID, &rec.ProjectID,
				&rec.ProjectUID, &rec.ProjectName, &rec.IssueCount, &rec.EventCount, &rec.AliasCount,
				&rec.CommentCount, &rec.LinkCount, &rec.LabelCount, &rec.ClaimCount, &rec.PendingClaimRequestCount,
				&rec.EventsDeletedMinID, &rec.EventsDeletedMaxID, &rec.PurgeResetAfterEventID,
				&rec.Actor, &rec.Reason, &rec.PurgedAt); err != nil {
				return db.ProjectPurgeLogExport{}, scanError("project_purge_log", err)
			}
			return rec, nil
		})
}

// ExportEvents streams events ordered by id, reproducing the orphan filter and
// related-id scrub from the v10 jsonl export. The subject join matches by row
// id / UID alone — kata move rehomes the issue row while its historical
// events stay in the source project, so requiring the subject's project to
// equal the event's would silently drop every event of a moved issue.
func (d *Store) ExportEvents(ctx context.Context, f db.ExportFilter) iter.Seq2[db.EventExport, error] {
	// Missing peer rows require a numeric-FK scrub. Comment events retain their
	// portable target UID when a target has been purged, so their content hash
	// and removed-target evidence survive export and restore. Link history keeps
	// its peer UID when no local peer exists, because federation-inserted link
	// events carry only that UID. A project-filtered export still strips
	// references to a peer in an omitted project.
	relatedIDScrub := `(peer.id IS NULL AND (events.related_issue_id IS NOT NULL OR events.related_issue_uid IS NOT NULL))`
	relatedUIDScrub := `(peer.id IS NULL AND (events.related_issue_id IS NOT NULL OR events.related_issue_uid IS NOT NULL) AND events.type NOT IN ('issue.commented', 'issue.links_changed'))`
	if f.ProjectID == nil {
		relatedUIDScrub += ` AND NOT (events.type IN ('issue.linked','issue.unlinked')
 AND events.origin_instance_uid=(SELECT value FROM meta WHERE key='instance_uid')
 AND (` + db.FederationHeldEventSQL("events") + ` OR (EXISTS (SELECT 1 FROM federation_bindings b WHERE b.project_id=events.project_id AND events.id>b.push_cursor_event_id) AND ` + db.FederationEventReferencesMovedIssueSQL("events", false) + `)))`
	}
	// SELECT-list args precede every WHERE-clause arg. Each expression binds
	// its own project filter when the peer is in an omitted project.
	var scrubArgs []any
	if f.ProjectID != nil {
		relatedIDScrub += ` OR (peer.id IS NOT NULL AND peer.project_id <> ?)`
		relatedUIDScrub += ` OR (peer.id IS NOT NULL AND peer.project_id <> ?)`
		scrubArgs = append(scrubArgs, *f.ProjectID, *f.ProjectID)
	}
	if !f.IncludeDeleted {
		relatedIDScrub += ` OR (events.type = 'issue.links_changed' AND peer.deleted_at IS NOT NULL) OR (events.type = 'issue.commented' AND peer.deleted_at IS NOT NULL)`
		relatedUIDScrub += ` OR (events.type = 'issue.links_changed' AND peer.deleted_at IS NOT NULL)`
	}
	relatedIDExpr := `CASE WHEN ` + relatedIDScrub + ` THEN NULL ELSE events.related_issue_id END`
	// Root receipts sign related_issue_uid as part of the event hash. Keep that
	// value when a signed event's peer is omitted, while clearing its local FK.
	relatedUIDScrub = `(` + relatedUIDScrub + `) AND NOT EXISTS (
		SELECT 1 FROM federation_event_provenance signed_receipt
		 WHERE signed_receipt.project_uid=export_project.uid
		   AND signed_receipt.event_uid=events.uid
		   AND signed_receipt.content_hash=events.content_hash)`
	relatedUIDExpr := `CASE WHEN ` + relatedUIDScrub + ` THEN NULL ELSE events.related_issue_uid END`
	issueIDExpr := `events.issue_id`
	var subjectArgs []any
	if f.ProjectID != nil {
		// A moved subject is alive in another project: its events stay in
		// this envelope, but a project-filtered envelope omits the issue
		// row itself and events.issue_id carries an FK the importer would
		// trip over. Scrub the row id and keep issue_uid (the content-hash
		// identity) — the UID-only shape federation-inserted events
		// already use.
		issueIDExpr = `CASE WHEN subject_issue.id IS NOT NULL AND subject_issue.project_id <> ? THEN NULL ELSE events.issue_id END`
		subjectArgs = append(subjectArgs, *f.ProjectID)
	}
	// Subject liveness: id-keyed events need a joined row — a missing row
	// means the issue was purged (the v10 orphan rule). UID-only events
	// (issue_id NULL, issue_uid set) pass without a row: moved-issue
	// events re-imported from a scoped envelope and federation-pending
	// events reference subjects that legitimately live elsewhere, and
	// requiring a row made first-generation preservation decay on the
	// next export. On live-only exports any JOINED subject must also be
	// un-deleted; a UID-only event whose subject does materialize locally
	// as a soft-deleted row drops like its id-keyed siblings.
	subjectLiveClause := `(events.issue_id IS NULL OR subject_issue.id IS NOT NULL)`
	if !f.IncludeDeleted {
		subjectLiveClause = `((events.issue_id IS NULL AND subject_issue.id IS NULL) OR (subject_issue.id IS NOT NULL AND subject_issue.deleted_at IS NULL))`
	}
	query := `SELECT events.id, events.uid, events.origin_instance_uid, events.project_id, export_project.uid, events.project_name, ` + issueIDExpr + `, events.issue_uid,
	                 ` + relatedIDExpr + `, ` + relatedUIDExpr + `,
	                 events.type, events.actor, events.payload, events.hlc_physical_ms, events.hlc_counter, events.content_hash,
	                 CAST(events.created_at AS TEXT)
	          FROM events
	          JOIN projects export_project ON export_project.id = events.project_id
	          LEFT JOIN issues subject_issue ON subject_issue.id = events.issue_id
	               OR (events.issue_id IS NULL AND events.issue_uid IS NOT NULL AND subject_issue.uid = events.issue_uid)
	          LEFT JOIN issues peer ON peer.id = events.related_issue_id
	               OR (events.related_issue_id IS NULL AND events.related_issue_uid IS NOT NULL AND peer.uid = events.related_issue_uid)`

	clauses := []string{subjectLiveClause}
	// SELECT-list args bind in column order — the subject scrub (issue_id
	// CASE) precedes the related scrubs — and all of them precede every
	// WHERE-clause arg.
	args := append(subjectArgs, scrubArgs...)
	if f.ProjectID != nil {
		clauses = append(clauses, `events.project_id = ?`)
		args = append(args, *f.ProjectID)
	}
	if !f.IncludeDeleted {
		// Drop events whose related peer is soft-deleted, by id or by uid
		// (the latter covers federation-inserted UID-only events).
		// issue.links_changed and issue.commented events remain useful when
		// their peer is soft-deleted. The comment event keeps the portable UID
		// while its numeric FK is scrubbed above.
		clauses = append(clauses,
			`(events.issue_id IS NULL OR EXISTS (SELECT 1 FROM issues WHERE issues.id = events.issue_id AND issues.deleted_at IS NULL))`,
			`(events.type IN ('issue.links_changed', 'issue.commented')
			  OR ((events.related_issue_id IS NULL OR NOT EXISTS (SELECT 1 FROM issues WHERE issues.id = events.related_issue_id AND issues.deleted_at IS NOT NULL))
			      AND (events.related_issue_uid IS NULL OR NOT EXISTS (SELECT 1 FROM issues WHERE issues.uid = events.related_issue_uid AND issues.deleted_at IS NOT NULL))))`,
		)
	}
	query += joinClauses(clauses) + ` ORDER BY events.id ASC`

	return streamRows(ctx, d.readQ, "events", query, args,
		func(rows *sql.Rows) (db.EventExport, error) {
			var rec db.EventExport
			var payload string
			if err := rows.Scan(&rec.ID, &rec.UID, &rec.OriginInstanceUID, &rec.ProjectID, &rec.ProjectUID, &rec.ProjectName, &rec.IssueID,
				&rec.IssueUID, &rec.RelatedIssueID, &rec.RelatedIssueUID,
				&rec.Type, &rec.Actor, &payload, &rec.HLCPhysicalMS, &rec.HLCCounter, &rec.ContentHash, &rec.CreatedAt); err != nil {
				return db.EventExport{}, scanError("event", err)
			}
			if !jsontext.Value([]byte(payload)).IsValid() {
				return db.EventExport{}, invalidJSONErr("event", rec.ID, "payload")
			}
			rec.Payload = jsontext.Value(payload)
			contentHash, err := db.EventContentHash(db.EventHashInput{
				UID:               rec.UID,
				OriginInstanceUID: rec.OriginInstanceUID,
				ProjectUID:        rec.ProjectUID,
				ProjectName:       rec.ProjectName,
				IssueUID:          rec.IssueUID,
				RelatedIssueUID:   rec.RelatedIssueUID,
				Type:              rec.Type,
				Actor:             rec.Actor,
				HLCPhysicalMS:     rec.HLCPhysicalMS,
				HLCCounter:        rec.HLCCounter,
				CreatedAt:         rec.CreatedAt,
				Payload:           rec.Payload,
			})
			if err != nil {
				return db.EventExport{}, fmt.Errorf("event %d content hash: %w", rec.ID, err)
			}
			rec.ContentHash = contentHash
			return rec, nil
		})
}

// ExportProjects streams projects ordered by id. Archived (soft-deleted)
// projects are always included; ExportFilter.IncludeDeleted does not apply.
func (d *Store) ExportProjects(ctx context.Context, f db.ExportFilter) iter.Seq2[db.ProjectExport, error] {
	query := `SELECT id, uid, name, CAST(created_at AS TEXT),
	                 CAST(deleted_at AS TEXT), metadata, revision FROM projects`
	query, args := withProjectIDFilter(query, f, "id")
	query += ` ORDER BY id ASC`
	return streamRows(ctx, d.readQ, "projects", query, args,
		func(rows *sql.Rows) (db.ProjectExport, error) {
			var rec db.ProjectExport
			var metadata string
			if err := rows.Scan(&rec.ID, &rec.UID, &rec.Name, &rec.CreatedAt, &rec.DeletedAt,
				&metadata, &rec.Revision); err != nil {
				return db.ProjectExport{}, scanError("project", err)
			}
			if !jsontext.Value([]byte(metadata)).IsValid() {
				return db.ProjectExport{}, invalidJSONErr("project", rec.ID, "metadata")
			}
			rec.Metadata = jsontext.Value(metadata)
			return rec, nil
		})
}
