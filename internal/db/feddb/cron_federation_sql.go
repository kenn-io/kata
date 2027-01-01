package feddb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/crondb"
)

// RequireRepresentableWorkflows refuses to replace a project's history while
// it retains a workflow document this version cannot decode, whether in an
// event, a tombstone, or a restored row. Resets would otherwise discard
// evidence a compatible version needs for recovery.
func RequireRepresentableWorkflows(ctx context.Context, tx *sql.Tx, projectID int64) error {
	if err := crondb.CheckRetainedWorkflowSnapshots(ctx, tx, db.Project{ID: projectID}); err != nil {
		return err
	}
	_, err := crondb.CronSQL{Query: tx}.WorkflowsForReplay(ctx, db.CronList{ProjectID: projectID, IncludeDeleted: true}, true)
	if errors.Is(err, cron.ErrInvalid) {
		return fmt.Errorf("%w: retained workflow row: %w", db.ErrFederationIngestValidation, err)
	}
	return err
}

// RequireRepresentableCheckpoint refuses to overwrite an installed reset
// checkpoint whose snapshot retains an undecodable workflow document.
func RequireRepresentableCheckpoint(snapshot db.RootResetSnapshot) error {
	return db.EachResetSourceEvent(snapshot, func(event db.RemoteEvent) error {
		return crondb.RepresentableWorkflowEvent(event.EventUID, event.Type, string(event.Payload))
	})
}

// CronMaterializationNeeded reports whether a federated rebuild must rewrite
// cron rows. Those rows derive only from cron events, so an ingest batch that
// accepted none leaves them unchanged; nil accepted UIDs mean a full rebuild.
func CronMaterializationNeeded(events []db.FoldEvent, acceptedEventUIDs []string) bool {
	if acceptedEventUIDs == nil {
		return true
	}
	accepted := make(map[string]bool, len(acceptedEventUIDs))
	for _, uid := range acceptedEventUIDs {
		accepted[uid] = true
	}
	for _, event := range events {
		if accepted[event.UID] && db.EventRequiredFeatures(event.Type) == db.CronEventFeature {
			return true
		}
	}
	return false
}
