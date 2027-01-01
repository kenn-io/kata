package feddb

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"time"

	"go.kenn.io/kata/internal/db"
)

type savedFederationImportMapping struct {
	ProjectUID       string  `json:"project_uid,omitempty"`
	Source           string  `json:"source"`
	ExternalID       string  `json:"external_id"`
	ObjectType       string  `json:"object_type"`
	IssueUID         string  `json:"issue_uid"`
	CommentUID       string  `json:"comment_uid,omitempty"`
	LinkFromUID      string  `json:"link_from_uid,omitempty"`
	LinkToUID        string  `json:"link_to_uid,omitempty"`
	LinkType         string  `json:"link_type,omitempty"`
	Label            *string `json:"label,omitempty"`
	SourceUpdatedAt  *string `json:"source_updated_at,omitempty"`
	ImportedAt       string  `json:"imported_at,omitempty"`
	ObservedStatus   *string `json:"observed_status,omitempty"`
	ObservedStatusAt *string `json:"observed_status_at,omitempty"`
	PendingEventUID  *string `json:"pending_event_uid,omitempty"`
	RemoteLocator    *string `json:"remote_locator,omitempty"`
	SourceSnapshot   *string `json:"source_snapshot,omitempty"`
}

func federationImportMappingMetaKey(resettingProjectUID, mappingProjectUID, objectType, source, externalID string) string {
	h := sha256.New()
	_, _ = h.Write([]byte(mappingProjectUID))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(objectType))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(source))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(externalID))
	return db.FederationImportMappingMetadataPrefix + resettingProjectUID + "." + hex.EncodeToString(h.Sum(nil))
}

// SaveFederationImportMappings keeps spoke-local import mappings (such as Beads
// and issue-sync links) across separately committed replay batches after a hub
// purge reset. A second reset can arrive before the first replay finishes, so
// each mapping is stored under its own key and deleted only once restored.
func SaveFederationImportMappings(ctx context.Context, tx *sql.Tx, projectID int64) error {
	var resettingProjectUID string
	if err := tx.QueryRowContext(ctx, `SELECT uid FROM projects WHERE id=$1`, projectID).Scan(&resettingProjectUID); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT
 p.uid, m.source, m.external_id, m.object_type, i.uid,
 c.uid, lf.uid, lt.uid, l.type, m.label,
 CAST(m.source_updated_at AS TEXT), CAST(m.imported_at AS TEXT),
 m.observed_status, CAST(m.observed_status_at AS TEXT),
 m.pending_event_uid, m.remote_locator, m.source_snapshot
 FROM import_mappings m
 JOIN projects p ON p.id=m.project_id
 JOIN issues i ON i.id=m.issue_id
 LEFT JOIN comments c ON c.id=m.comment_id
 LEFT JOIN links l ON l.id=m.link_id
 LEFT JOIN issues lf ON lf.id=l.from_issue_id
 LEFT JOIN issues lt ON lt.id=l.to_issue_id
 WHERE m.project_id=$1
    OR (m.object_type='link' AND (
        l.from_issue_id IN (SELECT id FROM issues WHERE project_id=$1)
     OR l.to_issue_id   IN (SELECT id FROM issues WHERE project_id=$1)
    ))`, projectID)
	if err != nil {
		return fmt.Errorf("save federation import mappings: %w", err)
	}
	type entry struct {
		key   string
		value string
	}
	var saved []entry
	for rows.Next() {
		var (
			m                savedFederationImportMapping
			commentUID       sql.NullString
			linkFromUID      sql.NullString
			linkToUID        sql.NullString
			linkType         sql.NullString
			label            sql.NullString
			sourceUpdatedAt  sql.NullString
			importedAt       sql.NullString
			observedStatus   sql.NullString
			observedStatusAt sql.NullString
			pendingEventUID  sql.NullString
			remoteLocator    sql.NullString
			sourceSnapshot   sql.NullString
		)
		if err := rows.Scan(
			&m.ProjectUID, &m.Source, &m.ExternalID, &m.ObjectType, &m.IssueUID,
			&commentUID, &linkFromUID, &linkToUID, &linkType, &label,
			&sourceUpdatedAt, &importedAt,
			&observedStatus, &observedStatusAt,
			&pendingEventUID, &remoteLocator, &sourceSnapshot,
		); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan federation import mapping: %w", err)
		}
		if commentUID.Valid {
			m.CommentUID = commentUID.String
		}
		if linkFromUID.Valid {
			m.LinkFromUID = linkFromUID.String
		}
		if linkToUID.Valid {
			m.LinkToUID = linkToUID.String
		}
		if linkType.Valid {
			m.LinkType = linkType.String
		}
		if label.Valid {
			v := label.String
			m.Label = &v
		}
		if sourceUpdatedAt.Valid {
			v := sourceUpdatedAt.String
			m.SourceUpdatedAt = &v
		}
		if importedAt.Valid {
			m.ImportedAt = importedAt.String
		}
		if observedStatus.Valid {
			v := observedStatus.String
			m.ObservedStatus = &v
		}
		if observedStatusAt.Valid {
			v := observedStatusAt.String
			m.ObservedStatusAt = &v
		}
		if pendingEventUID.Valid {
			v := pendingEventUID.String
			m.PendingEventUID = &v
		}
		if remoteLocator.Valid {
			v := remoteLocator.String
			m.RemoteLocator = &v
		}
		if sourceSnapshot.Valid {
			v := sourceSnapshot.String
			m.SourceSnapshot = &v
		}
		raw, err := json.Marshal(m)
		if err != nil {
			_ = rows.Close()
			return fmt.Errorf("marshal federation import mapping: %w", err)
		}
		key := federationImportMappingMetaKey(resettingProjectUID, m.ProjectUID, m.ObjectType, m.Source, m.ExternalID)
		saved = append(saved, entry{key: key, value: string(raw)})
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate federation import mappings: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close federation import mappings: %w", err)
	}
	for _, item := range saved {
		if _, err := tx.ExecContext(ctx, `INSERT INTO meta(key, value) VALUES($1, $2) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, item.key, item.value); err != nil {
			return fmt.Errorf("store federation import mapping: %w", err)
		}
	}
	return nil
}

// RestoreFederationImportMappings restores saved import mappings whose target
// issue (and comment or link, when applicable) has been materialized, consuming
// each meta key only once restored.
func RestoreFederationImportMappings(ctx context.Context, tx *sql.Tx, projectID int64) error {
	var projectUID string
	if err := tx.QueryRowContext(ctx, `SELECT uid FROM projects WHERE id=$1`, projectID).Scan(&projectUID); err != nil {
		return err
	}
	prefix := db.FederationImportMappingMetadataPrefix + projectUID + "."
	rows, err := tx.QueryContext(ctx, `SELECT key, value FROM meta WHERE substr(key, 1, length($1))=$1`, prefix)
	if err != nil {
		return fmt.Errorf("read saved federation import mappings: %w", err)
	}
	type entry struct {
		key   string
		value string
	}
	var pending []entry
	for rows.Next() {
		var item entry
		if err := rows.Scan(&item.key, &item.value); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan saved federation import mapping: %w", err)
		}
		pending = append(pending, item)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate saved federation import mappings: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close saved federation import mappings: %w", err)
	}
	if len(pending) == 0 {
		return nil
	}
	for _, item := range pending {
		var m savedFederationImportMapping
		if err := json.Unmarshal([]byte(item.value), &m); err != nil {
			return fmt.Errorf("decode saved federation import mapping %s: %w", item.key, err)
		}
		targetProjectID := projectID
		if m.ProjectUID != "" && m.ProjectUID != projectUID {
			err := tx.QueryRowContext(ctx, `SELECT id FROM projects WHERE uid=$1`, m.ProjectUID).Scan(&targetProjectID)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return fmt.Errorf("resolve import mapping project %s: %w", m.ProjectUID, err)
			}
		}
		var issueID int64
		err := tx.QueryRowContext(ctx, `SELECT id FROM issues WHERE project_id=$1 AND uid=$2`, targetProjectID, m.IssueUID).Scan(&issueID)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return fmt.Errorf("resolve import mapping issue %s: %w", m.IssueUID, err)
		}
		var commentID, linkID sql.NullInt64
		switch m.ObjectType {
		case "issue":
		case "label":
			if m.Label == nil {
				continue
			}
		case "comment":
			if m.CommentUID == "" {
				continue
			}
			var id int64
			err := tx.QueryRowContext(ctx, `SELECT id FROM comments WHERE issue_id=$1 AND uid=$2`, issueID, m.CommentUID).Scan(&id)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return fmt.Errorf("resolve import mapping comment %s: %w", m.CommentUID, err)
			}
			commentID = sql.NullInt64{Int64: id, Valid: true}
		case "link":
			if m.LinkFromUID == "" || m.LinkToUID == "" || m.LinkType == "" {
				continue
			}
			var id int64
			if m.LinkType == "related" {
				err = tx.QueryRowContext(ctx,
					`SELECT id FROM links WHERE type='related' AND ((from_issue_uid=$1 AND to_issue_uid=$2) OR (from_issue_uid=$2 AND to_issue_uid=$1)) LIMIT 1`,
					m.LinkFromUID, m.LinkToUID).Scan(&id)
			} else {
				err = tx.QueryRowContext(ctx,
					`SELECT id FROM links WHERE type=$1 AND from_issue_uid=$2 AND to_issue_uid=$3 LIMIT 1`,
					m.LinkType, m.LinkFromUID, m.LinkToUID).Scan(&id)
			}
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return fmt.Errorf("resolve import mapping link %s->%s (%s): %w", m.LinkFromUID, m.LinkToUID, m.LinkType, err)
			}
			linkID = sql.NullInt64{Int64: id, Valid: true}
		default:
			continue
		}
		importedAt := m.ImportedAt
		if importedAt == "" {
			importedAt = time.Now().UTC().Format(db.EventTimestampFormat)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO import_mappings(
 source, external_id, object_type, project_id, issue_id, comment_id, link_id,
 label, source_updated_at, imported_at, observed_status, observed_status_at,
 pending_event_uid, remote_locator, source_snapshot
) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15)
ON CONFLICT(source, external_id, object_type, project_id) DO NOTHING`,
			m.Source, m.ExternalID, m.ObjectType, targetProjectID, issueID, commentID, linkID,
			m.Label, m.SourceUpdatedAt, importedAt, m.ObservedStatus, m.ObservedStatusAt,
			m.PendingEventUID, m.RemoteLocator, m.SourceSnapshot,
		); err != nil {
			return fmt.Errorf("restore federation import mapping %s: %w", item.key, err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key=$1`, item.key); err != nil {
			return fmt.Errorf("consume federation import mapping %s: %w", item.key, err)
		}
	}
	return nil
}
