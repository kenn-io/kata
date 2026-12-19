package pgstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federationcoord"
)

func attributionReceiptsAfterQuery(ctx context.Context, tx interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, projectUID string, epoch, after int64, limit int, keyIDs []string) ([]db.AttributionReceipt, error) {
	if epoch <= 0 || after < 0 || limit <= 0 || limit > 1000 {
		return nil, errors.New("invalid receipt cursor or limit")
	}
	args := []any{projectUID, epoch, after}
	query := `SELECT receipt FROM federation_event_provenance WHERE project_uid=$1 AND (reset_epoch,sequence)>($2,$3)`
	if len(keyIDs) > 0 {
		places := make([]string, len(keyIDs))
		for i, keyID := range keyIDs {
			places[i] = fmt.Sprintf("$%d", len(args)+1)
			args = append(args, keyID)
		}
		query += ` AND key_id IN (` + strings.Join(places, ",") + `)` //nolint:gosec // G202: only generated placeholders are concatenated; values stay bound.
	}
	args = append(args, limit)
	query += fmt.Sprintf(" ORDER BY reset_epoch,sequence LIMIT $%d", len(args)) //nolint:gosec // G202: only the generated placeholder number is interpolated.
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	receipts := make([]db.AttributionReceipt, 0, limit)
	for rows.Next() {
		receipt, err := readReceipt(rows)
		if err != nil {
			return nil, err
		}
		receipts = append(receipts, receipt)
	}
	return receipts, rows.Err()
}

func readDirectReceiptStateTx(ctx context.Context, tx *sql.Tx, projectID int64) (db.DirectReceiptState, error) {
	return db.ReadDirectReceiptState(ctx, tx, projectID)
}

// DirectReceiptState reads the local negotiated direct-receipt cursor.
func (d *Store) DirectReceiptState(ctx context.Context, projectID int64) (db.DirectReceiptState, error) {
	return db.ReadDirectReceiptState(ctx, d, projectID)
}

// Reuse the transaction's binding, root pin, metadata and UI reset operations.
type directReceiptBackend struct{ relayResetBackend }

func (b directReceiptBackend) ReceiptsAfter(ctx context.Context, projectUID string, in db.FederationReadParams, keys []string) ([]db.AttributionReceipt, error) {
	return attributionReceiptsAfterQuery(ctx, b.tx, projectUID, in.ReceiptEpoch, in.ReceiptAfter, in.Limit, keys)
}

func (b directReceiptBackend) RotateRoot(ctx context.Context, transition db.RootKeyTransition) error {
	return b.d.rotateRootAuthorityTx(ctx, b.tx, transition)
}

func (b directReceiptBackend) AttributionSource(ctx context.Context, projectID int64, receipt db.AttributionReceipt) (db.RemoteEvent, error) {
	return attributionSourceTx(ctx, b.tx, projectID, receipt)
}

func (b directReceiptBackend) PersistReceipt(ctx context.Context, receipt db.AttributionReceipt, refs []db.EntityProvenance) error {
	return persistReceiptTx(ctx, b.tx, receipt, refs, true)
}

func (d *Store) readDirectReceiptPageTx(ctx context.Context, tx *sql.Tx, project db.Project, in db.FederationReadParams) (*db.DirectReceiptPage, error) {
	return db.ReadDirectReceiptPage(ctx, directReceiptBackend{relayResetBackend{d: d, tx: tx}}, project.UID, in)
}

// ApplyDirectReceiptPage verifies and commits one direct-receipt page atomically.
func (d *Store) ApplyDirectReceiptPage(ctx context.Context, binding db.FederationBinding, state db.DirectReceiptState, page *db.DirectReceiptPage) error {
	if page == nil {
		return nil
	}
	return d.withProjectAccessTx(ctx, func(tx *sql.Tx) error {
		backend := directReceiptBackend{relayResetBackend{d: d, tx: tx}}
		return db.ApplyDirectReceiptPageTx(ctx, tx, backend, binding, state, page, federationcoord.RelayRootTransitionPath)
	})
}
