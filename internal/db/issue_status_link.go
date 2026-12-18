package db

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"time"
)

// IssueStatusLink selects a verified existing object. A nil remote removes
// only a status link, never a content mapping.
type IssueStatusLink struct {
	Binding     IssueSyncBinding
	Issue       Issue
	Actor       string
	Remote      *IssuePublicationRemote
	StaleBefore time.Time
}

// ErrIssueStatusConflict indicates an incompatible status link.
var ErrIssueStatusConflict = errors.New("status link conflict")

// ErrIssueStatusLinkNotFound distinguishes an absent link from a missing binding.
var ErrIssueStatusLinkNotFound = fmt.Errorf("status link not found: %w", ErrNotFound)

// ChangeIssueStatusLink uses publication's project lock and local event log.
// It never adopts content or enters the create recovery journal.
func (a IssuePublicationSQL) ChangeIssueStatusLink(ctx context.Context, in IssueStatusLink) (ImportMapping, []Event, error) {
	var mapping ImportMapping
	var events []Event
	err := a.Transact(ctx, in.Binding.ProjectID, func(tx *sql.Tx) error {
		events = nil
		mapping = ImportMapping{}
		b, err := a.Binding(ctx, tx, in.Binding.ID)
		if err != nil {
			return err
		}
		if b.ProjectID != in.Binding.ProjectID || b.SourceKey != in.Binding.SourceKey || !b.UpdatedAt.Equal(in.Binding.UpdatedAt) {
			return ErrIssueSyncBindingChanged
		}
		if err := a.RejectSpoke(ctx, tx, b.ProjectID); err != nil {
			return err
		}
		if strings.TrimSpace(in.Actor) == "" {
			return ErrImportValidation
		}
		g := IssuePublicationGuard{ProjectID: b.ProjectID, IssueID: in.Issue.ID, ProjectUID: in.Issue.ProjectUID, IssueUID: in.Issue.UID}
		issue, err := a.guardedIssue(ctx, tx, g)
		if err != nil {
			return err
		}
		var id sql.NullInt64
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT MIN(id),COUNT(*) FROM import_mappings WHERE project_id=$1 AND issue_id=$2 AND source=$3 AND object_type='issue'`, b.ProjectID, issue.ID, b.SourceKey).Scan(&id, &count); err != nil {
			return err
		}
		if count > 0 {
			mapping, err = a.MappingByID(ctx, tx, id.Int64)
			if err != nil {
				return err
			}
			if count != 1 || !mapping.StatusOnly {
				return fmt.Errorf("%w: issue already has a content mapping in this source", ErrIssueStatusConflict)
			}
		}
		kind := IssueStatusLinkedEventType
		if in.Remote == nil {
			if count == 0 {
				return ErrIssueStatusLinkNotFound
			}
			// Serialize unlink with status delivery, including admission of an outbound write.
			q := `SELECT sync_started_at IS NOT NULL AND sync_started_at >= $2 FROM issue_sync_status WHERE binding_id=$1`
			if a.Postgres {
				q += " FOR UPDATE"
			}
			var busy bool
			if err := tx.QueryRowContext(ctx, q, b.ID, a.Time(in.StaleBefore)).Scan(&busy); err != nil {
				return err
			}
			if busy {
				return ErrIssueSyncAlreadyRunning
			}
			if _, err := tx.ExecContext(ctx, `UPDATE issue_sync_status SET sync_started_at=NULL WHERE binding_id=$1 AND sync_started_at < $2`, b.ID, a.Time(in.StaleBefore)); err != nil {
				return err
			}
			kind = IssueStatusUnlinkedEventType
			if _, err := tx.ExecContext(ctx, `DELETE FROM import_mappings WHERE id=$1 AND status_only`, mapping.ID); err != nil {
				return err
			}
		} else {
			if count != 0 {
				if mapping.ExternalID == in.Remote.ExternalID {
					return nil
				}
				return fmt.Errorf("%w: issue already linked in this source", ErrIssueStatusConflict)
			}
			mapping, err = a.insertStatusLink(ctx, tx, b, issue, *in.Remote)
			if err != nil {
				return err
			}
		}
		payload, err := json.Marshal(map[string]string{"provider": b.Provider, "source": b.SourceKey, "external_id": mapping.ExternalID})
		if err != nil {
			return err
		}
		event, err := a.InsertEvent(ctx, tx, g, kind, in.Actor, string(payload))
		if err != nil {
			return err
		}
		events = []Event{event}
		return nil
	})
	return mapping, events, err
}

func (a IssuePublicationSQL) insertStatusLink(ctx context.Context, tx *sql.Tx, b IssueSyncBinding, i Issue, r IssuePublicationRemote) (ImportMapping, error) {
	var zero ImportMapping
	if r.ExternalID == "" || (r.Status != "open" && r.Status != "closed") {
		return zero, ErrImportValidation
	}
	if r.Status != i.Status {
		return zero, fmt.Errorf("%w: Kata is %s and the upstream task is %s", ErrIssueStatusConflict, i.Status, r.Status)
	}
	if err := rejectPublicationRoot(ctx, tx, i.ID); err != nil {
		return zero, err
	}
	if pending, err := a.pending(ctx, tx, i.ProjectUID); err != nil {
		return zero, err
	} else if pending != nil && (pending.IssueUID == i.UID || (pending.BindingID == b.ID && pending.Remote != nil && pending.Remote.ExternalID == r.ExternalID)) {
		return zero, a.pendingError(ctx, tx, pending)
	}
	for _, alias := range r.LegacyExternalIDs {
		if alias == "" || alias == r.ExternalID {
			continue
		}
		if _, err := a.MappingBySource(ctx, tx, b.ProjectID, b.SourceKey, alias); err == nil {
			return zero, fmt.Errorf("%w: remote alias already mapped", ErrIssueStatusConflict)
		} else if !errors.Is(err, ErrNotFound) {
			return zero, err
		}
	}
	var observed, raw, sourceUpdated any
	if !r.Version.IsZero() {
		observed = r.Version.UTC().Format(time.RFC3339Nano)
		raw = r.RawStatus
	}
	if r.SourceUpdatedAt != nil && !r.SourceUpdatedAt.IsZero() {
		sourceUpdated = r.SourceUpdatedAt.UTC().Format(time.RFC3339Nano)
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO import_mappings(source,external_id,object_type,status_only,project_id,issue_id,remote_locator,observed_status,observed_status_at,source_updated_at)
 VALUES($1,$2,'issue',TRUE,$3,$4,NULLIF($5,''),$6,$7,$8) ON CONFLICT(source,external_id,object_type,project_id) DO NOTHING`, b.SourceKey, r.ExternalID, i.ProjectID, i.ID, r.Locator, raw, observed, sourceUpdated)
	if err != nil {
		return zero, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return zero, err
	}
	if n == 0 {
		return zero, fmt.Errorf("%w: remote object already mapped", ErrIssueStatusConflict)
	}
	return a.MappingBySource(ctx, tx, b.ProjectID, b.SourceKey, r.ExternalID)
}
