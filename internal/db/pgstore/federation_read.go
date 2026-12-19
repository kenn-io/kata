package pgstore

import (
	"context"
	"database/sql"
	"errors"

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
	project, err := s.ProjectByID(ctx, in.ProjectID)
	if err != nil {
		return nil, err
	}
	binding, err := s.FederationBindingByProject(ctx, in.ProjectID)
	if err != nil {
		return nil, err
	}
	if binding.Role != db.FederationRoleHub || !binding.Enabled {
		return nil, nil
	}
	page := &db.DirectReceiptPage{ProjectUID: project.UID, Receipts: make([]db.AttributionReceipt, 0)}
	active, err := s.RootAuthority(ctx, project.UID)
	if errors.Is(err, db.ErrNotFound) {
		page.SignsDirect = in.ReceiptAuthorityUID != ""
		return page, nil
	}
	if err != nil {
		return nil, err
	}
	page.KeyID = active.KeyID
	page.SignsDirect = in.ReceiptAuthorityUID != "" && active.AuthorityUID == in.ReceiptAuthorityUID
	transitions, err := s.RootKeyTransitions(ctx, project.UID)
	if err != nil {
		return nil, err
	}
	includeChain := in.ReceiptAuthorityUID == "" || in.ReceiptKeyID == "" || in.ReceiptKeyID != active.KeyID
	keyIDs := []string{active.KeyID}
	if includeChain {
		page.Root = &active
		root := active
		var chain []db.RootKeyTransition
		for {
			var found *db.RootKeyTransition
			for _, transition := range transitions {
				if transition.Next.KeyID != root.KeyID {
					continue
				}
				transitionCopy := transition
				found = &transitionCopy
				break
			}
			if found == nil {
				break
			}
			root, err = s.RootAuthorityKey(ctx, project.UID, found.PreviousKeyID)
			if err != nil {
				return nil, err
			}
			chain = append(chain, *found)
		}
		page.EnrollmentRoot = &root
		page.RootKeyTransitions = chain
		for _, transition := range chain {
			keyIDs = append(keyIDs, transition.PreviousKeyID, transition.Next.KeyID)
		}
	}
	if in.ReceiptAuthorityUID == "" {
		keyIDs = nil
	}
	page.Receipts, err = s.AttributionReceiptsAfter(ctx, project.UID, in.ReceiptEpoch, in.ReceiptAfter, in.Limit, keyIDs...)
	page.More = len(page.Receipts) == in.Limit
	return page, err
}
