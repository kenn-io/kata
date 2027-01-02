package feddb

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"

	"go.kenn.io/kata/internal/db"
)

// RelaySettledEventCache memoizes the set of events proved purged or compacted
// by the installed root reset checkpoint for one ingest transaction.
type RelaySettledEventCache struct {
	loaded  bool
	settled map[string]string
}

// Lookup reports whether eventUID was already accepted by the root authority
// and subsequently removed from the live event log (purged or compacted).
// On the root itself, federation_event_provenance is authoritative because the
// root only records provenance after inserting the event. On a relay or spoke,
// receipts may arrive ahead of live events on the receipt stream, so only an
// installed root reset checkpoint that carries the event's receipt while
// omitting the event proves the event is permanently settled.
func (c *RelaySettledEventCache) Lookup(
	ctx context.Context,
	tx db.Transaction,
	projectUID string,
	authorityUID string,
	localInstanceUID string,
	eventUID string,
	loadRootPin func(keyID string) (db.RootKeyPin, error),
) (string, bool, error) {
	var provenanceHash string
	err := tx.QueryRowContext(ctx, `SELECT content_hash FROM federation_event_provenance WHERE project_uid=$1 AND event_uid=$2`, projectUID, eventUID).Scan(&provenanceHash)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if authorityUID == localInstanceUID {
		return provenanceHash, true, nil
	}
	if !c.loaded {
		c.loaded = true
		var raw string
		err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=$1`, db.RelayResetMetadataPrefix+projectUID).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return "", false, nil
		}
		if err != nil {
			return "", false, err
		}
		var checkpoint db.RelayResetCheckpoint
		if err := json.Unmarshal([]byte(raw), &checkpoint, json.RejectUnknownMembers(true)); err != nil {
			return "", false, err
		}
		pin, err := loadRootPin(checkpoint.Manifest.KeyID)
		if err != nil {
			return "", false, err
		}
		events, provenance, err := db.DecodeRootResetPayload(pin, checkpoint.Snapshot)
		if err != nil {
			return "", false, err
		}
		settled := make(map[string]string, len(provenance.Receipts))
		for _, receipt := range provenance.Receipts {
			if receipt.ProjectUID == projectUID && receipt.AuthorityUID == authorityUID {
				settled[receipt.EventUID] = receipt.ContentHash
			}
		}
		for _, ev := range events {
			delete(settled, ev.EventUID)
		}
		c.settled = settled
	}
	hash, ok := c.settled[eventUID]
	return hash, ok, nil
}

// ReopenRelayEvents makes the event deliveries above through owed again and
// returns how many were acknowledged. Deliveries the installed checkpoint shows
// the root accepted and then purged stay settled, so a restored root never
// receives them again.
func (p RelayResetProtocol) ReopenRelayEvents(ctx context.Context, tx db.Transaction, projectID int64, bindingUID string, epoch, through int64) (int, error) {
	purged, err := p.purgedRelayDeliveries(ctx, tx, projectID, bindingUID, epoch, through)
	if err != nil {
		return 0, err
	}
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM federation_relay_outbox WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3 AND id>$4 AND acknowledged=1`, bindingUID, db.RelayStreamEvent, epoch, through).Scan(&count); err != nil {
		return 0, err
	}
	for _, id := range purged {
		var acknowledged int
		if err := tx.QueryRowContext(ctx, `SELECT acknowledged FROM federation_relay_outbox WHERE id=$1`, id).Scan(&acknowledged); err != nil {
			return 0, err
		}
		count -= acknowledged
	}
	if _, err := tx.ExecContext(ctx, `UPDATE federation_relay_outbox SET acknowledged=0,emitted=0 WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3 AND id>$4`, bindingUID, db.RelayStreamEvent, epoch, through); err != nil {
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
func (p RelayResetProtocol) purgedRelayDeliveries(ctx context.Context, tx db.Transaction, projectID int64, bindingUID string, epoch, after int64) ([]int64, error) {
	projectUID, err := p.Backend.ProjectUID(ctx, projectID)
	if err != nil {
		return nil, err
	}
	raw, found, err := p.Backend.Meta(ctx, db.RelayResetMetadataPrefix+projectUID)
	if err != nil || !found {
		return nil, err
	}
	var checkpoint db.RelayResetCheckpoint
	if err := json.Unmarshal([]byte(raw), &checkpoint, json.RejectUnknownMembers(true)); err != nil {
		return nil, err
	}
	pin, err := p.Backend.RootPin(ctx, projectUID, checkpoint.Manifest.KeyID)
	if err != nil {
		return nil, err
	}
	events, provenance, err := db.DecodeRootResetPayload(pin, checkpoint.Snapshot)
	if err != nil {
		return nil, err
	}
	projection := db.FoldEvents(db.RemoteResetFoldEvents(events))
	accepted := map[string]string{}
	for _, receipt := range provenance.Receipts {
		accepted[receipt.EventUID] = receipt.ContentHash
	}
	for _, event := range events {
		delete(accepted, event.EventUID)
	}
	var purged []int64
	page := RelayRetainedPage{ProjectUID: projectUID, BindingUID: bindingUID, Stream: db.RelayStreamEvent, Epoch: epoch, After: after, Limit: relayResetSeedPageSize}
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
			var envelope db.RelayEnvelope
			if err := json.Unmarshal([]byte(row.Envelope), &envelope); err != nil {
				return nil, err
			}
			source, err := db.DecodeRelaySourceEvent(envelope.Body)
			if err != nil {
				return nil, err
			}
			if gone, err := relayEventPurged(ctx, tx, projection.Issues, source); err != nil {
				return nil, err
			} else if gone {
				purged = append(purged, row.Sequence)
			}
		}
	}
}

// relayEventPurged reports whether the checkpoint dropped the event's issue, or
// its link peer. A peer the checkpoint omits but this store still holds belongs
// to another project, so its link stays owed.
func relayEventPurged(ctx context.Context, tx db.Transaction, live map[string]db.FoldIssue, event db.RemoteEvent) (bool, error) {
	if event.IssueUID == nil {
		return false, nil
	}
	if _, ok := live[*event.IssueUID]; !ok {
		return true, nil
	}
	if event.Type != "issue.linked" || event.RelatedIssueUID == nil {
		return false, nil
	}
	if _, ok := live[*event.RelatedIssueUID]; ok {
		return false, nil
	}
	var stored bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM issues WHERE uid=$1)`, *event.RelatedIssueUID).Scan(&stored)
	return !stored, err
}
