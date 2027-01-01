package pgstore

import (
	"context"
	"database/sql"
	"errors"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
)

func (d *Store) activateRelayCheckpointTx(ctx context.Context, tx *sql.Tx, grant db.FederationEnrollment) (db.FederationEnrollment, error) {
	return d.relayReset(tx).ActivateCheckpoint(ctx, grant)
}

func (b relayResetBackend) Meta(ctx context.Context, key string) (string, bool, error) {
	var value string
	err := b.tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=$1`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, mapSQLError(err, nil)
	}
	return value, true, nil
}

func (b relayResetBackend) PutMeta(ctx context.Context, key, value string) error {
	_, err := b.tx.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES($1,$2) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, value)
	return err
}

func (b relayResetBackend) DeleteMeta(ctx context.Context, key string) error {
	_, err := b.tx.ExecContext(ctx, `DELETE FROM meta WHERE key=$1`, key)
	if err != nil {
		return mapSQLError(err, nil)
	}
	return nil
}

func (b relayResetBackend) RootPin(ctx context.Context, projectUID, keyID string) (db.RootKeyPin, error) {
	return rootPinTx(ctx, b.tx, projectUID, keyID)
}

func (b relayResetBackend) RelayUnacknowledgedEnvelopes(ctx context.Context, bindingUID string, epoch int64, keepStream string, boundaryID int64) ([]string, error) {
	rows, err := b.tx.QueryContext(ctx, `SELECT o.stream, o.envelope
FROM federation_relay_outbox o
WHERE o.binding_uid=$1 AND o.reset_epoch=$2
  AND (
    (o.acknowledged=0 AND (o.stream=$3 OR o.id>$4))
    OR (o.stream=$3 AND EXISTS(
      SELECT 1 FROM federation_relay_outbox e
      WHERE e.binding_uid=o.binding_uid
        AND e.reset_epoch=o.reset_epoch
        AND e.stream='events'
        AND e.acknowledged=0
        AND e.id>$4
        AND (e.source_uid=o.source_uid OR e.source_hash=o.source_hash)
    ))
  )
ORDER BY o.id`, bindingUID, epoch, keepStream, boundaryID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	type pendingRow struct {
		stream   string
		envelope string
	}
	var candidates []pendingRow
	for rows.Next() {
		var row pendingRow
		if err := rows.Scan(&row.stream, &row.envelope); err != nil {
			return nil, err
		}
		candidates = append(candidates, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	envelopes := make([]string, 0, len(candidates))
	for _, row := range candidates {
		if row.stream == db.RelayStreamReceipt {
			keep, err := feddb.RelayReceiptEnvelopeLiveTx(ctx, b.tx, row.envelope)
			if err != nil {
				return nil, err
			}
			if !keep {
				continue
			}
		}
		envelopes = append(envelopes, row.envelope)
	}
	return envelopes, nil
}

func (b relayResetBackend) SetRelayGrantEpoch(ctx context.Context, grantID, epoch int64) error {
	_, err := b.tx.ExecContext(ctx, `UPDATE federation_enrollments SET relay_reset_epoch=$1 WHERE id=$2`, epoch, grantID)
	return err
}

func (b relayResetBackend) QueueRelayBody(ctx context.Context, body feddb.RelayQueuedBody) error {
	return queueRelayBodyTx(ctx, b.tx, body.ProjectID, body.ProjectUID, body.Stream, body.SourceUID, body.SourceHash, body.Body, b.d.instanceUID, body.Grant)
}
