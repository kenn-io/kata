package feddb

import (
	"context"
	"database/sql"

	"go.kenn.io/kata/internal/db"
)

// CommitFederationMoveResets returns only committed resets to an outer caller.
func CommitFederationMoveResets(ctx context.Context, resets []db.FederationProjectReset) {
	if capture, ok := ctx.Value(db.FederationMoveResetCaptureKey{}).(*db.FederationMoveResetCapture); ok {
		for _, reset := range resets {
			capture.Add(reset)
		}
	}
}

// RecordFederationProjectUIReset records a committed reset of one project for
// open stream clients and hands it to the caller's capture for publication.
func RecordFederationProjectUIReset(ctx context.Context, tx *sql.Tx, project db.Project, cursor int64) error {
	return db.RecordFederationMoveUIReset(ctx, tx, project, cursor)
}
