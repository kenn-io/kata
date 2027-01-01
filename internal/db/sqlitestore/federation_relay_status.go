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
	if configured == 0 {
		return count, highWater, false, nil
	}
	// Held push quarantine records remain unaccepted outbound intent even after
	// moving aside from the active outbox.
	var projectUID string
	uidArgs := []any{projectID}
	if pErr := d.QueryRowContext(ctx, `SELECT uid FROM projects p WHERE p.id=? AND `+authorizedProjectPredicate(ctx, "p.uid", &uidArgs), uidArgs...).Scan(&projectUID); pErr != nil {
		if errors.Is(pErr, sql.ErrNoRows) {
			return count, highWater, true, nil
		}
		return 0, 0, false, pErr
	}
	prefix := feddb.RelayHeldOutboxPrefix(projectUID)
	rows, err := d.QueryContext(ctx,
		`SELECT value FROM meta WHERE substr(key,1,length(?))=?`,
		prefix, prefix)
	if err != nil {
		return 0, 0, false, err
	}
	var held []db.RelayHeldOutboxRecord
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			_ = rows.Close()
			return 0, 0, false, err
		}
		var rec db.RelayHeldOutboxRecord
		if json.Unmarshal([]byte(raw), &rec) == nil {
			held = append(held, rec)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, 0, false, err
	}
	if err := rows.Close(); err != nil {
		return 0, 0, false, err
	}
	for _, rec := range held {
		if len(rec.Envelope.Path) == 0 || rec.Envelope.Path[0] != originInstanceUID {
			continue
		}
		var hasReceipt bool
		if err := d.QueryRowContext(ctx,
			`SELECT EXISTS(SELECT 1 FROM federation_event_provenance WHERE project_uid=? AND event_uid=? AND content_hash=?)`,
			projectUID, rec.SourceUID, rec.SourceHash,
		).Scan(&hasReceipt); err != nil {
			return 0, 0, false, err
		}
		if hasReceipt {
			continue
		}
		count++
		var evID int64
		if err := d.QueryRowContext(ctx, `SELECT id FROM events WHERE project_id=? AND uid=?`, projectID, rec.SourceUID).Scan(&evID); err == nil && evID > highWater {
			highWater = evID
		}
	}
	return count, highWater, true, nil
}
