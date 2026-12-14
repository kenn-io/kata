package db

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"strings"
	"time"
)

// ErrIssueStatusLinkRequired identifies mappings reserved for explicit links.
var ErrIssueStatusLinkRequired = fmt.Errorf("%w: Roam block mappings require an explicit link in the destination project", ErrImportValidation)

// Roam mappings confer permission to update a block. Generic imports and
// project moves must never manufacture that permission.
func rejectManualLinkSource(source string) error {
	if strings.HasPrefix(source, "roam-research:") {
		return ErrIssueStatusLinkRequired
	}
	return nil
}

// CheckNewIssueStatusSource refuses to adopt mappings imported before the
// provider reserved its namespace. Run only on first enable, under the project lock.
func CheckNewIssueStatusSource(ctx context.Context, tx Transaction, p UpsertIssueSyncBindingParams) error {
	if p.Provider != "roam-research" {
		return nil
	}
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM import_mappings WHERE project_id=$1 AND source=$2 AND object_type='issue')`, p.ProjectID, p.SourceKey).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return fmt.Errorf("%w: existing imports conflict with the requested Roam source", ErrImportValidation)
	}
	return nil
}

// IssueStatusLinkParams identifies both sides of a manual status link. Unlink
// resolves the external identity from the issue under the project lock.
type IssueStatusLinkParams struct {
	ProjectID, IssueID   int64
	ProjectUID, IssueUID string
	ExternalID, Actor    string
	StaleBefore          time.Time
}

// IssueStatusLinkStore edits existing issue mappings without publishing or importing.
type IssueStatusLinkStore interface {
	LinkIssueStatus(context.Context, IssueStatusLinkParams) (ImportMapping, []Event, error)
	UnlinkIssueStatus(context.Context, IssueStatusLinkParams) (ImportMapping, []Event, error)
}

// LinkIssueStatus attaches an existing block without manufacturing intent.
func (a IssuePublicationSQL) LinkIssueStatus(ctx context.Context, p IssueStatusLinkParams) (ImportMapping, []Event, error) {
	if strings.TrimSpace(p.ExternalID) == "" {
		return ImportMapping{}, nil, fmt.Errorf("%w: block UID is required", ErrImportValidation)
	}
	return a.changeIssueStatusLink(ctx, p, false)
}

// UnlinkIssueStatus discards the mapping and its pending intent together.
func (a IssuePublicationSQL) UnlinkIssueStatus(ctx context.Context, p IssueStatusLinkParams) (ImportMapping, []Event, error) {
	return a.changeIssueStatusLink(ctx, p, true)
}

func (a IssuePublicationSQL) changeIssueStatusLink(ctx context.Context, p IssueStatusLinkParams, unlink bool) (ImportMapping, []Event, error) {
	if strings.TrimSpace(p.Actor) == "" || p.StaleBefore.IsZero() {
		return ImportMapping{}, nil, fmt.Errorf("%w: missing link actor or claim horizon", ErrImportValidation)
	}
	g := IssuePublicationGuard{ProjectID: p.ProjectID, ProjectUID: p.ProjectUID, IssueID: p.IssueID, IssueUID: p.IssueUID}
	var mapping ImportMapping
	var events []Event
	err := a.Transact(ctx, p.ProjectID, func(tx *sql.Tx) error {
		events = nil
		if err := a.RejectSpoke(ctx, tx, p.ProjectID); err != nil {
			return err
		}
		b, err := a.Binding(ctx, tx, p.ProjectID)
		if err != nil {
			return err
		}
		if b.Provider != "roam-research" {
			return ErrIssueSyncProjectAlreadyBound
		}
		if !unlink && !b.Enabled {
			return ErrIssueSyncNotEnabled
		}
		if _, err := a.guardedIssue(ctx, tx, g); err != nil {
			return err
		}
		owned, err := a.owner(ctx, tx, p.ProjectID, p.IssueID, b.SourceKey)
		if err != nil {
			return err
		}
		if unlink && owned == nil {
			return ErrNotFound
		}
		if !unlink && owned != nil {
			if owned.ExternalID != p.ExternalID {
				return fmt.Errorf("%w: issue already links to a different block", ErrImportValidation)
			}
			mapping = *owned
			return nil
		}
		// Admission releases its read transaction before dispatch. Serialize with
		// claim acquisition so a live or retiring write cannot outlast its link.
		result, err := tx.ExecContext(ctx, `UPDATE issue_sync_status SET sync_started_at=NULL
   WHERE binding_id=$1 AND (sync_started_at IS NULL OR sync_started_at<$2)`, b.ID, a.Time(p.StaleBefore))
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return ErrIssueSyncAlreadyRunning
		}
		kind := "issue.sync_linked"
		if unlink {
			kind = "issue.sync_unlinked"
			mapping = *owned
			if _, err := tx.ExecContext(ctx, `DELETE FROM import_mappings WHERE id=$1`, mapping.ID); err != nil {
				return err
			}
		} else {
			if _, err := tx.ExecContext(ctx, `INSERT INTO import_mappings(source,external_id,object_type,project_id,issue_id)
    VALUES($1,$2,'issue',$3,$4) ON CONFLICT(source,external_id,object_type,project_id) DO NOTHING`, b.SourceKey, p.ExternalID, p.ProjectID, p.IssueID); err != nil {
				return err
			}
			mapping, err = a.MappingBySource(ctx, tx, p.ProjectID, b.SourceKey, p.ExternalID)
			if err != nil {
				return err
			}
			if mapping.IssueID == nil || *mapping.IssueID != p.IssueID {
				return fmt.Errorf("%w: block already maps to another issue", ErrImportValidation)
			}
		}
		payload, err := json.Marshal(map[string]string{"provider": b.Provider, "source_key": b.SourceKey, "external_id": mapping.ExternalID})
		if err != nil {
			return err
		}
		event, err := a.InsertEvent(ctx, tx, g, kind, p.Actor, string(payload))
		if err != nil {
			return err
		}
		events = []Event{event}
		return nil
	})
	return mapping, events, err
}
