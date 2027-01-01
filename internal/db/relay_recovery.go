package db

import "context"

// RelayCursorState summarizes one relay hop's durable stream positions at a
// single reset epoch so peers can detect backup rollbacks on either side.
type RelayCursorState struct {
	EventEmitted        int64
	EventAcknowledged   int64
	EventHead           int64
	EventAccepted       int64
	ReceiptEmitted      int64
	ReceiptAcknowledged int64
	ReceiptHead         int64
	ReceiptAccepted     int64
}

// RelayRootRollbackInfo reports whether a spoke holds root-authored history
// that a restored root hub rolled back past, without any sibling-relay edits
// waiting for their author relay to resend.
type RelayRootRollbackInfo struct {
	HasRootOnlyRollback bool
	RootOnlyCount       int
}

// RelayCursorStore exposes read-only relay stream cursor and rollback
// inspection for backup-restore recovery.
type RelayCursorStore interface {
	RelayBindingCursorState(ctx context.Context, bindingUID string, epoch int64) (RelayCursorState, error)
	RelayRootRollbackState(ctx context.Context, projectID int64, projectUID, bindingUID string, epoch, hubEventHead, hubReceiptHead int64) (RelayRootRollbackInfo, error)
}

// RelayQuarantineStore supports isolating a refused relay push subject group
// without blocking unrelated tasks in the outbox.
type RelayQuarantineStore interface {
	// HoldRelayPushQuarantine atomically records a push quarantine and removes
	// only its unaccepted outbox rows so unrelated tasks can advance past it.
	HoldRelayPushQuarantine(ctx context.Context, p RecordFederationQuarantineParams) (FederationQuarantine, error)
	// PendingRelayOutboxSourceUIDs returns unacknowledged outbound event UIDs
	// without marking rows emitted.
	PendingRelayOutboxSourceUIDs(ctx context.Context, bindingUID string, epoch int64) ([]string, error)
}

type relaySpokeRestorePreserveLocalKey struct{}

// WithRelaySpokeRestorePreserveLocal marks an InstallRelayReset call recovering
// a spoke restored behind its upstream hub so any post-restore local edits on a
// leaf spoke are preserved and re-queued into the new checkpoint epoch.
func WithRelaySpokeRestorePreserveLocal(ctx context.Context) context.Context {
	return context.WithValue(ctx, relaySpokeRestorePreserveLocalKey{}, true)
}

// RelaySpokeRestorePreserveLocal reports whether InstallRelayReset should
// preserve and re-queue unaccepted local-origin edits into the new epoch.
func RelaySpokeRestorePreserveLocal(ctx context.Context) bool {
	preserve, _ := ctx.Value(relaySpokeRestorePreserveLocalKey{}).(bool)
	return preserve
}
