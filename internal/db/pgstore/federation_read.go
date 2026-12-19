package pgstore

import (
	"context"
	"database/sql"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kit/search/sqlquery"
)

// ReadFederation reads a consistent federation projection and cursor.
func (s *Store) ReadFederation(ctx context.Context, in db.FederationReadParams) (db.FederationReadResult, error) {
	if out, quiet, err := db.QuietFederationPoll(ctx, s, in, true); quiet || err != nil {
		if quiet && err == nil && in.ReceiptOptIn {
			out.DirectReceipts, err = s.readDirectReceiptPage(ctx, in)
		}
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
		readPage := func(afterID int64, limit int) ([]db.Event, error) {
			return db.ReadFederationEventPage(ctx, tx, project, in.IssueUID, afterID, limit, true, func(where string, args ...any) ([]db.Event, error) {
				return (sqlquery.Query{SQL: eventSelect + where, Args: args}).All(ctx, tx, func(rows *sql.Rows) (db.Event, error) {
					return scanEvent(rows)
				})
			})
		}
		readEvents := func(afterID int64, limit int) ([]db.Event, error) {
			return db.ReadFederationMoveHistory(ctx, tx, afterID, limit, readPage)
		}
		out, err = db.ReadFederationTransaction(ctx, tx, in, project, binding, refresh, readEvents, true)
		if err == nil && in.ReceiptOptIn && in.IssueUID == "" && !in.Metadata && out.ResetAfterID == 0 && out.Binding.Role == db.FederationRoleHub && out.Binding.Enabled {
			out.DirectReceipts, err = s.readDirectReceiptPageTx(ctx, tx, project, in)
		}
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

func (s *Store) readDirectReceiptPage(ctx context.Context, in db.FederationReadParams) (*db.DirectReceiptPage, error) {
	// One statement observes the binding, root and receipt head in one snapshot.
	// Anything except a known, caught-up root takes the transactional path.
	if in.ReceiptEpoch > 0 && in.ReceiptAfter >= 0 && in.Limit > 0 && in.Limit <= 1000 && in.ReceiptKeyID != "" {
		var uid, authority string
		err := s.QueryRowContext(ctx, `SELECT p.uid,k.authority_uid FROM projects p
			JOIN federation_bindings b ON b.project_id=p.id AND b.role='hub' AND b.enabled=1
			JOIN federation_root_keys k ON k.project_uid=p.uid AND k.active=1
			WHERE p.id=$1 AND p.deleted_at IS NULL AND k.key_id=$2
			AND NOT EXISTS (SELECT 1 FROM federation_event_provenance r WHERE r.project_uid=p.uid AND (r.reset_epoch,r.sequence)>($3,$4))`,
			in.ProjectID, in.ReceiptKeyID, in.ReceiptEpoch, in.ReceiptAfter).Scan(&uid, &authority)
		if err == nil {
			return &db.DirectReceiptPage{ProjectUID: uid, KeyID: in.ReceiptKeyID, SignsDirect: in.ReceiptAuthorityUID != "" && authority == in.ReceiptAuthorityUID, Receipts: []db.AttributionReceipt{}}, nil
		}
		if err != sql.ErrNoRows {
			return nil, err
		}
	}
	var page *db.DirectReceiptPage
	err := s.withRepeatableReadTx(ctx, func(tx *sql.Tx) error {
		project, err := scanProject(tx.QueryRowContext(ctx, projectSelect+` WHERE id=$1 AND deleted_at IS NULL`, in.ProjectID))
		if err != nil {
			return err
		}
		binding, err := scanFederationBinding(tx.QueryRowContext(ctx, federationBindingSelect+` WHERE project_id=$1`, in.ProjectID))
		if err != nil {
			return err
		}
		if binding.Role != db.FederationRoleHub || !binding.Enabled {
			return nil
		}
		page, err = s.readDirectReceiptPageTx(ctx, tx, project, in)
		return err
	})
	return page, err
}
