package feddb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"iter"
	"strings"
	"time"

	"go.kenn.io/kata/internal/db"
)

// SaveFederationImportMappings snapshots a resetting project's import_mappings
// (plus any cross-project link mappings whose link touches an issue in
// projectID and will cascade-delete during reset) by immutable issue, comment,
// and link UIDs into federation_reset_import_mappings. Queries drive from
// issues(project_id) into import_mappings indexes to avoid scanning unrelated
// projects.
func SaveFederationImportMappings(ctx context.Context, tx *sql.Tx, projectID int64) error {
	const upsertTail = `
ON CONFLICT(project_id, owner_project_id, source, external_id, object_type) DO UPDATE SET
	issue_uid = excluded.issue_uid,
	comment_uid = excluded.comment_uid,
	link_from_uid = excluded.link_from_uid,
	link_to_uid = excluded.link_to_uid,
	link_type = excluded.link_type,
	label = excluded.label,
	source_updated_at = excluded.source_updated_at,
	imported_at = excluded.imported_at,
	observed_status = excluded.observed_status,
	observed_status_at = excluded.observed_status_at,
	pending_event_uid = excluded.pending_event_uid,
	remote_locator = excluded.remote_locator,
	source_snapshot = excluded.source_snapshot`

	if _, err := tx.ExecContext(ctx, `
INSERT INTO federation_reset_import_mappings(
	project_id, owner_project_id, source, external_id, object_type,
	issue_uid, comment_uid, link_from_uid, link_to_uid, link_type, label,
	source_updated_at, imported_at, observed_status, observed_status_at,
	pending_event_uid, remote_locator, source_snapshot
)
SELECT
	$1, m.project_id, m.source, m.external_id, m.object_type,
	i.uid, c.uid, l.from_issue_uid, l.to_issue_uid, l.type, m.label,
	CAST(m.source_updated_at AS TEXT), CAST(m.imported_at AS TEXT),
	m.observed_status, CAST(m.observed_status_at AS TEXT),
	m.pending_event_uid, m.remote_locator, m.source_snapshot
FROM issues i
JOIN import_mappings m ON m.issue_id = i.id
LEFT JOIN comments c ON c.id = m.comment_id
LEFT JOIN links l ON l.id = m.link_id
WHERE i.project_id = $1
  AND m.project_id = $1
  AND (m.object_type <> 'comment' OR c.uid IS NOT NULL)
  AND (m.object_type <> 'link' OR (l.from_issue_uid IS NOT NULL AND l.to_issue_uid IS NOT NULL AND l.type IS NOT NULL))
  AND (m.object_type <> 'label' OR m.label IS NOT NULL)`+upsertTail, projectID); err != nil {
		return fmt.Errorf("save federation import mappings: %w", err)
	}

	// Also save cross-project link mappings owned by another project whose
	// link references an issue in projectID (and will cascade-delete on reset).
	const crossProjectLinkSelect = `
INSERT INTO federation_reset_import_mappings(
	project_id, owner_project_id, source, external_id, object_type,
	issue_uid, comment_uid, link_from_uid, link_to_uid, link_type, label,
	source_updated_at, imported_at, observed_status, observed_status_at,
	pending_event_uid, remote_locator, source_snapshot
)
SELECT
	$1, m.project_id, m.source, m.external_id, m.object_type,
	mi.uid, NULL, l.from_issue_uid, l.to_issue_uid, l.type, m.label,
	CAST(m.source_updated_at AS TEXT), CAST(m.imported_at AS TEXT),
	m.observed_status, CAST(m.observed_status_at AS TEXT),
	m.pending_event_uid, m.remote_locator, m.source_snapshot
FROM issues i `
	const crossProjectLinkTail = `
JOIN import_mappings m ON m.link_id = l.id
JOIN issues mi ON mi.id = m.issue_id
WHERE i.project_id = $1
  AND m.project_id <> $1
  AND m.object_type = 'link'
  AND l.from_issue_uid IS NOT NULL
  AND l.to_issue_uid IS NOT NULL
  AND l.type IS NOT NULL` + upsertTail
	for _, query := range []string{
		crossProjectLinkSelect + `JOIN links l ON l.from_issue_id = i.id` + crossProjectLinkTail,
		crossProjectLinkSelect + `JOIN links l ON l.to_issue_id = i.id` + crossProjectLinkTail,
	} {
		if _, err := tx.ExecContext(ctx, query, projectID); err != nil {
			return fmt.Errorf("save cross-project link import mappings: %w", err)
		}
	}

	// Also retain already-saved cross-project link mappings from another
	// project that started resetting first (cascade-deleting the live link row
	// before projectID began its reset) so whichever project finishes replay
	// last still restores the mapping.
	if _, err := tx.ExecContext(ctx, `
INSERT INTO federation_reset_import_mappings(
	project_id, owner_project_id, source, external_id, object_type,
	issue_uid, comment_uid, link_from_uid, link_to_uid, link_type, label,
	source_updated_at, imported_at, observed_status, observed_status_at,
	pending_event_uid, remote_locator, source_snapshot
)
SELECT
	$1, r.owner_project_id, r.source, r.external_id, r.object_type,
	r.issue_uid, r.comment_uid, r.link_from_uid, r.link_to_uid, r.link_type, r.label,
	r.source_updated_at, r.imported_at, r.observed_status, r.observed_status_at,
	r.pending_event_uid, r.remote_locator, r.source_snapshot
FROM federation_reset_import_mappings r
WHERE r.project_id <> $1
  AND r.object_type = 'link'
  AND (
    EXISTS (SELECT 1 FROM issues i WHERE i.project_id = $1 AND i.uid = r.link_from_uid)
    OR EXISTS (SELECT 1 FROM issues i WHERE i.project_id = $1 AND i.uid = r.link_to_uid)
  )
ON CONFLICT(project_id, owner_project_id, source, external_id, object_type) DO NOTHING`, projectID); err != nil {
		return fmt.Errorf("save peer-reset link import mappings: %w", err)
	}
	return nil
}

// PruneClaimRetainedImportMappings removes label ownership and dangling
// pending_event_uid references from import_mappings that stayed behind on
// claim-retained placeholder issues during a reset. Surviving labels are
// restored when baseline replay completes, and immediate backups stay valid.
func PruneClaimRetainedImportMappings(ctx context.Context, tx *sql.Tx, projectID int64) error {
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM import_mappings
		  WHERE id IN (
		    SELECT m.id
		      FROM issues i
		      JOIN import_mappings m ON m.issue_id = i.id
		     WHERE i.project_id = $1 AND m.project_id = $1 AND m.object_type = 'label'
		  )`,
		projectID); err != nil {
		return fmt.Errorf("prune claim-retained label import mappings: %w", err)
	}
	return clearStaleImportPendingEvents(ctx, tx, projectID)
}

func hasPendingFederationImportMappings(ctx context.Context, tx *sql.Tx, projectID int64) (bool, error) {
	var pending bool
	if err := tx.QueryRowContext(ctx,
		`SELECT EXISTS(
		   SELECT 1 FROM federation_reset_import_mappings
		    WHERE project_id = $1 OR owner_project_id = $1
		 )`,
		projectID).Scan(&pending); err != nil {
		return false, fmt.Errorf("check pending federation import mappings: %w", err)
	}
	return pending, nil
}

// RequireNoPendingFederationImportMappings refuses overlapping imports while
// saved mappings are still waiting for a federation reset replay to finish.
func RequireNoPendingFederationImportMappings(ctx context.Context, tx *sql.Tx, projectID int64) error {
	pending, err := hasPendingFederationImportMappings(ctx, tx, projectID)
	if err != nil || !pending {
		return err
	}
	return fmt.Errorf("%w: project is reloading after a federation reset; wait for sync to finish before importing", db.ErrImportValidation)
}

// RequireNoPendingFederationImportMappingsForMove refuses moving an issue out
// of projectID while saved import mappings are still waiting for a federation
// reset replay to finish.
func RequireNoPendingFederationImportMappingsForMove(ctx context.Context, tx *sql.Tx, projectID int64) error {
	pending, err := hasPendingFederationImportMappings(ctx, tx, projectID)
	if err != nil || !pending {
		return err
	}
	return db.ErrFederatedMoveResetInProgress
}

// CompleteFederationImportMappings finishes replay for projectID: when no
// saved reset mappings exist it returns immediately without scanning
// import_mappings; otherwise it prunes live mappings still attached to
// claim-retained placeholders whose issues never returned in replay, restores
// surviving issue, comment, link, and label mappings once, deletes all saved
// rows for projectID (so purged issue bodies do not linger), and clears any
// stale pending_event_uid references.
func CompleteFederationImportMappings(ctx context.Context, tx *sql.Tx, projectID int64) error {
	var hasSaved bool
	if err := tx.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM federation_reset_import_mappings WHERE project_id = $1)`,
		projectID).Scan(&hasSaved); err != nil {
		return fmt.Errorf("check saved federation import mappings: %w", err)
	}
	if !hasSaved {
		return nil
	}
	// Remove live mappings left on claim-retained placeholder issues whose
	// issue was purged on the hub and never returned during replay, while
	// keeping the placeholder issue row itself for the pending claim.
	if _, err := tx.ExecContext(ctx, `
DELETE FROM import_mappings
 WHERE id IN (
   SELECT m.id
     FROM import_mappings m
     JOIN issues i ON i.id = m.issue_id
    WHERE m.project_id = $1
      AND i.project_id = $1
      AND NOT EXISTS (
        SELECT 1 FROM events e WHERE e.project_id = $1 AND e.issue_uid = i.uid
      )
 )`, projectID); err != nil {
		return fmt.Errorf("prune purged placeholder import mappings: %w", err)
	}
	if err := restoreFederationImportMappingsTx(ctx, tx, projectID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM federation_reset_import_mappings WHERE project_id = $1`,
		projectID); err != nil {
		return fmt.Errorf("discard unmatched federation import mappings: %w", err)
	}
	return clearStaleImportPendingEvents(ctx, tx, projectID)
}

// ClearFederationImportMappings deletes all saved reset import mappings for a
// project that is leaving federation or being archived, including cross-project
// link mappings owned by the departing project under a resetting neighbor.
func ClearFederationImportMappings(ctx context.Context, tx *sql.Tx, projectID int64) error {
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM federation_reset_import_mappings WHERE project_id = $1 OR owner_project_id = $1`,
		projectID); err != nil {
		return fmt.Errorf("clear federation import mappings: %w", err)
	}
	return nil
}

func clearStaleImportPendingEvents(ctx context.Context, tx *sql.Tx, projectID int64) error {
	if _, err := tx.ExecContext(ctx, `
UPDATE import_mappings
   SET pending_event_uid = NULL
 WHERE id IN (
   SELECT m.id
     FROM issues i
     JOIN import_mappings m ON m.issue_id = i.id
    WHERE i.project_id = $1
      AND m.project_id = $1
      AND m.pending_event_uid IS NOT NULL
      AND NOT EXISTS (
        SELECT 1 FROM events e WHERE e.project_id = $1 AND e.uid = m.pending_event_uid
      )
 )`, projectID); err != nil {
		return fmt.Errorf("clear stale import mapping pending events: %w", err)
	}
	return nil
}

func restoreFederationImportMappingsTx(ctx context.Context, tx *sql.Tx, projectID int64) error {
	const query = `
SELECT project_id, owner_project_id, source, external_id, object_type, issue_uid,
       comment_uid, link_from_uid, link_to_uid, link_type, label,
       source_updated_at, imported_at, observed_status, observed_status_at,
       pending_event_uid, remote_locator, source_snapshot
  FROM federation_reset_import_mappings
 WHERE project_id = $1`
	rows, err := tx.QueryContext(ctx, query, projectID)
	if err != nil {
		return fmt.Errorf("load saved federation import mappings: %w", err)
	}
	var saved []db.FederationResetImportMappingExport
	for rows.Next() {
		var m db.FederationResetImportMappingExport
		if err := rows.Scan(
			&m.ProjectID, &m.OwnerProjectID, &m.Source, &m.ExternalID, &m.ObjectType, &m.IssueUID,
			&m.CommentUID, &m.LinkFromUID, &m.LinkToUID, &m.LinkType, &m.Label,
			&m.SourceUpdatedAt, &m.ImportedAt, &m.ObservedStatus, &m.ObservedStatusAt,
			&m.PendingEventUID, &m.RemoteLocator, &m.SourceSnapshot,
		); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan saved federation import mapping: %w", err)
		}
		saved = append(saved, m)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close saved federation import mappings: %w", err)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate saved federation import mappings: %w", err)
	}
	if len(saved) == 0 {
		return nil
	}

	type issueKey struct {
		projectID int64
		issueUID  string
	}
	issueIDs := make(map[issueKey]int64, len(saved))
	for _, m := range saved {
		if m.OwnerProjectID <= 0 {
			m.OwnerProjectID = projectID
		}
		if strings.TrimSpace(m.ImportedAt) == "" {
			m.ImportedAt = time.Now().UTC().Format(db.EventTimestampFormat)
		}
		if db.ValidateFederationResetImportMappingExport(m) != nil {
			continue
		}
		ownerProjectID := m.OwnerProjectID
		key := issueKey{projectID: ownerProjectID, issueUID: m.IssueUID}
		issueID, cached := issueIDs[key]
		ok := issueID > 0
		if !cached {
			var err error
			issueID, ok, err = lookupReplayedIssueID(ctx, tx, ownerProjectID, m.IssueUID)
			if err != nil {
				return err
			}
			issueIDs[key] = issueID
		}
		if !ok {
			continue
		}
		var commentID, linkID *int64
		var label *string
		switch m.ObjectType {
		case "issue":
		case "comment":
			id, ok, err := lookupReplayedCommentID(ctx, tx, issueID, *m.CommentUID)
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
			commentID = &id
		case "link":
			id, ok, err := lookupReplayedLinkID(ctx, tx, *m.LinkType, *m.LinkFromUID, *m.LinkToUID)
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
			linkID = &id
		case "label":
			ok, err := replayedLabelExists(ctx, tx, issueID, *m.Label)
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
			label = m.Label
		default:
			continue
		}

		// Refuse to transfer an existing live mapping's ownership to a
		// different issue (e.g. if another issue already claimed this external
		// identity in ownerProjectID).
		var existingIssueID int64
		err := tx.QueryRowContext(ctx, `
SELECT issue_id
  FROM import_mappings
 WHERE source = $1 AND external_id = $2 AND object_type = $3 AND project_id = $4`,
			m.Source, m.ExternalID, m.ObjectType, ownerProjectID).Scan(&existingIssueID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("check existing federation import mapping: %w", err)
		}
		if err == nil && existingIssueID != issueID {
			return fmt.Errorf("restore federation import mapping: %w", &db.ProjectMergeImportMappingCollisionError{
				Mappings: []db.ProjectMergeImportMappingCollision{{
					Source: m.Source, ExternalID: m.ExternalID, ObjectType: m.ObjectType,
				}},
			})
		}

		pendingEventUID, err := validateReplayedPendingEventUID(ctx, tx, ownerProjectID, m.PendingEventUID)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
INSERT INTO import_mappings(
	source, external_id, object_type, project_id,
	issue_id, comment_id, link_id, label,
	source_updated_at, imported_at, observed_status, observed_status_at,
	pending_event_uid, remote_locator, source_snapshot
) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15)
ON CONFLICT(source, external_id, object_type, project_id) DO UPDATE SET
	issue_id = excluded.issue_id,
	comment_id = excluded.comment_id,
	link_id = excluded.link_id,
	label = excluded.label,
	source_updated_at = excluded.source_updated_at,
	imported_at = excluded.imported_at,
	observed_status = excluded.observed_status,
	observed_status_at = excluded.observed_status_at,
	pending_event_uid = excluded.pending_event_uid,
	remote_locator = excluded.remote_locator,
	source_snapshot = excluded.source_snapshot`,
			m.Source, m.ExternalID, m.ObjectType, ownerProjectID,
			issueID, commentID, linkID, label,
			m.SourceUpdatedAt, m.ImportedAt, m.ObservedStatus, m.ObservedStatusAt,
			pendingEventUID, m.RemoteLocator, m.SourceSnapshot,
		); err != nil {
			return fmt.Errorf("restore federation import mapping: %w", err)
		}
	}
	return nil
}

func lookupReplayedIssueID(ctx context.Context, tx *sql.Tx, projectID int64, issueUID string) (int64, bool, error) {
	// Require a replayed event for issue_uid so a claim-retained placeholder
	// does not consume the saved mapping before replay actually delivers the
	// issue; if the claim is later rejected, the saved mapping stays intact.
	var id int64
	err := tx.QueryRowContext(ctx, `
SELECT i.id
  FROM issues i
 WHERE i.project_id = $1
   AND i.uid = $2
   AND EXISTS (SELECT 1 FROM events e WHERE e.project_id = $1 AND e.issue_uid = $2)`,
		projectID, issueUID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("lookup replayed issue %s: %w", issueUID, err)
	}
	return id, true, nil
}

func lookupReplayedCommentID(ctx context.Context, tx *sql.Tx, issueID int64, commentUID string) (int64, bool, error) {
	var id int64
	err := tx.QueryRowContext(ctx,
		`SELECT id FROM comments WHERE issue_id = $1 AND uid = $2`,
		issueID, commentUID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("lookup replayed comment %s: %w", commentUID, err)
	}
	return id, true, nil
}

func lookupReplayedLinkID(ctx context.Context, tx *sql.Tx, linkType, fromUID, toUID string) (int64, bool, error) {
	var id int64
	err := tx.QueryRowContext(ctx, `
SELECT id
  FROM links
 WHERE type = $1
   AND ((from_issue_uid = $2 AND to_issue_uid = $3)
     OR ($1 = 'related' AND from_issue_uid = $3 AND to_issue_uid = $2))
 ORDER BY id ASC LIMIT 1`,
		linkType, fromUID, toUID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("lookup replayed link %s->%s: %w", fromUID, toUID, err)
	}
	return id, true, nil
}

func replayedLabelExists(ctx context.Context, tx *sql.Tx, issueID int64, label string) (bool, error) {
	var exists bool
	if err := tx.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM issue_labels WHERE issue_id = $1 AND label = $2)`,
		issueID, label).Scan(&exists); err != nil {
		return false, fmt.Errorf("check replayed label %q: %w", label, err)
	}
	return exists, nil
}

func validateReplayedPendingEventUID(ctx context.Context, tx *sql.Tx, projectID int64, eventUID *string) (*string, error) {
	if eventUID == nil || strings.TrimSpace(*eventUID) == "" {
		return nil, nil
	}
	var exists bool
	if err := tx.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM events WHERE project_id = $1 AND uid = $2)`,
		projectID, *eventUID).Scan(&exists); err != nil {
		return nil, fmt.Errorf("check replayed pending event %s: %w", *eventUID, err)
	}
	if !exists {
		return nil, nil
	}
	return eventUID, nil
}

// ExportFederationResetImportMappingsSQL streams every saved reset import
// mapping for a full backup. A project-scoped filter yields nothing because
// federation reset state and cross-project owner references do not travel in
// single-project portable exports. Filtered exports (IncludeDeleted == false)
// are refused while saved mappings exist because saved source_snapshot payloads
// cannot be filtered against deleted tasks until replay finishes.
func ExportFederationResetImportMappingsSQL(ctx context.Context, query db.CronQuery, filter db.ExportFilter) iter.Seq2[db.FederationResetImportMappingExport, error] {
	return func(yield func(db.FederationResetImportMappingExport, error) bool) {
		if filter.ProjectID != nil {
			return
		}
		if !filter.IncludeDeleted {
			rows, err := query(ctx, `SELECT 1 FROM federation_reset_import_mappings LIMIT 1`)
			if err != nil {
				yield(db.FederationResetImportMappingExport{}, err)
				return
			}
			hasSaved := rows.Next()
			rowsErr := rows.Err()
			closeErr := rows.Close()
			if rowsErr != nil {
				yield(db.FederationResetImportMappingExport{}, rowsErr)
				return
			}
			if closeErr != nil {
				yield(db.FederationResetImportMappingExport{}, closeErr)
				return
			}
			if hasSaved {
				yield(db.FederationResetImportMappingExport{}, errors.New("cannot export without deleted issues while a federation reset replay is in progress; wait for sync to finish or export with --include-deleted"))
			}
			return
		}
		rows, err := query(ctx, `
SELECT project_id, owner_project_id, source, external_id, object_type,
       issue_uid, comment_uid, link_from_uid, link_to_uid, link_type, label,
       source_updated_at, imported_at, observed_status, observed_status_at,
       pending_event_uid, remote_locator, source_snapshot
  FROM federation_reset_import_mappings
 ORDER BY project_id, owner_project_id, source, external_id, object_type`)
		if err != nil {
			yield(db.FederationResetImportMappingExport{}, err)
			return
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var r db.FederationResetImportMappingExport
			if err := rows.Scan(
				&r.ProjectID, &r.OwnerProjectID, &r.Source, &r.ExternalID, &r.ObjectType,
				&r.IssueUID, &r.CommentUID, &r.LinkFromUID, &r.LinkToUID, &r.LinkType, &r.Label,
				&r.SourceUpdatedAt, &r.ImportedAt, &r.ObservedStatus, &r.ObservedStatusAt,
				&r.PendingEventUID, &r.RemoteLocator, &r.SourceSnapshot,
			); err != nil {
				yield(db.FederationResetImportMappingExport{}, err)
				return
			}
			if !yield(r, nil) {
				return
			}
		}
		if err := rows.Err(); err != nil {
			yield(db.FederationResetImportMappingExport{}, err)
		}
	}
}

// ReplayFederationResetImportMapping validates and writes one saved reset
// import mapping inside a full restore or cutover transaction. When
// preserveStatus is false (ordinary restore), instance-private issue-status
// observations are cleared to match import_mappings replay semantics while
// preserving external identity mappings across a mid-reset backup.
func ReplayFederationResetImportMapping(ctx context.Context, tx *sql.Tx, rec *db.FederationResetImportMappingExport, preserveStatus bool) error {
	if rec == nil {
		return fmt.Errorf("nil federation reset import mapping")
	}
	if err := db.ValidateFederationResetImportMappingExport(*rec); err != nil {
		return err
	}
	var observedStatus, observedStatusAt, pendingEventUID, remoteLocator *string
	if preserveStatus {
		observedStatus = rec.ObservedStatus
		observedStatusAt = rec.ObservedStatusAt
		pendingEventUID = rec.PendingEventUID
		remoteLocator = rec.RemoteLocator
	}
	_, err := tx.ExecContext(ctx, `
INSERT INTO federation_reset_import_mappings(
	project_id, owner_project_id, source, external_id, object_type,
	issue_uid, comment_uid, link_from_uid, link_to_uid, link_type, label,
	source_updated_at, imported_at, observed_status, observed_status_at,
	pending_event_uid, remote_locator, source_snapshot
) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18)
ON CONFLICT(project_id, owner_project_id, source, external_id, object_type) DO UPDATE SET
	issue_uid = excluded.issue_uid,
	comment_uid = excluded.comment_uid,
	link_from_uid = excluded.link_from_uid,
	link_to_uid = excluded.link_to_uid,
	link_type = excluded.link_type,
	label = excluded.label,
	source_updated_at = excluded.source_updated_at,
	imported_at = excluded.imported_at,
	observed_status = excluded.observed_status,
	observed_status_at = excluded.observed_status_at,
	pending_event_uid = excluded.pending_event_uid,
	remote_locator = excluded.remote_locator,
	source_snapshot = excluded.source_snapshot`,
		rec.ProjectID, rec.OwnerProjectID, rec.Source, rec.ExternalID, rec.ObjectType,
		rec.IssueUID, rec.CommentUID, rec.LinkFromUID, rec.LinkToUID, rec.LinkType, rec.Label,
		rec.SourceUpdatedAt, rec.ImportedAt, observedStatus, observedStatusAt,
		pendingEventUID, remoteLocator, rec.SourceSnapshot,
	)
	return err
}
