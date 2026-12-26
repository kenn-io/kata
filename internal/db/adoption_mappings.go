package db

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// AdoptionMapping carries the provider identity and comparison baseline, never
// a local row ID, delivery intent, or provider locator.
type AdoptionMapping struct {
	Source          string                  `json:"source"`
	ExternalID      string                  `json:"external_id"`
	CommentUID      string                  `json:"comment_uid,omitempty"`
	Label           *string                 `json:"label,omitzero"`
	SourceUpdatedAt *time.Time              `json:"source_updated_at,omitzero"`
	SourceSnapshot  *SourceSnapshot         `json:"source_snapshot,omitzero"`
	Observed        *IssueStatusObservation `json:"observed,omitzero"`
}

// AdoptionMappingRows selects the stored mappings that an adoption carries.
const AdoptionMappingRows = ` FROM import_mappings m
 JOIN issues i ON i.id=m.issue_id AND i.project_id=m.project_id
 LEFT JOIN comments c ON c.id=m.comment_id AND c.issue_id=i.id
 WHERE m.project_id=$1 AND (m.object_type IN ('issue','label') OR (m.object_type='comment' AND c.id IS NOT NULL))
 AND EXISTS (SELECT 1 FROM issue_sync_bindings b WHERE b.project_id=m.project_id AND b.source_key=m.source)`

// HasAdoptionMappings includes disabled bindings: a spoke must stop polling before joining.
func HasAdoptionMappings(ctx context.Context, tx *sql.Tx, projectID int64) (bool, error) {
	var found bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1`+AdoptionMappingRows+`)`, projectID).Scan(&found)
	return found, err
}

// Apply stores the mapping for an adopted issue, label or comment.
func (m AdoptionMapping) Apply(ctx context.Context, tx *sql.Tx, projectID, issueID int64) error {
	kind := "issue"
	var comment sql.NullInt64
	if m.Label != nil {
		kind = "label"
	} else if m.CommentUID != "" {
		kind = "comment"
		err := tx.QueryRowContext(ctx, `SELECT id FROM comments WHERE issue_id=$1 AND uid=$2`, issueID, m.CommentUID).Scan(&comment)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
	}
	var updated, raw, observedAt *string
	if m.SourceUpdatedAt != nil {
		updated = new(m.SourceUpdatedAt.UTC().Format(time.RFC3339Nano))
	}
	if m.Observed != nil {
		raw = m.Observed.Raw
		observedAt = new(m.Observed.Version.UTC().Format(time.RFC3339Nano))
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO import_mappings
 (source,external_id,object_type,project_id,issue_id,comment_id,label,source_updated_at,source_snapshot,observed_status,observed_status_at)
 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)
 ON CONFLICT(source,external_id,object_type,project_id) DO NOTHING`, m.Source, m.ExternalID, kind, projectID, issueID, comment, m.Label, updated, m.SourceSnapshot, raw, observedAt)
	return err
}
