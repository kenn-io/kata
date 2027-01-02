package pgstore

import (
	"context"
	"database/sql"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kit/search/sqlquery"
)

// ReadFederation reads a consistent federation projection and cursor.
func (s *Store) ReadFederation(ctx context.Context, in db.FederationReadParams) (db.FederationReadResult, error) {
	if out, quiet, err := db.QuietFederationPoll(ctx, s, in, true); quiet || err != nil {
		return out, err
	}
	var out db.FederationReadResult
	run := func(tx *sql.Tx) error {
		project, err := scanProject(tx.QueryRowContext(ctx, projectSelect+` WHERE id=$1 AND deleted_at IS NULL`, in.ProjectID))
		if err != nil {
			return err
		}
		binding, err := scanFederationBinding(tx.QueryRowContext(ctx, federationBindingSelect+` WHERE project_id=$1`, in.ProjectID))
		if err != nil {
			return err
		}
		refresh := func() (db.FederationBinding, error) {
			event, err := s.insertFederationBaselineEventsTx(ctx, tx, project, "federation")
			if err != nil {
				return binding, err
			}
			_, err = tx.ExecContext(ctx, `UPDATE federation_bindings SET replay_horizon_event_id=$1,pull_cursor_event_id=$2 WHERE project_id=$3`, event.ID, event.ID-1, project.ID)
			if err != nil {
				return binding, err
			}
			return scanFederationBinding(tx.QueryRowContext(ctx, federationBindingSelect+` WHERE project_id=$1`, project.ID))
		}
		includeBaselineCloses := db.RequireEventFeatures(in.Features, db.BaselineClosesEventFeature) == nil
		readPage := func(afterID int64, limit int) ([]db.Event, error) {
			return db.ReadFederationEventPageWithOptions(ctx, tx, project, in.IssueUID, afterID, limit, true, includeBaselineCloses, func(where string, args ...any) ([]db.Event, error) {
				return (sqlquery.Query{SQL: eventSelect + where, Args: args}).All(ctx, tx, func(rows *sql.Rows) (db.Event, error) {
					return scanEvent(rows)
				})
			})
		}
		readEvents := func(afterID int64, limit int) ([]db.Event, error) {
			return feddb.ReadFederationMoveHistory(ctx, tx, afterID, limit, readPage)
		}
		out, err = db.ReadFederationTransaction(ctx, tx, in, project, binding, refresh, readEvents, true)
		return err
	}
	runTx := s.withSerializableTx
	if !in.Metadata {
		// The page and cursor need one snapshot. Keep the transaction writable
		// for authorization fences, while leaving predicate locks to writers.
		runTx = s.withRepeatableReadTx
	}
	err := runTx(ctx, run)
	return out, err
}
