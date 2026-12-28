package mcpevent

import (
	"context"
	"database/sql"
	"fmt"
	"iter"

	"go.kenn.io/kata/internal/db"
)

// SubscriptionExportOf converts a stored row to its export form.
func SubscriptionExportOf(s db.MCPEventSubscription) db.MCPEventSubscriptionExport {
	return db.MCPEventSubscriptionExport{
		ID: s.ID, PrincipalAuthority: s.PrincipalAuthority, PrincipalSubject: s.PrincipalSubject, PrincipalKey: s.PrincipalKey,
		Actor: s.Actor, EventName: s.EventName, Arguments: string(s.Arguments), CallbackURL: s.CallbackURL,
		SecretEnc: s.SecretEnc, PreviousSecretEnc: s.PreviousSecretEnc, PreviousSecretUntil: s.PreviousSecretUntil,
		VerifiedAt: s.VerifiedAt, Incarnation: s.Incarnation, Generation: s.Generation,
		State: string(s.State), EndReason: s.EndReason, ExpiresAt: s.ExpiresAt,
		Dirty: s.Dirty, CatalogVersion: s.CatalogVersion, PendingKind: string(s.PendingKind), PendingMessageID: s.PendingMessageID,
		PendingBody: s.PendingBody, AttemptCount: s.AttemptCount,
		NextAttemptAt: s.NextAttemptAt, ClaimToken: s.ClaimToken, ClaimUntil: s.ClaimUntil, FailedSince: s.FailedSince,
		FailedAttempts: s.FailedAttempts, LastDeliveryAt: s.LastDeliveryAt, LastError: s.LastError,
		DeadLetterCount: s.DeadLetterCount, EndedAt: s.EndedAt, CreatedAt: s.CreatedAt, UpdatedAt: s.UpdatedAt,
	}
}

// ExportMCPEventSubscriptionsSQL streams every subscription for a full
// backup. A project-scoped filter yields nothing: subscriptions belong to
// principals, not projects, and callbacks must not follow partial data.
func ExportMCPEventSubscriptionsSQL(ctx context.Context, query db.CronQuery, filter db.ExportFilter) iter.Seq2[db.MCPEventSubscriptionExport, error] {
	return func(yield func(db.MCPEventSubscriptionExport, error) bool) {
		if filter.ProjectID != nil {
			return
		}
		rows, err := query(ctx, "SELECT "+mcpEventColumns+" FROM mcp_event_subscriptions ORDER BY id")
		if err != nil {
			yield(db.MCPEventSubscriptionExport{}, err)
			return
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			s, err := scanMCPEvent(rows)
			if !yield(SubscriptionExportOf(s), err) || err != nil {
				return
			}
		}
		if err := rows.Err(); err != nil {
			yield(db.MCPEventSubscriptionExport{}, err)
		}
	}
}

// ReplayMCPEventSubscription validates and writes one backup row inside the
// backend's restore transaction. Full restore and cutover only. The scan
// position never travels in a backup, so the restored daemon marks every
// active subscription dirty once: a restore can roll an inbox back.
func ReplayMCPEventSubscription(ctx context.Context, tx *sql.Tx, record *db.MCPEventSubscriptionExport) error {
	if record == nil {
		return fmt.Errorf("nil mcp event subscription")
	}
	s := record.Subscription()
	if err := db.ValidateMCPEventSubscription(s); err != nil {
		return err
	}
	return mcpEventUpsertTx(ctx, tx, s)
}
