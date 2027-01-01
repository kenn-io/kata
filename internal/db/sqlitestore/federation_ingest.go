package sqlitestore

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/crondb"
	"go.kenn.io/kata/internal/db/feddb"
	katauid "go.kenn.io/kata/internal/uid"
)

type preparedFederationIngestEvent struct {
	SourceEventID int64
	Event         db.RemoteEvent
	Duplicate     bool
}

// IngestFederationEvents validates and stores a spoke push batch. The batch is
// all-or-nothing: any invalid event, conflicting duplicate, or materialization
// failure rolls back every insert from the batch.
func (d *Store) IngestFederationEvents(
	ctx context.Context,
	p db.FederationIngestParams,
) (db.FederationIngestResult, error) {
	moved := false
	for _, input := range p.Events {
		if input.Event.Type == "issue.moved" {
			moved = true
			break
		}
	}
	hasOwnershipFence := moved
	if hasOwnershipFence {
		ctx = withOwnershipFence(ctx)
	}
	var result db.FederationIngestResult
	run := func(runCtx context.Context, fenced bool) error {
		return d.retryFederationPreparation(runCtx, func(locked bool) error {
			var err error
			result, err = d.ingestFederationEventsOnce(runCtx, p, locked || fenced, fenced)
			return err
		})
	}
	err := run(ctx, hasOwnershipFence)
	if errors.Is(err, errNeedsOwnershipFence) && !hasOwnershipFence {
		err = run(withOwnershipFence(ctx), true)
	}
	return result, err
}

// federationIngestOptimisticAttempts bounds how often a push or pull prepares its
// materialization outside the writer lock. Any commit during preparation
// invalidates the snapshot, so steady unrelated writes could otherwise make
// every attempt fail. Later attempts take the project lock before preparing.
const federationIngestOptimisticAttempts = 2

func (d *Store) ingestFederationEventsOnce(
	ctx context.Context,
	p db.FederationIngestParams,
	lockBeforePreparation bool,
	hasOwnershipFence bool,
) (db.FederationIngestResult, error) {
	if len(p.Events) == 0 {
		return d.negotiateEmptyFederationIngest(ctx, p)
	}
	txCtx := ctx
	if !lockBeforePreparation {
		txCtx = withOptimisticWrite(ctx)
	}
	tx, err := d.BeginTx(txCtx, nil)
	if err != nil {
		return db.FederationIngestResult{}, fmt.Errorf("begin federation ingest: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	projectUID, projectName, err := requireFederationIngestHub(ctx, tx, p.ProjectID)
	if err != nil {
		return db.FederationIngestResult{}, err
	}
	if lockBeforePreparation {
		if err := crondb.LockCronProject(ctx, tx, p.ProjectID); err != nil {
			return db.FederationIngestResult{}, err
		}
	}
	required, err := db.ProjectRequiredEventFeatures(ctx, tx, projectUID, false)
	if err != nil {
		return db.FederationIngestResult{}, err
	}
	if err := db.RequireEventFeatures(p.EventFeatures, required); err != nil {
		return db.FederationIngestResult{}, err
	}
	result := db.FederationIngestResult{RequiredEventFeatures: required}
	ctx, resets := db.WithFederationMoveResetCapture(ctx)
	for _, input := range p.Events {
		feature, err := db.PayloadRequiredFeatures(input.Event.Type, string(input.Event.Payload))
		if err != nil {
			return db.FederationIngestResult{}, err
		}
		if err := crondb.CheckRecurringSpokeEvent(ctx, tx, input.Event); err != nil {
			return db.FederationIngestResult{}, err
		}
		if err := db.RequireEventFeatures(p.EventFeatures, feature); err != nil {
			return db.FederationIngestResult{}, err
		}
		if feature != "" {
			result.RequiredEventFeatures = db.MergeEventFeatures(result.RequiredEventFeatures, feature)
		}
	}
	knownIssueUIDs, err := federationIngestKnownIssueUIDSet(ctx, tx, p.ProjectID, p.Events)
	if err != nil {
		return db.FederationIngestResult{}, err
	}
	adoptionSnapshotAuthorState, err := computeFederationIngestAdoptionSnapshotAuthorState(ctx, tx,
		p.ProjectID, p.FederationEnrollmentID, p.SpokeInstanceUID,
		p.AllowSnapshotAuthorPreservation, p.AdoptionBaseline, p.AdoptionBaselineEndSourceEventID, p.Events)
	if err != nil {
		return db.FederationIngestResult{}, err
	}
	prepared := make([]preparedFederationIngestEvent, 0, len(p.Events))
	seenBatch := map[string]string{}
	// Projection writes happen after validation; later moves can depend on
	// fully validated creations earlier in this batch.
	batchIssueProjects := map[string]int64{}
	moveSnapshots := feddb.NewFederationMoveSnapshotValidator(tx)
	freshSnapshotSeen := false
	boundActor := strings.TrimSpace(p.BoundActor)
	var history []db.RemoteEvent
	var repeatedWinners []repeatedAdoptionSnapshot
	repeatedSkipped := 0
	repeatedLookups := feddb.RepeatedSnapshotSQLLookups(ctx, tx, p.Events)
	repeatedSeen := map[string]bool{}
	for _, in := range p.Events {
		if in.SourceEventID <= 0 {
			return db.FederationIngestResult{}, fmt.Errorf("%w: source event id must be positive", db.ErrFederationIngestValidation)
		}
		result.PushCursorEventID = max(result.PushCursorEventID, in.SourceEventID)
		ev := in.Event
		if len(ev.Payload) == 0 {
			ev.Payload = jsontext.Value(`{}`)
		}
		if ev.Type == "issue.close_history" && adoptionSnapshotAuthorState.duplicateOnly {
			if err := db.ValidateAdoptionCloseRetry(ctx, tx, ev); err != nil {
				return db.FederationIngestResult{}, err
			}
			result.Duplicates++
			continue
		}
		// The subject is portable identity; live source checks apply only to
		// fresh moves after duplicate recognition and content integrity checks.
		if ev.Type == "issue.moved" && ev.IssueUID != nil {
			knownIssueUIDs[*ev.IssueUID] = struct{}{}
		}

		if err := validateFederationProjectEvent(projectUID, p.SpokeInstanceUID, ev, knownIssueUIDs); err != nil {
			return db.FederationIngestResult{}, err
		}
		if err := db.ValidateCronControlEvent(ev, ""); err != nil {
			return db.FederationIngestResult{}, err
		}
		if err := db.ValidateEmbeddingProducerEvent(ev, ""); err != nil {
			return db.FederationIngestResult{}, err
		}
		if err := validateFederationEventHash(ev); err != nil {
			return db.FederationIngestResult{}, err
		}
		if existingHash, ok := seenBatch[ev.EventUID]; ok {
			matches, err := federationEventHashMatches(ev, existingHash, boundActor, adoptionSnapshotAuthorState.overrideSnapshotAuthors)
			if err != nil {
				return db.FederationIngestResult{}, err
			}
			if !matches {
				return db.FederationIngestResult{}, fmt.Errorf("%w: event %s", db.ErrRemoteEventConflict, ev.EventUID)
			}
			result.Duplicates++
			prepared = append(prepared, preparedFederationIngestEvent{
				SourceEventID: in.SourceEventID,
				Event:         ev,
				Duplicate:     true,
			})
			continue
		}
		existingHash, err := federationEventHashByUID(ctx, tx, projectUID, ev.EventUID)
		if err == nil {
			matches, err := federationEventHashMatches(ev, existingHash, boundActor, adoptionSnapshotAuthorState.overrideSnapshotAuthors)
			if err != nil {
				return db.FederationIngestResult{}, err
			}
			if !matches {
				return db.FederationIngestResult{}, fmt.Errorf("%w: event %s", db.ErrRemoteEventConflict, ev.EventUID)
			}
			result.Duplicates++
			rememberIngestIssueUIDs(ev, knownIssueUIDs)
			prepared = append(prepared, preparedFederationIngestEvent{
				SourceEventID: in.SourceEventID,
				Event:         ev,
				Duplicate:     true,
			})
			continue
		}
		if !errors.Is(err, db.ErrNotFound) {
			return db.FederationIngestResult{}, err
		}
		// Exact retained history may predate an actor rebind. It is already
		// admitted and must not be rewritten or projected again; fresh intent
		// still requires the current enrollment's actor.
		if boundActor != "" && ev.Actor != boundActor {
			return db.FederationIngestResult{}, fmt.Errorf("%w: event %s actor %q does not match bound actor",
				db.ErrFederationIngestValidation, ev.EventUID, ev.Actor)
		}
		var moveFrom, moveTo int64
		if ev.Type == "issue.moved" {
			var err error
			moveFrom, moveTo, err = db.FederationMoveProjects(ctx, tx, p.ProjectID, ev)
			if err != nil {
				return db.FederationIngestResult{}, err
			}
			if err := d.authorizeFederationMoveTx(ctx, tx, p, moveFrom, moveTo, ev); err != nil {
				return db.FederationIngestResult{}, db.FinishTransactionRollback(ctx, err, tx.Rollback())
			}
		}
		if ev.Type == "issue.moved" {
			current, staged := batchIssueProjects[*ev.IssueUID]
			if !staged {
				err := tx.QueryRowContext(ctx, `SELECT project_id FROM issues WHERE uid=$1`, *ev.IssueUID).Scan(&current)
				if errors.Is(err, sql.ErrNoRows) {
					return db.FederationIngestResult{}, fmt.Errorf("%w: moved issue source creation has not arrived", db.ErrNotFound)
				}
				if err != nil {
					return db.FederationIngestResult{}, err
				}
			}
			if current != moveFrom && current != moveTo {
				fromUID, _ := db.StringValue(db.PayloadMap(ev.Payload)["from_project_uid"])
				observed, err := feddb.FederationMoveSourceObserved(ctx, tx, *ev.IssueUID, fromUID)
				if err != nil {
					return db.FederationIngestResult{}, err
				}
				if !observed {
					return db.FederationIngestResult{}, fmt.Errorf("%w: moved issue predecessor has not arrived", db.ErrNotFound)
				}
			}
		}
		// An adoption snapshot of an issue this project already holds is never
		// stored. A copy that is not newer than the hub's is acknowledged and
		// changes nothing; that includes the retry of a consumed baseline.
		repeated, err := repeatedAdoptionSnapshotIssueTx(ctx, tx, p.ProjectID, ev, feddb.AllowsRepeatedIssueSnapshot(ev.Type,
			adoptionSnapshotAuthorState.allowAuthorPreservation || adoptionSnapshotAuthorState.overrideSnapshotAuthors ||
				adoptionSnapshotAuthorState.duplicateOnly, p.EventFeatures))
		if err != nil {
			return db.FederationIngestResult{}, err
		}
		if repeated != nil {
			if repeatedSeen[repeated.UID] {
				return db.FederationIngestResult{}, fmt.Errorf("%w: adoption baseline carries issue %s twice",
					db.ErrFederationIngestValidation, repeated.UID)
			}
			repeatedSeen[repeated.UID] = true
			result.SupersededEventUIDs = append(result.SupersededEventUIDs, ev.EventUID)
		}
		// A retry of a consumed adoption decided each copy the first time. The
		// issue's updated_at can have moved since, so it is not asked again.
		wins := repeated != nil && !adoptionSnapshotAuthorState.duplicateOnly && db.RepeatedSnapshotWins(ev.Payload, repeated.UpdatedAt)
		if repeated != nil && !wins {
			result.Duplicates++
			repeatedSkipped++
			freshSnapshotSeen = true
			continue
		}
		if adoptionSnapshotAuthorState.duplicateOnly {
			return db.FederationIngestResult{}, db.FreshAdoptionRetryError(ev)
		}
		if adoptionSnapshotAuthorState.overrideSnapshotAuthors {
			var err error
			ev, err = canonicalizeFederationSnapshotAuthors(ev, boundActor)
			if err != nil {
				return db.FederationIngestResult{}, err
			}
		}
		if err := validateLegacyRelayAdmissionTx(ctx, tx, p.ProjectID, ev); err != nil {
			return db.FederationIngestResult{}, err
		}
		if err := feddb.ValidateFederationBoundActorPayload(ctx, ev, feddb.FederationBoundActorCheck{
			// Only cron events reach this callback. The write lock it takes
			// is held through commit, so a concurrent grant revocation waits.
			CronAccess: func(ctx context.Context, event db.RemoteEvent) error {
				if err := lockProjectAccess(ctx, tx); err != nil {
					return err
				}
				return crondb.RequireFederationCronGrant(ctx, tx, p.ProjectID, projectUID, boundActor, event)
			},
			BoundActor:                      boundActor,
			AllowSnapshotAuthorPreservation: adoptionSnapshotAuthorState.allowAuthorPreservation,
			AdoptionBaseline:                adoptionSnapshotAuthorState.allowAuthorPreservation || adoptionSnapshotAuthorState.overrideSnapshotAuthors,
			Known:                           feddb.FederationAttributionSQL{Tx: tx, ProjectID: p.ProjectID},
		}); err != nil {
			return db.FederationIngestResult{}, err
		}
		if err := moveSnapshots.Validate(ctx, ev, boundActor); err != nil {
			return db.FederationIngestResult{}, err
		}
		if freshSnapshotSeen && !db.IsFederationSnapshotEvent(ev.Type) {
			return db.FederationIngestResult{}, fmt.Errorf("%w: non-snapshot event %s follows snapshot baseline in same batch",
				db.ErrFederationIngestValidation, ev.EventUID)
		}
		if repeated != nil {
			// A newer copy becomes ordinary hub events, written after the
			// batch's own events below.
			current, err := d.federationAdoptionIssueSnapshotPayload(ctx, tx, *repeated)
			if err != nil {
				return db.FederationIngestResult{}, err
			}
			deltas, err := db.RepeatedSnapshotDeltas(ev.Actor, jsontext.Value(current), ev.Payload, repeatedLookups)
			if err != nil {
				return db.FederationIngestResult{}, err
			}
			repeatedWinners = append(repeatedWinners, repeatedAdoptionSnapshot{issue: *repeated, event: ev, deltas: deltas})
			freshSnapshotSeen = true
			seenBatch[ev.EventUID] = ev.ContentHash
			continue
		}
		if ev.Type == "issue.close_history" {
			history = append(history, ev)
			freshSnapshotSeen = true
			seenBatch[ev.EventUID] = ev.ContentHash
			continue
		}
		if err := rejectFreshCreateSnapshotForKnownIssue(ctx, tx, p.ProjectID, ev, knownIssueUIDs); err != nil {
			return db.FederationIngestResult{}, err
		}
		if db.IsFederationSnapshotEvent(ev.Type) {
			freshSnapshotSeen = true
		}
		seenBatch[ev.EventUID] = ev.ContentHash
		rememberIngestIssueUIDs(ev, knownIssueUIDs)
		switch ev.Type {
		case "issue.created":
			batchIssueProjects[db.EventIssueUID(ev.IssueUID)] = p.ProjectID
		case "issue.moved":
			batchIssueProjects[*ev.IssueUID] = moveTo
		}
		moveSnapshots.ObservePrepared(ev)
		prepared = append(prepared, preparedFederationIngestEvent{
			SourceEventID: in.SourceEventID,
			Event:         ev,
		})
	}

	cronValidator := crondb.NewCronReplayValidator(tx, false)
	var closes []db.FoldEvent
	freshEvents := make([]db.RemoteEvent, 0, len(prepared))
	for _, input := range prepared {
		if !input.Duplicate {
			freshEvents = append(freshEvents, input.Event)
		}
	}
	if err := cronValidator.PrepareEvents(ctx, p.ProjectID, freshEvents); err != nil {
		return db.FederationIngestResult{}, err
	}

	materialization, err := prepareFederationMaterializationTx(ctx, tx, p.ProjectID, prepared)
	if err != nil {
		return db.FederationIngestResult{}, err
	}
	if !lockBeforePreparation {
		if d.federationIngestPrepared != nil {
			d.federationIngestPrepared()
		}
		if err := crondb.LockCronProject(ctx, tx, p.ProjectID); err != nil {
			return db.FederationIngestResult{}, err
		}
	}
	// A repeated snapshot is not stored, but the links it adds still need the
	// pushing spoke's authority over every project they touch.
	for _, winner := range repeatedWinners {
		freshEvents = append(freshEvents, winner.event)
	}
	freshEvents = append(freshEvents, history...)
	allowPartial := len(history) == 0 && p.AllowPartialNotEnrolled &&
		p.AdoptionBaseline == "" &&
		!adoptionSnapshotAuthorState.allowAuthorPreservation &&
		!adoptionSnapshotAuthorState.overrideSnapshotAuthors &&
		!adoptionSnapshotAuthorState.duplicateOnly
	notEnrolled, err := d.authorizeFederationCurrentIssuesTx(ctx, tx, p, freshEvents, moveSnapshots, allowPartial)
	if err != nil {
		return db.FederationIngestResult{}, db.FinishTransactionRollback(ctx, err, tx.Rollback())
	}
	sessionRefused, err := db.RefusedCurrentRunSessionEvents(ctx, tx, p.ProjectID, p.EventFeatures, freshEvents, allowPartial, false)
	if err != nil {
		return db.FederationIngestResult{}, err
	}
	refused := feddb.MergeFederationIngestRefusals(notEnrolled, sessionRefused)
	if len(refused) > 0 {
		for _, in := range prepared {
			if in.Duplicate {
				continue
			}
			if err := cronValidator.Validate(ctx, p.ProjectID, in.Event); err != nil {
				return db.FederationIngestResult{}, err
			}
		}
		result.RefusedEvents, result.PushCursorEventID = feddb.SummarizeRefusedFederationIngestEvents(p.Events, refused)
		filteredPrepared := make([]preparedFederationIngestEvent, 0, len(prepared))
		filteredFresh := make([]db.RemoteEvent, 0, len(freshEvents))
		result.RequiredEventFeatures = required
		for _, in := range prepared {
			if _, isRefused := refused[in.Event.EventUID]; isRefused {
				if in.Duplicate {
					result.Duplicates--
				}
				continue
			}
			filteredPrepared = append(filteredPrepared, in)
			if !in.Duplicate {
				filteredFresh = append(filteredFresh, in.Event)
			}
			feature, featureErr := db.PayloadRequiredFeatures(in.Event.Type, string(in.Event.Payload))
			if featureErr != nil {
				return db.FederationIngestResult{}, featureErr
			}
			if feature != "" {
				result.RequiredEventFeatures = db.MergeEventFeatures(result.RequiredEventFeatures, feature)
			}
		}
		prepared = filteredPrepared
		if len(filteredFresh) > 0 {
			cronValidator = crondb.NewCronReplayValidator(tx, false)
			if err := cronValidator.PrepareEvents(ctx, p.ProjectID, filteredFresh); err != nil {
				return db.FederationIngestResult{}, err
			}
			materialization, err = prepareFederationMaterializationTx(ctx, tx, p.ProjectID, prepared)
			if err != nil {
				return db.FederationIngestResult{}, err
			}
		}
	}
	if materialization.needsOwnershipFence && !hasOwnershipFence && anyFreshPrepared(prepared) {
		return db.FederationIngestResult{}, errNeedsOwnershipFence
	}
	var batchEvents []db.FoldEvent
	for _, in := range prepared {
		if in.Duplicate {
			continue
		}
		ev := in.Event
		inserted, err := insertFederationEventTx(ctx, tx, p.ProjectID, projectName, ev, cronValidator)
		if err != nil {
			return db.FederationIngestResult{}, err
		}
		if !inserted {
			result.Duplicates++
			continue
		}
		// claim.violated is best-effort audit metadata evaluated against
		// current hub claim state at ingest time. It is not a causally precise
		// historical authorization judgment for offline work.
		auditEvents, err := d.annotateFederationIngestClaimWorkTx(ctx, tx, p.ProjectID, ev, db.ClaimPrincipal{
			HolderInstanceUID: p.SpokeInstanceUID,
			Holder:            p.BoundActor,
		})
		if err != nil {
			return db.FederationIngestResult{}, err
		}
		if ev.Type == "issue.closed" {
			closes = append(closes, db.FoldEvent{UID: ev.EventUID, IssueUID: db.EventIssueUID(ev.IssueUID), Actor: ev.Actor})
		}
		result.Accepted++
		batchEvents = append(batchEvents, feddb.FoldEventFromRemoteEvent(ev))
		result.InsertedEventUIDs = append(result.InsertedEventUIDs, ev.EventUID)
		result.Events = append(result.Events, auditEvents...)
		for _, auditEvent := range auditEvents {
			result.InsertedEventUIDs = append(result.InsertedEventUIDs, auditEvent.UID)
		}
	}
	for _, winner := range repeatedWinners {
		clock, err := feddb.RepeatedImportClock(ctx, tx, winner.issue.UID, db.EventHLCTimestamp{PhysicalMS: winner.event.HLCPhysicalMS, Counter: winner.event.HLCCounter})
		if err != nil {
			return db.FederationIngestResult{}, err
		}
		for _, delta := range winner.deltas {
			insert := eventInsert{
				ProjectID: p.ProjectID, ProjectUID: projectUID, ProjectName: projectName,
				IssueID: &winner.issue.ID, IssueUID: &winner.issue.UID,
				Type: delta.Type, Actor: delta.Actor, Payload: string(delta.Payload),
				// The copy takes the place of the snapshot it replaces, so changes
				// the home made after that snapshot replay after the copy.
				HLC: &clock,
			}
			if delta.RelatedIssueUID != "" {
				insert.RelatedIssueUID = &delta.RelatedIssueUID
				// A peer the same push creates has no row yet; its UID is enough.
				if peer, err := eventIssueByUID(ctx, tx, delta.RelatedIssueUID); err == nil {
					insert.RelatedIssueID = &peer.ID
				} else if !errors.Is(err, db.ErrNotFound) {
					return db.FederationIngestResult{}, err
				}
			}
			// The change replays the pushing home's copy, not the request teammate's work.
			event, err := d.insertEventTx(db.WithoutEventTeammate(ctx), tx, insert)
			if err != nil {
				return db.FederationIngestResult{}, err
			}
			batchEvents = append(batchEvents, feddb.FoldEventFromDBEvent(event))
			result.Events = append(result.Events, event)
			result.InsertedEventUIDs = append(result.InsertedEventUIDs, event.UID)
			// The change comes from the pushing spoke, so a claim another
			// holder has on the issue is audited as for any pushed event.
			auditEvents, err := d.annotateFederationIngestClaimWorkTx(ctx, tx, p.ProjectID, db.RemoteEvent{
				EventUID: event.UID, OriginInstanceUID: p.SpokeInstanceUID, ProjectUID: projectUID, ProjectName: projectName,
				IssueUID: insert.IssueUID, RelatedIssueUID: insert.RelatedIssueUID,
				Type: delta.Type, Actor: winner.event.Actor, Payload: delta.Payload,
			}, db.ClaimPrincipal{HolderInstanceUID: p.SpokeInstanceUID, Holder: p.BoundActor})
			if err != nil {
				return db.FederationIngestResult{}, err
			}
			result.Events = append(result.Events, auditEvents...)
			for _, auditEvent := range auditEvents {
				result.InsertedEventUIDs = append(result.InsertedEventUIDs, auditEvent.UID)
			}
		}
		result.Accepted++
	}
	if result.Accepted > 0 {
		var err error
		switch {
		case materialization.fullReplay:
			err = d.materializeFederatedProjectTx(ctx, tx, p.ProjectID, true, result.InsertedEventUIDs, cronValidator)
		case materialization.scopedMoves || len(repeatedWinners) > 0:
			// A batch with moves, relocations, or hub-authored repeated-adoption
			// deltas reconciles post-insert while keeping the scope limited to
			// its touched subjects (unless a project-wide event widened scope).
			scope := append([]string(nil), materialization.issueScope...)
			linksAffected := materialization.linksAffected
			if len(repeatedWinners) > 0 && (len(scope) > 0 || materialization.cronOnly || len(prepared) == 0 || !anyFreshPrepared(prepared)) {
				seen := make(map[string]struct{}, len(scope)+len(repeatedWinners))
				for _, uid := range scope {
					seen[uid] = struct{}{}
				}
				for _, winner := range repeatedWinners {
					if _, ok := seen[winner.issue.UID]; !ok {
						seen[winner.issue.UID] = struct{}{}
						scope = append(scope, winner.issue.UID)
					}
					for _, delta := range winner.deltas {
						linksAffected = linksAffected || feddb.FederationEventAffectsLinks(delta.Type)
					}
				}
			}
			if len(scope) == 0 {
				err = d.materializeFederatedProjectTx(ctx, tx, p.ProjectID, true, result.InsertedEventUIDs, cronValidator)
			} else {
				err = d.materializeFederatedProjectScopedTx(ctx, tx, p.ProjectID, federatedMaterializeOptions{
					issueScope:        scope,
					batchEvents:       batchEvents,
					reconcileLinks:    linksAffected,
					reconcileCron:     materialization.cronAffected,
					acceptedEventUIDs: result.InsertedEventUIDs,
					validator:         cronValidator,
				})
			}
		default:
			err = materialization.apply(ctx, tx, p.ProjectID, cronValidator)
		}
		if err != nil {
			return db.FederationIngestResult{}, err
		}
	}
	if err := db.ImportAdoptionCloses(ctx, tx, history, &result, func(event db.RemoteEvent) (bool, error) {
		return insertFederationEventTx(ctx, tx, p.ProjectID, projectName, event, cronValidator)
	}); err != nil {
		return db.FederationIngestResult{}, err
	}
	// A chunk whose snapshots were all skipped still advances the adoption.
	// The retry of a consumed baseline has nothing left to advance.
	if result.Accepted > 0 || len(history) > 0 || (repeatedSkipped > 0 && !adoptionSnapshotAuthorState.duplicateOnly) {
		if adoptionSnapshotAuthorState.allowAuthorPreservation || adoptionSnapshotAuthorState.overrideSnapshotAuthors {
			if err := feddb.ApplyAdoptionMappings(ctx, tx, p.ProjectID, p.Events); err != nil {
				return db.FederationIngestResult{}, err
			}
		}
		if !adoptionSnapshotAuthorState.shouldDeferMarker {
			if err := consumeFederationAdoptionSnapshotAuthorMarker(ctx, tx,
				p.ProjectID, p.FederationEnrollmentID, p.SpokeInstanceUID); err != nil {
				return db.FederationIngestResult{}, err
			}
		} else if err := recordFederationAdoptionBaselineProgress(ctx, tx,
			p.ProjectID, p.FederationEnrollmentID, p.SpokeInstanceUID,
			adoptionSnapshotAuthorState.nextSourceEventID,
			adoptionSnapshotAuthorState.endSourceEventID,
			adoptionSnapshotAuthorState.deferAuthorPreservationGrant); err != nil {
			return db.FederationIngestResult{}, err
		}
	}

	generated, err := db.AdvancePushedCloses(ctx, tx, p.ProjectID, closes, federationFoldEventsForIssues, d.materializeNextTx, eventsAfterTx)
	if err != nil {
		return db.FederationIngestResult{}, err
	}
	for _, event := range generated {
		result.InsertedEventUIDs = append(result.InsertedEventUIDs, event.UID)
	}
	result.Events = append(result.Events, generated...)
	result.InsertedEventUIDs, result.Events, err = db.RetainFederationEvents(ctx, result.InsertedEventUIDs, result.Events, func(ctx context.Context, ids []string) ([]db.Event, error) {
		return eventsByUIDs(ctx, tx, p.ProjectID, ids)
	})
	if err != nil {
		return db.FederationIngestResult{}, err
	}
	for _, event := range result.Events {
		if err := d.queueRelaySourceTx(ctx, tx, event); err != nil {
			return db.FederationIngestResult{}, err
		}
	}
	if err := feddb.RecordFederationCurrentProjectResets(ctx, tx, result.InsertedEventUIDs, nil); err != nil {
		return db.FederationIngestResult{}, err
	}
	if err := federationFailpoint("before_federation_ingest_commit"); err != nil {
		return db.FederationIngestResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return db.FederationIngestResult{}, fmt.Errorf("commit federation ingest: %w", err)
	}
	result.Resets = resets.Resets
	return result, nil
}

type federationIngestAdoptionSnapshotAuthorState struct {
	allowAuthorPreservation      bool
	shouldDeferMarker            bool
	deferAuthorPreservationGrant bool
	overrideSnapshotAuthors      bool
	duplicateOnly                bool
	nextSourceEventID            int64
	endSourceEventID             int64
}

func computeFederationIngestAdoptionSnapshotAuthorState(
	ctx context.Context,
	tx *sql.Tx,
	projectID int64,
	enrollmentID int64,
	spokeInstanceUID string,
	allowExplicit bool,
	adoptionBaseline string,
	adoptionBaselineEndSourceEventID int64,
	events []db.FederationIngestEvent,
) (federationIngestAdoptionSnapshotAuthorState, error) {
	// Adoption emits an initial baseline: optional project metadata followed by
	// issue.snapshot events that preserve historical issue/comment authors. That
	// exception must be explicitly attached to the enrollment token and is
	// consumed with the accepted baseline. Chunk-aware spokes mark non-terminal
	// baseline chunks so the hub can keep the one-time marker open until the
	// terminal chunk arrives.
	state := federationIngestAdoptionSnapshotAuthorState{}
	if enrollmentID <= 0 {
		return state, nil
	}
	baselineShape := federationIngestAdoptionBaselineShape(events)
	if !allowExplicit {
		return computeFederationIngestConsumedAdoptionBaselineRetryState(
			adoptionBaseline, adoptionBaselineEndSourceEventID, baselineShape)
	}
	marker, err := federationIngestAdoptionSnapshotAuthorMarkerState(ctx, tx,
		projectID, enrollmentID, spokeInstanceUID)
	if err != nil {
		return state, err
	}
	if !marker.allowSnapshotAuthors && !marker.baselineOpen {
		return computeFederationIngestConsumedAdoptionBaselineRetryState(
			adoptionBaseline, adoptionBaselineEndSourceEventID, baselineShape)
	}
	if marker.baselineOpen && adoptionBaseline == "" {
		return state, fmt.Errorf("%w: adoption baseline continuation is open and requires adoption_baseline marker",
			db.ErrFederationIngestValidation)
	}
	if !baselineShape.valid {
		if adoptionBaseline != "" || marker.baselineOpen {
			return state, fmt.Errorf("%w: adoption baseline chunk contains non-baseline event",
				db.ErrFederationIngestValidation)
		}
		return state, nil
	}
	switch adoptionBaseline {
	case db.FederationAdoptionBaselineOpen:
		return computeFederationIngestOpenAdoptionBaselineState(ctx, tx,
			projectID, spokeInstanceUID, marker, baselineShape, adoptionBaselineEndSourceEventID)
	case db.FederationAdoptionBaselineComplete:
		return computeFederationIngestCompleteAdoptionBaselineState(ctx, tx,
			projectID, spokeInstanceUID, marker, baselineShape, adoptionBaselineEndSourceEventID)
	}
	prior, err := federationIngestHasPriorEvents(ctx, tx, projectID, spokeInstanceUID)
	if err != nil {
		return state, err
	}
	if prior {
		return state, nil
	}

	state.allowAuthorPreservation = true
	return state, nil
}

func computeFederationIngestConsumedAdoptionBaselineRetryState(
	adoptionBaseline string,
	adoptionBaselineEndSourceEventID int64,
	baselineShape federationIngestBaselineShape,
) (federationIngestAdoptionSnapshotAuthorState, error) {
	state := federationIngestAdoptionSnapshotAuthorState{}
	switch adoptionBaseline {
	case "":
		return state, nil
	case db.FederationAdoptionBaselineOpen, db.FederationAdoptionBaselineComplete:
	default:
		return state, nil
	}
	if !baselineShape.valid {
		return state, fmt.Errorf("%w: adoption baseline retry contains non-baseline event",
			db.ErrFederationIngestValidation)
	}
	nonTerminal := adoptionBaseline == db.FederationAdoptionBaselineOpen
	if err := validateFederationIngestAdoptionBaselineCursor(federationIngestAdoptionMarkerState{},
		baselineShape, adoptionBaselineEndSourceEventID, nonTerminal); err != nil {
		return federationIngestAdoptionSnapshotAuthorState{}, err
	}
	return federationIngestAdoptionSnapshotAuthorState{
		overrideSnapshotAuthors: baselineShape.hasSnapshot,
		duplicateOnly:           true,
	}, nil
}

type federationIngestAdoptionMarkerState struct {
	allowSnapshotAuthors bool
	baselineOpen         bool
	nextSourceEventID    int64
	endSourceEventID     int64
}

func computeFederationIngestOpenAdoptionBaselineState(
	ctx context.Context,
	tx *sql.Tx,
	projectID int64,
	spokeInstanceUID string,
	marker federationIngestAdoptionMarkerState,
	baselineShape federationIngestBaselineShape,
	adoptionBaselineEndSourceEventID int64,
) (federationIngestAdoptionSnapshotAuthorState, error) {
	// A transport chunk is not the whole adoption. Preserve the grant until
	// the recorded terminal cursor commits, including across retries.
	state := federationIngestAdoptionSnapshotAuthorState{
		allowAuthorPreservation:      baselineShape.hasSnapshot && marker.allowSnapshotAuthors,
		shouldDeferMarker:            true,
		deferAuthorPreservationGrant: marker.allowSnapshotAuthors,
		overrideSnapshotAuthors:      baselineShape.hasSnapshot && marker.baselineOpen && !marker.allowSnapshotAuthors,
		nextSourceEventID:            baselineShape.maxSourceEventID + 1,
		endSourceEventID:             adoptionBaselineEndSourceEventID,
	}
	if err := validateFederationIngestAdoptionBaselineCursor(marker, baselineShape, adoptionBaselineEndSourceEventID, true); err != nil {
		return federationIngestAdoptionSnapshotAuthorState{}, err
	}
	if marker.baselineOpen {
		if err := validateFederationIngestAdoptionBaselineBoundary(ctx, tx, projectID, spokeInstanceUID, baselineShape.events); err != nil {
			return federationIngestAdoptionSnapshotAuthorState{}, err
		}
		if baselineShape.minSourceEventID < marker.nextSourceEventID {
			state.duplicateOnly = true
		}
		return state, nil
	}
	prior, err := federationIngestHasPriorEvents(ctx, tx, projectID, spokeInstanceUID)
	if err != nil {
		return federationIngestAdoptionSnapshotAuthorState{}, err
	}
	if prior {
		return federationIngestAdoptionSnapshotAuthorState{}, fmt.Errorf("%w: adoption baseline open chunk has no recorded baseline continuation",
			db.ErrFederationIngestValidation)
	}
	return state, nil
}

func computeFederationIngestCompleteAdoptionBaselineState(
	ctx context.Context,
	tx *sql.Tx,
	projectID int64,
	spokeInstanceUID string,
	marker federationIngestAdoptionMarkerState,
	baselineShape federationIngestBaselineShape,
	adoptionBaselineEndSourceEventID int64,
) (federationIngestAdoptionSnapshotAuthorState, error) {
	state := federationIngestAdoptionSnapshotAuthorState{
		allowAuthorPreservation: baselineShape.hasSnapshot && marker.allowSnapshotAuthors,
		overrideSnapshotAuthors: baselineShape.hasSnapshot && marker.baselineOpen && !marker.allowSnapshotAuthors,
		endSourceEventID:        adoptionBaselineEndSourceEventID,
	}
	if err := validateFederationIngestAdoptionBaselineCursor(marker, baselineShape, adoptionBaselineEndSourceEventID, false); err != nil {
		return federationIngestAdoptionSnapshotAuthorState{}, err
	}
	if marker.baselineOpen {
		if err := validateFederationIngestAdoptionBaselineBoundary(ctx, tx, projectID, spokeInstanceUID, baselineShape.events); err != nil {
			return federationIngestAdoptionSnapshotAuthorState{}, err
		}
		if baselineShape.minSourceEventID < marker.nextSourceEventID {
			state.duplicateOnly = true
		}
		return state, nil
	}
	prior, err := federationIngestHasPriorEvents(ctx, tx, projectID, spokeInstanceUID)
	if err != nil {
		return federationIngestAdoptionSnapshotAuthorState{}, err
	}
	if prior {
		return federationIngestAdoptionSnapshotAuthorState{}, fmt.Errorf("%w: adoption baseline complete chunk has no recorded baseline continuation",
			db.ErrFederationIngestValidation)
	}
	return state, nil
}

func validateFederationIngestAdoptionBaselineCursor(
	marker federationIngestAdoptionMarkerState,
	baselineShape federationIngestBaselineShape,
	adoptionBaselineEndSourceEventID int64,
	nonTerminal bool,
) error {
	if baselineShape.minSourceEventID <= 0 {
		return nil
	}
	if adoptionBaselineEndSourceEventID <= 0 {
		return fmt.Errorf("%w: adoption baseline terminal source event cursor is missing",
			db.ErrFederationIngestValidation)
	}
	if !baselineShape.contiguousSourceEventIDs {
		return fmt.Errorf("%w: adoption baseline source event cursor is not contiguous",
			db.ErrFederationIngestValidation)
	}
	if baselineShape.maxSourceEventID > adoptionBaselineEndSourceEventID {
		return fmt.Errorf("%w: adoption baseline chunk exceeds terminal source event %d",
			db.ErrFederationIngestValidation, adoptionBaselineEndSourceEventID)
	}
	if nonTerminal && baselineShape.maxSourceEventID >= adoptionBaselineEndSourceEventID {
		return fmt.Errorf("%w: adoption baseline open chunk reaches terminal source event %d",
			db.ErrFederationIngestValidation, adoptionBaselineEndSourceEventID)
	}
	if !nonTerminal && baselineShape.maxSourceEventID != adoptionBaselineEndSourceEventID {
		return fmt.Errorf("%w: adoption baseline complete chunk ends at source event %d before terminal source event %d",
			db.ErrFederationIngestValidation, baselineShape.maxSourceEventID, adoptionBaselineEndSourceEventID)
	}
	if !marker.baselineOpen {
		return nil
	}
	if marker.nextSourceEventID <= 0 {
		return fmt.Errorf("%w: adoption baseline continuation cursor is missing",
			db.ErrFederationIngestValidation)
	}
	if marker.endSourceEventID > 0 && adoptionBaselineEndSourceEventID != marker.endSourceEventID {
		return fmt.Errorf("%w: adoption baseline terminal source event %d does not match recorded terminal source event %d",
			db.ErrFederationIngestValidation, adoptionBaselineEndSourceEventID, marker.endSourceEventID)
	}
	if baselineShape.minSourceEventID <= marker.nextSourceEventID {
		return nil
	}
	stage := "complete"
	if nonTerminal {
		stage = "open"
	}
	return fmt.Errorf("%w: adoption baseline %s chunk starts at source event %d after expected %d",
		db.ErrFederationIngestValidation, stage, baselineShape.minSourceEventID, marker.nextSourceEventID)
}

type federationIngestBaselineShape struct {
	valid                    bool
	hasSnapshot              bool
	contiguousSourceEventIDs bool
	minSourceEventID         int64
	maxSourceEventID         int64
	events                   []db.FederationIngestEvent
}

func federationIngestAdoptionBaselineShape(events []db.FederationIngestEvent) federationIngestBaselineShape {
	shape := federationIngestBaselineShape{valid: true, contiguousSourceEventIDs: true}
	for i, in := range events {
		if i == 0 || in.SourceEventID < shape.minSourceEventID {
			shape.minSourceEventID = in.SourceEventID
		}
		if i > 0 && in.SourceEventID != events[i-1].SourceEventID+1 {
			shape.contiguousSourceEventIDs = false
		}
		if in.SourceEventID > shape.maxSourceEventID {
			shape.maxSourceEventID = in.SourceEventID
		}
		shape.events = append(shape.events, in)
		switch in.Event.Type {
		case "project.metadata_updated":
			if shape.hasSnapshot {
				shape.valid = false
				return shape
			}
		case "issue.snapshot", "issue.close_history", "cron.job.snapshot", "cron.workflow.snapshot", "cron.run.snapshot":
			shape.hasSnapshot = true
		default:
			shape.valid = false
			return shape
		}
	}
	return shape
}

func validateFederationIngestAdoptionBaselineBoundary(
	ctx context.Context,
	tx *sql.Tx,
	projectID int64,
	spokeInstanceUID string,
	events []db.FederationIngestEvent,
) error {
	var (
		hlcPhysicalMS int64
		hlcCounter    int64
	)
	err := tx.QueryRowContext(ctx, `
		SELECT hlc_physical_ms, hlc_counter
		  FROM events
		 WHERE project_id = ?
		   AND origin_instance_uid = ?
		   AND type IN ('project.metadata_updated',`+db.FederationSnapshotEventTypesSQL()+`)
		 ORDER BY id ASC
		 LIMIT 1`,
		projectID, spokeInstanceUID).Scan(&hlcPhysicalMS, &hlcCounter)
	if errors.Is(err, sql.ErrNoRows) {
		// Earlier chunks held only issues this project already had, so the
		// hub stored none of their snapshots and has no boundary to compare
		// with. The chunk must still be one baseline.
		return feddb.ValidateAdoptionBaselineSingleClock(events)
	}
	if err != nil {
		return fmt.Errorf("lookup adoption baseline boundary: %w", err)
	}
	for _, in := range events {
		if in.Event.HLCPhysicalMS == hlcPhysicalMS && in.Event.HLCCounter == hlcCounter {
			continue
		}
		return fmt.Errorf("%w: adoption baseline event %s is outside recorded baseline boundary",
			db.ErrFederationIngestValidation, in.Event.EventUID)
	}
	return nil
}

func federationIngestAdoptionSnapshotAuthorMarkerState(
	ctx context.Context,
	tx *sql.Tx,
	projectID int64,
	enrollmentID int64,
	spokeInstanceUID string,
) (federationIngestAdoptionMarkerState, error) {
	var (
		state        federationIngestAdoptionMarkerState
		allow        int
		baselineOpen int
	)
	err := tx.QueryRowContext(ctx, `
			SELECT allow_adoption_snapshot_authors,
			       adoption_baseline_open,
			       adoption_baseline_next_source_event_id,
			       adoption_baseline_end_source_event_id
			  FROM federation_enrollments
			 WHERE id = ?
			   AND spoke_instance_uid = ?
			   AND revoked_at IS NULL
			   AND project_id = ?`,
		enrollmentID, spokeInstanceUID, projectID).Scan(
		&allow, &baselineOpen, &state.nextSourceEventID, &state.endSourceEventID)
	if errors.Is(err, sql.ErrNoRows) {
		return federationIngestAdoptionMarkerState{}, nil
	}
	if err != nil {
		return federationIngestAdoptionMarkerState{}, fmt.Errorf("lookup federation adoption snapshot author marker: %w", err)
	}
	state.allowSnapshotAuthors = allow != 0
	state.baselineOpen = baselineOpen != 0
	return state, nil
}

func federationIngestHasPriorEvents(
	ctx context.Context,
	tx *sql.Tx,
	projectID int64,
	spokeInstanceUID string,
) (bool, error) {
	var one int
	err := tx.QueryRowContext(ctx, `
		SELECT 1
		  FROM events
		 WHERE project_id = ?
		   AND origin_instance_uid = ?
		 LIMIT 1`,
		projectID, spokeInstanceUID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("lookup prior federation ingest events: %w", err)
	}
	return true, nil
}

func consumeFederationAdoptionSnapshotAuthorMarker(
	ctx context.Context,
	tx *sql.Tx,
	projectID int64,
	enrollmentID int64,
	spokeInstanceUID string,
) error {
	if enrollmentID <= 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, `
		UPDATE federation_enrollments
		   SET allow_adoption_snapshot_authors = 0,
		       adoption_baseline_open = 0,
		       adoption_baseline_next_source_event_id = 0,
		       adoption_baseline_end_source_event_id = 0,
		       updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		 WHERE id = ?
		   AND spoke_instance_uid = ?
		   AND revoked_at IS NULL
		   AND project_id = ?`,
		enrollmentID, spokeInstanceUID, projectID)
	if err != nil {
		return fmt.Errorf("consume federation adoption snapshot author marker: %w", err)
	}
	return nil
}

func recordFederationAdoptionBaselineProgress(
	ctx context.Context,
	tx *sql.Tx,
	projectID int64,
	enrollmentID int64,
	spokeInstanceUID string,
	nextSourceEventID int64,
	endSourceEventID int64,
	deferAuthorPreservationGrant bool,
) error {
	if enrollmentID <= 0 || nextSourceEventID <= 0 || endSourceEventID <= 0 {
		return nil
	}
	allowSnapshotAuthors := 0
	if deferAuthorPreservationGrant {
		allowSnapshotAuthors = 1
	}
	_, err := tx.ExecContext(ctx, `
		UPDATE federation_enrollments
		   SET allow_adoption_snapshot_authors = ?,
		       adoption_baseline_open = 1,
		       adoption_baseline_next_source_event_id = ?,
		       adoption_baseline_end_source_event_id = ?,
		       updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		 WHERE id = ?
		   AND spoke_instance_uid = ?
		   AND revoked_at IS NULL
		   AND project_id = ?`,
		allowSnapshotAuthors, nextSourceEventID, endSourceEventID, enrollmentID, spokeInstanceUID, projectID)
	if err != nil {
		return fmt.Errorf("record federation adoption baseline progress: %w", err)
	}
	return nil
}

func federationEventHashMatches(
	ev db.RemoteEvent,
	storedHash string,
	boundActor string,
	allowCanonicalSnapshotAuthors bool,
) (bool, error) {
	if storedHash == ev.ContentHash {
		return true, nil
	}
	if !allowCanonicalSnapshotAuthors || ev.Actor != boundActor {
		return false, nil
	}
	canonical, err := canonicalizeFederationSnapshotAuthors(ev, boundActor)
	if err != nil {
		return false, err
	}
	return storedHash == canonical.ContentHash, nil
}

func canonicalizeFederationSnapshotAuthors(ev db.RemoteEvent, boundActor string) (db.RemoteEvent, error) {
	return feddb.CanonicalizeFederationSnapshotAuthors(ev, boundActor)
}

func insertFederationEventTx(
	ctx context.Context,
	tx *sql.Tx,
	projectID int64,
	projectName string,
	ev db.RemoteEvent,
	validator *crondb.CronReplayValidator,
) (bool, error) {
	if err := validator.Validate(ctx, projectID, ev); err != nil {
		return false, err
	}
	storedProjectName := ev.ProjectName
	if storedProjectName == "" {
		storedProjectName = projectName
	}
	res, err := tx.ExecContext(ctx,
		`INSERT INTO events(
		   uid, origin_instance_uid, project_id, project_name,
		   issue_id, issue_uid, related_issue_id, related_issue_uid,
		   type, actor, payload, hlc_physical_ms, hlc_counter, content_hash, created_at
		 )
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(uid) DO NOTHING`,
		ev.EventUID, ev.OriginInstanceUID,
		projectID, storedProjectName,
		nil, stringPtrValue(ev.IssueUID),
		nil, stringPtrValue(ev.RelatedIssueUID),
		ev.Type, ev.Actor, string(ev.Payload),
		ev.HLCPhysicalMS, ev.HLCCounter, ev.ContentHash,
		ev.CreatedAt.UTC().Format(sqliteTimeFormat))
	if err != nil {
		return false, fmt.Errorf("insert federation event: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("insert federation event rows affected: %w", err)
	}
	if affected > 0 {
		return true, nil
	}
	existingHash, err := federationEventHashByUID(ctx, tx, ev.ProjectUID, ev.EventUID)
	if err != nil {
		return false, err
	}
	if existingHash != ev.ContentHash {
		return false, fmt.Errorf("%w: event %s", db.ErrRemoteEventConflict, ev.EventUID)
	}
	return false, nil
}

// negotiateEmptyFederationIngest answers a push that carries no events. It
// writes nothing, so it uses plain reads outside any transaction or
// enrollment fence. It still refuses a peer that lacks the event features the
// project's history requires.
func (d *Store) negotiateEmptyFederationIngest(ctx context.Context, p db.FederationIngestParams) (db.FederationIngestResult, error) {
	projectUID, _, err := requireFederationIngestHub(ctx, d, p.ProjectID)
	if err != nil {
		return db.FederationIngestResult{}, err
	}
	required, err := db.ProjectRequiredEventFeatures(ctx, d, projectUID, false)
	if err != nil {
		return db.FederationIngestResult{}, err
	}
	if err := db.RequireEventFeatures(p.EventFeatures, required); err != nil {
		return db.FederationIngestResult{}, err
	}
	return db.FederationIngestResult{RequiredEventFeatures: required}, nil
}

func requireFederationIngestHub(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, projectID int64) (string, string, error) {
	var projectUID, projectName, role string
	var enabled int
	err := q.QueryRowContext(ctx, `
		SELECT p.uid, p.name, fb.role, fb.enabled
		  FROM projects p
		  JOIN federation_bindings fb ON fb.project_id = p.id
		 WHERE p.id = ? AND p.deleted_at IS NULL`, projectID).
		Scan(&projectUID, &projectName, &role, &enabled)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", db.ErrNotFound
	}
	if err != nil {
		return "", "", fmt.Errorf("lookup federation ingest hub: %w", err)
	}
	if role != string(db.FederationRoleHub) || enabled != 1 {
		return "", "", fmt.Errorf("%w: project is not an enabled federation hub", db.ErrFederationIngestValidation)
	}
	return projectUID, projectName, nil
}

func validateFederationEventHash(ev db.RemoteEvent) error {
	expectedHash, err := db.EventContentHash(db.EventHashInput{
		UID:               ev.EventUID,
		OriginInstanceUID: ev.OriginInstanceUID,
		ProjectUID:        ev.ProjectUID,
		ProjectName:       ev.ProjectName,
		IssueUID:          ev.IssueUID,
		RelatedIssueUID:   ev.RelatedIssueUID,
		Type:              ev.Type,
		Actor:             ev.Actor,
		HLCPhysicalMS:     ev.HLCPhysicalMS,
		HLCCounter:        ev.HLCCounter,
		CreatedAt:         ev.CreatedAt.UTC().Format(sqliteTimeFormat),
		Payload:           ev.Payload,
	})
	if err != nil {
		return fmt.Errorf("federation event content hash: %w", err)
	}
	if !strings.EqualFold(expectedHash, ev.ContentHash) {
		return fmt.Errorf("%w: event %s", db.ErrRemoteEventHashMismatch, ev.EventUID)
	}
	return nil
}

func federationEventHashByUID(ctx context.Context, tx *sql.Tx, projectUID, eventUID string) (string, error) {
	var hash string
	err := tx.QueryRowContext(ctx,
		`SELECT content_hash FROM events WHERE uid = ?`, eventUID).Scan(&hash)
	if errors.Is(err, sql.ErrNoRows) {
		if projectUID != "" {
			err = tx.QueryRowContext(ctx,
				`SELECT value FROM meta WHERE key = ?`, db.CronPrunedEventMetadataPrefix+projectUID+"."+eventUID).Scan(&hash)
			if err == nil {
				return hash, nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return "", fmt.Errorf("lookup pruned federation event duplicate: %w", err)
			}
		}
		return "", db.ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("lookup federation event duplicate: %w", err)
	}
	return hash, nil
}

func validateFederationProjectEvent(
	projectUID, spokeInstanceUID string,
	ev db.RemoteEvent,
	knownIssueUIDs map[string]struct{},
	allowLocalLifecycle ...bool,
) error {
	if ev.ProjectUID != projectUID {
		return fmt.Errorf("%w: event %s targets project %s", db.ErrFederationIngestValidation, ev.EventUID, ev.ProjectUID)
	}
	if ev.OriginInstanceUID != spokeInstanceUID {
		return fmt.Errorf("%w: event %s origin mismatch", db.ErrFederationIngestValidation, ev.EventUID)
	}
	if ev.EventUID == "" || ev.HLCPhysicalMS <= 0 || ev.HLCCounter < 0 || strings.TrimSpace(ev.Actor) == "" {
		return fmt.Errorf("%w: event %s has invalid envelope", db.ErrFederationIngestValidation, ev.EventUID)
	}
	if strings.HasPrefix(ev.Type, "recurrence.") {
		return fmt.Errorf("%w: event type %s unsupported in phase 2", db.ErrFederationIngestValidation, ev.Type)
	}
	if strings.HasPrefix(ev.Type, "cron.") {
		return db.ValidateCronFederationEvent(ev)
	}
	payload := db.PayloadMap(ev.Payload)
	// Relay lifecycle records audit one instance's local archive/restore.
	// The issue fold never applies them to another node's project catalog.
	// Legacy direct-spoke ingress retains its original strict allowlist.
	if len(allowLocalLifecycle) > 0 && allowLocalLifecycle[0] && (ev.Type == "project.removed" || ev.Type == "project.restored") {
		if ev.IssueUID != nil || ev.RelatedIssueUID != nil {
			return db.ErrFederationIngestValidation
		}
		if target, ok := db.StringValue(payload["project_uid"]); ok && target != projectUID {
			return db.ErrFederationIngestValidation
		}
		return nil
	}
	if ev.Type == "project.metadata_updated" {
		if payloadProjectUID, ok := db.StringValue(payload["project_uid"]); ok && payloadProjectUID != projectUID {
			return fmt.Errorf("%w: project metadata payload targets %s", db.ErrFederationIngestValidation, payloadProjectUID)
		}
		return nil
	}
	issueUID, err := db.RemoteEventIssueUID(ev)
	if err != nil {
		return err
	}
	switch ev.Type {
	case "issue.created", "issue.snapshot":
		// A creation or snapshot may introduce its issue.
	case "issue.moved", "issue.updated", db.RepeatedImportEventType, "issue.assigned", "issue.unassigned",
		"issue.assignment_renewed", "issue.assignment_expired",
		"issue.priority_set", "issue.priority_cleared",
		"issue.closed", "issue.close_history", "issue.reopened", "issue.soft_deleted", "issue.restored",
		"issue.commented", "issue.comment_edited", "issue.labeled", "issue.unlabeled",
		"issue.linked", "issue.unlinked", "issue.links_changed", "issue.metadata_updated",
		"issue.external_root_bound", "issue.external_root_paused",
		"issue.external_root_resumed", "issue.external_root_unbound",
		"issue.external_comment_resolved", "issue.external_field_conflicted",
		"issue.external_field_resolved":
		if _, ok := knownIssueUIDs[issueUID]; !ok {
			return fmt.Errorf("%w: %s references unknown issue %s", db.ErrFederationIngestValidation, ev.Type, issueUID)
		}
	default:
		return fmt.Errorf("%w: unsupported event type %s", db.ErrFederationIngestValidation, ev.Type)
	}
	deferredLinkUIDs, err := payloadDeferredLinkIssueUIDs(ev, payload, issueUID)
	if err != nil {
		return err
	}
	referencedIssueUIDs, err := payloadReferencedIssueUIDs(ev, payload)
	if err != nil {
		return err
	}
	for _, ref := range referencedIssueUIDs {
		if ref == issueUID {
			continue
		}
		if _, ok := knownIssueUIDs[ref]; !ok {
			if _, deferred := deferredLinkUIDs[ref]; deferred {
				continue
			}
			return fmt.Errorf("%w: event %s references unknown issue %s", db.ErrFederationIngestValidation, ev.EventUID, ref)
		}
	}
	return nil
}

type repeatedAdoptionSnapshot struct {
	issue  db.Issue
	event  db.RemoteEvent
	deltas []db.RepeatedSnapshotDelta
}

// repeatedAdoptionSnapshotIssueTx returns the issue an adoption snapshot
// repeats, or nil when the event is not one or the project does not hold the
// issue yet. An issue held by another project is refused.
func repeatedAdoptionSnapshotIssueTx(ctx context.Context, tx *sql.Tx, projectID int64, ev db.RemoteEvent, allowed bool) (*db.Issue, error) {
	if !allowed {
		return nil, nil
	}
	issueUID := db.EventIssueUID(ev.IssueUID)
	if issueUID == "" {
		return nil, nil
	}
	if err := feddb.CheckFederationFreshIssueHolder(ctx, tx, projectID, ev.Type, issueUID); err != nil {
		return nil, err
	}
	issue, err := eventIssueByUID(ctx, tx, issueUID)
	if errors.Is(err, db.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &issue, nil
}

// rejectFreshCreateSnapshotForKnownIssue keeps creation create-only. An
// adoption snapshot of an issue this project already holds never reaches it;
// see repeatedAdoptionSnapshotIssueTx.
func rejectFreshCreateSnapshotForKnownIssue(ctx context.Context, tx *sql.Tx, projectID int64, ev db.RemoteEvent, knownIssueUIDs map[string]struct{}) error {
	switch ev.Type {
	case "issue.created", "issue.snapshot":
	default:
		return nil
	}
	issueUID := db.EventIssueUID(ev.IssueUID)
	if err := feddb.CheckFederationFreshIssueHolder(ctx, tx, projectID, ev.Type, issueUID); err != nil {
		return err
	}
	if _, ok := knownIssueUIDs[issueUID]; ok {
		return fmt.Errorf("%w: fresh %s targets existing issue %s",
			db.ErrFederationIngestValidation, ev.Type, issueUID)
	}
	return nil
}

func payloadReferencedIssueUIDs(ev db.RemoteEvent, payload map[string]jsontext.Value) ([]string, error) {
	var refs []string
	if ev.RelatedIssueUID != nil && *ev.RelatedIssueUID != "" {
		refs = append(refs, *ev.RelatedIssueUID)
	}
	for _, key := range []string{
		"from_uid", "to_uid", "from_issue_uid", "to_issue_uid",
	} {
		if uid, ok := db.StringValue(payload[key]); ok {
			refs = append(refs, uid)
		}
	}
	changedRefs, err := payloadLinksChangedIssueUIDs(ev, payload)
	if err != nil {
		return nil, err
	}
	refs = append(refs, changedRefs...)
	links, err := payloadLinks(ev)
	if err != nil {
		return nil, fmt.Errorf("%w: decode links: %v", db.ErrFederationIngestValidation, err)
	}
	for _, link := range links {
		if link.ToIssueUID != "" {
			refs = append(refs, link.ToIssueUID)
		}
	}
	return refs, nil
}

func payloadDeferredLinkIssueUIDs(
	ev db.RemoteEvent,
	payload map[string]jsontext.Value,
	primaryIssueUID string,
) (map[string]struct{}, error) {
	out := map[string]struct{}{}
	add := func(uid string) {
		if uid != "" {
			out[uid] = struct{}{}
		}
	}
	switch ev.Type {
	case "issue.commented":
		if target, ok := db.StringValue(payload["reply_to_uid"]); ok && target != "" && ev.RelatedIssueUID != nil {
			add(*ev.RelatedIssueUID)
		}

	case "issue.created", "issue.snapshot", "issue.moved":
		links, err := payloadLinks(ev)
		if err != nil {
			return nil, fmt.Errorf("%w: decode links: %v", db.ErrFederationIngestValidation, err)
		}
		for _, link := range links {
			if err := validateFederationLinkType(link.Type); err != nil {
				return nil, fmt.Errorf("links: %w", err)
			}
			if err := validateFederationLinkPeer(primaryIssueUID, link.ToIssueUID); err != nil {
				return nil, fmt.Errorf("links: %w", err)
			}
			if ev.Type == "issue.created" && link.Type == "parent" && link.Incoming {
				return nil, fmt.Errorf("%w: parent link cannot be incoming", db.ErrFederationIngestValidation)
			}
			add(link.ToIssueUID)
		}
	case "issue.linked", "issue.unlinked":
		fromUID, fromOK, err := payloadLinkEndpointUID(payload, "from_uid", "from_issue_uid")
		if err != nil {
			return nil, err
		}
		toUID, toOK, err := payloadLinkEndpointUID(payload, "to_uid", "to_issue_uid")
		if err != nil {
			return nil, err
		}
		if !fromOK || !toOK {
			return nil, fmt.Errorf("%w: %s missing link endpoint uid", db.ErrFederationIngestValidation, ev.Type)
		}
		linkType, ok := db.StringValue(payload["type"])
		if !ok {
			return nil, fmt.Errorf("%w: %s missing link type", db.ErrFederationIngestValidation, ev.Type)
		}
		if err := validateFederationLinkType(linkType); err != nil {
			return nil, err
		}
		peerUID := ""
		switch primaryIssueUID {
		case fromUID:
			peerUID = toUID
		case toUID:
			peerUID = fromUID
		default:
			return nil, fmt.Errorf("%w: %s primary issue %s is not a link endpoint",
				db.ErrFederationIngestValidation, ev.Type, primaryIssueUID)
		}
		if ev.RelatedIssueUID != nil && *ev.RelatedIssueUID != peerUID {
			return nil, fmt.Errorf("%w: %s related issue %s is not the opposite endpoint %s",
				db.ErrFederationIngestValidation, ev.Type, *ev.RelatedIssueUID, peerUID)
		}
		if err := validateFederationLinkPeer(primaryIssueUID, peerUID); err != nil {
			return nil, err
		}
		if err := feddb.ValidateUnlinkStorageEndpoints(ev, payload, linkType, primaryIssueUID, fromUID, toUID); err != nil {
			return nil, err
		}
		add(peerUID)
	case "issue.links_changed":
		peerUIDs, err := payloadLinksChangedIssueUIDs(ev, payload)
		if err != nil {
			return nil, err
		}
		for _, uid := range peerUIDs {
			add(uid)
		}
		if ev.RelatedIssueUID != nil {
			if _, ok := out[*ev.RelatedIssueUID]; !ok {
				return nil, fmt.Errorf("%w: %s related issue %s is not a payload peer",
					db.ErrFederationIngestValidation, ev.Type, *ev.RelatedIssueUID)
			}
		}
		for peerUID := range out {
			if err := validateFederationLinkPeer(primaryIssueUID, peerUID); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

func payloadLinksChangedIssueUIDs(
	ev db.RemoteEvent,
	payload map[string]jsontext.Value,
) ([]string, error) {
	if ev.Type != "issue.links_changed" {
		return nil, nil
	}
	var refs []string
	for _, key := range []string{"parent_set_uid", "parent_removed_uid"} {
		raw, ok := payload[key]
		if !ok {
			continue
		}
		var uid string
		if err := json.Unmarshal(raw, &uid); err != nil {
			return nil, fmt.Errorf("%w: %s must be a string: %v",
				db.ErrFederationIngestValidation, key, err)
		}
		refs = append(refs, uid)
	}
	for _, key := range []string{
		"blocks_added_uids", "blocks_removed_uids",
		"blocked_by_added_uids", "blocked_by_removed_uids",
		"related_added_uids", "related_removed_uids",
	} {
		raw, ok := payload[key]
		if !ok {
			continue
		}
		if trimmed := strings.TrimSpace(string(raw)); len(trimmed) == 0 || trimmed[0] != '[' {
			return nil, fmt.Errorf("%w: %s must be an array of strings",
				db.ErrFederationIngestValidation, key)
		}
		var uids []string
		if err := json.Unmarshal(raw, &uids); err != nil {
			return nil, fmt.Errorf("%w: %s must be an array of strings: %v",
				db.ErrFederationIngestValidation, key, err)
		}
		refs = append(refs, uids...)
	}
	return refs, nil
}

func validateFederationLinkType(linkType string) error {
	switch linkType {
	case "parent", "blocks", "related":
		return nil
	default:
		return fmt.Errorf("%w: unsupported link type %q", db.ErrFederationIngestValidation, linkType)
	}
}

func validateFederationLinkPeer(primaryIssueUID, peerUID string) error {
	if !katauid.Valid(peerUID) {
		return fmt.Errorf("%w: invalid link peer uid %q", db.ErrFederationIngestValidation, peerUID)
	}
	if peerUID == primaryIssueUID {
		return fmt.Errorf("%w: issue cannot link to itself", db.ErrFederationIngestValidation)
	}
	return nil
}

func payloadLinkEndpointUID(
	payload map[string]jsontext.Value,
	canonicalKey, alternateKey string,
) (string, bool, error) {
	canonical, canonicalOK := db.StringValue(payload[canonicalKey])
	alternate, alternateOK := db.StringValue(payload[alternateKey])
	if !canonicalOK && alternateOK {
		return "", false, fmt.Errorf("%w: link endpoint must use %s",
			db.ErrFederationIngestValidation, canonicalKey)
	}
	if canonicalOK && alternateOK && canonical != alternate {
		return "", false, fmt.Errorf("%w: link endpoint uid disagreement", db.ErrFederationIngestValidation)
	}
	return canonical, canonicalOK, nil
}

type payloadLink struct {
	Type       string `json:"type"`
	ToIssueUID string `json:"to_issue_uid"`
	Incoming   bool   `json:"incoming"`
}

func payloadLinks(ev db.RemoteEvent) ([]payloadLink, error) {
	moved := ev.Type == "issue.moved"
	ev = db.FederationMoveSnapshotEvent(ev)
	if moved && len(ev.Payload) == 0 {
		return nil, nil
	}
	var created struct {
		Links []payloadLink `json:"links"`
	}
	if err := json.Unmarshal(ev.Payload, &created); err != nil {
		return nil, err
	}
	return created.Links, nil
}

// Only identities referenced by this batch participate in admission checks.
// Resolve them from both current rows and retained creation/move history, just
// as the complete set does for relay ingress.
func federationIngestKnownIssueUIDSet(ctx context.Context, tx *sql.Tx, projectID int64, events []db.FederationIngestEvent) (map[string]struct{}, error) {
	candidates := map[string]struct{}{}
	for _, input := range events {
		if !strings.HasPrefix(input.Event.Type, "issue.") {
			continue
		}
		ev := input.Event
		if len(ev.Payload) == 0 {
			ev.Payload = jsontext.Value(`{}`)
		}
		payload := db.PayloadMap(ev.Payload)
		if uid := db.EventIssueUID(ev.IssueUID); uid != "" {
			candidates[uid] = struct{}{}
		}
		refs, err := payloadReferencedIssueUIDs(ev, payload)
		if err != nil {
			return nil, err
		}
		for _, ref := range refs {
			if ref != "" {
				candidates[ref] = struct{}{}
			}
		}
	}
	if len(candidates) == 0 {
		return map[string]struct{}{}, nil
	}
	scope := make([]string, 0, len(candidates))
	for uid := range candidates {
		scope = append(scope, uid)
	}
	return currentFederatedIssueUIDSet(ctx, tx, projectID, scope...)
}

func anyFreshPrepared(prepared []preparedFederationIngestEvent) bool {
	for _, in := range prepared {
		if !in.Duplicate {
			return true
		}
	}
	return false
}

func currentFederatedIssueUIDSet(ctx context.Context, tx *sql.Tx, projectID int64, scope ...string) (map[string]struct{}, error) {
	out, err := materializedIssueUIDSet(ctx, tx, projectID, scope...)
	if err != nil {
		return nil, err
	}
	var query string
	var args []any
	if len(scope) > 0 {
		query = `
		WITH scope(uid) AS MATERIALIZED (SELECT DISTINCT value FROM json_each(?))
		SELECT e.issue_uid
		  FROM scope s
		  CROSS JOIN events e ON e.issue_uid = s.uid
		 WHERE e.project_id = ?
		   AND e.type IN ('issue.created', 'issue.snapshot', 'issue.moved')`
		args = []any{encodeFederationUIDArray(scope), projectID}
	} else {
		query = `
		SELECT issue_uid
		  FROM events
		 WHERE project_id = ?
		   AND issue_uid IS NOT NULL
		   AND type IN ('issue.created', 'issue.snapshot', 'issue.moved')`
		args = []any{projectID}
	}
	eventRows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list event issue uids: %w", err)
	}
	defer func() { _ = eventRows.Close() }()
	for eventRows.Next() {
		var uid string
		if err := eventRows.Scan(&uid); err != nil {
			return nil, fmt.Errorf("scan event issue uid: %w", err)
		}
		out[uid] = struct{}{}
	}
	return out, eventRows.Err()
}

func materializedIssueUIDSet(ctx context.Context, tx *sql.Tx, projectID int64, scope ...string) (map[string]struct{}, error) {
	out := map[string]struct{}{}
	var query string
	var args []any
	if len(scope) > 0 {
		query = `
		WITH scope(uid) AS MATERIALIZED (SELECT DISTINCT value FROM json_each(?))
		SELECT i.uid
		  FROM scope s
		  CROSS JOIN issues i ON i.uid = s.uid
		 WHERE i.project_id = ?`
		args = []any{encodeFederationUIDArray(scope), projectID}
	} else {
		query = `SELECT uid FROM issues WHERE project_id = ?`
		args = []any{projectID}
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list current issue uids: %w", err)
	}
	for rows.Next() {
		var uid string
		if err := rows.Scan(&uid); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("scan current issue uid: %w", err)
		}
		out[uid] = struct{}{}
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close current issue uids: %w", err)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate current issue uids: %w", err)
	}
	return out, nil
}

func rememberIngestIssueUIDs(ev db.RemoteEvent, known map[string]struct{}) {
	if uid := db.EventIssueUID(ev.IssueUID); uid != "" {
		switch ev.Type {
		case "issue.created", "issue.snapshot":
			known[uid] = struct{}{}
		}
	}
}

// A move uses the destination bearer when it covers both projects, or the
// exact source enrollment authenticated by the transport proof.
func (d *Store) authorizeFederationMoveTx(ctx context.Context, tx *sql.Tx, p db.FederationIngestParams, from, to int64, e db.RemoteEvent) error {
	m := db.PayloadMap(e.Payload)
	fromUID, _ := db.StringValue(m["from_project_uid"])
	toUID, _ := db.StringValue(m["to_project_uid"])
	if p.FederationEnrollmentID == 0 {
		if !db.ProjectAttributionVisible(ctx, fromUID) || !db.ProjectAttributionVisible(ctx, toUID) {
			return db.ErrNotFound
		}
	} else {
		admitted, err := federationEnrollmentByIDTx(ctx, tx, p.FederationEnrollmentID)
		if err != nil {
			return err
		}
		if admitted.SpokeInstanceUID != p.SpokeInstanceUID || admitted.Actor != p.BoundActor {
			return db.ErrNotFound
		}
		if err := d.FederationEnrollmentTransactionFence(admitted, to, "push")(ctx, tx); err != nil {
			return err
		}
		if err := d.authorizeFederationAffectedProjectTx(ctx, tx, p, from, fromUID, false); err != nil {
			return err
		}
	}
	if p.BoundActor != "" {
		return d.ProjectAccessTransactionFence(p.BoundActor, []string{fromUID, toUID})(ctx, tx)
	}
	return nil
}

// Fresh events retain their authored envelope, but authorization follows every
// affected issue's current owner. Duplicates already passed this acceptance
// boundary and must not acquire new authority merely to acknowledge a retry.
func (d *Store) authorizeFederationCurrentIssuesTx(
	ctx context.Context,
	tx *sql.Tx,
	p db.FederationIngestParams,
	events []db.RemoteEvent,
	moveSnapshots *feddb.FederationMoveSnapshotValidator,
	allowPartial bool,
) (map[string]*db.FederationProjectNotEnrolledError, error) {
	return feddb.AuthorizeFederationCurrentIssuesTx(
		ctx, tx, p, events, moveSnapshots, allowPartial,
		func(event db.RemoteEvent) ([]string, error) {
			return payloadReferencedIssueUIDs(event, db.PayloadMap(event.Payload))
		},
		func(ctx context.Context, projectID int64, projectUID string, reference bool) error {
			return d.authorizeFederationAffectedProjectTx(ctx, tx, p, projectID, projectUID, reference)
		},
	)
}

// A supplemental project uses the route grant only when that grant covers it.
// An explicit peer link may use its own project actor when the host approves.
func (d *Store) authorizeFederationAffectedProjectTx(ctx context.Context, tx *sql.Tx, p db.FederationIngestParams, projectID int64, projectUID string, reference bool) error {
	var authorize func(context.Context, db.Transaction, db.FederationEnrollment, db.Project) error
	var grant db.FederationEnrollment
	actor := p.BoundActor
	if p.FederationEnrollmentID == 0 {
		if !db.ProjectAttributionVisible(ctx, projectUID) {
			return db.ErrNotFound
		}
	} else {
		grantID := p.FederationEnrollmentID
		var err error
		grant, err = federationEnrollmentByIDTx(ctx, tx, grantID)
		if err != nil {
			return err
		}
		if grant.ProjectID != nil && *grant.ProjectID != projectID {
			grantID = p.MoveSourceEnrollmentIDs[projectUID]
			if grantID == 0 {
				return db.ErrFederationMoveSourceUnauthorized
			}
			grant, err = federationEnrollmentByIDTx(ctx, tx, grantID)
			if errors.Is(err, db.ErrNotFound) {
				return db.ErrFederationMoveSourceUnauthorized
			}
			if err != nil {
				return err
			}
		}
		authorize = p.AuthorizeMove
		if grant.Actor != p.BoundActor {
			if !reference || p.AuthorizeReference == nil || grant.ProjectID == nil || *grant.ProjectID != projectID || grant.ID == p.FederationEnrollmentID {
				return db.ErrFederationMoveSourceUnauthorized
			}
			authorize = p.AuthorizeReference
			actor = grant.Actor
		}
		if grant.SpokeInstanceUID != p.SpokeInstanceUID || grant.RelayProtocolVersion != 0 {
			return db.ErrFederationMoveSourceUnauthorized
		}
		if err := d.FederationEnrollmentTransactionFence(grant, projectID, "push")(ctx, tx); err != nil {
			if errors.Is(err, db.ErrNotFound) {
				return fmt.Errorf("%w: %w", db.ErrFederationMoveSourceUnauthorized, err)
			}
			return err
		}
	}
	if actor != "" {
		if err := d.ProjectAccessTransactionFence(actor, []string{projectUID})(ctx, tx); err != nil {
			return err
		}
	}
	if authorize != nil {
		project, err := scanProject(tx.QueryRowContext(ctx, projectSelect+` WHERE id=$1 AND deleted_at IS NULL`, projectID))
		if err != nil {
			return err
		}
		return authorize(ctx, tx, grant, project)
	}
	return nil
}
