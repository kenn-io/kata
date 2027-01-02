package pgstore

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
	args := []any{projectID, db.RelayStreamEvent, originInstanceUID}
	query := `WITH configured AS (
 SELECT relay_config FROM federation_bindings WHERE project_id=$1 AND role='spoke' AND relay_config IS NOT NULL
)
SELECT (SELECT COUNT(*) FROM configured),COUNT(o.id),COALESCE(MAX(e.id),0)
FROM configured c
JOIN federation_relay_outbox o ON o.binding_uid=c.relay_config::jsonb->>'binding_uid' AND o.reset_epoch=(c.relay_config::jsonb->>'reset_epoch')::BIGINT AND o.stream=$2
JOIN projects p ON p.uid=o.project_uid
LEFT JOIN events e ON e.uid=o.source_uid AND e.project_id=p.id
LEFT JOIN federation_event_provenance r ON r.project_uid=o.project_uid AND r.event_uid=o.source_uid AND r.content_hash=o.source_hash
WHERE o.envelope::jsonb->'path'->>0=$3 AND p.id=$1 AND r.event_uid IS NULL AND ` + authorizedProjectPredicate(ctx, "p.uid", &args)
	var configured int64
	err = d.QueryRowContext(ctx, query, args...).Scan(&configured, &count, &highWater)
	if err != nil {
		return 0, 0, false, err
	}
	if configured > 0 {
		var projectUID, rawCfg string
		if err := d.QueryRowContext(ctx, `SELECT p.uid, b.relay_config FROM projects p JOIN federation_bindings b ON b.project_id=p.id WHERE p.id=$1 AND b.role='spoke' AND b.relay_config IS NOT NULL`, projectID).Scan(&projectUID, &rawCfg); err == nil {
			var cfg db.RelayBindingConfig
			if json.Unmarshal([]byte(rawCfg), &cfg) == nil && cfg.BindingUID != "" {
				var extra int64
				txErr := d.withRepeatableReadTx(ctx, func(tx *sql.Tx) error {
					var err error
					extra, err = feddb.CountUnaccountedRelayPushHoldEnvelopesTx(ctx, tx, projectUID, cfg.BindingUID, cfg.ResetEpoch, originInstanceUID)
					return mapSQLError(err, nil)
				})
				if txErr != nil && !errors.Is(txErr, sql.ErrNoRows) {
					return 0, 0, false, txErr
				}
				count += extra
			}
		}
	}
	return count, highWater, configured > 0, nil
}
