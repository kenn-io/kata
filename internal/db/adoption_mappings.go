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
	Label           *string                 `json:"label,omitzero"`
	SourceUpdatedAt *time.Time              `json:"source_updated_at,omitzero"`
	SourceSnapshot  *SourceSnapshot         `json:"source_snapshot,omitzero"`
	Observed        *IssueStatusObservation `json:"observed,omitzero"`
}

// ErrAdoptionPendingStatus blocks joining until the provider receives local changes.
var ErrAdoptionPendingStatus = errors.New("a status change is queued: enable sync, wait for delivery, disable sync, and join again")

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
func AdoptionMappings(ctx context.Context, tx *sql.Tx, projectID int64, features string) (map[int64][]AdoptionMapping, error) {
	rows, err := tx.QueryContext(ctx, `SELECT i.id,m.source,m.external_id,COALESCE(c.uid,''),m.label,m.pending_event_uid IS NOT NULL AND i.deleted_at IS NULL AS pending,m.source_updated_at,m.source_snapshot,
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
		var pending bool
		var id int64
		var m AdoptionMapping
		var updated, raw, observedAt *string
		if err := rows.Scan(&id, &m.Source, &m.ExternalID, &m.CommentUID, &m.Label, &pending, &updated, &m.SourceSnapshot, &raw, &observedAt); err != nil {
			return nil, err
		}
		if pending {
			return nil, ErrAdoptionPendingStatus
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
		if err := applySnapshotMappings(ctx, tx, projectID, issueID, doc.ImportMappings); err != nil {
			return err
		}
	}
	return nil
}

// Resolve issue ownership before comments and labels, regardless of snapshot order.
func applySnapshotMappings(ctx context.Context, tx *sql.Tx, projectID, issueID int64, mappings []AdoptionMapping) error {
	conflicts := make(map[string]bool)
	for _, m := range mappings {
		if m.Label != nil || m.CommentUID != "" {
			continue
		}
		owner, err := m.issueOwner(ctx, tx, projectID)
		if err != nil {
			return err
		}
		if owner != 0 && owner != issueID {
			conflicts[m.Source] = true
		}
	}
	for _, m := range mappings {
		if conflicts[m.Source] {
			continue
		}
		if err := m.apply(ctx, tx, projectID, issueID); err != nil {
			return err
		}
	}
	return nil
}

func (m AdoptionMapping) issueOwner(ctx context.Context, tx *sql.Tx, projectID int64) (int64, error) {
	keys := []string{m.ExternalID}
	if m.SourceSnapshot != nil {
		keys = append(keys, m.SourceSnapshot.LegacyExternalIDs...)
	}
	for _, key := range keys {
		var owner int64
		err := tx.QueryRowContext(ctx, `SELECT issue_id FROM import_mappings WHERE project_id=$1 AND source=$2 AND object_type='issue' AND external_id=$3`, projectID, m.Source, key).Scan(&owner)
		if !errors.Is(err, sql.ErrNoRows) {
			return owner, err
		}
	}
	return 0, nil
}

func (m AdoptionMapping) apply(ctx context.Context, tx *sql.Tx, projectID, issueID int64) error {
	if m.Source == "" || m.ExternalID == "" || (m.Observed != nil && m.Observed.Version.IsZero()) {
		return fmt.Errorf("%w: invalid adoption mapping for %q %q", ErrFederationIngestValidation, m.Source, m.ExternalID)
	}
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
