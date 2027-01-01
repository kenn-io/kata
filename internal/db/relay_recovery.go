package db

import (
	"context"
	"errors"
)

// RelayHeldOutboxMetadataPrefix stores durable immutable relay outbox envelopes
// held aside by per-task push quarantine so unrelated tasks can advance while
// retry, lifecycle checks, pending stats, and compaction keep the exact body.
const RelayHeldOutboxMetadataPrefix = "federation_relay_held_outbox."

// RelayHeldOutboxKey returns the metadata key for one held outbound relay event.
func RelayHeldOutboxKey(projectUID, sourceUID string) string {
	return RelayHeldOutboxMetadataPrefix + projectUID + "." + sourceUID
}

// RelayRootRollbackMetadataPrefix records the installed root manifest epoch
// when a relay installed a root-only backup rollback checkpoint so downstream
// children receiving that forwarded checkpoint reconcile rolled-back root edits.
const RelayRootRollbackMetadataPrefix = "federation_relay_root_rollback."

// RelayRootRollbackKey returns the metadata key recording a root-rollback epoch.
func RelayRootRollbackKey(projectUID string) string {
	return RelayRootRollbackMetadataPrefix + projectUID
}

// RelayHeldOutboxRecord is the durable immutable outbox payload kept while a
// task's push edits are isolated in quarantine.
type RelayHeldOutboxRecord struct {
	BindingUID   string        `json:"binding_uid"`
	Stream       string        `json:"stream"`
	ResetEpoch   int64         `json:"reset_epoch"`
	SourceUID    string        `json:"source_uid"`
	SourceHash   string        `json:"source_hash"`
	Envelope     RelayEnvelope `json:"envelope"`
	QuarantineID int64         `json:"quarantine_id,omitempty"`
}

// ErrRelayResetNeedsUpstream reports that an intermediate relay has no
// installed root checkpoint yet and must obtain one from its upstream before
// issuing a fresh checkpoint to a child.
var ErrRelayResetNeedsUpstream = errors.New("relay has no installed root checkpoint to forward")

// RelayCursorState summarizes one relay hop's durable stream positions and
// endpoint digests at a single reset epoch so peers can detect backup rollbacks
// and sequence-identity divergence on either side.
type RelayCursorState struct {
	EventEmitted        int64
	EventAcknowledged   int64
	EventHead           int64
	EventHeadDigest     string
	EventAccepted       int64
	EventAcceptedDigest string
	ReceiptAcknowledged int64
	ReceiptHead         int64
	ReceiptHeadDigest   string
	ReceiptAccepted     int64
}

// RelayRootRollbackQuery carries the upstream hub's advertised stream heads and
// digests for root-only rollback detection.
type RelayRootRollbackQuery struct {
	ProjectID        int64
	ProjectUID       string
	BindingUID       string
	Epoch            int64
	HubEventHead     int64
	HubEventDigest   string
	HubReceiptHead   int64
	HubReceiptDigest string
}

// RelayRootRollbackInfo reports whether a spoke holds root-authored history
// that a restored root hub rolled back past, without any sibling-relay edits
// waiting for their author relay to resend.
type RelayRootRollbackInfo struct {
	HasRootOnlyRollback bool
	RootOnlyCount       int
}

// RelayCursorStore exposes read-only relay stream cursor, digest, and rollback
// inspection for backup-restore recovery.
type RelayCursorStore interface {
	RelayBindingCursorState(ctx context.Context, bindingUID string, epoch int64) (RelayCursorState, error)
	RelayOutboxDigestAt(ctx context.Context, bindingUID, stream string, epoch, sequence int64) (string, bool, error)
	RelayRootRollbackState(ctx context.Context, q RelayRootRollbackQuery) (RelayRootRollbackInfo, error)
	// RelayCheckpointMetadata returns the root manifest epoch of the currently
	// installed checkpoint and, if that checkpoint reconciled a root rollback,
	// its recorded rollback root epoch.
	RelayCheckpointMetadata(ctx context.Context, projectUID string) (installedRootEpoch int64, rollbackRootEpoch int64, err error)
	// RecordRelayCheckpointOmissions compares a restored root's re-created
	// recovery checkpoint provenance against local live root receipts, records
	// displaced receipt witnesses for any non-local omissions, and reports
	// whether only root-authored events were omitted and no local reset blocker
	// is active.
	RecordRelayCheckpointOmissions(ctx context.Context, projectID int64, projectUID, bindingUID string, epoch int64, checkpointReceiptUIDs map[string]struct{}) (bool, error)
}

// RelayQuarantineStore supports isolating a refused relay push subject group
// without blocking unrelated tasks in the outbox.
type RelayQuarantineStore interface {
	// HoldRelayPushQuarantine atomically persists a push quarantine (merging into
	// an existing active push quarantine when mergeQuarantineID > 0 or on conflict
	// for first_event_id), saves each event's immutable outbox envelope in
	// durable hold metadata, and removes those unaccepted rows from the active
	// outbox so unrelated tasks can advance.
	HoldRelayPushQuarantine(ctx context.Context, p RecordFederationQuarantineParams, mergeQuarantineID int64) (FederationQuarantine, error)
	// HeldRelayPushEvents decodes durable held-outbox source events for
	// eventUIDs when the local events table no longer holds them (for example
	// after an unrelated root reset checkpoint replaced local history).
	HeldRelayPushEvents(ctx context.Context, projectUID string, eventUIDs []string) ([]RemoteEvent, bool, error)
	// DeferRelayOutboxEvents atomically moves specified unacknowledged outbox
	// events to fresh tail sequence IDs (preserving exact immutable bodies) so
	// interleaved subject groups can be tested atomically without splitting a task.
	DeferRelayOutboxEvents(ctx context.Context, bindingUID string, epoch int64, sourceUIDs []string) error
	// CountPendingRelayOutboxEvents returns the count of unacknowledged outbound
	// event rows at (bindingUID, epoch) without marking rows emitted.
	CountPendingRelayOutboxEvents(ctx context.Context, bindingUID string, epoch int64) (int, error)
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

type relayRootRollbackInstallKey struct{}

// WithRelayRootRollbackInstall marks an InstallRelayReset call reconciling a
// root-only backup rollback so omitted root-authored receipts past the fresh
// checkpoint's high-water mark are dropped instead of replayed back onto the
// restored projection.
func WithRelayRootRollbackInstall(ctx context.Context) context.Context {
	return context.WithValue(ctx, relayRootRollbackInstallKey{}, true)
}

// RelayRootRollbackInstall reports whether InstallRelayReset is reconciling a
// root-only backup rollback.
func RelayRootRollbackInstall(ctx context.Context) bool {
	rollback, _ := ctx.Value(relayRootRollbackInstallKey{}).(bool)
	return rollback
}

type relayMinRootEpochKey struct{}

// WithRelayMinRootEpoch sets a minimum root manifest epoch floor for
// CreateRelayReset so a restored root whose retained checkpoints were lost
// issues a manifest epoch strictly above the recovering spoke's retained epoch.
func WithRelayMinRootEpoch(ctx context.Context, epoch int64) context.Context {
	if epoch <= 0 {
		return ctx
	}
	return context.WithValue(ctx, relayMinRootEpochKey{}, epoch)
}

// RelayMinRootEpoch returns the minimum root manifest epoch floor from ctx.
func RelayMinRootEpoch(ctx context.Context) int64 {
	epoch, _ := ctx.Value(relayMinRootEpochKey{}).(int64)
	return epoch
}
