package sqlitestore

import (
	"context"
	"database/sql"
	"strings"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kit/search/sqlquery"
)

// ReadFederation reads a consistent federation projection and cursor.
func (d *Store) ReadFederation(ctx context.Context, in db.FederationReadParams) (db.FederationReadResult, error) {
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
			event, err := d.insertFederationBaselineEventsTx(ctx, tx, project, "federation")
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
			return db.ReadFederationEventPageWithOptions(ctx, tx, project, in.IssueUID, afterID, limit, false, includeBaselineCloses, func(where string, args ...any) ([]db.Event, error) {
				return (sqlquery.Query{SQL: strings.TrimSuffix(eventSelectByID, " WHERE e.id = ?") + where, Args: args}).All(ctx, tx, func(rows *sql.Rows) (db.Event, error) {
					return scanEvent(rows)
				})
			})
		}
		readEvents := func(afterID int64, limit int) ([]db.Event, error) {
			return feddb.ReadFederationMoveHistory(ctx, tx, afterID, limit, readPage)
		}
		out, err = db.ReadFederationTransaction(ctx, tx, in, project, binding, refresh, readEvents, false)
		return err
	}
	err := d.RetryTransient(ctx, func() error {
		var quiet bool
		var err error
		out, quiet, err = db.QuietFederationPoll(ctx, d, in, false)
		if quiet || err != nil {
			return err
		}
		tx, err := d.BeginTx(ctx, &sql.TxOptions{ReadOnly: !in.Metadata})
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		if err := run(tx); err != nil {
			return err
		}
		return tx.Commit()
	})
	return out, err
}
