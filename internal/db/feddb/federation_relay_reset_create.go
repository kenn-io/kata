package feddb

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"time"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/uid"
)

// A root checkpoint's current-state records summarize history the root still
// holds. A root only loses history from the front: adopting a hub identity
// replaces earlier events with a baseline, and purges remove whole issues. So
// a record is dated at the start of the history it summarizes, not after its
// latest event. Retained events then replay over it, and an edit a relay
// resends after a root restore keeps its own place in clock order. A checkpoint
// also leaves out events that point into another project; a record is never
// dated before those, because nothing would replay them over it.

// RelayCaptureProjectClock dates checkpoint project records at the project's
// earliest retained project-level event. It reports false when there is none.
func RelayCaptureProjectClock(ctx context.Context, tx db.Transaction, projectID int64) (db.EventHLCTimestamp, bool, error) {
	var clock db.EventHLCTimestamp
	err := tx.QueryRowContext(ctx, `SELECT hlc_physical_ms, hlc_counter FROM events WHERE project_id=$1 AND issue_uid IS NULL ORDER BY hlc_physical_ms, hlc_counter LIMIT 1`, projectID).Scan(&clock.PhysicalMS, &clock.Counter)
	if errors.Is(err, sql.ErrNoRows) {
		return db.EventHLCTimestamp{}, false, nil
	}
	return clock, err == nil, err
}

// RelayOmittedIssueClocks records, per issue, the clock of the latest event a
// checkpoint leaves out of its history.
type RelayOmittedIssueClocks map[string]db.EventHLCTimestamp

// Add records an omitted event.
func (o RelayOmittedIssueClocks) Add(event db.Event) {
	if event.IssueUID == nil {
		return
	}
	clock := db.EventHLCTimestamp{PhysicalMS: event.HLCPhysicalMS, Counter: event.HLCCounter}
	if latest, ok := o[*event.IssueUID]; !ok || db.CompareEventHLC(clock, latest) > 0 {
		o[*event.IssueUID] = clock
	}
}

// RelayCaptureIssueClock dates a checkpoint issue snapshot at the issue's
// earliest retained event, or at its latest omitted event when that is later.
// An issue without retained events falls back to its last update, the time of
// its newest saved value.
func RelayCaptureIssueClock(ctx context.Context, tx db.Transaction, projectID int64, issue db.Issue, omitted RelayOmittedIssueClocks) (db.EventHLCTimestamp, error) {
	var clock db.EventHLCTimestamp
	err := tx.QueryRowContext(ctx, `SELECT hlc_physical_ms, hlc_counter FROM events WHERE project_id=$1 AND issue_uid=$2 AND NOT (type='issue.closed' AND hlc_physical_ms<$3) ORDER BY hlc_physical_ms, hlc_counter LIMIT 1`, projectID, issue.UID, db.ImportedCloseClockLimit).Scan(&clock.PhysicalMS, &clock.Counter)
	if errors.Is(err, sql.ErrNoRows) {
		return db.EventHLCTimestamp{PhysicalMS: issue.UpdatedAt.UnixMilli()}, nil
	}
	if err != nil {
		return db.EventHLCTimestamp{}, err
	}
	if latest, ok := omitted[issue.UID]; ok && db.CompareEventHLC(latest, clock) > 0 {
		return latest, nil
	}
	return clock, nil
}

// RelayCheckpointStateEvent is one current-state record checkpoint creation
// writes into the project's history at the capture boundary's clock.
type RelayCheckpointStateEvent struct {
	Project   db.Project
	Type      string
	Actor     string
	Payload   string
	Clock     db.EventHLCTimestamp
	CreatedAt time.Time
}

// NextRootResetEpoch returns the root epoch a new checkpoint signs, above
// every checkpoint the root retained for the project. Root epochs are per
// project, independent of every binding's hop epoch, so a second enrollment
// cannot reuse an epoch with a different signed snapshot. Epoch 1 is the
// enrollment baseline; the first checkpoint is epoch 2.
func NextRootResetEpoch(retained []string) (int64, error) {
	rootEpoch := int64(1)
	for _, value := range retained {
		var checkpoint db.RelayResetCheckpoint
		if err := json.Unmarshal([]byte(value), &checkpoint, json.RejectUnknownMembers(true)); err != nil {
			return 0, err
		}
		rootEpoch = max(rootEpoch, checkpoint.Manifest.ResetEpoch)
	}
	return rootEpoch + 1, nil
}

// RelayResetRetryEpoch decides whether a retained checkpoint may be disclosed
// to the grant again: only one prepared for the grant's current epoch or the
// next one belongs to this enrollment.
func RelayResetRetryEpoch(cached, current int64) error {
	if cached != current && cached != current+1 {
		return db.ErrFederationIngestValidation
	}
	return nil
}

// relayResetCreate is the enrollment a checkpoint is being created for.
type relayResetCreate struct {
	bindingUID string
	grant      db.FederationEnrollment
	project    db.Project
	pin        db.RootKeyPin
	key        string
}

// CreateReset captures a root's current snapshot and creation proofs under
// its existing native transaction and signing authority. Exact retries
// disclose the retained checkpoint only while the requesting enrollment
// remains live. A relay that is not the root forwards its installed
// checkpoint instead.
func (p RelayResetProtocol) CreateReset(ctx context.Context, bindingUID string, signer db.RootAttributionSigner, opts db.RelayResetCreateOptions) (db.RelayResetCheckpoint, error) {
	requestedEpoch := RelayRequestedEpoch(ctx)
	// A reset prepares the requested epoch; grant lookup must not activate it.
	ctx = db.WithRelayRequestedEpoch(ctx, 0)
	grant, err := p.Backend.RelayGrant(ctx, bindingUID, "pull")
	if err != nil {
		return db.RelayResetCheckpoint{}, err
	}
	if grant.ID <= 0 {
		return db.RelayResetCheckpoint{}, errors.New("root reset generation requires a downstream enrollment")
	}
	project, err := p.Backend.Project(ctx, *grant.ProjectID)
	if err != nil {
		return db.RelayResetCheckpoint{}, err
	}
	if !db.ProjectAttributionVisible(ctx, project.UID) {
		return db.RelayResetCheckpoint{}, db.ErrNotFound
	}
	if err := p.Backend.RequireProjectEventFeatures(ctx, project.UID); err != nil {
		return db.RelayResetCheckpoint{}, err
	}
	pin, err := p.Backend.RootPin(ctx, project.UID, "")
	if err != nil {
		return db.RelayResetCheckpoint{}, err
	}
	if pin.AuthorityUID == p.InstanceUID && (signer.AuthorityUID != p.InstanceUID || len(signer.PrivateKey) != ed25519.PrivateKeySize || db.RootPublicKeyID(signer.PrivateKey.Public().(ed25519.PublicKey)) != pin.KeyID) {
		return db.RelayResetCheckpoint{}, &db.RootSigningKeyError{ProjectID: project.ID, Project: project.Name}
	}
	create := relayResetCreate{bindingUID: bindingUID, grant: grant, project: project, pin: pin, key: db.RelayResetMetadataPrefix + project.UID + "." + bindingUID}
	cached, found, err := p.Backend.Meta(ctx, create.key)
	if err != nil {
		return db.RelayResetCheckpoint{}, err
	}
	if found {
		result, refresh, err := p.retainedCheckpoint(ctx, create, cached, requestedEpoch)
		if err != nil {
			return db.RelayResetCheckpoint{}, err
		}
		minRoot := opts.MinRootEpoch
		needsHigherRoot := minRoot > 0 && result.Manifest.ResetEpoch < minRoot && (requestedEpoch == grant.RelayResetEpoch+1 || result.Translation.Authority.Epoch == grant.RelayResetEpoch+1)
		if !refresh && !needsHigherRoot && (requestedEpoch != grant.RelayResetEpoch+1 || result.Translation.Authority.Epoch != grant.RelayResetEpoch) {
			return p.AuthorizeCheckpointDownload(ctx, bindingUID, result)
		}
	}
	if pin.AuthorityUID == p.InstanceUID {
		// An authoritative root can snapshot its current state and carry
		// every retained delivery into the activated checkpoint epoch.
		return p.captureRootCheckpoint(ctx, create, signer, requestedEpoch, opts.MinRootEpoch)
	}
	// When a child explicitly requests a fresh next-epoch checkpoint and this
	// intermediate relay does not already have a prepared next-epoch forward,
	// its installed root checkpoint predates work accepted in grant.RelayResetEpoch.
	// Fetch a strictly newer root checkpoint from upstream so the child's own
	// previously synced history is included in the snapshot.
	if requestedEpoch == grant.RelayResetEpoch+1 {
		return db.RelayResetCheckpoint{}, db.ErrRelayResetNeedsUpstream
	}
	// A relay hop forwards only what the root already owns. The same per-row
	// rule as installation applies, whether this is the first forward or a
	// rebuild of a retained one: an event the root has not receipted blocks,
	// while artifact offers and receipts are supersedable and never strand a
	// downstream whose superseded rows the old epoch no longer offers.
	deliveries, err := p.Backend.RelayUnacknowledgedDeliveries(ctx, bindingUID, grant.RelayResetEpoch)
	if err != nil {
		return db.RelayResetCheckpoint{}, err
	}
	superseded, _, err := p.SupersededDeliveries(ctx, project.UID, bindingUID)
	if err != nil {
		return db.RelayResetCheckpoint{}, err
	}
	var rollbackAuthorityUID string
	if opts.RootRollback {
		rollbackAuthorityUID = pin.AuthorityUID
	} else if _, active, err := p.Backend.Meta(ctx, db.RelayRootRollbackKey(project.UID)); err != nil {
		return db.RelayResetCheckpoint{}, err
	} else if active {
		rollbackAuthorityUID = pin.AuthorityUID
	}
	deliveries = filterUnsupersededDeliveries(deliveries, grant.RelayResetEpoch, superseded, rollbackAuthorityUID)
	if err := RelayDownstreamOwesRootWork(grant, deliveries, nil); err != nil {
		return db.RelayResetCheckpoint{}, err
	}
	prepared, err := p.PrepareForwardedCheckpoint(ctx, grant, pin, opts.MinRootEpoch)
	if err != nil {
		return db.RelayResetCheckpoint{}, err
	}
	return p.AuthorizeCheckpointDownload(ctx, bindingUID, prepared)
}

// retainedCheckpoint verifies the checkpoint retained for the enrollment and
// reports whether it must be rebuilt: a later root purge or installed
// upstream checkpoint made its snapshot obsolete, or history grew past a
// checkpoint the grant has not activated yet.
func (p RelayResetProtocol) retainedCheckpoint(ctx context.Context, create relayResetCreate, cached string, requestedEpoch int64) (db.RelayResetCheckpoint, bool, error) {
	var result db.RelayResetCheckpoint
	if err := json.Unmarshal([]byte(cached), &result, json.RejectUnknownMembers(true)); err != nil {
		return db.RelayResetCheckpoint{}, false, err
	}
	if err := RelayResetRetryEpoch(result.Translation.Authority.Epoch, create.grant.RelayResetEpoch); err != nil {
		return db.RelayResetCheckpoint{}, false, err
	}
	authority := db.RelayHopAuthority{BindingUID: create.bindingUID, ProjectUID: create.project.UID, AuthorityUID: create.pin.AuthorityUID, SenderInstanceUID: p.InstanceUID, ReceiverInstanceUID: create.grant.SpokeInstanceUID, Epoch: result.Translation.Authority.Epoch}
	if err := db.ValidateRelayResetTranslation(authority, result.Manifest, result.Translation); err != nil {
		return db.RelayResetCheckpoint{}, false, err
	}
	historical, err := p.Backend.RootPin(ctx, create.project.UID, result.Manifest.KeyID)
	if err != nil {
		return db.RelayResetCheckpoint{}, false, err
	}
	if historical.AuthorityUID != create.pin.AuthorityUID {
		return db.RelayResetCheckpoint{}, false, errors.New("cached reset changes pinned root authority")
	}
	if err := db.VerifyRootResetManifest(historical, result.Manifest, result.Snapshot); err != nil {
		return db.RelayResetCheckpoint{}, false, err
	}
	refresh, err := p.Backend.RelayCheckpointNeedsRefresh(ctx, create.project.UID, result)
	if err != nil {
		return db.RelayResetCheckpoint{}, false, err
	}
	// When an installing peer requests a fresh checkpoint (requestedEpoch == 0),
	// rebuild if newer history arrived on the root after the unactivated
	// checkpoint was captured. Non-root relays compare SnapshotUID in
	// RelayCheckpointNeedsRefresh above; their local event IDs are independent
	// of the root's Manifest.HistoryEventID. When a peer already at epoch+1
	// explicitly requests epoch+1 to recover and activate the prepared checkpoint,
	// reuse it without rebuilding past checkpoint capacity.
	if !refresh && create.pin.AuthorityUID == p.InstanceUID && requestedEpoch != create.grant.RelayResetEpoch+1 && result.Translation.Authority.Epoch == create.grant.RelayResetEpoch+1 {
		latest, err := p.Backend.LatestEventID(ctx, create.project.ID)
		if err != nil {
			return db.RelayResetCheckpoint{}, false, err
		}
		refresh = latest > result.Manifest.HistoryEventID
	}
	return result, refresh, nil
}

// captureRootCheckpoint writes the current-state records, serializes the
// project's portable history and signs the checkpoint for the enrollment.
func (p RelayResetProtocol) captureRootCheckpoint(ctx context.Context, create relayResetCreate, signer db.RootAttributionSigner, requestedEpoch, minRootEpoch int64) (db.RelayResetCheckpoint, error) {
	grant, project, pin := create.grant, create.project, create.pin
	// Captured records take the clock where their retained history starts
	// (see RelayCaptureIssueClock), so resent relay edits still order by clock.
	// Snapshot labels remain state; only the original signed creation references
	// below confer creator verification. Captured records do not create echo work.
	capture := WithRelayStateCapture(ctx)
	boundary, err := p.Backend.InsertFederationBaselineEvents(capture, project, grant.Actor)
	if err != nil {
		return db.RelayResetCheckpoint{}, err
	}
	payload, err := db.ProjectMetadataAdoptionPayload(project.Metadata)
	if err != nil {
		return db.RelayResetCheckpoint{}, err
	}
	clock := db.EventHLCTimestamp{PhysicalMS: boundary.HLCPhysicalMS, Counter: boundary.HLCCounter}
	state := RelayCheckpointStateEvent{Project: project, Type: "project.metadata_updated", Actor: grant.Actor, Payload: payload, Clock: clock, CreatedAt: boundary.CreatedAt}
	if err := p.Backend.InsertRelayCheckpointStateEvent(capture, state); err != nil {
		return db.RelayResetCheckpoint{}, err
	}
	// Read the existing portable history once. The new baseline's current entity
	// records are committed separately from immutable source history.
	records, err := p.Backend.RelayCheckpointRecords(ctx, project, boundary.ID)
	if err != nil {
		return db.RelayResetCheckpoint{}, err
	}
	snapshot, err := records.Snapshot()
	if err != nil {
		return db.RelayResetCheckpoint{}, err
	}
	size := db.RelayCheckpointSize{Bytes: db.RootResetSnapshotBytes(snapshot), Capacity: p.Backend.RelayCheckpointCapacity()}
	if err := size.CapacityError(project.UID); err != nil {
		return db.RelayResetCheckpoint{}, err
	}
	if _, _, err := db.DecodeRootResetPayload(pin, snapshot); err != nil {
		return db.RelayResetCheckpoint{}, err
	}
	retained, err := p.Backend.MetaValuesWithPrefix(ctx, db.RelayResetMetadataPrefix+project.UID+".")
	if err != nil {
		return db.RelayResetCheckpoint{}, err
	}
	rootEpoch, err := NextRootResetEpoch(retained)
	if err != nil {
		return db.RelayResetCheckpoint{}, err
	}
	if minRootEpoch > rootEpoch {
		rootEpoch = minRootEpoch
	}
	snapshotUID, err := uid.New()
	if err != nil {
		return db.RelayResetCheckpoint{}, err
	}
	var baselines db.RelayStreamCursors
	for stream, target := range map[string]*int64{db.RelayStreamEvent: &baselines.Events, db.RelayStreamReceipt: &baselines.Receipts, db.RelayStreamArtifact: &baselines.Artifacts} {
		if *target, err = p.Backend.RelayOutboxMaxID(ctx, project.UID, stream); err != nil {
			return db.RelayResetCheckpoint{}, err
		}
	}
	historyID, err := p.Backend.LatestEventID(ctx, project.ID)
	if err != nil {
		return db.RelayResetCheckpoint{}, err
	}
	manifest, err := db.SignRootResetManifest(db.RootResetManifest{Version: 1, ProjectUID: project.UID, AuthorityUID: pin.AuthorityUID, KeyID: pin.KeyID, ResetEpoch: rootEpoch, SnapshotUID: snapshotUID, RootBaselines: baselines, HistoryEventID: historyID}, snapshot, signer.PrivateKey)
	if err != nil {
		return db.RelayResetCheckpoint{}, err
	}
	newEpoch := grant.RelayResetEpoch + 1
	translation := db.RelayResetTranslation{Authority: db.RelayHopAuthority{BindingUID: create.bindingUID, ProjectUID: project.UID, AuthorityUID: pin.AuthorityUID, SenderInstanceUID: p.InstanceUID, ReceiverInstanceUID: grant.SpokeInstanceUID, Epoch: newEpoch}, SnapshotUID: snapshotUID, SnapshotDigest: manifest.SnapshotDigest}
	result := db.RelayResetCheckpoint{Manifest: manifest, Snapshot: snapshot, Translation: translation}
	raw, err := json.Marshal(result)
	if err != nil {
		return db.RelayResetCheckpoint{}, err
	}
	if err := p.Backend.PutMeta(ctx, create.key, string(raw)); err != nil {
		return db.RelayResetCheckpoint{}, err
	}
	// The signed current state replaces old event/artifact offers, including
	// private source bytes excluded from the checkpoint's history. Reuse the
	// same covered-delivery record as forwarded resets; receipts stay owed.
	summary, err := p.Backend.RelayOutboxEpochSummary(ctx, create.bindingUID, grant.RelayResetEpoch)
	if err != nil {
		return db.RelayResetCheckpoint{}, err
	}
	covered := db.RelayResetSupersededDeliveries{
		Epoch: grant.RelayResetEpoch, NextEpoch: newEpoch, SnapshotUID: snapshotUID,
		ThroughID: max(baselines.Events, baselines.Artifacts),
		Events:    summary.UnacknowledgedEvents, Artifacts: summary.UnacknowledgedArtifacts,
	}
	raw, err = json.Marshal(covered)
	if err != nil {
		return db.RelayResetCheckpoint{}, err
	}
	// A peer already in this epoch will not install this checkpoint, so its
	// outstanding deliveries must follow activation instead of being hidden.
	if requestedEpoch != newEpoch {
		if err := p.Backend.PutMeta(ctx, db.RelayResetSupersededMetadataKey(project.UID, create.bindingUID), string(raw)); err != nil {
			return db.RelayResetCheckpoint{}, err
		}
	}
	grant.RelayResetEpoch = newEpoch
	if err := p.Backend.SeedRelayArtifactManifests(ctx, grant, project.UID); err != nil {
		return db.RelayResetCheckpoint{}, err
	}
	return p.AuthorizeCheckpointDownload(ctx, create.bindingUID, result)
}
