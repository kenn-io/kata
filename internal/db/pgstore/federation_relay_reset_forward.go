package pgstore

import (
	"context"
	"database/sql"
	"errors"

	"go.kenn.io/kata/internal/db"
)

func (b relayResetBackend) SeedRetainedRelayEvents(ctx context.Context, grant db.FederationEnrollment, projectUID string, covered map[string]struct{}, stream string) error {
	if grant.ProjectID == nil {
		return db.ErrNotFound
	}
	projectID := *grant.ProjectID
	var after int64
	for {
		// #nosec G202 -- The event-type predicate is fixed; values use placeholders.
		rows, err := b.tx.QueryContext(ctx, `SELECT e.id FROM events e WHERE e.project_id=$1 AND e.id>$2 AND `+pgFederationPushEventTypeCondition("e.type")+` ORDER BY e.id LIMIT 100`, projectID, after)
		if err != nil {
			return err
		}
		var ids []int64
		for rows.Next() {
			var id int64
			if err = rows.Scan(&id); err != nil {
				break
			}
			ids = append(ids, id)
		}
		if err == nil {
			err = rows.Err()
		}
		_ = rows.Close()
		if err != nil {
			return err
		}
		if len(ids) == 0 {
			return nil
		}
		for _, id := range ids {
			event, err := scanEvent(b.tx.QueryRowContext(ctx, eventSelect+` WHERE e.id=$1`, id))
			if err != nil {
				return err
			}
			if _, ok := covered[event.UID]; ok {
				continue
			}
			source := db.RemoteEventFromStored(event)
			crossing, err := relayEventCrossesProjectTx(ctx, b.tx, projectID, source)
			if err != nil {
				return err
			}
			if crossing {
				continue
			}
			if stream == db.RelayStreamEvent {
				body, err := db.EncodeRelaySourceEvent(source)
				if err != nil {
					return err
				}
				if err := queueRelayBodyTx(ctx, b.tx, projectID, projectUID, db.RelayStreamEvent, event.UID, event.ContentHash, body, b.d.instanceUID, grant); err != nil {
					return err
				}
				continue
			}
			var receipt string
			err = b.tx.QueryRowContext(ctx, `SELECT receipt FROM federation_event_provenance WHERE project_uid=$1 AND event_uid=$2`, projectUID, event.UID).Scan(&receipt)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if err == nil {
				if err := queueRelayBodyTx(ctx, b.tx, projectID, projectUID, db.RelayStreamReceipt, event.UID, event.ContentHash, []byte(receipt), b.d.instanceUID, grant); err != nil {
					return err
				}
			}
		}
		after = ids[len(ids)-1]
	}
}

func (b relayResetBackend) RelayServingBinding(ctx context.Context, projectID int64) (db.FederationBinding, error) {
	binding, _, err := b.d.relayServingBindingTx(ctx, b.tx, projectID, db.RelayProtocolVersion)
	return binding, err
}

func (b relayResetBackend) UpstreamRelayGrant(ctx context.Context, bindingUID string) (db.FederationEnrollment, error) {
	return b.d.upstreamRelayGrantTx(ctx, b.tx, bindingUID)
}

func (b relayResetBackend) RelayGrant(ctx context.Context, bindingUID, capability string) (db.FederationEnrollment, error) {
	return b.d.relayGrantTx(ctx, b.tx, bindingUID, capability)
}

func (b relayResetBackend) SeedRelayArtifactManifests(ctx context.Context, grant db.FederationEnrollment, projectUID string) error {
	return b.d.seedRelayArtifactManifestsTx(ctx, b.tx, grant, projectUID)
}

func (b relayResetBackend) RelayAcceptedInboxPage(ctx context.Context, page db.RelayRetainedPage) ([]db.RelayRetainedEnvelopeRow, error) {
	rows, err := b.tx.QueryContext(ctx, `SELECT sequence,source_uid,source_hash,envelope FROM federation_relay_inbox WHERE project_uid=$1 AND binding_uid=$2 AND stream=$3 AND reset_epoch=$4 AND sequence>$5 AND accepted=1 ORDER BY sequence LIMIT $6`, page.ProjectUID, page.BindingUID, page.Stream, page.Epoch, page.After, page.Limit)
	if err != nil {
		return nil, err
	}
	return scanRetainedEnvelopeRows(rows)
}

func (b relayResetBackend) RelayOutboxPage(ctx context.Context, page db.RelayRetainedPage) ([]db.RelayRetainedEnvelopeRow, error) {
	if page.UnemittedOnly {
		rows, err := b.tx.QueryContext(ctx, `SELECT id,source_uid,source_hash,envelope FROM federation_relay_outbox WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3 AND emitted=0 AND id>$4 ORDER BY id LIMIT $5`, page.BindingUID, page.Stream, page.Epoch, page.After, page.Limit)
		if err != nil {
			return nil, mapSQLError(err, nil)
		}
		return scanRetainedEnvelopeRows(rows)
	}
	rows, err := b.tx.QueryContext(ctx, `SELECT id,source_uid,source_hash,envelope FROM federation_relay_outbox WHERE project_uid=$1 AND binding_uid=$2 AND stream=$3 AND reset_epoch=$4 AND id>$5 ORDER BY id LIMIT $6`, page.ProjectUID, page.BindingUID, page.Stream, page.Epoch, page.After, page.Limit)
	if err != nil {
		return nil, err
	}
	return scanRetainedEnvelopeRows(rows)
}

func scanRetainedEnvelopeRows(rows *sql.Rows) ([]db.RelayRetainedEnvelopeRow, error) {
	defer func() { _ = rows.Close() }()
	var page []db.RelayRetainedEnvelopeRow
	for rows.Next() {
		var row db.RelayRetainedEnvelopeRow
		if err := rows.Scan(&row.Sequence, &row.SourceUID, &row.SourceHash, &row.Envelope); err != nil {
			return nil, err
		}
		page = append(page, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return page, rows.Close()
}
