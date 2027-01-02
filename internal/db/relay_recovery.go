package db

import (
	"context"
	"errors"
)

// RelayRootRollbackMetadataPrefix records the installed root manifest epoch
// when a relay installed a root-only backup rollback checkpoint so downstream
// children receiving that forwarded checkpoint reconcile rolled-back root edits.
const RelayRootRollbackMetadataPrefix = "federation_relay_root_rollback."

// RelayRootRollbackKey returns the metadata key recording a root-rollback epoch.
func RelayRootRollbackKey(projectUID string) string {
	return RelayRootRollbackMetadataPrefix + projectUID
}

// RelayPendingReplacementRootEpochPrefix records the minimum root manifest
// epoch a spoke must install via a fresh replacement checkpoint after
// activating a recovered hop epoch whose upstream manifest superseded the
// local installed manifest. Persisting it before epoch activation guarantees
// the replacement survives rewound acknowledged edits, transient HTTP 503s,
// and restarts.
const RelayPendingReplacementRootEpochPrefix = "federation_relay_pending_replacement_root_epoch."

// RelayPendingReplacementRootEpochKey returns the metadata key recording a
// pending replacement root manifest epoch for one project.
func RelayPendingReplacementRootEpochKey(projectUID string) string {
	return RelayPendingReplacementRootEpochPrefix + projectUID
}

// RelayDisplacedEventMetadataPrefix records inbound relay events that were
// rewound from federation_relay_inbox when an upstream hub replaced earlier
// sequence positions after a backup restore, so rollback reconciliation keeps
// visibility even after a lost ACK before receipts arrived.
const RelayDisplacedEventMetadataPrefix = "federation_relay_displaced_event."

// RelayDisplacedEventKey returns the metadata key for one displaced inbound event.
func RelayDisplacedEventKey(projectUID, eventUID string) string {
	return RelayDisplacedEventMetadataPrefix + projectUID + "." + eventUID
}

// DisplacedRelayEvent records one inbound relay event removed from the inbox
// suffix by a hub sequence-replacement rewind.
type DisplacedRelayEvent struct {
	ProjectUID        string `json:"project_uid"`
	EventUID          string `json:"event_uid"`
	OriginInstanceUID string `json:"origin_instance_uid"`
}

// ErrRelayResetNeedsUpstream reports that an intermediate relay has no
// installed root checkpoint yet and must obtain one from its upstream before
// issuing a fresh checkpoint to a child.
var ErrRelayResetNeedsUpstream = errors.New("relay has no installed root checkpoint to forward")

// RelayCursorState summarizes one relay hop's durable stream positions and
// endpoint digests at a single reset epoch so peers can detect backup rollbacks
// and sequence-identity divergence on either side.
type RelayCursorState struct {
	EventEmitted           int64
	EventAcknowledged      int64
	EventHead              int64
	EventHeadDigest        string
	EventAccepted          int64
	EventAcceptedDigest    string
	ReceiptAcknowledged    int64
	ReceiptHead            int64
	ReceiptHeadDigest      string
	ReceiptAccepted        int64
	ArtifactEmitted        int64
	ArtifactAcknowledged   int64
	ArtifactHead           int64
	ArtifactHeadDigest     string
	ArtifactAccepted       int64
	ArtifactAcceptedDigest string
	ArtifactOffered        int64
	ArtifactOfferedDigest  string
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

// RelayRootRollbackInfo reports whether a spoke holds history that a restored
// upstream hub rolled back past. HasRootOnlyRollback is true only when every
// rolled-back item is root-authored and no local reset blocker is active;
// HasAnyHubRollback is true whenever any displaced witness or inbox divergence
// exists past the hub's advertised heads, including mixed root + spoke history.
type RelayRootRollbackInfo struct {
	HasRootOnlyRollback bool
	HasAnyHubRollback   bool
	RootOnlyCount       int
}

// RelayCheckpointEntity identifies one entity present in a root reset snapshot.
type RelayCheckpointEntity struct {
	Kind      string
	EntityUID string
}

// RelayCheckpointMeta summarizes the currently installed root reset checkpoint
// and any active root-rollback marker for a project.
type RelayCheckpointMeta struct {
	InstalledRootEpoch   int64
	InstalledEntities    []RelayCheckpointEntity
	InstalledReceiptUIDs []string
	RollbackRootEpoch    int64
}

// RelayCursorStore exposes read-only relay stream cursor, digest, and rollback
// inspection for backup-restore recovery.
type RelayCursorStore interface {
	RelayBindingCursorState(ctx context.Context, bindingUID string, epoch int64) (RelayCursorState, error)
	RelayOutboxDigestAt(ctx context.Context, bindingUID, stream string, epoch, sequence int64) (string, bool, error)
	RelayRootRollbackState(ctx context.Context, q RelayRootRollbackQuery) (RelayRootRollbackInfo, error)
	RewindRelayArtifactDeliveries(ctx context.Context, bindingUID string, epoch int64, through int64) (int, error)
	// RelayCheckpointMetadata returns the root manifest epoch and snapshot
	// digest of the currently installed checkpoint and, if that checkpoint
	// reconciled a root rollback, its recorded rollback root epoch.
	RelayCheckpointMetadata(ctx context.Context, projectUID string) (RelayCheckpointMeta, error)
	// RecordRelayCheckpointOmissions compares a restored root's re-created
	// recovery checkpoint provenance against local live root receipts, records
	// displaced receipt witnesses for any non-local omissions, and reports
	// whether only root-authored events were omitted and no local reset blocker
	// is active.
	RecordRelayCheckpointOmissions(ctx context.Context, projectID int64, projectUID, bindingUID string, epoch int64, checkpointReceiptUIDs map[string]struct{}) (bool, error)
	// RecordRelayPendingReplacementRootEpoch durably records that the project
	// must install a fresh replacement checkpoint at or above minRootEpoch
	// after draining pending pushes.
	RecordRelayPendingReplacementRootEpoch(ctx context.Context, projectUID string, minRootEpoch int64) error
	// RelayPendingReplacementRootEpoch returns the minimum root manifest epoch
	// still owed for a pending replacement checkpoint, or zero if none.
	RelayPendingReplacementRootEpoch(ctx context.Context, projectUID string) (int64, error)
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

type relayUnactivatedEpochSupersedeKey struct{}

// WithRelayUnactivatedEpochSupersede permits InstallRelayReset to replace a
// locally installed checkpoint for an unactivated hop epoch when the upstream
// prepared a strictly newer signed root manifest for that same hop epoch.
func WithRelayUnactivatedEpochSupersede(ctx context.Context) context.Context {
	return context.WithValue(ctx, relayUnactivatedEpochSupersedeKey{}, true)
}

// RelayUnactivatedEpochSupersede reports whether InstallRelayReset may replace
// an unactivated hop epoch with a newer signed root manifest.
func RelayUnactivatedEpochSupersede(ctx context.Context) bool {
	allow, _ := ctx.Value(relayUnactivatedEpochSupersedeKey{}).(bool)
	return allow
}

type relayBatchAfterAuthoritativeKey struct{}

// WithRelayBatchAfterAuthoritative marks an upstream relay pull batch whose
// sender explicitly populated batch.After from its durable acknowledged_through
// cursor (including zero when nothing has been acknowledged yet).
func WithRelayBatchAfterAuthoritative(ctx context.Context) context.Context {
	return context.WithValue(ctx, relayBatchAfterAuthoritativeKey{}, true)
}

// RelayBatchAfterAuthoritative reports whether batch.After on an inbound pull
// batch reflects the sender's durable acknowledged_through cursor.
func RelayBatchAfterAuthoritative(ctx context.Context) bool {
	auth, _ := ctx.Value(relayBatchAfterAuthoritativeKey{}).(bool)
	return auth
}
