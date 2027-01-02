package db

import "errors"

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

// RelayResetInstallOptions configures explicit backup-recovery overrides for
// InstallRelayReset.
type RelayResetInstallOptions struct {
	// PreserveLocal keeps and re-queues unaccepted local-origin edits (and
	// forwarded edits when advancing a relay's hop epoch) across catch-up.
	PreserveLocal bool
	// RootRollback reconciles a restored root backup by dropping omitted
	// root-authored receipts and preserving replayable omitted sibling edits
	// with their displaced witnesses until the sibling author reconnects.
	RootRollback bool
	// UnactivatedEpochSupersede allows replacing an already-installed
	// checkpoint for the same hop epoch when the hop has never exchanged
	// traffic and upstream prepared a strictly newer signed root manifest.
	UnactivatedEpochSupersede bool
}

// RelayResetCreateOptions configures explicit backup-recovery overrides for
// CreateRelayReset.
type RelayResetCreateOptions struct {
	// MinRootEpoch sets a minimum root manifest epoch floor so a restored root
	// issues a manifest epoch strictly above the recovering spoke's retained
	// epoch.
	MinRootEpoch int64
	// RootRollback marks downstream delivery filtering for an explicit root
	// backup rollback reconciliation.
	RootRollback bool
}
