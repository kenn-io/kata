package db

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"time"
)

// AdoptionMapping carries the provider identity and comparison baseline, never
// a local row ID, delivery intent, or provider locator.
type AdoptionMapping struct {
	Source          string                  `json:"source"`
	ExternalID      string                  `json:"external_id"`
	CommentUID      string                  `json:"comment_uid,omitempty"`
	SourceUpdatedAt *time.Time              `json:"source_updated_at,omitzero"`
	SourceSnapshot  *SourceSnapshot         `json:"source_snapshot,omitzero"`
	Observed        *IssueStatusObservation `json:"observed,omitzero"`
}

const adoptionMappingRows = ` FROM import_mappings m
 JOIN issues i ON i.id=m.issue_id AND i.project_id=m.project_id
 LEFT JOIN comments c ON c.id=m.comment_id AND c.issue_id=i.id
 WHERE m.project_id=$1 AND (m.object_type='issue' OR (m.object_type='comment' AND c.id IS NOT NULL))
 AND EXISTS (SELECT 1 FROM issue_sync_bindings b WHERE b.project_id=m.project_id AND b.source_key=m.source)`

// HasAdoptionMappings includes disabled bindings: a spoke must stop polling before joining.
func HasAdoptionMappings(ctx context.Context, tx *sql.Tx, projectID int64) (bool, error) {
	var found bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1`+adoptionMappingRows+`)`, projectID).Scan(&found)
	return found, err
}

// AdoptionMappings checks the actual baseline again inside the adoption transaction.
func AdoptionMappings(ctx context.Context, tx *sql.Tx, projectID int64, features string) (map[int64][]AdoptionMapping, error) {
	rows, err := tx.QueryContext(ctx, `SELECT i.id,m.source,m.external_id,COALESCE(c.uid,''),m.source_updated_at,m.source_snapshot,
 m.observed_status,CAST(m.observed_status_at AS TEXT)`+adoptionMappingRows+` ORDER BY m.id`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	groups := make(map[int64][]AdoptionMapping)
	for rows.Next() {
		if len(groups) == 0 {
			if err := RequireEventFeatures(features, AdoptionMappingsFeature); err != nil {
				return nil, err
			}
		}
		var id int64
		var m AdoptionMapping
		var updated, raw, observedAt *string
		if err := rows.Scan(&id, &m.Source, &m.ExternalID, &m.CommentUID, &updated, &m.SourceSnapshot, &raw, &observedAt); err != nil {
			return nil, err
		}
		if updated != nil {
			stamp, err := time.Parse(time.RFC3339Nano, *updated)
			if err != nil {
				return nil, err
			}
			m.SourceUpdatedAt = &stamp
		}
		state, err := DecodeIssueStatusColumns(raw, observedAt, nil, nil)
		if err != nil {
			return nil, err
		}
		m.Observed = state.Observed
		groups[id] = append(groups[id], m)
	}
	return groups, rows.Err()
}

// ApplyAdoptionMappings also visits snapshots skipped in favor of the hub's copy.
func ApplyAdoptionMappings(ctx context.Context, tx *sql.Tx, projectID int64, events []FederationIngestEvent) error {
	for _, input := range events {
		ev := input.Event
		if ev.Type != "issue.snapshot" || ev.IssueUID == nil {
			continue
		}
		var doc IssueDocumentPayload
		if err := json.Unmarshal(ev.Payload, &doc); err != nil {
			return fmt.Errorf("%w: decode adoption snapshot: %v", ErrFederationIngestValidation, err)
		}
		if len(doc.ImportMappings) == 0 {
			continue
		}
		var issueID int64
		if err := tx.QueryRowContext(ctx, `SELECT id FROM issues WHERE project_id=$1 AND uid=$2`, projectID, *ev.IssueUID).Scan(&issueID); err != nil {
			return err
		}
		for _, m := range doc.ImportMappings {
			if err := m.apply(ctx, tx, projectID, issueID); err != nil {
				return err
			}
		}
	}
	return nil
}

func (m AdoptionMapping) apply(ctx context.Context, tx *sql.Tx, projectID, issueID int64) error {
	if m.Source == "" || m.ExternalID == "" || (m.Observed != nil && m.Observed.Version.IsZero()) {
		return fmt.Errorf("%w: invalid adoption mapping for %q %q", ErrFederationIngestValidation, m.Source, m.ExternalID)
	}
	kind := "issue"
	var comment sql.NullInt64
	if m.CommentUID != "" {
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
	result, err := tx.ExecContext(ctx, `INSERT INTO import_mappings
 (source,external_id,object_type,project_id,issue_id,comment_id,source_updated_at,source_snapshot,observed_status,observed_status_at)
 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
 ON CONFLICT(source,external_id,object_type,project_id) DO NOTHING`, m.Source, m.ExternalID, kind, projectID, issueID, comment, updated, m.SourceSnapshot, raw, observedAt)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n > 0 {
		return err
	}
	var existing int64
	var prior sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT issue_id,comment_id FROM import_mappings
 WHERE source=$1 AND external_id=$2 AND object_type=$3 AND project_id=$4`, m.Source, m.ExternalID, kind, projectID).Scan(&existing, &prior); err != nil {
		return err
	}
	if existing != issueID || prior != comment {
		return fmt.Errorf("%w: %s %s %s already maps to issue %d (comment %d), cannot map to issue %d (comment %d)", ErrFederationIngestValidation, m.Source, kind, m.ExternalID, existing, prior.Int64, issueID, comment.Int64)
	}
	return nil
}
