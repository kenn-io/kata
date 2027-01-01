package feddb

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"time"

	"go.kenn.io/kata/internal/db"
)

type savedFederationImportMapping struct {
	ProjectUID         string  `json:"project_uid,omitempty"`
	Source             string  `json:"source"`
	ExternalID         string  `json:"external_id"`
	ObjectType         string  `json:"object_type"`
	IssueUID           string  `json:"issue_uid"`
	CommentUID         string  `json:"comment_uid,omitempty"`
	LinkFromUID        string  `json:"link_from_uid,omitempty"`
	LinkFromProjectUID string  `json:"link_from_project_uid,omitempty"`
	LinkToUID          string  `json:"link_to_uid,omitempty"`
	LinkToProjectUID   string  `json:"link_to_project_uid,omitempty"`
	LinkType           string  `json:"link_type,omitempty"`
	Label              *string `json:"label,omitempty"`
	SourceUpdatedAt    *string `json:"source_updated_at,omitempty"`
	ImportedAt         string  `json:"imported_at,omitempty"`
	ObservedStatus     *string `json:"observed_status,omitempty"`
	ObservedStatusAt   *string `json:"observed_status_at,omitempty"`
	PendingEventUID    *string `json:"pending_event_uid,omitempty"`
	RemoteLocator      *string `json:"remote_locator,omitempty"`
	SourceSnapshot     *string `json:"source_snapshot,omitempty"`
}

func federationImportMappingPendingKey(projectUID string) string {
	return db.FederationImportMappingPendingPrefix + projectUID
}

func federationImportMappingPrefixBounds(projectUID string) (prefix, lower, upper string) {
	prefix = db.FederationImportMappingMetadataPrefix + projectUID + "."
	// Hex-encoded SHA-256 digests always start with [0-9a-f], which sort inside
	// ['0', 'g') under both BINARY/C and Unicode collations, allowing an indexed
	// B-tree range scan on meta(key) on both SQLite and PostgreSQL.
	return prefix, prefix + "0", prefix + "g"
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
// each mapping is stored under its own key and deleted once restored or when
// replay completes.
func SaveFederationImportMappings(ctx context.Context, tx *sql.Tx, projectID int64) error {
	var resettingProjectUID string
	if err := tx.QueryRowContext(ctx, `SELECT uid FROM projects WHERE id=$1`, projectID).Scan(&resettingProjectUID); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT
 p.uid, m.source, m.external_id, m.object_type, i.uid,
 c.uid, lf.uid, lfp.uid, lt.uid, ltp.uid, l.type, m.label,
 CAST(m.source_updated_at AS TEXT), CAST(m.imported_at AS TEXT),
 m.observed_status, CAST(m.observed_status_at AS TEXT),
 m.pending_event_uid, m.remote_locator, m.source_snapshot
 FROM import_mappings m
 JOIN projects p ON p.id=m.project_id
 JOIN issues i ON i.id=m.issue_id
 LEFT JOIN comments c ON c.id=m.comment_id
 LEFT JOIN links l ON l.id=m.link_id
 LEFT JOIN issues lf ON lf.id=l.from_issue_id
 LEFT JOIN projects lfp ON lfp.id=lf.project_id
 LEFT JOIN issues lt ON lt.id=l.to_issue_id
 LEFT JOIN projects ltp ON ltp.id=lt.project_id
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
			m                  savedFederationImportMapping
			commentUID         sql.NullString
			linkFromUID        sql.NullString
			linkFromProjectUID sql.NullString
			linkToUID          sql.NullString
			linkToProjectUID   sql.NullString
			linkType           sql.NullString
			label              sql.NullString
			sourceUpdatedAt    sql.NullString
			importedAt         sql.NullString
			observedStatus     sql.NullString
			observedStatusAt   sql.NullString
			pendingEventUID    sql.NullString
			remoteLocator      sql.NullString
			sourceSnapshot     sql.NullString
		)
		if err := rows.Scan(
			&m.ProjectUID, &m.Source, &m.ExternalID, &m.ObjectType, &m.IssueUID,
			&commentUID, &linkFromUID, &linkFromProjectUID, &linkToUID, &linkToProjectUID, &linkType, &label,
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
		if linkFromProjectUID.Valid {
			m.LinkFromProjectUID = linkFromProjectUID.String
		}
		if linkToUID.Valid {
			m.LinkToUID = linkToUID.String
		}
		if linkToProjectUID.Valid {
			m.LinkToProjectUID = linkToProjectUID.String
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
	// If another project in a cross-project link already reset (deleting the link
	// row before this project reset), retain a copy under this project so that
	// completing the other project's replay early cannot discard the link mapping
	// before this project finishes replaying and reconciles the link.
	crossRows, err := tx.QueryContext(ctx,
		`SELECT value FROM meta WHERE substr(key, 1, length($1))=$1 AND substr(key, 1, length($2))<>$2`,
		db.FederationImportMappingMetadataPrefix,
		db.FederationImportMappingMetadataPrefix+resettingProjectUID+".",
	)
	if err != nil {
		return fmt.Errorf("scan cross-project saved federation import mappings: %w", err)
	}
	for crossRows.Next() {
		var raw string
		if err := crossRows.Scan(&raw); err != nil {
			_ = crossRows.Close()
			return fmt.Errorf("scan cross-project saved federation import mapping: %w", err)
		}
		var m savedFederationImportMapping
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			continue
		}
		if m.ObjectType != "link" {
			continue
		}
		if m.LinkFromProjectUID != resettingProjectUID && m.LinkToProjectUID != resettingProjectUID {
			continue
		}
		key := federationImportMappingMetaKey(resettingProjectUID, m.ProjectUID, m.ObjectType, m.Source, m.ExternalID)
		saved = append(saved, entry{key: key, value: raw})
	}
	if err := crossRows.Err(); err != nil {
		_ = crossRows.Close()
		return fmt.Errorf("iterate cross-project saved federation import mappings: %w", err)
	}
	if err := crossRows.Close(); err != nil {
		return fmt.Errorf("close cross-project saved federation import mappings: %w", err)
	}
	if len(saved) == 0 {
		return nil
	}
	for _, item := range saved {
		if _, err := tx.ExecContext(ctx, `INSERT INTO meta(key, value) VALUES($1, $2) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, item.key, item.value); err != nil {
			return fmt.Errorf("store federation import mapping: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO meta(key, value) VALUES($1, '1') ON CONFLICT(key) DO UPDATE SET value=excluded.value`, federationImportMappingPendingKey(resettingProjectUID)); err != nil {
		return fmt.Errorf("mark pending federation import mappings: %w", err)
	}
	return nil
}

// RequireNoPendingFederationImportMappings refuses an overlapping import batch
// while saved mappings from an in-progress federation reset are still awaiting
// replay completion, preventing duplicate issues or external-ID hijacking.
func RequireNoPendingFederationImportMappings(ctx context.Context, tx *sql.Tx, projectID int64) error {
	var projectUID string
	if err := tx.QueryRowContext(ctx, `SELECT uid FROM projects WHERE id=$1`, projectID).Scan(&projectUID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	var marker string
	err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=$1`, federationImportMappingPendingKey(projectUID)).Scan(&marker)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check pending federation import mappings: %w", err)
	}
	return fmt.Errorf("%w: project is reloading after a federation reset; wait for sync to finish before importing", db.ErrImportValidation)
}

// ClearFederationImportMappings discards any unmatched saved import mappings
// once a federation reset replay finishes or the project leaves federation, so
// purged issue snapshots and removed links/labels do not linger in metadata or
// backups.
func ClearFederationImportMappings(ctx context.Context, tx *sql.Tx, projectID int64) error {
	var projectUID string
	if err := tx.QueryRowContext(ctx, `SELECT uid FROM projects WHERE id=$1`, projectID).Scan(&projectUID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	pendingKey := federationImportMappingPendingKey(projectUID)
	var marker string
	err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=$1`, pendingKey).Scan(&marker)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check pending federation import mappings: %w", err)
	}
	prefix, lower, upper := federationImportMappingPrefixBounds(projectUID)
	if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key=$1 OR (key >= $2 AND key < $3 AND substr(key, 1, length($4))=$4)`, pendingKey, lower, upper, prefix); err != nil {
		return fmt.Errorf("clear federation import mappings: %w", err)
	}
	return nil
}

// RestoreFederationImportMappings restores saved import mappings for each
// listed project whose target issue (and comment, label, or link) has been
// materialized, consuming each meta key only once restored. A primary-key
// sentinel lookup makes normal syncs with no pending mappings O(log N) without
// scanning meta.
func RestoreFederationImportMappings(ctx context.Context, tx *sql.Tx, projectIDs ...int64) error {
	var visited []int64
	for _, projectID := range projectIDs {
		if projectID <= 0 || slices.Contains(visited, projectID) {
			continue
		}
		visited = append(visited, projectID)
		if err := restoreProjectFederationImportMappings(ctx, tx, projectID); err != nil {
			return err
		}
	}
	return nil
}

func loadProjectIssueIDsByUID(ctx context.Context, tx *sql.Tx, projectID int64) (map[string]int64, error) {
	rows, err := tx.QueryContext(ctx, `SELECT uid, id FROM issues WHERE project_id=$1`, projectID)
	if err != nil {
		return nil, fmt.Errorf("load project issues for import mapping restore: %w", err)
	}
	ids := make(map[string]int64)
	for rows.Next() {
		var issueUID string
		var issueID int64
		if err := rows.Scan(&issueUID, &issueID); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("scan project issue for import mapping restore: %w", err)
		}
		ids[issueUID] = issueID
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("iterate project issues for import mapping restore: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close project issues for import mapping restore: %w", err)
	}
	return ids, nil
}

func restoreProjectFederationImportMappings(ctx context.Context, tx *sql.Tx, projectID int64) error {
	var projectUID string
	if err := tx.QueryRowContext(ctx, `SELECT uid FROM projects WHERE id=$1`, projectID).Scan(&projectUID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	pendingKey := federationImportMappingPendingKey(projectUID)
	var marker string
	err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=$1`, pendingKey).Scan(&marker)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check pending federation import mappings: %w", err)
	}
	prefix, lower, upper := federationImportMappingPrefixBounds(projectUID)
	rows, err := tx.QueryContext(ctx, `SELECT key, value FROM meta WHERE key >= $1 AND key < $2 AND substr(key, 1, length($3))=$3`, lower, upper, prefix)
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
		if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key=$1`, pendingKey); err != nil {
			return fmt.Errorf("clear empty pending federation import mappings marker: %w", err)
		}
		return nil
	}
	// Preload materialized issue IDs once per referenced project so multi-page
	// replays skip unmaterialized mappings in memory instead of querying the DB
	// for every pending mapping under the writer lock.
	projectIDByUID := map[string]int64{projectUID: projectID}
	issuesByProject := map[int64]map[string]int64{}
	localIssues, err := loadProjectIssueIDsByUID(ctx, tx, projectID)
	if err != nil {
		return err
	}
	issuesByProject[projectID] = localIssues

	remaining := 0
	for _, item := range pending {
		var m savedFederationImportMapping
		if err := json.Unmarshal([]byte(item.value), &m); err != nil {
			return fmt.Errorf("decode saved federation import mapping %s: %w", item.key, err)
		}
		targetProjectUID := m.ProjectUID
		if targetProjectUID == "" {
			targetProjectUID = projectUID
		}
		targetProjectID, ok := projectIDByUID[targetProjectUID]
		if !ok {
			err := tx.QueryRowContext(ctx, `SELECT id FROM projects WHERE uid=$1`, targetProjectUID).Scan(&targetProjectID)
			if errors.Is(err, sql.ErrNoRows) {
				projectIDByUID[targetProjectUID] = 0
				remaining++
				continue
			}
			if err != nil {
				return fmt.Errorf("resolve import mapping project %s: %w", targetProjectUID, err)
			}
			projectIDByUID[targetProjectUID] = targetProjectID
		}
		if targetProjectID == 0 {
			remaining++
			continue
		}
		projectIssues, loaded := issuesByProject[targetProjectID]
		if !loaded {
			projectIssues, err = loadProjectIssueIDsByUID(ctx, tx, targetProjectID)
			if err != nil {
				return err
			}
			issuesByProject[targetProjectID] = projectIssues
		}
		issueID, ok := projectIssues[m.IssueUID]
		if !ok {
			remaining++
			continue
		}
		var commentID, linkID sql.NullInt64
		dropInvalid := false
		switch m.ObjectType {
		case "issue":
		case "label":
			if m.Label == nil {
				dropInvalid = true
			} else {
				var hasLabel bool
				if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM issue_labels WHERE issue_id=$1 AND label=$2)`, issueID, *m.Label).Scan(&hasLabel); err != nil {
					return fmt.Errorf("resolve import mapping label %s: %w", *m.Label, err)
				}
				if !hasLabel {
					remaining++
					continue
				}
			}
		case "comment":
			if m.CommentUID == "" {
				dropInvalid = true
			} else {
				var id int64
				err := tx.QueryRowContext(ctx, `SELECT id FROM comments WHERE issue_id=$1 AND uid=$2`, issueID, m.CommentUID).Scan(&id)
				if errors.Is(err, sql.ErrNoRows) {
					remaining++
					continue
				}
				if err != nil {
					return fmt.Errorf("resolve import mapping comment %s: %w", m.CommentUID, err)
				}
				commentID = sql.NullInt64{Int64: id, Valid: true}
			}
		case "link":
			if m.LinkFromUID == "" || m.LinkToUID == "" || m.LinkType == "" {
				dropInvalid = true
			} else {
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
					remaining++
					continue
				}
				if err != nil {
					return fmt.Errorf("resolve import mapping link %s->%s (%s): %w", m.LinkFromUID, m.LinkToUID, m.LinkType, err)
				}
				linkID = sql.NullInt64{Int64: id, Valid: true}
			}
		default:
			dropInvalid = true
		}
		if dropInvalid {
			if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key=$1`, item.key); err != nil {
				return fmt.Errorf("drop invalid federation import mapping %s: %w", item.key, err)
			}
			continue
		}
		pendingEventUID := m.PendingEventUID
		if pendingEventUID != nil && *pendingEventUID != "" {
			if m.ObjectType != "issue" {
				pendingEventUID = nil
			} else {
				var eventExists bool
				if err := tx.QueryRowContext(ctx,
					`SELECT EXISTS(
						SELECT 1 FROM events
						WHERE project_id=$1 AND uid=$2 AND issue_uid=$3
						  AND (issue_id IS NULL OR issue_id=$4)
						  AND type IN ('issue.closed', 'issue.reopened')
					)`,
					targetProjectID, *pendingEventUID, m.IssueUID, issueID,
				).Scan(&eventExists); err != nil {
					return fmt.Errorf("validate import mapping pending event %s: %w", *pendingEventUID, err)
				}
				if !eventExists {
					pendingEventUID = nil
				}
			}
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
			pendingEventUID, m.RemoteLocator, m.SourceSnapshot,
		); err != nil {
			return fmt.Errorf("restore federation import mapping %s: %w", item.key, err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key=$1`, item.key); err != nil {
			return fmt.Errorf("consume federation import mapping %s: %w", item.key, err)
		}
	}
	if remaining == 0 {
		if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key=$1`, pendingKey); err != nil {
			return fmt.Errorf("clear pending federation import mappings marker: %w", err)
		}
	}
	return nil
}
