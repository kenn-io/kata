package sqlitestore

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"go.kenn.io/kata/internal/db"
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
		readPage := func(afterID int64, limit int) ([]db.Event, error) {
			return db.ReadFederationEventPage(ctx, tx, project, in.IssueUID, afterID, limit, false, func(where string, args ...any) ([]db.Event, error) {
				return (sqlquery.Query{SQL: strings.TrimSuffix(eventSelectByID, " WHERE e.id = ?") + where, Args: args}).All(ctx, tx, func(rows *sql.Rows) (db.Event, error) {
					return scanEvent(rows)
				})
			})
		}
		readEvents := func(afterID int64, limit int) ([]db.Event, error) {
			return db.ReadFederationMoveHistory(ctx, tx, afterID, limit, readPage)
		}
		out, err = db.ReadFederationTransaction(ctx, tx, in, project, binding, refresh, readEvents, false)
		if err == nil && in.ReceiptOptIn && in.IssueUID == "" && !in.Metadata && out.ResetAfterID == 0 && out.Binding.Role == db.FederationRoleHub && out.Binding.Enabled {
			out.DirectReceipts, err = d.readDirectReceiptPageTx(ctx, tx, project, in)
		}
		return err
	}
	err := d.RetryTransient(ctx, func() error {
		var quiet bool
		var err error
		out, quiet, err = db.QuietFederationPoll(ctx, d, in, false)
		if quiet || err != nil {
			if quiet && err == nil && in.ReceiptOptIn {
				out.DirectReceipts, err = d.readDirectReceiptPage(ctx, in)
			}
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

func (d *Store) readDirectReceiptPage(ctx context.Context, in db.FederationReadParams) (*db.DirectReceiptPage, error) {
	project, err := d.ProjectByID(ctx, in.ProjectID)
	if err != nil {
		return nil, err
	}
	binding, err := d.FederationBindingByProject(ctx, in.ProjectID)
	if err != nil {
		return nil, err
	}
	if binding.Role != db.FederationRoleHub || !binding.Enabled {
		return nil, nil
	}
	page := &db.DirectReceiptPage{ProjectUID: project.UID, Receipts: make([]db.AttributionReceipt, 0)}
	active, err := d.RootAuthority(ctx, project.UID)
	if errors.Is(err, db.ErrNotFound) {
		page.SignsDirect = in.ReceiptAuthorityUID != ""
		return page, nil
	}
	if err != nil {
		return nil, err
	}
	page.KeyID = active.KeyID
	page.SignsDirect = in.ReceiptAuthorityUID != "" && active.AuthorityUID == in.ReceiptAuthorityUID
	transitions, err := d.RootKeyTransitions(ctx, project.UID)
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
			root, err = d.RootAuthorityKey(ctx, project.UID, found.PreviousKeyID)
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
	page.Receipts, err = d.AttributionReceiptsAfter(ctx, project.UID, in.ReceiptEpoch, in.ReceiptAfter, in.Limit, keyIDs...)
	page.More = len(page.Receipts) == in.Limit
	return page, err
}
