package db

import (
	"context"
	"encoding/json/v2"
)

// ReopenRelayEvents makes the event deliveries above through owed again and
// returns how many were acknowledged. Deliveries the installed checkpoint shows
// the root accepted and then purged stay settled, so a restored root never
// receives them again.
func (p RelayResetProtocol) ReopenRelayEvents(ctx context.Context, tx Transaction, projectID int64, bindingUID string, epoch, through int64) (int, error) {
	purged, err := p.purgedRelayDeliveries(ctx, projectID, bindingUID, epoch, through)
	if err != nil {
		return 0, err
	}
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM federation_relay_outbox WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3 AND id>$4 AND acknowledged=1`, bindingUID, RelayStreamEvent, epoch, through).Scan(&count); err != nil {
		return 0, err
	}
	for _, id := range purged {
		var acknowledged int
		if err := tx.QueryRowContext(ctx, `SELECT acknowledged FROM federation_relay_outbox WHERE id=$1`, id).Scan(&acknowledged); err != nil {
			return 0, err
		}
		count -= acknowledged
	}
	if _, err := tx.ExecContext(ctx, `UPDATE federation_relay_outbox SET acknowledged=0,emitted=0 WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3 AND id>$4`, bindingUID, RelayStreamEvent, epoch, through); err != nil {
		return 0, err
	}
	for _, id := range purged {
		if _, err := tx.ExecContext(ctx, `UPDATE federation_relay_outbox SET acknowledged=1,emitted=1 WHERE id=$1`, id); err != nil {
			return 0, err
		}
	}
	return count, nil
}

// purgedRelayDeliveries lists event rows above after whose receipt the checkpoint
// carries without the event or its issue. A compacted event keeps its issue in
// the snapshot, so it is never listed.
func (p RelayResetProtocol) purgedRelayDeliveries(ctx context.Context, projectID int64, bindingUID string, epoch, after int64) ([]int64, error) {
	projectUID, err := p.Backend.ProjectUID(ctx, projectID)
	if err != nil {
		return nil, err
	}
	raw, found, err := p.Backend.Meta(ctx, RelayResetMetadataPrefix+projectUID)
	if err != nil || !found {
		return nil, err
	}
	var checkpoint RelayResetCheckpoint
	if err := json.Unmarshal([]byte(raw), &checkpoint, json.RejectUnknownMembers(true)); err != nil {
		return nil, err
	}
	pin, err := p.Backend.RootPin(ctx, projectUID, checkpoint.Manifest.KeyID)
	if err != nil {
		return nil, err
	}
	events, provenance, err := DecodeRootResetPayload(pin, checkpoint.Snapshot)
	if err != nil {
		return nil, err
	}
	projection := FoldEvents(remoteResetFoldEvents(events))
	accepted := map[string]string{}
	for _, receipt := range provenance.Receipts {
		accepted[receipt.EventUID] = receipt.ContentHash
	}
	for _, event := range events {
		delete(accepted, event.EventUID)
	}
	var purged []int64
	page := RelayRetainedPage{ProjectUID: projectUID, BindingUID: bindingUID, Stream: RelayStreamEvent, Epoch: epoch, After: after, Limit: relayResetSeedPageSize}
	for {
		rows, err := p.Backend.RelayOutboxPage(ctx, page)
		if err != nil || len(rows) == 0 {
			return purged, err
		}
		for _, row := range rows {
			page.After = row.Sequence
			if hash, ok := accepted[row.SourceUID]; !ok || hash != row.SourceHash {
				continue
			}
			var envelope RelayEnvelope
			if err := json.Unmarshal([]byte(row.Envelope), &envelope); err != nil {
				return nil, err
			}
			source, err := DecodeRelaySourceEvent(envelope.Body)
			if err != nil {
				return nil, err
			}
			if source.IssueUID != nil {
				if _, live := projection.Issues[*source.IssueUID]; !live {
					purged = append(purged, row.Sequence)
				}
			}
		}
	}
}
