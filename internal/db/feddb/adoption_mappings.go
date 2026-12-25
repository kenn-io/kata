package feddb

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"time"

	"go.kenn.io/kata/internal/db"
)

const adoptionMappingRows = ` FROM import_mappings m
 JOIN issues i ON i.id=m.issue_id AND i.project_id=m.project_id
 LEFT JOIN comments c ON c.id=m.comment_id AND c.issue_id=i.id
 WHERE m.project_id=$1 AND (m.object_type IN ('issue','label') OR (m.object_type='comment' AND c.id IS NOT NULL))
 AND EXISTS (SELECT 1 FROM issue_sync_bindings b WHERE b.project_id=m.project_id AND b.source_key=m.source)`

// HasAdoptionMappings includes disabled bindings: a spoke must stop polling before joining.
func HasAdoptionMappings(ctx context.Context, tx *sql.Tx, projectID int64) (bool, error) {
	var found bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1`+adoptionMappingRows+`)`, projectID).Scan(&found)
	return found, err
}

// AdoptionMappings checks the actual baseline again inside the adoption transaction.
func AdoptionMappings(ctx context.Context, tx *sql.Tx, projectID int64, features string) (map[int64][]db.AdoptionMapping, error) {
	rows, err := tx.QueryContext(ctx, `SELECT i.id,m.source,m.external_id,COALESCE(c.uid,''),m.label,m.source_updated_at,m.source_snapshot,
 m.observed_status,CAST(m.observed_status_at AS TEXT)`+adoptionMappingRows+` ORDER BY CASE WHEN m.object_type='issue' THEN 0 ELSE 1 END, m.id`, projectID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	groups := make(map[int64][]db.AdoptionMapping)
	for rows.Next() {
		if len(groups) == 0 {
			if err := RequireEventFeatures(features, AdoptionMappingsFeature); err != nil {
				return nil, err
			}
		}
		var id int64
		var m db.AdoptionMapping
		var updated, raw, observedAt *string
		if err := rows.Scan(&id, &m.Source, &m.ExternalID, &m.CommentUID, &m.Label, &updated, &m.SourceSnapshot, &raw, &observedAt); err != nil {
			return nil, err
		}
		if updated != nil {
			stamp, err := time.Parse(time.RFC3339Nano, *updated)
			if err != nil {
				return nil, err
			}
			m.SourceUpdatedAt = &stamp
		}
		state, err := db.DecodeIssueStatusColumns(raw, observedAt, nil, nil)
		if err != nil {
			return nil, err
		}
		m.Observed = state.Observed
		groups[id] = append(groups[id], m)
	}
	return groups, rows.Err()
}

// ApplyAdoptionMappings also visits snapshots skipped in favor of the hub's copy.
func ApplyAdoptionMappings(ctx context.Context, tx *sql.Tx, projectID int64, events []db.FederationIngestEvent) error {
	for _, input := range events {
		ev := input.Event
		if ev.Type != "issue.snapshot" || ev.IssueUID == nil {
			continue
		}
		var doc db.IssueDocumentPayload
		if err := json.Unmarshal(ev.Payload, &doc); err != nil {
			return fmt.Errorf("%w: decode adoption snapshot: %v", db.ErrFederationIngestValidation, err)
		}
		if len(doc.ImportMappings) == 0 {
			continue
		}
		var issueID int64
		if err := tx.QueryRowContext(ctx, `SELECT id FROM issues WHERE project_id=$1 AND uid=$2`, projectID, *ev.IssueUID).Scan(&issueID); err != nil {
			return err
		}
		for _, m := range doc.ImportMappings {
			if m.CommentUID != "" || m.Label != nil {
				// A conflicting issue link leaves the hub's copy in charge of its comments and labels.
				var linked bool
				err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM import_mappings
 WHERE project_id=$1 AND source=$2 AND object_type='issue' AND issue_id=$3)`, projectID, m.Source, issueID).Scan(&linked)
				if err != nil {
					return err
				}
				if !linked {
					continue
				}
			}
			if err := m.Apply(ctx, tx, projectID, issueID); err != nil {
				return err
			}
		}
	}
	return nil
}
