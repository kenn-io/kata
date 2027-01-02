package sqlitestore

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
)

// A hop ACK is delivery, not root acceptance. Retained source intent survives
// compaction; an exact validated root receipt is what clears negotiated pending
// state. A compacted source has no backend-local event high-water ID to report.
func (d *Store) pendingRelayRootStats(ctx context.Context, projectID int64, originInstanceUID string) (count, highWater int64, negotiated bool, err error) {
	args := []any{projectID, db.RelayStreamEvent, originInstanceUID, projectID}
	query := `WITH configured AS (
 SELECT relay_config FROM federation_bindings WHERE project_id=? AND role='spoke' AND relay_config IS NOT NULL
)
SELECT (SELECT COUNT(*) FROM configured),COUNT(o.id),COALESCE(MAX(e.id),0)
FROM configured c
JOIN federation_relay_outbox o ON o.binding_uid=json_extract(c.relay_config,'$.binding_uid') AND o.reset_epoch=json_extract(c.relay_config,'$.reset_epoch') AND o.stream=?
JOIN projects p ON p.uid=o.project_uid
LEFT JOIN events e ON e.uid=o.source_uid AND e.project_id=p.id
LEFT JOIN federation_event_provenance r ON r.project_uid=o.project_uid AND r.event_uid=o.source_uid AND r.content_hash=o.source_hash
WHERE json_extract(o.envelope,'$.path[0]')=? AND p.id=? AND r.event_uid IS NULL AND ` + authorizedProjectPredicate(ctx, "p.uid", &args)
	var configured int64
	err = d.QueryRowContext(ctx, query, args...).Scan(&configured, &count, &highWater)
	if err != nil {
		return 0, 0, false, err
	}
	if configured > 0 {
		var projectUID, rawCfg string
		if err := d.QueryRowContext(ctx, `SELECT p.uid, b.relay_config FROM projects p JOIN federation_bindings b ON b.project_id=p.id WHERE p.id=? AND b.role='spoke' AND b.relay_config IS NOT NULL`, projectID).Scan(&projectUID, &rawCfg); err == nil {
			var cfg db.RelayBindingConfig
			if json.Unmarshal([]byte(rawCfg), &cfg) == nil && cfg.BindingUID != "" {
				tx, txErr := d.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
				if txErr == nil {
					extra, extraErr := feddb.CountUnaccountedRelayPushHoldEnvelopesTx(ctx, tx, projectUID, cfg.BindingUID, cfg.ResetEpoch, originInstanceUID)
					_ = tx.Rollback()
					if extraErr != nil && !errors.Is(extraErr, sql.ErrNoRows) {
						return 0, 0, false, extraErr
					}
					count += extra
				}
			}
		}
	}
	return count, highWater, configured > 0, nil
}
