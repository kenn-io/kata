package feddb

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"strconv"
	"time"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/embedding"
)

// RelayRetainedArtifactRow is one retained, unexpired embedding artifact of a
// project together with the current title and body of its issue.
type RelayRetainedArtifactRow struct {
	Artifact string
	Title    string
	Body     string
}

// RelayCursorSeed is the position one hop stream starts from in a new epoch.
type RelayCursorSeed struct {
	ProjectUID string
	BindingUID string
	Stream     string
	Epoch      int64
	Baseline   int64
}

// RelayResetAcceptedEvents returns the events a checkpoint proves the root
// accepted, keyed by event UID with the accepted content hash: each receipt
// issued by the pinned authority for this project whose hash matches the
// event the checkpoint carries. Deliveries of these events may be superseded
// by the checkpoint instead of blocking its installation.
func RelayResetAcceptedEvents(projectUID, authorityUID string, events []db.RemoteEvent, receipts []db.AttributionReceipt) map[string]string {
	hashes := make(map[string]string, len(events))
	for _, event := range events {
		hashes[event.EventUID] = event.ContentHash
	}
	accepted := make(map[string]string, len(receipts))
	for _, receipt := range receipts {
		if receipt.ProjectUID == projectUID && receipt.AuthorityUID == authorityUID && hashes[receipt.EventUID] == receipt.ContentHash {
			accepted[receipt.EventUID] = receipt.ContentHash
		}
	}
	return accepted
}

// RelayResetSupersedes decides whether a checkpoint may replace the one a
// relay retained for the project. A later root epoch always may; the same
// epoch may only when the manifest is identical; an earlier epoch is stale.
func RelayResetSupersedes(retained, next db.RootResetManifest) error {
	if next.ResetEpoch < retained.ResetEpoch {
		return errors.New("stale or conflicting root reset checkpoint")
	}
	if next.ResetEpoch > retained.ResetEpoch {
		return nil
	}
	previous, err := json.Marshal(retained)
	if err != nil {
		return err
	}
	current, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if string(previous) != string(current) {
		return errors.New("stale or conflicting root reset checkpoint")
	}
	return nil
}

// relayResetInstall is a verified checkpoint installation about to replace
// the project's projection: everything the apply phase needs.
type relayResetInstall struct {
	bindingUID         string
	projectID          int64
	projectUID         string
	pin                db.RootKeyPin
	events             []db.RemoteEvent
	provenance         db.RootResetProvenance
	retained           RelayRetainedPostCheckpoint
	downstream         []db.FederationEnrollment
	config             db.RelayBindingConfig
	checkpoint         db.RelayResetCheckpoint
	rawCheckpoint      string
	preservedLocal     []RelayPreservedEvent
	preservedArtifacts []RelayPreservedArtifact
	retireOldLocal     bool
	retireOldEpoch     int64
}

// RelayPreservedEvent pairs an unaccepted upstream event preserved across a
// spoke or intermediate-relay backup catch-up with its original relay routing
// path so re-queuing into the new epoch never echoes back to the origin leaf.
type RelayPreservedEvent struct {
	Event db.RemoteEvent
	Path  []string
}

// RelayPreservedArtifact pairs an unacknowledged upstream embedding artifact
// offer preserved across a spoke or intermediate-relay backup catch-up with
// its original relay routing path so artifacts absent from the checkpoint can
// be re-offered in the new epoch without blocking catch-up.
type RelayPreservedArtifact struct {
	Digest   string
	Manifest string
	Path     []string
}

// RelaySpokeRestoreLocalBackend is an optional RelayResetBackend capability
// used when recovering a leaf spoke or intermediate relay restored behind its
// upstream hub, allowing unaccepted local or forwarded edits and pending
// embedding artifacts to survive the catch-up checkpoint, enqueue cleanly into
// the new epoch, and retire superseded old-epoch outbox rows.
type RelaySpokeRestoreLocalBackend interface {
	RelayPendingLocalEvents(ctx context.Context, projectID int64, projectUID, bindingUID string, epoch int64, originUID string, allowForwarded bool) ([]RelayPreservedEvent, []RelayPreservedArtifact, bool, error)
	RequeueLocalRelayEvent(ctx context.Context, projectID int64, projectUID string, preserved RelayPreservedEvent, upstreamGrant db.FederationEnrollment) error
	RequeueLocalRelayArtifact(ctx context.Context, projectID int64, projectUID string, preserved RelayPreservedArtifact, grants ...db.FederationEnrollment) error
	RetireLocalRelayOutbox(ctx context.Context, bindingUID string, throughEpoch int64) error
	DeleteUnacknowledgedRelayOutbox(ctx context.Context, bindingUID string, epoch int64) error
}

// InstallReset verifies the pinned root and current upstream authority inside
// the same transaction that replaces the projection and stream baselines.
// Work the root has not accepted blocks replacement before any mutation;
// active downstream enrollments are moved to a forwarded checkpoint epoch
// instead.
func (p RelayResetProtocol) InstallReset(ctx context.Context, bindingUID string, manifest db.RootResetManifest, snapshot db.RootResetSnapshot, translation db.RelayResetTranslation) error {
	if db.RootResetSnapshotBytes(snapshot) > db.MaxRelayEnvelopeBytes {
		return fmt.Errorf("%w: reset exceeds byte limit", db.ErrFederationIngestValidation)
	}
	grant, err := p.Backend.RelayGrant(ctx, bindingUID, "push")
	if err != nil {
		return err
	}
	if grant.ID != 0 {
		return errors.New("reset installation requires the configured upstream hop")
	}
	install := relayResetInstall{bindingUID: bindingUID, projectID: *grant.ProjectID}
	install.projectUID, err = p.Backend.ProjectUID(ctx, install.projectID)
	if err != nil {
		return err
	}
	if !db.ProjectAttributionVisible(ctx, install.projectUID) {
		return db.ErrNotFound
	}
	install.pin, err = p.Backend.RootPin(ctx, install.projectUID, "")
	if err != nil {
		return err
	}
	historical, err := p.Backend.RootPin(ctx, install.projectUID, manifest.KeyID)
	if err != nil {
		return err
	}
	if historical.AuthorityUID != install.pin.AuthorityUID {
		return errors.New("reset changes pinned root authority")
	}
	if err := db.VerifyRootResetManifest(historical, manifest, snapshot); err != nil {
		return err
	}
	authority := db.RelayHopAuthority{BindingUID: bindingUID, ProjectUID: install.projectUID, AuthorityUID: install.pin.AuthorityUID, SenderInstanceUID: grant.SpokeInstanceUID, ReceiverInstanceUID: p.InstanceUID, Epoch: translation.Authority.Epoch}
	if err := db.ValidateRelayResetTranslation(authority, manifest, translation); err != nil {
		return err
	}
	install.events, install.provenance, err = db.DecodeRootResetPayload(historical, snapshot)
	if err != nil {
		return err
	}
	snapshotEvents, snapshotReceipts := len(install.events), len(install.provenance.Receipts)
	install.events, err = p.RetainPostCheckpointEvents(ctx, install.projectID, install.projectUID, historical, install.events, &install.provenance)
	if err != nil {
		return err
	}
	install.retained = RelayRetainedPostCheckpoint{Events: install.events[snapshotEvents:], Receipts: install.provenance.Receipts[snapshotReceipts:]}
	rootAccepted := RelayResetAcceptedEvents(install.projectUID, install.pin.AuthorityUID, install.events, install.provenance.Receipts)
	install.checkpoint = db.RelayResetCheckpoint{Manifest: manifest, Snapshot: snapshot, Translation: translation}
	raw, err := json.Marshal(install.checkpoint)
	if err != nil {
		return err
	}
	install.rawCheckpoint = string(raw)
	previous, found, err := p.Backend.Meta(ctx, db.RelayResetMetadataPrefix+install.projectUID)
	if err != nil {
		return err
	}
	if found {
		if previous == install.rawCheckpoint && translation.Authority.Epoch == grant.RelayResetEpoch {
			return nil
		}
		var old db.RelayResetCheckpoint
		if err := json.Unmarshal([]byte(previous), &old, json.RejectUnknownMembers(true)); err != nil {
			return err
		}
		if err := RelayResetSupersedes(old.Manifest, manifest); err != nil {
			return err
		}
		if err := RequireRepresentableCheckpoint(old.Snapshot); err != nil {
			return err
		}
	}
	if translation.Authority.Epoch <= grant.RelayResetEpoch {
		if !db.RelayUnactivatedEpochSupersede(ctx) || !found || translation.Authority.Epoch != grant.RelayResetEpoch {
			return errors.New("stale immediate-hop reset epoch")
		}
	}
	binding, err := p.Backend.RelayBinding(ctx, install.projectID)
	if err != nil {
		return err
	}
	if binding.RelayConfig == nil {
		return db.ErrNotFound
	}
	// Also include every verified receipt from the checkpoint's provenance
	// (even if its issue was later purged on the root) so restoring an older
	// backup neither resurrects a purged task nor wedges waiting for a receipt
	// the checkpoint already proves.
	rootReceipted := make(map[string]string, len(install.provenance.Receipts))
	for _, receipt := range install.provenance.Receipts {
		if receipt.ProjectUID == install.projectUID && receipt.AuthorityUID == install.pin.AuthorityUID {
			rootReceipted[receipt.EventUID] = receipt.ContentHash
		}
	}
	acceptedOrReceipted := make(map[string]string, len(rootAccepted)+len(rootReceipted))
	maps.Copy(acceptedOrReceipted, rootAccepted)
	maps.Copy(acceptedOrReceipted, rootReceipted)

	// Active downstream enrollments follow the relay into the new epoch
	// instead of blocking it; only work the root never accepted refuses.
	// Pending artifact offers on a new-epoch checkpoint install are retired and
	// re-queued for still-live issues so an artifact for a purged issue cannot
	// block purge convergence while live embeddings survive catch-up.
	if localBackend, ok := p.Backend.(RelaySpokeRestoreLocalBackend); ok {
		canPreserveLocal := db.RelaySpokeRestorePreserveLocal(ctx)
		if canPreserveLocal {
			activeDownstream, err := p.Backend.RelayActiveDownstreamGrants(ctx, install.projectID)
			if err != nil {
				return err
			}
			// Leaf spokes can always preserve local edits; intermediate relays
			// with active downstream enrollments preserve/retire unaccepted
			// upstream edits whenever advancing to a strictly newer hop epoch
			// (in-place same-epoch supersede still falls through to drain).
			canPreserveLocal = len(activeDownstream) == 0 || translation.Authority.Epoch > binding.RelayConfig.ResetEpoch
		}
		canRetireArtifactsOnly := !canPreserveLocal && translation.Authority.Epoch > binding.RelayConfig.ResetEpoch
		if canPreserveLocal || canRetireArtifactsOnly {
			allowForwarded := canPreserveLocal && translation.Authority.Epoch > binding.RelayConfig.ResetEpoch
			pendingLocal, pendingArtifacts, hasOther, err := localBackend.RelayPendingLocalEvents(ctx, install.projectID, install.projectUID, binding.RelayConfig.BindingUID, binding.RelayConfig.ResetEpoch, p.InstanceUID, allowForwarded)
			if err != nil {
				return err
			}
			if !hasOther && (canPreserveLocal || len(pendingLocal) == 0) {
				preservedByUID := make(map[string]string, len(pendingLocal))
				for _, item := range pendingLocal {
					ev := item.Event
					if rootAccepted[ev.EventUID] == ev.ContentHash || rootReceipted[ev.EventUID] == ev.ContentHash {
						continue
					}
					install.preservedLocal = append(install.preservedLocal, item)
					preservedByUID[ev.EventUID] = ev.ContentHash
				}
				if len(pendingArtifacts) > 0 {
					var checkpointArtifacts []embedding.ArtifactManifest
					if err := json.Unmarshal(install.checkpoint.Snapshot.Artifacts, &checkpointArtifacts, json.RejectUnknownMembers(true)); err != nil {
						return err
					}
					rootArtifactDigests := make(map[string]struct{}, len(checkpointArtifacts))
					for _, manifest := range checkpointArtifacts {
						rootArtifactDigests[manifest.Digest] = struct{}{}
					}
					for _, art := range pendingArtifacts {
						if _, ok := rootArtifactDigests[art.Digest]; ok {
							continue
						}
						install.preservedArtifacts = append(install.preservedArtifacts, art)
					}
				}
				acceptedOrPreserved := make(map[string]string, len(acceptedOrReceipted)+len(preservedByUID))
				maps.Copy(acceptedOrPreserved, acceptedOrReceipted)
				maps.Copy(acceptedOrPreserved, preservedByUID)
				awaiting, err := p.Backend.RelayLocalEventsAwaitingReceipt(ctx, install.projectUID, binding.RelayConfig.BindingUID, binding.RelayConfig.ResetEpoch, p.InstanceUID)
				if err != nil {
					return err
				}
				if err := RelayLocalWorkBlocksReset(awaiting, acceptedOrPreserved); err != nil {
					return err
				}
				open, err := p.Backend.PendingClaimRequestsOpen(ctx, install.projectID)
				if err != nil {
					return err
				}
				if open {
					return db.ErrFederationResetBlockedByPendingPush
				}
				install.downstream, err = p.DownstreamGrants(ctx, install.projectID, acceptedOrPreserved)
				if err != nil {
					return err
				}
				install.retireOldLocal = true
				install.retireOldEpoch = binding.RelayConfig.ResetEpoch
				goto validatedUpstreamWork
			}
		}
	}
	install.downstream, err = p.DownstreamGrants(ctx, install.projectID, acceptedOrReceipted)
	if err != nil {
		return err
	}
	if err := p.ValidateUpstreamWork(ctx, install.projectID, install.projectUID, binding.RelayConfig, acceptedOrReceipted); err != nil {
		return err
	}
validatedUpstreamWork:
	if err := p.installBlockers(ctx, install.projectID, install.projectUID); err != nil {
		return err
	}
	if err := p.Backend.ValidateRelayResetEvents(install.projectUID, install.events); err != nil {
		return err
	}
	if err := p.Backend.RequireRepresentableWorkflows(ctx, install.projectID); err != nil {
		return err
	}
	install.config = *binding.RelayConfig
	install.config.ResetEpoch = translation.Authority.Epoch
	return p.applyReset(ctx, install)
}

// installBlockers refuses an installation while the project holds
// quarantined deliveries or an external root binding; neither state survives a
// projection replacement.
func (p RelayResetProtocol) installBlockers(ctx context.Context, projectID int64, _ string) error {
	quarantined, err := p.Backend.RelayQuarantineOpen(ctx, projectID)
	if err != nil {
		return err
	}
	if quarantined {
		return db.ErrFederationResetBlockedByQuarantine
	}
	external, err := p.Backend.ExternalRootBindingExists(ctx, projectID)
	if err != nil {
		return err
	}
	if external {
		return db.ErrFederationResetBlockedByExternalRoot
	}
	return nil
}

// applyReset replaces the project's history, projection and provenance with
// the verified checkpoint, then installs the new hop epoch and forwards the
// checkpoint downstream in the same transaction.
func (p RelayResetProtocol) applyReset(ctx context.Context, install relayResetInstall) error {
	// The reset's imported events must not be echoed as fresh local intent.
	// They are inserted with original IDs/hashes, independently of hop sequencing.
	// Daemon-local catalog history, such as renames and alias removals, has no
	// root receipt and is not in the snapshot, so it stays. Every other record,
	// including anything a root receipt attests, is replaced.
	if err := p.Backend.ReplaceRelayHistory(ctx, install.projectID, install.projectUID); err != nil {
		return err
	}
	if err := p.Backend.DeleteProjectProvenance(ctx, install.projectUID); err != nil {
		return err
	}
	for _, key := range install.provenance.Keys {
		retained, err := p.Backend.RootPin(ctx, install.projectUID, key.KeyID)
		if err == nil {
			if retained.AuthorityUID != key.AuthorityUID || retained.KeyID != key.KeyID {
				return errors.New("reset historical key conflicts with retained root")
			}
			continue
		}
		if !errors.Is(err, db.ErrNotFound) {
			return err
		}
		if !key.Retired {
			return errors.New("reset cannot replace the active root")
		}
		if err := p.Backend.InsertRetiredRootKey(ctx, key); err != nil {
			return err
		}
	}
	for _, event := range install.events {
		if err := p.Backend.InsertRelayResetEvent(ctx, install.projectID, event); err != nil {
			return err
		}
	}
	if err := p.Backend.MaterializeFederatedProject(ctx, install.projectID); err != nil {
		return err
	}
	// Projection replacement cannot leave portable bytes reachable for issues
	// excluded by the authoritative snapshot. Artifacts have a project FK,
	// so the issue deletion alone does not remove them. When preserved local
	// edits are about to be replayed below, defer orphan cleanup until those
	// preserved issues are materialized so their durable embeddings survive.
	if !install.retireOldLocal || len(install.preservedLocal) == 0 {
		if err := p.Backend.DeleteOrphanRelayArtifacts(ctx, install.projectUID); err != nil {
			return err
		}
	}
	if err := p.Backend.DeleteOrphanPendingCreations(ctx, install.projectID, install.projectUID); err != nil {
		return err
	}
	if err := p.retainResetArtifacts(ctx, install.projectUID, install.checkpoint.Snapshot.Artifacts); err != nil {
		return err
	}
	for _, receipt := range install.provenance.Receipts {
		bytes, err := json.Marshal(receipt)
		if err != nil {
			return err
		}
		if err := p.Backend.InsertEventProvenance(ctx, install.projectUID, receipt, string(bytes)); err != nil {
			return err
		}
	}
	for _, ref := range install.provenance.Entities {
		if err := p.Backend.InsertEntityProvenance(ctx, install.projectUID, ref); err != nil {
			return err
		}
		if err := p.Backend.DeletePendingCreation(ctx, install.projectUID, ref.Kind, ref.EntityUID); err != nil {
			return err
		}
	}
	witnesses, err := p.Backend.MetaValuesWithPrefix(ctx, db.DisplacedRelayReceiptPrefix+install.projectUID+".")
	if err != nil {
		return err
	}
	for _, raw := range witnesses {
		var witness db.DisplacedRelayReceipt
		if err := json.Unmarshal([]byte(raw), &witness, json.RejectUnknownMembers(true)); err != nil {
			return err
		}
		if err := p.Backend.DeleteMeta(ctx, db.DisplacedRelayReceiptKey(install.projectUID, witness.Receipt.EventUID)); err != nil {
			return err
		}
	}
	displacedEvents, err := p.Backend.MetaValuesWithPrefix(ctx, db.RelayDisplacedEventMetadataPrefix+install.projectUID+".")
	if err != nil {
		return err
	}
	for _, raw := range displacedEvents {
		var witness db.DisplacedRelayEvent
		if err := json.Unmarshal([]byte(raw), &witness, json.RejectUnknownMembers(true)); err != nil {
			return err
		}
		if err := p.Backend.DeleteMeta(ctx, db.RelayDisplacedEventKey(install.projectUID, witness.EventUID)); err != nil {
			return err
		}
	}
	if err := p.installEpoch(ctx, install); err != nil {
		return err
	}
	if db.RelayRootRollbackInstall(ctx) {
		if err := p.Backend.PutMeta(ctx, db.RelayRootRollbackKey(install.projectUID), strconv.FormatInt(install.checkpoint.Manifest.ResetEpoch, 10)); err != nil {
			return err
		}
	} else {
		if err := p.Backend.DeleteMeta(ctx, db.RelayRootRollbackKey(install.projectUID)); err != nil {
			return err
		}
	}
	if rawPending, found, err := p.Backend.Meta(ctx, db.RelayPendingReplacementRootEpochKey(install.projectUID)); err != nil {
		return err
	} else if found {
		pendingEpoch, parseErr := strconv.ParseInt(rawPending, 10, 64)
		if parseErr != nil || install.checkpoint.Manifest.ResetEpoch >= pendingEpoch {
			if err := p.Backend.DeleteMeta(ctx, db.RelayPendingReplacementRootEpochKey(install.projectUID)); err != nil {
				return err
			}
		}
	}
	if install.retireOldLocal {
		localBackend, ok := p.Backend.(RelaySpokeRestoreLocalBackend)
		if !ok {
			return db.ErrFederationResetBlockedByPendingPush
		}
		if install.retireOldEpoch != install.config.ResetEpoch {
			if err := localBackend.RetireLocalRelayOutbox(ctx, install.bindingUID, install.retireOldEpoch); err != nil {
				return err
			}
		} else {
			if install.retireOldEpoch > 1 {
				if err := localBackend.RetireLocalRelayOutbox(ctx, install.bindingUID, install.retireOldEpoch-1); err != nil {
					return err
				}
			}
			if err := localBackend.DeleteUnacknowledgedRelayOutbox(ctx, install.bindingUID, install.config.ResetEpoch); err != nil {
				return err
			}
		}
		if len(install.preservedLocal) > 0 || len(install.preservedArtifacts) > 0 {
			upstreamGrant := db.FederationEnrollment{
				ProjectID:            &install.projectID,
				RelayBindingUID:      install.config.BindingUID,
				RelayProtocolVersion: install.config.ProtocolVersion,
				RelayResetEpoch:      install.config.ResetEpoch,
				SpokeInstanceUID:     install.config.UpstreamInstanceUID,
			}
			for _, preserved := range install.preservedLocal {
				if err := localBackend.RequeueLocalRelayEvent(ctx, install.projectID, install.projectUID, preserved, upstreamGrant); err != nil {
					return err
				}
				if len(install.downstream) > 0 {
					body, err := db.EncodeRelaySourceEvent(preserved.Event)
					if err != nil {
						return err
					}
					fwdCtx := WithRelayForwardPath(ctx, preserved.Path)
					for _, child := range install.downstream {
						child.RelayResetEpoch++
						queued := RelayQueuedBody{
							ProjectID:  install.projectID,
							ProjectUID: install.projectUID,
							Stream:     db.RelayStreamEvent,
							SourceUID:  preserved.Event.EventUID,
							SourceHash: preserved.Event.ContentHash,
							Body:       body,
							Grant:      child,
						}
						if err := p.Backend.QueueRelayBody(fwdCtx, queued); err != nil {
							return err
						}
					}
				}
			}
			if len(install.preservedLocal) > 0 {
				if err := p.Backend.MaterializeFederatedProject(ctx, install.projectID); err != nil {
					return err
				}
				if err := p.Backend.DeleteOrphanRelayArtifacts(ctx, install.projectUID); err != nil {
					return err
				}
			}
			if len(install.preservedArtifacts) > 0 {
				artifactGrants := make([]db.FederationEnrollment, 0, 1+len(install.downstream))
				artifactGrants = append(artifactGrants, upstreamGrant)
				for _, child := range install.downstream {
					child.RelayResetEpoch++
					artifactGrants = append(artifactGrants, child)
				}
				for _, preserved := range install.preservedArtifacts {
					if err := localBackend.RequeueLocalRelayArtifact(ctx, install.projectID, install.projectUID, preserved, artifactGrants...); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

// installEpoch moves the upstream hop to the checkpoint epoch, records the
// checkpoint and carries every downstream enrollment into its own new epoch.
func (p RelayResetProtocol) installEpoch(ctx context.Context, install relayResetInstall) error {
	configBytes, err := json.Marshal(install.config)
	if err != nil {
		return err
	}
	if err := p.Backend.UpdateRelayBindingConfig(ctx, install.projectID, string(configBytes)); err != nil {
		return err
	}
	baselines := install.checkpoint.Translation.HopBaselines
	for stream, baseline := range map[string]int64{db.RelayStreamEvent: baselines.Events, db.RelayStreamReceipt: baselines.Receipts, db.RelayStreamArtifact: baselines.Artifacts} {
		seed := RelayCursorSeed{ProjectUID: install.projectUID, BindingUID: install.bindingUID, Stream: stream, Epoch: install.config.ResetEpoch, Baseline: baseline}
		if err := p.Backend.InsertRelayCursor(ctx, seed); err != nil {
			return err
		}
	}
	if err := p.Backend.PutMeta(ctx, db.RelayResetMetadataPrefix+install.projectUID, install.rawCheckpoint); err != nil {
		return err
	}
	if err := p.Backend.ReserveAttributionUIReset(ctx, install.projectUID); err != nil {
		return err
	}
	// The installed checkpoint is forwarded to every downstream enrollment
	// in the same transaction, so a descendant can never observe a relay
	// projection without the epoch that carries it.
	for _, child := range install.downstream {
		if err := p.ForwardToDownstream(ctx, child, install.pin, install.retained); err != nil {
			return fmt.Errorf("forward relay reset to downstream enrollment %s: %w", child.RelayBindingUID, err)
		}
	}
	// Time-dependent authority is rechecked at commit; binding/policy row fences
	// held by the upstream grant load retain the account and membership decision.
	_, err = p.Backend.UpstreamRelayGrant(ctx, install.bindingUID)
	return err
}

// retainResetArtifacts keeps the staged embedding artifacts the checkpoint's
// manifests describe. Metadata alone cannot supply missing or expired bytes;
// retained bytes must match their manifest exactly, and stale bytes remain
// portable without becoming active-index evidence.
func (p RelayResetProtocol) retainResetArtifacts(ctx context.Context, projectUID string, manifests []byte) error {
	var offered []embedding.ArtifactManifest
	if err := json.Unmarshal(manifests, &offered, json.RejectUnknownMembers(true)); err != nil {
		return err
	}
	for _, manifest := range offered {
		row, found, err := p.Backend.RetainedRelayArtifact(ctx, projectUID, manifest.Digest, time.Now())
		if err != nil {
			return err
		}
		if !found {
			continue
		}
		var artifact embedding.EmbeddingArtifact
		input := embedding.EmbedText(row.Title, row.Body)
		if manifest.InputHash != embedding.ArtifactInputHash(input) {
			input = ""
		}
		if json.Unmarshal([]byte(row.Artifact), &artifact, json.RejectUnknownMembers(true)) != nil || embedding.ValidateArtifact(artifact, input, "") != nil || !reflect.DeepEqual(artifact.Manifest(), manifest) {
			return db.ErrFederationIngestValidation
		}
		if err := p.Backend.ActivateStagedRelayArtifact(ctx, projectUID, manifest.Digest); err != nil {
			return err
		}
	}
	return nil
}
