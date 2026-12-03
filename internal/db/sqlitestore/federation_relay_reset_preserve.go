package sqlitestore

import (
	"context"

	"go.kenn.io/kata/internal/db"
)

func (b relayResetBackend) RelayPostCheckpointReceipts(ctx context.Context, projectID int64, projectUID string, epoch, sequence int64) ([]db.RelayRetainedReceiptRow, error) {
	rows, err := b.tx.QueryContext(ctx, `SELECT e.id,p.receipt,p.content_hash,p.reset_epoch,p.sequence,p.key_id
FROM events e JOIN federation_event_provenance p ON p.project_uid=? AND p.event_uid=e.uid
WHERE e.project_id=? AND (p.reset_epoch>? OR (p.reset_epoch=? AND p.sequence>?))
ORDER BY p.reset_epoch,p.sequence,e.uid`, projectUID, projectID, epoch, epoch, sequence)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var retained []db.RelayRetainedReceiptRow
	for rows.Next() {
		var row db.RelayRetainedReceiptRow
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
	return scanEvent(b.tx.QueryRowContext(ctx, eventSelectByID, eventID))
}

func (b relayResetBackend) RelayRetainedInboxEvents(ctx context.Context, projectID int64, bindingUID string) ([]db.RelayEventRef, error) {
	rows, err := b.tx.QueryContext(ctx, `SELECT DISTINCT i.source_uid,i.source_hash FROM federation_relay_inbox i JOIN events e ON e.uid=i.source_uid AND e.project_id=? WHERE i.binding_uid=? AND i.stream='events' AND i.accepted=1`, projectID, bindingUID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var refs []db.RelayEventRef
	for rows.Next() {
		var ref db.RelayEventRef
		if err := rows.Scan(&ref.EventUID, &ref.ContentHash); err != nil {
			return nil, err
		}
		refs = append(refs, ref)
	}
	return refs, rows.Err()
}
