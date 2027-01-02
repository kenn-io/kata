package federation

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federationcoord"
	"go.kenn.io/kata/internal/federationsigning"
	"go.kenn.io/kata/pkg/client/generated"
)

// relaySyncTurnBatches bounds the batches one sync turn exchanges per stream
// and direction before it yields. The runner starts the next pass at once
// while deliveries remain, so one backlog delays the other streams, the other
// projects and local indexing by at most one bounded turn, never a full drain.
var relaySyncTurnBatches = 8

// relaySyncBatchLimit is the delivery count one event or receipt batch carries.
var relaySyncBatchLimit = federationPollLimit

// relayPushBatchBodyBytes keeps bridge/relay push requests below common 1 MiB
// reverse-proxy limits (such as nginx client_max_body_size), matching direct
// spoke pushes. A single envelope larger than this cap is sent alone.
var relayPushBatchBodyBytes = maxFederationPushIngestBodyBytes

// nextRelayPushBatchEnvelopes returns the longest non-empty prefix of envelopes
// whose wire JSON request body fits within relayPushBatchBodyBytes. An
// oversized first envelope is sent alone so one large change cannot stall the
// stream when the upstream accepts it.
func nextRelayPushBatchEnvelopes(stream string, after int64, envelopes []db.RelayEnvelope) ([]db.RelayEnvelope, error) {
	if len(envelopes) <= 1 {
		return envelopes, nil
	}
	overhead, err := relayWireBatchOverhead(stream, after)
	if err != nil {
		return nil, err
	}
	size := overhead
	for i, envelope := range envelopes {
		encodedSize, err := relayWireEnvelopeSize(envelope)
		if err != nil {
			return nil, err
		}
		size += encodedSize
		if i > 0 {
			size++
		}
		if size > relayPushBatchBodyBytes && i > 0 {
			return envelopes[:i], nil
		}
	}
	return envelopes, nil
}

// Measure using generated.AcceptRelayDeliveriesBody with v1-compatible HTML
// escaping and nil-slice formatting to match the exact bytes oapi-codegen-dd
// writes on the wire.
func marshalRelayWireJSON(v any) ([]byte, error) {
	return json.Marshal(v, jsontext.EscapeForHTML(true), jsontext.EscapeForJS(true), json.FormatNilSliceAsNull(true))
}

func relayWireBatchOverhead(stream string, after int64) (int, error) {
	raw, err := marshalRelayWireJSON(generated.AcceptRelayDeliveriesBody{
		Stream:    stream,
		After:     after,
		Envelopes: []generated.RelayEnvelope{},
	})
	if err != nil {
		return 0, fmt.Errorf("marshal relay batch for size check: %w", err)
	}
	return len(raw), nil
}

func relayWireEnvelopeSize(envelope db.RelayEnvelope) (int, error) {
	encoded, err := marshalRelayWireJSON(envelope)
	if err != nil {
		return 0, fmt.Errorf("encode wire relay envelope for size check: %w", err)
	}
	return len(encoded), nil
}

// relaySyncTurn records that a budgeted loop stopped with work still pending.
type relaySyncTurn struct{ remaining bool }

// spent records one processed nonempty batch and reports whether the loop's
// turn budget is used up. Delivery counts, manifest bytes and vector bytes all
// cut batches short, so a short batch does not prove the stream is drained:
// every batch that uses up the budget leaves possible work, and only an empty
// batch, which ends the loop before this call, proves the stream empty.
func (t *relaySyncTurn) spent(batches int) bool {
	if batches < relaySyncTurnBatches {
		return false
	}
	t.remaining = true
	return true
}

// errRelayRecoveredNewEpoch signals that push fallback detected a spoke
// restored behind an older hub without cursor metadata and installed a fresh
// checkpoint at epoch+1; callers must stop using the stale binding and continue
// on the next pass.
var errRelayRecoveredNewEpoch = errors.New("relay spoke recovered to new epoch")

func isRelaySpokeBehindHub(ctx context.Context, store db.Storage, handshake *api.RelayHandshake, local db.RelayCursorState, bindingUID string, epoch int64) (bool, error) {
	if handshake.EventAcknowledgedThrough > local.EventAccepted ||
		handshake.ReceiptAcknowledgedThrough > local.ReceiptAccepted ||
		handshake.AcceptedEventThrough > local.EventEmitted ||
		handshake.ArtifactAcknowledgedThrough > local.ArtifactAccepted ||
		handshake.AcceptedArtifactThrough > local.ArtifactEmitted ||
		handshake.OfferedArtifactThrough > local.ArtifactEmitted {
		return true, nil
	}
	if handshake.AcceptedEventThrough > 0 && handshake.AcceptedEventDigest != "" {
		localDigest, found, err := store.RelayOutboxDigestAt(ctx, bindingUID, db.RelayStreamEvent, epoch, handshake.AcceptedEventThrough)
		if err != nil {
			return false, err
		}
		if !found || localDigest != handshake.AcceptedEventDigest {
			return true, nil
		}
	}
	if handshake.AcceptedArtifactThrough > 0 && handshake.AcceptedArtifactDigest != "" {
		localDigest, found, err := store.RelayOutboxDigestAt(ctx, bindingUID, db.RelayStreamArtifact, epoch, handshake.AcceptedArtifactThrough)
		if err != nil {
			return false, err
		}
		if !found || localDigest != handshake.AcceptedArtifactDigest {
			return true, nil
		}
	}
	if handshake.OfferedArtifactThrough > 0 && handshake.OfferedArtifactDigest != "" {
		localDigest, found, err := store.RelayOutboxDigestAt(ctx, bindingUID, db.RelayStreamArtifact, epoch, handshake.OfferedArtifactThrough)
		if err != nil {
			return false, err
		}
		if !found || localDigest != handshake.OfferedArtifactDigest {
			return true, nil
		}
	}
	return false, nil
}

// syncRelayBinding runs one turn inside the existing per-project sync
// coordination. The sole outbound connection carries both directions and
// independent streams; each stream loop stops at the turn budget.
func syncRelayBinding(ctx context.Context, store db.Storage, binding db.FederationBinding, remoteProjectID int64, client *Client, onPulledEvents func(int64, []db.Event), validateLease func(context.Context) error, turn *relaySyncTurn) error {
	c := binding.RelayConfig
	if err := c.Validate(store.InstanceUID()); err != nil {
		return err
	}
	if !binding.Enabled || !binding.PushEnabled {
		return db.ErrNotFound
	}
	project, err := store.ProjectByID(ctx, binding.ProjectID)
	if err != nil {
		return err
	}
	meta, features, err := relayMetadataWithRecovery(ctx, store, project.UID, client, remoteProjectID, validateLease)
	if err != nil {
		return err
	}
	ctx = db.WithRelayPeerEventFeatures(ctx, features)
	pin, err := store.RootAuthority(ctx, project.UID)
	if err != nil {
		return err
	}
	handshake := meta.Relay
	if handshake == nil || handshake.ProtocolVersion != db.RelayProtocolVersion || meta.ProjectUID != project.UID || project.UID != binding.HubProjectUID || handshake.BindingUID != c.BindingUID || handshake.UpstreamInstanceUID != c.UpstreamInstanceUID || handshake.Root.AuthorityUID != c.AuthorityUID || handshake.Root.ProjectUID != project.UID || !slices.Equal(handshake.HubPath, c.HubPath) {
		return errors.New("relay metadata differs from the pinned project, hop or authority")
	}
	hasCursors := handshake.HasCursors
	transitions, err := relayRootTransitionPath(pin, handshake.Root, handshake.RootKeyTransitions)
	if err != nil {
		return err
	}
	recoveredRevocation := false
	if c.UpstreamRevoked {
		// Validate the complete signed transition chain before reopening the
		// recovered hop. The expected config keeps a concurrent operator change
		// or policy update from being overwritten during this recovery.
		if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
			return err
		}
		recovered := *c
		recovered.UpstreamRevoked = false
		binding, err = store.SetRelayBindingConfig(ctx, binding.ProjectID, recovered, *c)
		if err != nil {
			return err
		}
		c = binding.RelayConfig
		recoveredRevocation = true
	}
	for _, transition := range transitions {
		if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
			return err
		}
		if err := store.RotateRootAuthority(ctx, transition); err != nil {
			if recoveredRevocation {
				revoked := *c
				revoked.UpstreamRevoked = true
				if leaseErr := validateFederationRunnerLease(ctx, validateLease); leaseErr != nil {
					return errors.Join(err, leaseErr)
				}
				if _, restoreErr := store.SetRelayBindingConfig(ctx, binding.ProjectID, revoked, *c); restoreErr != nil {
					return errors.Join(err, restoreErr)
				}
			}
			return err
		}
	}
	obs := relaySyncObservation{
		LocalHopEpoch:              c.ResetEpoch,
		HubHopEpoch:                handshake.ResetEpoch,
		ResetRequired:              handshake.ResetRequired,
		HasCursors:                 hasCursors,
		HubRootRollback:            handshake.RootRollback,
		HubAcceptedEventThrough:    handshake.AcceptedEventThrough,
		HubAcceptedArtifactThrough: handshake.AcceptedArtifactThrough,
		HubHasEpochActivity:        relayHandshakeHasEpochActivity(handshake),
	}
	// Installation may precede activation, or the upstream may have been
	// restored to the previous epoch before it needed a reset.
	if handshake.ResetEpoch > 0 && handshake.ResetEpoch < c.ResetEpoch {
		if err := syncRelayPreviousEpoch(ctx, store, binding, remoteProjectID, client, handshake.ResetEpoch, hasCursors, validateLease, turn); err != nil || turn.remaining {
			return err
		}
		next := handshake.ResetEpoch + 1
		rewound, rootOmitted, err := recoverRelayRootEpoch(ctx, store, binding, remoteProjectID, client, next, validateLease)
		if err != nil {
			return errors.Join(err, relayLostAcknowledgements(rewound))
		}
		if next < c.ResetEpoch {
			turn.remaining = true
		}
		if err := relayLostAcknowledgements(rewound); err != nil || turn.remaining {
			return err
		}
		if rootOmitted {
			if err := syncRelayPushBeforeReset(ctx, store, binding, remoteProjectID, client, hasCursors, validateLease, turn); err != nil {
				return err
			}
			if turn.remaining {
				return nil
			}
			updated, err := installRelayFreshCheckpoint(ctx, store, binding, remoteProjectID, client, db.RelayResetInstallOptions{RootRollback: true}, validateLease)
			if err != nil {
				return err
			}
			return syncRelayStreams(ctx, store, updated, remoteProjectID, client, hasCursors, onPulledEvents, validateLease, turn)
		}
		return syncRelayStreams(ctx, store, binding, remoteProjectID, client, hasCursors, onPulledEvents, validateLease, turn)
	}

	holdState, err := loadRelayPushHoldState(ctx, store, binding)
	if err != nil {
		return err
	}
	obs.HasQuarantine = holdState.hasBlockingQuarantine()
	if handshake.ResetEpoch == c.ResetEpoch && hasCursors {
		local, err := store.RelayBindingCursorState(ctx, c.BindingUID, c.ResetEpoch)
		if err != nil {
			return err
		}
		obs.LocalEventAcknowledged = local.EventAcknowledged
		obs.LocalArtifactAcknowledged = local.ArtifactAcknowledged
		spokeBehind, err := isRelaySpokeBehindHub(ctx, store, handshake, local, c.BindingUID, c.ResetEpoch)
		if err != nil {
			return err
		}
		obs.SpokeBehindHub = spokeBehind
		// 1. Hub restored behind this spoke's acknowledged outbound edits or
		// artifacts: rewind local outbox BEFORE any reset drain so lost
		// deliveries resend even when the restored hub also purged another
		// issue and requires a reset in the same epoch.
		if !obs.HasQuarantine && handshake.AcceptedArtifactThrough < local.ArtifactAcknowledged {
			if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
				return err
			}
			if _, rewindErr := store.RewindRelayArtifactDeliveries(ctx, c.BindingUID, c.ResetEpoch, handshake.AcceptedArtifactThrough); rewindErr != nil {
				return rewindErr
			}
		}
		if !obs.HasQuarantine && handshake.AcceptedEventThrough < local.EventAcknowledged {
			if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
				return err
			}
			n, rewindErr := store.RewindRelayDeliveries(ctx, c.BindingUID, c.ResetEpoch, handshake.AcceptedEventThrough)
			if lost := errors.Join(rewindErr, relayLostAcknowledgements(n)); lost != nil {
				if holdState.hasPushHolds() {
					return errors.Join(lost, formatRelayPushHoldError(ctx, store, holdState.holds))
				}
				return lost
			}
		}
		if !obs.HasQuarantine && (handshake.ResetRequired || !spokeBehind) {
			rb, err := store.RelayRootRollbackState(ctx, db.RelayRootRollbackQuery{
				ProjectID:        binding.ProjectID,
				ProjectUID:       project.UID,
				BindingUID:       c.BindingUID,
				Epoch:            c.ResetEpoch,
				HubEventHead:     handshake.EventHead,
				HubEventDigest:   handshake.EventHeadDigest,
				HubReceiptHead:   handshake.ReceiptHead,
				HubReceiptDigest: handshake.ReceiptHeadDigest,
			})
			if err != nil {
				return err
			}
			obs.RollbackInfo = rb
		}
	}
	pendingRootEpoch, err := store.RelayPendingReplacementRootEpoch(ctx, project.UID)
	if err != nil {
		return err
	}
	obs.PendingReplacementRootEpoch = pendingRootEpoch
	if handshake.ResetRequired || handshake.ResetEpoch != c.ResetEpoch || pendingRootEpoch > 0 {
		cpMeta, err := store.RelayCheckpointMetadata(ctx, project.UID)
		if err != nil {
			return err
		}
		obs.InstalledRootEpoch = cpMeta.InstalledRootEpoch
	}

	plan := planRelaySyncRecovery(obs)
	switch plan.Action {
	case relaySyncRecoverSpokeBehind:
		updated, err := recoverRelaySpokeBehindHub(ctx, store, binding, remoteProjectID, client, plan.InstallOpts, validateLease)
		if err != nil {
			return err
		}
		return syncRelayStreams(ctx, store, updated, remoteProjectID, client, hasCursors, onPulledEvents, validateLease, turn)
	case relaySyncReconcileRootRollback, relaySyncInstallPendingReplacement:
		if err := syncRelayPushBeforeReset(ctx, store, binding, remoteProjectID, client, hasCursors, validateLease, turn); err != nil {
			return err
		}
		if turn.remaining {
			return nil
		}
		updated, err := installRelayFreshCheckpoint(ctx, store, binding, remoteProjectID, client, plan.InstallOpts, validateLease)
		if err != nil {
			return err
		}
		return syncRelayStreams(ctx, store, updated, remoteProjectID, client, hasCursors, onPulledEvents, validateLease, turn)
	case relaySyncInstallReset:
		if plan.DrainBeforeReset {
			// A fresh signed baseline can contain state needed to apply queued root
			// mutations. Drain only this replica's outbound intent before requesting
			// it; incoming event and artifact deliveries resume after installation.
			if err := syncRelayPushBeforeReset(ctx, store, binding, remoteProjectID, client, hasCursors, validateLease, turn); err != nil {
				return err
			}
			if turn.remaining {
				// The drain stopped at the turn budget; request the checkpoint
				// on a later turn once this replica's intent is upstream.
				return nil
			}
		}
		if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
			return err
		}
		checkpoint, err := client.RelayReset(ctx, remoteProjectID, plan.RequestedEpoch, plan.MinRootEpoch)
		if err != nil {
			return err
		}
		if plan.RequestedEpoch > 0 {
			if checkpoint.Translation.Authority.Epoch < plan.RequestedEpoch {
				return errors.New("relay reset differs from requested recovery epoch")
			}
		} else if (!handshake.ResetRequired && checkpoint.Translation.Authority.Epoch != handshake.ResetEpoch) || (handshake.ResetRequired && checkpoint.Translation.Authority.Epoch < c.ResetEpoch) {
			return errors.New("relay reset differs from advertised epoch")
		}
		if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
			return err
		}
		if err := store.InstallRelayReset(ctx, c.BindingUID, checkpoint.Manifest, checkpoint.Snapshot, checkpoint.Translation, plan.InstallOpts); err != nil {
			return err
		}
		current, err := store.FederationBindingByProject(ctx, binding.ProjectID)
		if err != nil {
			return err
		}
		if current.RelayConfig == nil || current.RelayConfig.BindingUID != c.BindingUID || current.RelayConfig.ResetEpoch != checkpoint.Translation.Authority.Epoch {
			return errors.New("relay binding changed during reset")
		}
		binding = current
	}
	if err := syncRelayStreams(ctx, store, binding, remoteProjectID, client, hasCursors, onPulledEvents, validateLease, turn); err != nil {
		if errors.Is(err, errRelayRecoveredNewEpoch) {
			turn.remaining = true
			return nil
		}
		return err
	}
	if hasCursors && !turn.remaining {
		rb, err := store.RelayRootRollbackState(ctx, db.RelayRootRollbackQuery{
			ProjectID:        binding.ProjectID,
			ProjectUID:       project.UID,
			BindingUID:       c.BindingUID,
			Epoch:            binding.RelayConfig.ResetEpoch,
			HubEventHead:     handshake.EventHead,
			HubEventDigest:   handshake.EventHeadDigest,
			HubReceiptHead:   handshake.ReceiptHead,
			HubReceiptDigest: handshake.ReceiptHeadDigest,
		})
		if err != nil {
			return err
		}
		if rb.HasRootOnlyRollback {
			turn.remaining = true
		}
	}
	return nil
}

func recoverRelaySpokeBehindHub(ctx context.Context, store db.Storage, binding db.FederationBinding, remoteProjectID int64, client *Client, installOpts db.RelayResetInstallOptions, validateLease func(context.Context) error) (db.FederationBinding, error) {
	updated, err := installRelayFreshCheckpoint(ctx, store, binding, remoteProjectID, client, installOpts, validateLease)
	if err != nil {
		return binding, fmt.Errorf("spoke backup is behind upstream bridge and automatic catch-up failed: %w (retry sync once the upstream bridge is reachable; as a last resort that discards undelivered local relay work, reconnect with kata federation bridge disconnect --local-only and kata federation bridge connect)", err)
	}
	return updated, nil
}

func installRelayFreshCheckpoint(ctx context.Context, store db.Storage, binding db.FederationBinding, remoteProjectID int64, client *Client, installOpts db.RelayResetInstallOptions, validateLease func(context.Context) error) (db.FederationBinding, error) {
	c := binding.RelayConfig
	if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
		return binding, err
	}
	nextEpoch := c.ResetEpoch + 1
	cpMeta, err := store.RelayCheckpointMetadata(ctx, binding.HubProjectUID)
	if err != nil {
		return binding, err
	}
	pendingRootEpoch, err := store.RelayPendingReplacementRootEpoch(ctx, binding.HubProjectUID)
	if err != nil {
		return binding, err
	}
	minRootEpoch := relayMinReplacementRootEpoch(cpMeta.InstalledRootEpoch, pendingRootEpoch)
	checkpoint, err := client.RelayReset(ctx, remoteProjectID, nextEpoch, minRootEpoch)
	if err != nil {
		return binding, err
	}
	if checkpoint.Translation.Authority.Epoch < nextEpoch {
		return binding, errors.New("upstream bridge did not issue a fresh reset checkpoint")
	}
	if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
		return binding, err
	}
	if err := store.InstallRelayReset(ctx, c.BindingUID, checkpoint.Manifest, checkpoint.Snapshot, checkpoint.Translation, installOpts); err != nil {
		return binding, err
	}
	current, err := store.FederationBindingByProject(ctx, binding.ProjectID)
	if err != nil {
		return binding, err
	}
	if current.RelayConfig == nil || current.RelayConfig.BindingUID != c.BindingUID || current.RelayConfig.ResetEpoch != checkpoint.Translation.Authority.Epoch {
		return binding, errors.New("relay binding changed during reset")
	}
	return current, nil
}

// Rewind before activation so an interrupted recovery retries the same epoch.
func recoverRelayRootEpoch(ctx context.Context, store db.Storage, binding db.FederationBinding, remoteProjectID int64, client *Client, epoch int64, validateLease func(context.Context) error) (int, bool, error) {
	c := binding.RelayConfig
	if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
		return 0, false, err
	}
	unactivated := false
	if epoch == c.ResetEpoch {
		local, err := store.RelayBindingCursorState(ctx, c.BindingUID, c.ResetEpoch)
		if err != nil {
			return 0, false, err
		}
		// PendingRelayDeliveries marks rows emitted before sending, so a failed
		// first push leaves EventEmitted > 0 without ever activating the hop or
		// exchanging traffic; treat the epoch as unactivated whenever nothing
		// has been acknowledged, accepted, or staged yet on any stream.
		unactivated = local.EventAcknowledged == 0 &&
			local.EventAccepted == 0 &&
			local.ReceiptAccepted == 0 &&
			local.ArtifactAcknowledged == 0 &&
			local.ArtifactAccepted == 0 &&
			local.ArtifactOffered == 0
	}
	n, err := store.RewindRelayDeliveries(ctx, c.BindingUID, epoch, 0)
	if err != nil {
		return 0, false, err
	}
	if _, err := store.RewindRelayArtifactDeliveries(ctx, c.BindingUID, epoch, 0); err != nil {
		return n, false, err
	}
	if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
		return n, false, err
	}
	// Fetch and verify the recovery checkpoint BEFORE activating epoch on the
	// hub so a lost response on an earlier attempt still inspects the prepared
	// checkpoint and records any omitted root-authored receipts.
	checkpoint, err := client.RelayReset(ctx, remoteProjectID, epoch)
	if err != nil {
		return n, false, err
	}
	historical, err := verifyRecoveryCheckpoint(ctx, store, binding.HubProjectUID, checkpoint)
	if err != nil {
		return n, false, err
	}
	authority := db.RelayHopAuthority{BindingUID: c.BindingUID, ProjectUID: binding.HubProjectUID, AuthorityUID: c.AuthorityUID, SenderInstanceUID: c.UpstreamInstanceUID, ReceiverInstanceUID: store.InstanceUID(), Epoch: epoch}
	if err := db.ValidateRelayResetTranslation(authority, checkpoint.Manifest, checkpoint.Translation); err != nil {
		return n, false, err
	}
	rootOmitted := false
	if epoch == c.ResetEpoch {
		cpMeta, metaErr := store.RelayCheckpointMetadata(ctx, binding.HubProjectUID)
		if metaErr != nil {
			return n, false, metaErr
		}
		installedRootEpoch := cpMeta.InstalledRootEpoch
		superseded := false
		supersededBlocked := false
		if planRelayRecoverySupersede(true, unactivated, installedRootEpoch, checkpoint.Manifest.ResetEpoch) {
			// This hop never exchanged traffic in c.ResetEpoch (activation
			// was interrupted) and upstream replaced its prepared checkpoint
			// with a strictly newer signed root manifest. Install that newer
			// manifest locally while preserving any unemitted local edits
			// before activating epoch. Intermediate relays with active
			// downstream enrollments and pending pushes cannot preserve
			// edits during an in-place supersede, so fall through to
			// activate epoch, drain pending edits, and then install a fresh
			// checkpoint so purges in the newer manifest are not missed.
			if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
				return n, false, err
			}
			// Because this hop is unactivated in c.ResetEpoch, it has
			// received no post-checkpoint root events since installing
			// installedRootEpoch; any root-authored event omitted from
			// this strictly newer manifest came from a superseded or
			// rolled-back checkpoint and must be dropped rather than
			// retained as a post-capture edit.
			installOpts := db.RelayResetInstallOptions{
				PreserveLocal:             true,
				RootRollback:              true,
				UnactivatedEpochSupersede: true,
			}
			if err := store.InstallRelayReset(ctx, c.BindingUID, checkpoint.Manifest, checkpoint.Snapshot, checkpoint.Translation, installOpts); err != nil {
				if !errors.Is(err, db.ErrFederationResetBlockedByPendingPush) {
					return n, false, err
				}
				supersededBlocked = true
			} else {
				superseded = true
			}
		}
		if !superseded {
			checkpointEvents, provenance, err := db.DecodeRootResetPayload(historical, checkpoint.Snapshot)
			if err != nil {
				return n, false, err
			}
			receiptUIDs := make(map[string]struct{}, len(provenance.Receipts))
			for _, r := range provenance.Receipts {
				receiptUIDs[r.EventUID] = struct{}{}
			}
			if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
				return n, false, err
			}
			rootOnlyOmitted, err := store.RecordRelayCheckpointOmissions(ctx, binding.ProjectID, binding.HubProjectUID, c.BindingUID, c.ResetEpoch, receiptUIDs)
			if err != nil {
				return n, false, err
			}
			// A restored hub regenerating the same epoch assigns fresh
			// synthetic snapshot event UIDs, so compare committed entity
			// sets rather than raw snapshot digest: require replacement
			// when the epoch changed, an installed entity was omitted, or
			// a restored pre-purge backup resurrected an entity whose
			// creation receipt was already present in the installed
			// checkpoint (unlike newly created post-restore root issues,
			// which arrive on the normal event stream).
			installed := make(map[db.RelayCheckpointEntity]struct{}, len(cpMeta.InstalledEntities))
			for _, ent := range cpMeta.InstalledEntities {
				installed[ent] = struct{}{}
			}
			installedReceipts := make(map[string]struct{}, len(cpMeta.InstalledReceiptUIDs))
			for _, uid := range cpMeta.InstalledReceiptUIDs {
				installedReceipts[uid] = struct{}{}
			}
			present := make(map[db.RelayCheckpointEntity]struct{}, len(provenance.Entities)+len(checkpointEvents))
			provenanceEntities := make(map[db.RelayCheckpointEntity]struct{}, len(provenance.Entities))
			restoredPurgedEntity := false
			for _, ref := range provenance.Entities {
				if ref.Kind == "" || ref.EntityUID == "" {
					continue
				}
				ent := db.RelayCheckpointEntity{Kind: ref.Kind, EntityUID: ref.EntityUID}
				present[ent] = struct{}{}
				provenanceEntities[ent] = struct{}{}
				if _, ok := installed[ent]; !ok {
					if _, known := installedReceipts[ref.EventUID]; known {
						restoredPurgedEntity = true
					}
				}
			}
			for _, ev := range checkpointEvents {
				if ev.IssueUID != nil && *ev.IssueUID != "" {
					ent := db.RelayCheckpointEntity{Kind: "issue", EntityUID: *ev.IssueUID}
					present[ent] = struct{}{}
					if _, ok := installed[ent]; !ok {
						if _, hasProv := provenanceEntities[ent]; !hasProv {
							restoredPurgedEntity = true
						}
					}
				}
			}
			installedEntityOmitted := false
			for ent := range installed {
				if _, ok := present[ent]; !ok {
					installedEntityOmitted = true
					break
				}
			}
			decision := planRelayRecoveryReplacement(relayRecoveryCheckpointInput{
				SameAsLocalHop:         true,
				Unactivated:            unactivated,
				InstalledRootEpoch:     installedRootEpoch,
				CheckpointRootEpoch:    checkpoint.Manifest.ResetEpoch,
				Superseded:             superseded,
				SupersededBlocked:      supersededBlocked,
				RootOnlyOmitted:        rootOnlyOmitted,
				InstalledEntityOmitted: installedEntityOmitted,
				RestoredPurgedEntity:   restoredPurgedEntity,
			})
			rootOmitted = decision.RequiresReplacement
			// Persist the replacement requirement BEFORE activating epoch on
			// the hub so it survives rewound acknowledged-edit retries,
			// transient HTTP 503s on the replacement fetch, and restarts.
			if decision.RequiresReplacement {
				if err := store.RecordRelayPendingReplacementRootEpoch(ctx, binding.HubProjectUID, decision.RequiredRootEpoch); err != nil {
					return n, false, err
				}
			}
		}
	}
	if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
		return n, false, err
	}
	_, err = client.OfferRelayDeliveries(ctx, remoteProjectID, db.RelayStreamEvent, 1, epoch)
	return n, rootOmitted, err
}

func verifyRecoveryCheckpoint(ctx context.Context, store db.Storage, projectUID string, checkpoint db.RelayResetCheckpoint) (db.RootKeyPin, error) {
	current, err := store.RootAuthority(ctx, projectUID)
	if err != nil {
		return db.RootKeyPin{}, err
	}
	historical, err := store.RootAuthorityKey(ctx, projectUID, checkpoint.Manifest.KeyID)
	if err != nil {
		return db.RootKeyPin{}, err
	}
	if historical.AuthorityUID != current.AuthorityUID {
		return db.RootKeyPin{}, errors.New("reset changes pinned root authority")
	}
	return historical, db.VerifyRootResetManifest(historical, checkpoint.Manifest, checkpoint.Snapshot)
}

func relayLostAcknowledgements(n int) error {
	if n == 0 {
		return nil
	}
	return fmt.Errorf("root hub lost %d acknowledged relay %s; resending", n, map[bool]string{true: "edit", false: "edits"}[n == 1])
}

// Drain the previous namespace before activating a checkpoint after restore.
func syncRelayPreviousEpoch(ctx context.Context, store db.Storage, binding db.FederationBinding, remoteProjectID int64, client *Client, epoch int64, hasCursors bool, validateLease func(context.Context) error, turn *relaySyncTurn) error {
	holdState, err := loadRelayPushHoldState(ctx, store, binding)
	if err != nil {
		return err
	}
	if holdState.hasBlockingQuarantine() {
		return holdState.blockingError()
	}
	if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
		return err
	}
	probe, err := client.AcceptRelayDeliveries(ctx, remoteProjectID, db.RelayBatch{Stream: db.RelayStreamEvent})
	if err != nil {
		return err
	}
	uid := binding.RelayConfig.BindingUID
	acknowledged, err := store.RelayAcknowledgedThrough(ctx, uid, epoch, db.RelayStreamEvent)
	if err != nil {
		return err
	}
	if probe.Through < acknowledged {
		if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
			return err
		}
		if _, err := store.RewindRelayDeliveries(ctx, uid, epoch, probe.Through); err != nil {
			return err
		}
	}
	previous := db.WithRelaySkipActiveHolds(db.WithRelayRequestedEpoch(ctx, epoch))
	for batches := 1; ; batches++ {
		if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
			return err
		}
		pending, err := store.PendingRelayDeliveries(previous, uid, db.RelayStreamEvent, relaySyncBatchLimit)
		if err != nil {
			return err
		}
		if len(pending) == 0 {
			break
		}
		after, err := store.RelayAcknowledgedThrough(ctx, uid, epoch, db.RelayStreamEvent)
		if err != nil {
			return err
		}
		pending, err = nextRelayPushBatchEnvelopes(db.RelayStreamEvent, after, pending)
		if err != nil {
			return err
		}
		batch := db.RelayBatch{Stream: db.RelayStreamEvent, After: after, Envelopes: pending}
		accepted, err := client.AcceptRelayDeliveries(ctx, remoteProjectID, batch)
		if err != nil {
			return err
		}
		if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
			return err
		}
		if err := store.AckRelayDeliveries(ctx, uid, epoch, db.RelayStreamEvent, accepted.Through, accepted.Digest); err != nil {
			return err
		}
		if turn.spent(batches) {
			return nil
		}
	}
	if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
		return err
	}
	artProbe, err := client.AcceptRelayDeliveries(ctx, remoteProjectID, db.RelayBatch{Stream: db.RelayStreamArtifact})
	if err != nil {
		return relayArtifactFailure(err)
	}
	artAck, err := store.RelayAcknowledgedThrough(ctx, uid, epoch, db.RelayStreamArtifact)
	if err != nil {
		return err
	}
	if artProbe.Through < artAck {
		if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
			return err
		}
		if _, err := store.RewindRelayArtifactDeliveries(ctx, uid, epoch, artProbe.Through); err != nil {
			return err
		}
	}
	if err := syncRelayPushArtifactsForEpoch(ctx, store, binding, remoteProjectID, client, epoch, hasCursors, validateLease, turn); err != nil {
		return relayArtifactFailure(err)
	}
	return nil
}

// Exchange pending deliveries in both directions with native acceptance and
// emitted-prefix ACK checks, at most the turn budget per stream and direction.
func syncRelayStreams(ctx context.Context, store db.Storage, binding db.FederationBinding, remoteProjectID int64, client *Client, hasCursors bool, onPulledEvents func(int64, []db.Event), validateLease func(context.Context) error, turn *relaySyncTurn) error {
	c := binding.RelayConfig
	holdState, err := loadRelayPushHoldState(ctx, store, binding)
	if err != nil {
		return err
	}
	if holdState.hasBlockingQuarantine() {
		return holdState.blockingError()
	}
	if err := syncRelayPushEvents(ctx, store, binding, remoteProjectID, client, validateLease, turn); err != nil {
		return err
	}
	if err := store.RecordFederationSyncPushSuccess(ctx, binding.ProjectID, time.Now().UTC()); err != nil {
		return err
	}
	if err := store.RecordFederationSyncPullStarted(ctx, binding.ProjectID, time.Now().UTC()); err != nil {
		return err
	}
	for _, stream := range []string{db.RelayStreamEvent, db.RelayStreamReceipt} {
		for batches := 1; ; batches++ {
			if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
				return err
			}
			batch, err := client.OfferRelayDeliveries(ctx, remoteProjectID, stream, relaySyncBatchLimit, c.ResetEpoch)
			if err != nil {
				return err
			}
			if batch.Stream != stream {
				return errors.New("relay offer uses a different stream")
			}
			if len(batch.Envelopes) == 0 {
				break
			}
			batch.AfterAuthoritative = hasCursors
			accepted, err := store.AcceptRelayDeliveries(ctx, c.BindingUID, batch)
			if err != nil {
				return recordRelayEventQuarantine(ctx, store, binding, db.FederationQuarantineDirectionPull, batch, err, validateLease)
			}
			if len(accepted.InsertedEvents) > 0 && onPulledEvents != nil {
				onPulledEvents(binding.ProjectID, accepted.InsertedEvents)
			}
			if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
				return err
			}
			if err := client.AckRelayDeliveries(ctx, remoteProjectID, c.ResetEpoch, stream, capRelayBatchAck(batch, accepted)); err != nil {
				return err
			}
			if turn.spent(batches) {
				break
			}
		}
	}
	if err := syncRelayArtifacts(ctx, store, binding, remoteProjectID, client, hasCursors, validateLease, turn); err != nil {
		return relayArtifactFailure(err)
	}
	if err := store.RecordFederationSyncPullSuccess(ctx, binding.ProjectID, time.Now().UTC()); err != nil {
		return err
	}
	if !turn.remaining {
		holds, err := store.ActiveRelayPushHolds(ctx, c.BindingUID)
		if err != nil {
			return err
		}
		if len(holds) > 0 {
			return formatRelayPushHoldError(ctx, store, holds)
		}
	}
	return nil
}

// syncRelayPushBeforeReset retains local event and artifact intent without
// applying upstream deliveries against a projection that the signed baseline
// has not installed yet.
func syncRelayPushBeforeReset(ctx context.Context, store db.Storage, binding db.FederationBinding, remoteProjectID int64, client *Client, hasCursors bool, validateLease func(context.Context) error, turn *relaySyncTurn) error {
	holdState, err := loadRelayPushHoldState(ctx, store, binding)
	if err != nil {
		return err
	}
	if holdState.hasBlockingQuarantine() {
		return holdState.blockingError()
	}
	if err := syncRelayPushEvents(ctx, store, binding, remoteProjectID, client, validateLease, turn); err != nil {
		return err
	}
	if err := syncRelayPushArtifacts(ctx, store, binding, remoteProjectID, client, hasCursors, validateLease, turn); err != nil {
		return relayArtifactFailure(err)
	}
	if err := store.RecordFederationSyncPushSuccess(ctx, binding.ProjectID, time.Now().UTC()); err != nil {
		return err
	}
	return syncRelayPullReceiptsBeforeReset(ctx, store, binding, remoteProjectID, client, hasCursors, validateLease, turn)
}

func syncRelayPushEvents(ctx context.Context, store db.Storage, binding db.FederationBinding, remoteProjectID int64, client *Client, validateLease func(context.Context) error, turn *relaySyncTurn) error {
	c := binding.RelayConfig
	holdState, err := loadRelayPushHoldState(ctx, store, binding)
	if err != nil {
		return err
	}
	activeHolds := len(holdState.holds)
	skipCtx := db.WithRelaySkipActiveHolds(ctx)
	through := db.FederationPushThrough(ctx)

	// Event stream: supports per-task push holds, close/reopen atomicity across
	// pages, safe claim cutoffs, and lost-ACK reconciliation.
	for batches := 1; ; batches++ {
		if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
			return err
		}
		if activeHolds > 0 {
			sendable, err := store.HasSendableRelayOutboxEvents(ctx, c.BindingUID, c.ResetEpoch)
			if err != nil {
				return err
			}
			if !sendable {
				break
			}
			local, err := store.RelayBindingCursorState(ctx, c.BindingUID, c.ResetEpoch)
			if err != nil {
				return err
			}
			if local.EventEmitted > local.EventAcknowledged {
				advanced, recErr := reconcileRelayHubAcceptedCursor(ctx, store, binding, remoteProjectID, client, c.ResetEpoch, validateLease)
				if recErr != nil {
					return recErr
				}
				if advanced {
					continue
				}
			}
			if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
				return err
			}
			absorbed, err := store.AbsorbHeldRelayOutboxEvents(ctx, binding.ProjectID, c.BindingUID, c.ResetEpoch)
			if err != nil {
				return err
			}
			if absorbed > 0 {
				sendable, err = store.HasSendableRelayOutboxEvents(ctx, c.BindingUID, c.ResetEpoch)
				if err != nil {
					return err
				}
				if !sendable {
					break
				}
			}
		}
		if through > 0 {
			local, err := store.RelayBindingCursorState(ctx, c.BindingUID, c.ResetEpoch)
			if err != nil {
				return err
			}
			if local.EventEmitted > local.EventAcknowledged {
				advanced, recErr := reconcileRelayHubAcceptedCursor(ctx, store, binding, remoteProjectID, client, c.ResetEpoch, validateLease)
				if recErr != nil {
					return recErr
				}
				if advanced {
					continue
				}
			}
		}

		maxAccept := db.RelayMaxAcceptEnvelopes()
		batchLimit := min(relaySyncBatchLimit, maxAccept)
		pending, err := store.PendingRelayDeliveries(skipCtx, c.BindingUID, db.RelayStreamEvent, batchLimit)
		if err != nil {
			return err
		}
		if len(pending) == 0 {
			break
		}
		after, err := store.RelayAcknowledgedThrough(ctx, c.BindingUID, c.ResetEpoch, db.RelayStreamEvent)
		if err != nil {
			return err
		}
		ready, deferred, err := prepareRelayEventPushBatch(ctx, skipCtx, store, binding, remoteProjectID, client, pending, after, through, maxAccept, validateLease)
		if err != nil {
			return err
		}
		if deferred {
			if turn.spent(batches) {
				break
			}
			continue
		}
		if len(ready) == 0 {
			break
		}

		batch := db.RelayBatch{Stream: db.RelayStreamEvent, After: after, Envelopes: ready}
		accepted, err := client.AcceptRelayDeliveries(ctx, remoteProjectID, batch)
		if err != nil {
			isoErr := isolateRefusedRelayPushBatch(ctx, store, binding, remoteProjectID, client, batch, err, activeHolds, validateLease)
			if errors.Is(isoErr, errRelayPushBatchAdvanced) {
				if turn.spent(batches) {
					break
				}
				continue
			}
			if isoErr != nil {
				return isoErr
			}
			activeHolds++
			if turn.spent(batches) {
				break
			}
			continue
		}
		if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
			return err
		}
		if err := store.AckRelayDeliveries(ctx, c.BindingUID, c.ResetEpoch, db.RelayStreamEvent, accepted.Through, accepted.Digest); err != nil {
			return err
		}
		if turn.spent(batches) {
			break
		}
	}

	// Receipt stream: unchanged linear emission and acknowledgement.
	for batches := 1; ; batches++ {
		if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
			return err
		}
		pending, err := store.PendingRelayDeliveries(ctx, c.BindingUID, db.RelayStreamReceipt, relaySyncBatchLimit)
		if err != nil {
			return err
		}
		if len(pending) == 0 {
			break
		}
		pending, err = nextRelayPushBatchEnvelopes(db.RelayStreamReceipt, 0, pending)
		if err != nil {
			return err
		}
		batch := db.RelayBatch{Stream: db.RelayStreamReceipt, Envelopes: pending}
		accepted, err := client.AcceptRelayDeliveries(ctx, remoteProjectID, batch)
		if err != nil {
			return recordRelayEventQuarantine(ctx, store, binding, db.FederationQuarantineDirectionPush, batch, err, validateLease)
		}
		if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
			return err
		}
		if err := store.AckRelayDeliveries(ctx, c.BindingUID, c.ResetEpoch, db.RelayStreamReceipt, accepted.Through, accepted.Digest); err != nil {
			return err
		}
		if turn.spent(batches) {
			break
		}
	}
	return nil
}

// prepareRelayEventPushBatch enforces close/reopen atomicity across page
// boundaries, wire byte caps, and interactive claim cutoffs. It never defers
// pre-cutoff events during a claim, and always fetches extended spans through
// PendingRelayDeliveries so emitted_through stays ahead of acknowledged_through.
func prepareRelayEventPushBatch(
	ctx, skipCtx context.Context,
	store db.Storage,
	binding db.FederationBinding,
	remoteProjectID int64,
	client *Client,
	pending []db.RelayEnvelope,
	after, through int64,
	maxAccept int,
	validateLease func(context.Context) error,
) (ready []db.RelayEnvelope, deferred bool, err error) {
	c := binding.RelayConfig
	unitEvents, err := relayPushUnitEventsFromEnvelopes(pending)
	if err != nil {
		return pending, false, nil
	}
	units := partitionRelayPushUnits(unitEvents)
	fitPrefix, err := nextRelayPushBatchEnvelopes(db.RelayStreamEvent, after, pending)
	if err != nil {
		return nil, false, err
	}

	in := relayBatchPrepInput{
		BatchLen:          len(pending),
		MaxBatchEnvelopes: maxAccept,
		FitPrefixLen:      len(fitPrefix),
		HasClaimCutoff:    through > 0,
		ClaimCutIdx:       len(pending),
		Units:             units,
		TrailingSpanStart: -1,
	}

	if through > 0 {
		uids := make([]string, len(pending))
		for i, env := range pending {
			uids[i] = env.SourceUID
		}
		events, err := store.EventsByUIDs(ctx, binding.ProjectID, uids)
		if err != nil {
			return nil, false, err
		}
		if i := slices.IndexFunc(events, func(ev db.Event) bool { return ev.ID > through }); i >= 0 {
			in.ClaimCutIdx = i
		}
	}

	closedScope := unitEvents
	if through > 0 && in.ClaimCutIdx < len(unitEvents) {
		closedScope = unitEvents[:in.ClaimCutIdx]
	}
	closedIssues, earliestOpen := unmatchedClosedRelayIssues(closedScope)
	var trailingSpan db.RelayTrailingReopenSpan
	if len(closedIssues) > 0 {
		trailingSpan, err = store.ReopenedRelayIssuesAfter(ctx, c.BindingUID, c.ResetEpoch, pending[len(pending)-1].Sequence, closedIssues)
		if err != nil {
			return nil, false, err
		}
		if trailingSpan.LastSequence > 0 {
			in.TrailingExtra = trailingSpan.ExtraCount
			in.TrailingIssues = trailingSpan.IssueUIDs
			for _, issueUID := range trailingSpan.IssueUIDs {
				if idx, ok := earliestOpen[issueUID]; ok && (in.TrailingSpanStart < 0 || idx < in.TrailingSpanStart) {
					in.TrailingSpanStart = idx
				}
			}
			if through > 0 {
				if in.ClaimCutIdx < len(pending) {
					in.TrailingCrossesClaim = true
				} else if trailingSpan.LastSourceUID != "" {
					lastEvents, evErr := store.EventsByUIDs(ctx, binding.ProjectID, []string{trailingSpan.LastSourceUID})
					if evErr != nil || len(lastEvents) == 0 || lastEvents[0].ID > through {
						in.TrailingCrossesClaim = true
					}
				}
			}
		}
	}

	decision := planRelayBatchPrep(in)
	switch decision.Action {
	case relayBatchStopClaim:
		return nil, false, fmt.Errorf("claim push stopped safely: a close/reopen sequence crosses the claim cutoff or single-batch limit; run normal federation sync first")
	case relayBatchTrim:
		return pending[:decision.Count], false, nil
	case relayBatchSend:
		return pending[:decision.Count], false, nil
	case relayBatchExtend:
		extended, err := store.PendingRelayDeliveries(skipCtx, c.BindingUID, db.RelayStreamEvent, decision.Count)
		if err != nil {
			return nil, false, err
		}
		if len(extended) == 0 {
			return nil, false, nil
		}
		if through > 0 {
			uids := make([]string, len(extended))
			for i, env := range extended {
				uids[i] = env.SourceUID
			}
			events, err := store.EventsByUIDs(ctx, binding.ProjectID, uids)
			if err != nil {
				return nil, false, err
			}
			if slices.ContainsFunc(events, func(ev db.Event) bool { return ev.ID > through }) {
				return nil, false, fmt.Errorf("claim push stopped safely: a close/reopen sequence crosses the claim cutoff; run normal federation sync first")
			}
		}
		fitExt, err := nextRelayPushBatchEnvelopes(db.RelayStreamEvent, after, extended)
		if err != nil {
			return nil, false, err
		}
		if len(fitExt) < len(extended) {
			if through > 0 {
				return nil, false, fmt.Errorf("claim push stopped safely: a close/reopen sequence exceeds the single-batch byte limit; run normal federation sync first")
			}
			return nil, true, deferRelaySpanToTail(ctx, store, binding, remoteProjectID, client, trailingSpan.IssueUIDs, validateLease)
		}
		return extended, false, nil
	case relayBatchDefer:
		subjects := decision.DeferSubjects
		if len(subjects) == 0 && len(units) > 0 {
			subjectSet := map[string]bool{}
			for i := units[0].Start; i < units[0].End; i++ {
				if unitEvents[i].Type == "issue.closed" || unitEvents[i].Type == "issue.reopened" {
					if unitEvents[i].IssueUID != "" {
						subjectSet[unitEvents[i].IssueUID] = true
					}
				}
			}
			for s := range subjectSet {
				subjects = append(subjects, s)
			}
			slices.Sort(subjects)
		}
		return nil, true, deferRelaySpanToTail(ctx, store, binding, remoteProjectID, client, subjects, validateLease)
	default:
		return pending, false, nil
	}
}

func deferRelaySpanToTail(
	ctx context.Context,
	store db.Storage,
	binding db.FederationBinding,
	remoteProjectID int64,
	client *Client,
	seedSubjects []string,
	validateLease func(context.Context) error,
) error {
	c := binding.RelayConfig
	local, err := store.RelayBindingCursorState(ctx, c.BindingUID, c.ResetEpoch)
	if err != nil {
		return err
	}
	if local.EventEmitted > local.EventAcknowledged {
		advanced, recErr := reconcileRelayHubAcceptedCursor(ctx, store, binding, remoteProjectID, client, c.ResetEpoch, validateLease)
		if recErr != nil {
			return recErr
		}
		if advanced {
			return nil
		}
	}
	if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
		return err
	}
	_, err = store.DeferRelayOutboxGroup(ctx, c.BindingUID, c.ResetEpoch, seedSubjects)
	return err
}

// syncRelayPullReceiptsBeforeReset records root proof for local events already
// accepted upstream without applying event deliveries that depend on the new
// baseline.
func syncRelayPullReceiptsBeforeReset(ctx context.Context, store db.Storage, binding db.FederationBinding, remoteProjectID int64, client *Client, hasCursors bool, validateLease func(context.Context) error, turn *relaySyncTurn) error {
	c := binding.RelayConfig
	if err := store.RecordFederationSyncPullStarted(ctx, binding.ProjectID, time.Now().UTC()); err != nil {
		return err
	}
	for batches := 1; ; batches++ {
		if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
			return err
		}
		batch, err := client.OfferRelayDeliveries(ctx, remoteProjectID, db.RelayStreamReceipt, relaySyncBatchLimit, c.ResetEpoch)
		if err != nil {
			return err
		}
		if batch.Stream != db.RelayStreamReceipt {
			return errors.New("relay offer uses a different stream")
		}
		if len(batch.Envelopes) == 0 {
			break
		}
		batch.AfterAuthoritative = hasCursors
		accepted, err := store.AcceptRelayDeliveries(ctx, c.BindingUID, batch)
		if err != nil {
			return recordRelayEventQuarantine(ctx, store, binding, db.FederationQuarantineDirectionPull, batch, err, validateLease)
		}
		if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
			return err
		}
		if err := client.AckRelayDeliveries(ctx, remoteProjectID, c.ResetEpoch, db.RelayStreamReceipt, capRelayBatchAck(batch, accepted)); err != nil {
			return err
		}
		if turn.spent(batches) {
			break
		}
	}
	return store.RecordFederationSyncPullSuccess(ctx, binding.ProjectID, time.Now().UTC())
}

// capRelayBatchAck bounds an ACK to the highest sequence the peer offered in
// batch. When a restored hub re-offers an earlier matching prefix while this
// spoke still holds a higher pre-restore accepted_through, capping prevents
// acknowledging a sequence past what the restored hub has emitted.
func capRelayBatchAck(batch db.RelayBatch, accepted db.RelayAcceptance) db.RelayAcceptance {
	if len(batch.Envelopes) == 0 {
		return accepted
	}
	last := batch.Envelopes[len(batch.Envelopes)-1]
	if accepted.Through > last.Sequence {
		accepted.Through = last.Sequence
		accepted.Digest = last.Digest
	}
	return accepted
}

// Validate the complete replacement path before changing a pin. An authenticated
// hop cannot replace root authority without authorization from the existing key.
func relayRootTransitionPath(pin, advertised db.RootKeyPin, history []db.RootKeyTransition) ([]db.RootKeyTransition, error) {
	return federationcoord.RelayRootTransitionPath(pin, advertised, history)
}

// A rejection from the configured, origin-pinned upstream is an observed loss
// of authority. Persist it under the native policy/binding fence so descendants
// stop serving. Timeouts, server errors and protocol conflicts do not revoke.
// A rejected or unverifiable request signature is a signing configuration
// problem: the grant is intact, so it is reported instead of recorded as
// revocation.
func recordRelayUpstreamRejection(ctx context.Context, store db.Storage, original db.FederationBinding, syncErr error) error {
	status, ok := errors.AsType[*HubStatusError](syncErr)
	if !ok {
		return syncErr
	}
	if hubSignatureRejection(status) {
		return fmt.Errorf("%w: %w", federationsigning.ErrHubRejected, syncErr)
	}
	if status.StatusCode != http.StatusUnauthorized && status.StatusCode != http.StatusForbidden && status.StatusCode != http.StatusNotFound {
		return syncErr
	}
	current, err := store.FederationBindingByProject(ctx, original.ProjectID)
	if err != nil {
		return errors.Join(syncErr, err)
	}
	config := current.RelayConfig
	if config == nil || config.BindingUID != original.RelayConfig.BindingUID || config.ResetEpoch != original.RelayConfig.ResetEpoch || config.UpstreamRevoked {
		return syncErr
	}
	revoked := *config
	revoked.UpstreamRevoked = true
	_, err = store.SetRelayBindingConfig(ctx, current.ProjectID, revoked)
	return errors.Join(syncErr, err)
}

// Ordinary requests have succeeded in this pass; the next handshake detects a
// refused grant. Drop the 404 from the error chain so it cannot revoke the grant.
func relayArtifactFailure(err error) error {
	status, ok := errors.AsType[*HubStatusError](err)
	if ok && status.StatusCode == http.StatusNotFound {
		return fmt.Errorf("relay artifact exchange failed: %s", err)
	}
	return err
}

// hubSignatureRejection reports whether the hub refused this daemon's request
// signature or could not verify it, as opposed to refusing the bearer grant.
func hubSignatureRejection(status *HubStatusError) bool {
	var envelope api.ErrorEnvelope
	if json.Unmarshal([]byte(status.Body), &envelope) != nil {
		return false
	}
	return envelope.Error.Code == "signature_invalid" || envelope.Error.Code == "signing_unavailable" || envelope.Error.Code == "hub_signing_required"
}

// Keep unavailable statuses and disconnects in the chain for retry backoff.
// Other statuses stay out so a 401 or 404 cannot revoke the grant.
func relayOfferFailure(err error) error {
	if status, ok := errors.AsType[*HubStatusError](err); ok && hubUnavailable(status.StatusCode) || !ok && noAnswer(err) {
		return fmt.Errorf("relay root-key offer failed: %w", err)
	}
	return fmt.Errorf("relay root-key offer failed: %s", err)
}

func relayMetadataWithRecovery(ctx context.Context, store db.Storage, projectUID string, client *Client, remoteProjectID int64, validateLease func(context.Context) error) (api.ProjectFederationBody, string, error) {
	meta, features, original := client.projectFederationFeatures(ctx, remoteProjectID)
	status, ok := errors.AsType[*HubStatusError](original)
	if !ok || status.StatusCode != http.StatusConflict || federationHubErrorCode(status.Body) != "root_signing_key_conflict" {
		return meta, features, original
	}
	transitions, err := store.RootKeyTransitions(ctx, projectUID)
	if err != nil {
		return meta, features, errors.Join(original, err)
	}
	if len(transitions) == 0 {
		return meta, features, original
	}
	if err = validateFederationRunnerLease(ctx, validateLease); err != nil {
		return meta, features, errors.Join(original, err)
	}
	if err = client.OfferRootKeyTransitions(ctx, remoteProjectID, transitions); err != nil {
		if status, ok := errors.AsType[*HubStatusError](err); ok && (status.StatusCode == http.StatusUnauthorized || status.StatusCode == http.StatusForbidden) {
			// Older hubs authenticate the missing offer route as an API token.
			// Metadata shows whether the relay grant is still valid.
			_, _, recheck := client.projectFederationFeatures(ctx, remoteProjectID)
			if recheck != nil {
				if rs, ok := errors.AsType[*HubStatusError](recheck); !ok || rs.StatusCode != http.StatusConflict || federationHubErrorCode(rs.Body) != "root_signing_key_conflict" {
					return meta, features, errors.Join(recheck, original)
				}
			}
		}
		return meta, features, errors.Join(original, relayOfferFailure(err))
	}
	meta, features, err = client.projectFederationFeatures(ctx, remoteProjectID)
	if err != nil {
		return meta, features, errors.Join(err, original)
	}
	return meta, features, nil
}
