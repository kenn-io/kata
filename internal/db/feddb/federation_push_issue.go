package feddb

import (
	"context"

	"go.kenn.io/kata/internal/db"
)

const federationMaterializingPageSize = 100

// PendingFederationMaterializingEventID returns the latest unacknowledged local
// create, snapshot or move of issueUID above the project's push cursor, or zero
// when no unacknowledged materializing event remains. A later move or snapshot
// supersedes an earlier creation. It reads only the issue's own events, so an
// unrelated push backlog is never loaded.
func PendingFederationMaterializingEventID(ctx context.Context, store db.Storage, projectID, cursor int64, issueUID string) (int64, error) {
	return pendingFederationIssueEventID(ctx, store, projectID, cursor, issueUID, []string{"issue.created", "issue.snapshot", "issue.moved"})
}

// PendingFederationMoveSourceEventID returns the latest unacknowledged local
// pushable event of issueUID above the source project's push cursor, or zero
// when none remains. Move recovery uses this so pending source changes needed
// by a move snapshot (for example, an edit to an already-synced comment) are
// pushed before retrying the destination move while leaving later unrelated
// source events pending.
func PendingFederationMoveSourceEventID(ctx context.Context, store db.Storage, projectID, cursor int64, issueUID string) (int64, error) {
	return pendingFederationIssueEventID(ctx, store, projectID, cursor, issueUID, nil)
}

func pendingFederationIssueEventID(ctx context.Context, store db.Storage, projectID, cursor int64, issueUID string, types []string) (int64, error) {
	// This is internal federation transport over a binding the caller already
	// validated, and a delivery must see every event of the issue, including a
	// source project outside the request's scope. The read is keyed by one issue
	// and returns only an event ID, so it exposes no row to the caller and must
	// not record source or linked issues in the request's exposure registry.
	ctx = db.WithoutIssueRegistries(db.WithAuthorizedProjects(ctx, nil))
	var latest int64
	for afterID := cursor; ; {
		events, err := store.EventsAfter(ctx, db.EventsAfterParams{AfterID: afterID, ProjectID: projectID, IssueUID: issueUID, Types: types, Limit: federationMaterializingPageSize})
		if err != nil {
			return 0, err
		}
		for _, event := range events {
			// The project query also returns moves that left this project.
			if event.ProjectID != projectID || event.OriginInstanceUID != store.InstanceUID() {
				continue
			}
			if len(types) == 0 {
				if _, pushable := db.LookupFederationEventType(event.Type); !pushable {
					continue
				}
			}
			acknowledged, err := store.IsFederationEventAcknowledged(ctx, projectID, event.UID)
			if err != nil {
				return 0, err
			}
			if !acknowledged {
				latest = event.ID
			}
		}
		if len(events) < federationMaterializingPageSize {
			return latest, nil
		}
		afterID = events[len(events)-1].ID
	}
}
