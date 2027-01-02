package pgstore

import (
	"context"
	"errors"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
)

func (b relayResetBackend) RelayPostCheckpointReceipts(ctx context.Context, projectID int64, projectUID string, _, _ int64) ([]feddb.RelayRetainedReceiptRow, error) {
	rows, err := b.tx.QueryContext(ctx, `SELECT COALESCE(e.id,0),p.receipt,p.content_hash,p.reset_epoch,p.sequence,p.key_id
FROM federation_event_provenance p LEFT JOIN events e ON e.project_id=$2 AND e.uid=p.event_uid
WHERE p.project_uid=$1 AND (e.id IS NOT NULL OR EXISTS (SELECT 1 FROM federation_entity_provenance ep WHERE ep.project_uid=p.project_uid AND ep.event_uid=p.event_uid))
ORDER BY p.reset_epoch,p.sequence,p.event_uid`, projectUID, projectID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var retained []feddb.RelayRetainedReceiptRow
	for rows.Next() {
		var row feddb.RelayRetainedReceiptRow
		if err := rows.Scan(&row.EventID, &row.Receipt, &row.ContentHash, &row.ResetEpoch, &row.Sequence, &row.KeyID); err != nil {
			return nil, err
		}
		retained = append(retained, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return retained, rows.Close()
}

func (b relayResetBackend) StoredEvent(ctx context.Context, eventID int64) (db.Event, error) {
	return scanEvent(b.tx.QueryRowContext(ctx, eventSelect+` WHERE e.id=$1`, eventID))
}

func (b relayResetBackend) StoredEventByUID(ctx context.Context, projectID int64, eventUID string) (db.Event, bool, error) {
	ev, err := scanEvent(b.tx.QueryRowContext(ctx, eventSelect+` WHERE e.project_id=$1 AND e.uid=$2`, projectID, eventUID))
	if errors.Is(err, db.ErrNotFound) {
		return db.Event{}, false, nil
	}
	return ev, err == nil, err
}

func (b relayResetBackend) DisplacedRelayReceiptAlive(ctx context.Context, witness db.DisplacedRelayReceipt) (bool, error) {
	return feddb.DisplacedRelayReceiptAlive(ctx, b.tx, witness)
}
