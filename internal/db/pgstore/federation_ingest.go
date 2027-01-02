package pgstore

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
	sourceEventID int64
	event         db.RemoteEvent
	duplicate     bool
}

// IngestFederationEvents validates, stores, and materializes one spoke batch atomically.
func (s *Store) IngestFederationEvents(
	ctx context.Context,
	params db.FederationIngestParams,
) (db.FederationIngestResult, error) {
	moveBatch := false
	for _, input := range params.Events {
		moveBatch = moveBatch || input.Event.Type == "issue.moved"
	}
	// Take the ownership/policy epoch before project and enrollment locks. A
	// local move takes the same epoch exclusively before changing issue owners.
	original := ctx
	if len(params.Events) == 0 {
		return s.negotiateEmptyFederationIngest(withProjectAccessFence(original, false), params)
	}
	var result db.FederationIngestResult
	run := func(exclusive bool) error {
		runCtx := withProjectAccessFence(original, exclusive)
		return s.withSerializableTx(runCtx, func(tx *sql.Tx) error {
			result = db.FederationIngestResult{}
			ctx, resets := db.WithFederationMoveResetCapture(runCtx)
			if !exclusive {
				ctx = pgWithSharedProjectAccessLock(ctx)
			}
			projectUID, projectName, err := requireFederationIngestHub(ctx, tx, params.ProjectID, true)
			if err != nil {
				return err
			}
			required, err := db.ProjectRequiredEventFeatures(ctx, tx, projectUID, true)
			if err != nil {
				return err
			}
			if err := db.RequireEventFeatures(params.EventFeatures, required); err != nil {
				return err
			}
			result.RequiredEventFeatures = required
			if err := crondb.LockCronProject(ctx, tx, params.ProjectID); err != nil {
				return err
			}
			for _, input := range params.Events {
				feature, err := db.PayloadRequiredFeatures(input.Event.Type, string(input.Event.Payload))
				if err != nil {
					return err
				}
				if err := crondb.CheckRecurringSpokeEvent(ctx, tx, input.Event); err != nil {
					return err
				}
				if err := db.RequireEventFeatures(params.EventFeatures, feature); err != nil {
					return err
				}
				if feature != "" {
					result.RequiredEventFeatures = db.MergeEventFeatures(result.RequiredEventFeatures, feature)
				}
			}
			knownIssueUIDs, err := federationIngestKnownIssueUIDSet(ctx, tx, params.ProjectID, params.Events)
			if err != nil {
				return err
			}
			adoptionState, err := computeFederationIngestAdoptionSnapshotAuthorState(ctx, tx,
				params.ProjectID, params.FederationEnrollmentID, params.SpokeInstanceUID,
				params.AllowSnapshotAuthorPreservation, params.AdoptionBaseline,
				params.AdoptionBaselineEndSourceEventID, params.Events)
			if err != nil {
				return err
			}
			prepared := make([]preparedFederationIngestEvent, 0, len(params.Events))
			seenBatch := map[string]string{}
			// Projection writes happen after validation; later moves can depend on
			// fully validated creations earlier in this batch.
			batchIssueProjects := map[string]int64{}
			moveSnapshots := feddb.NewFederationMoveSnapshotValidator(tx)
			freshSnapshotSeen := false
			var history []db.RemoteEvent
			var repeatedWinners []repeatedAdoptionSnapshot
			repeatedSkipped := 0
			repeatedLookups := feddb.RepeatedSnapshotSQLLookups(ctx, tx, params.Events)
			repeatedSeen := map[string]bool{}
			boundActor := strings.TrimSpace(params.BoundActor)
			for _, input := range params.Events {
				if input.SourceEventID <= 0 {
					return fmt.Errorf("%w: source event id must be positive", db.ErrFederationIngestValidation)
				}
				result.PushCursorEventID = max(result.PushCursorEventID, input.SourceEventID)
				event := input.Event
				if len(event.Payload) == 0 {
					event.Payload = jsontext.Value(`{}`)
				}
				if event.Type == "issue.close_history" && adoptionState.duplicateOnly {
					if err := db.ValidateAdoptionCloseRetry(ctx, tx, event); err != nil {
						return err
					}
					result.Duplicates++
					continue
				}
				// The subject is portable identity; live source checks apply only to
				// fresh moves after duplicate recognition and content integrity checks.
				if event.Type == "issue.moved" && event.IssueUID != nil {
					knownIssueUIDs[*event.IssueUID] = struct{}{}
				}

				if err := validateFederationProjectEvent(
					projectUID, params.SpokeInstanceUID, event, knownIssueUIDs,
				); err != nil {
					return err
				}
				if err := db.ValidateCronControlEvent(event, ""); err != nil {
					return err
				}
				if err := db.ValidateEmbeddingProducerEvent(event, ""); err != nil {
					return err
				}
				if _, _, err := db.ValidateRemoteEventContentHash(event); err != nil {
					return err
				}
				if existingHash, ok := seenBatch[event.EventUID]; ok {
					matches, err := federationEventHashMatches(
						event, existingHash, boundActor, adoptionState.overrideSnapshotAuthors,
					)
					if err != nil {
						return err
					}
					if !matches {
						return fmt.Errorf("%w: event %s", db.ErrRemoteEventConflict, event.EventUID)
					}
					result.Duplicates++
					prepared = append(prepared, preparedFederationIngestEvent{
						sourceEventID: input.SourceEventID, event: event, duplicate: true,
					})
					continue
				}
				existingHash, err := federationEventHashByUID(ctx, tx, projectUID, event.EventUID)
				if err == nil {
					matches, matchErr := federationEventHashMatches(
						event, existingHash, boundActor, adoptionState.overrideSnapshotAuthors,
					)
					if matchErr != nil {
						return matchErr
					}
					if !matches {
						return fmt.Errorf("%w: event %s", db.ErrRemoteEventConflict, event.EventUID)
					}
					result.Duplicates++
					rememberIngestIssueUIDs(event, knownIssueUIDs)
					prepared = append(prepared, preparedFederationIngestEvent{
						sourceEventID: input.SourceEventID, event: event, duplicate: true,
					})
					continue
				}
				if !errors.Is(err, db.ErrNotFound) {
					return err
				}
				// Exact retained history may predate an actor rebind. It is already
				// admitted and must not be rewritten or projected again; fresh intent
				// still requires the current enrollment's actor.
				if boundActor != "" && event.Actor != boundActor {
					return fmt.Errorf("%w: event %s actor %q does not match bound actor",
						db.ErrFederationIngestValidation, event.EventUID, event.Actor)
				}
				var moveFrom, moveTo int64
				if event.Type == "issue.moved" {
					var err error
					moveFrom, moveTo, err = db.FederationMoveProjects(ctx, tx, params.ProjectID, event)
					if err != nil {
						return err
					}
					if err := s.authorizeFederationMoveTx(ctx, tx, params, moveFrom, moveTo, event); err != nil {
						return db.FinishTransactionRollback(ctx, err, tx.Rollback())
					}
				}
				if event.Type == "issue.moved" {
					current, staged := batchIssueProjects[*event.IssueUID]
					if !staged {
						err := tx.QueryRowContext(ctx, `SELECT project_id FROM issues WHERE uid=$1`, *event.IssueUID).Scan(&current)
						if errors.Is(err, sql.ErrNoRows) {
							return fmt.Errorf("%w: moved issue source creation has not arrived", db.ErrNotFound)
						}
						if err != nil {
							return err
						}
					}
					if current != moveFrom && current != moveTo {
						fromUID, _ := db.StringValue(db.PayloadMap(event.Payload)["from_project_uid"])
						observed, err := feddb.FederationMoveSourceObserved(ctx, tx, *event.IssueUID, fromUID)
						if err != nil {
							return err
						}
						if !observed {
							return fmt.Errorf("%w: moved issue predecessor has not arrived", db.ErrNotFound)
						}
					}
				}
				// An adoption snapshot of an issue this project already holds is
				// never stored. A copy that is not newer than the hub's is
				// acknowledged and changes nothing; that includes the retry of a
				// consumed baseline.
				repeated, err := repeatedAdoptionSnapshotIssueTx(ctx, tx, params.ProjectID, event, feddb.AllowsRepeatedIssueSnapshot(event.Type,
					adoptionState.allowAuthorPreservation || adoptionState.overrideSnapshotAuthors || adoptionState.duplicateOnly,
					params.EventFeatures))
				if err != nil {
					return err
				}
				if repeated != nil {
					if repeatedSeen[repeated.UID] {
						return fmt.Errorf("%w: adoption baseline carries issue %s twice",
							db.ErrFederationIngestValidation, repeated.UID)
					}
					repeatedSeen[repeated.UID] = true
					result.SupersededEventUIDs = append(result.SupersededEventUIDs, event.EventUID)
				}
				// A retry of a consumed adoption decided each copy the first time. The
				// issue's updated_at can have moved since, so it is not asked again.
				wins := repeated != nil && !adoptionState.duplicateOnly && db.RepeatedSnapshotWins(event.Payload, repeated.UpdatedAt)
				if repeated != nil && !wins {
					result.Duplicates++
					repeatedSkipped++
					freshSnapshotSeen = true
					continue
				}
				if adoptionState.duplicateOnly {
					return db.FreshAdoptionRetryError(event)
				}
				if adoptionState.overrideSnapshotAuthors {
					event, err = feddb.CanonicalizeFederationSnapshotAuthors(event, boundActor)
					if err != nil {
						return err
					}
				}
				if err := validateLegacyRelayAdmissionTx(ctx, tx, params.ProjectID, event); err != nil {
					return err
				}
				if err := feddb.ValidateFederationBoundActorPayload(ctx, event, feddb.FederationBoundActorCheck{
					// The transaction fence above already holds the access lock.
					CronAccess: func(ctx context.Context, event db.RemoteEvent) error {
						return crondb.RequireFederationCronGrant(ctx, tx, params.ProjectID, projectUID, boundActor, event)
					},
					BoundActor:                      boundActor,
					AllowSnapshotAuthorPreservation: adoptionState.allowAuthorPreservation,
					AdoptionBaseline:                adoptionState.allowAuthorPreservation || adoptionState.overrideSnapshotAuthors,
					Known:                           feddb.FederationAttributionSQL{Tx: tx, ProjectID: params.ProjectID},
				}); err != nil {
					return err
				}
				if err := moveSnapshots.Validate(ctx, event, boundActor); err != nil {
					return err
				}
				if freshSnapshotSeen && !db.IsFederationSnapshotEvent(event.Type) {
					return fmt.Errorf("%w: non-snapshot event %s follows snapshot baseline in same batch",
						db.ErrFederationIngestValidation, event.EventUID)
				}
				if repeated != nil {
					// A newer copy becomes ordinary hub events, written after the
					// batch's own events below.
					current, err := federationAdoptionIssueSnapshotPayload(ctx, tx, *repeated)
					if err != nil {
						return err
					}
					deltas, err := db.RepeatedSnapshotDeltas(event.Actor, jsontext.Value(current), event.Payload, repeatedLookups)
					if err != nil {
						return err
					}
					repeatedWinners = append(repeatedWinners, repeatedAdoptionSnapshot{issue: *repeated, event: event, deltas: deltas})
					freshSnapshotSeen = true
					seenBatch[event.EventUID] = event.ContentHash
					continue
				}
				if event.Type == "issue.close_history" {
					history = append(history, event)
					freshSnapshotSeen = true
					seenBatch[event.EventUID] = event.ContentHash
					continue
				}
				if err := rejectFreshCreateSnapshotForKnownIssue(ctx, tx, params.ProjectID, event, knownIssueUIDs); err != nil {
					return err
				}
				if db.IsFederationSnapshotEvent(event.Type) {
					freshSnapshotSeen = true
				}
				seenBatch[event.EventUID] = event.ContentHash
				rememberIngestIssueUIDs(event, knownIssueUIDs)
				switch event.Type {
				case "issue.created":
					batchIssueProjects[db.EventIssueUID(event.IssueUID)] = params.ProjectID
				case "issue.moved":
					batchIssueProjects[*event.IssueUID] = moveTo
				}
				moveSnapshots.ObservePrepared(event)
				prepared = append(prepared, preparedFederationIngestEvent{
					sourceEventID: input.SourceEventID, event: event,
				})
			}
			cronValidator := crondb.NewCronReplayValidator(tx, true)
			var closes []db.FoldEvent
			freshEvents := make([]db.RemoteEvent, 0, len(prepared))
			for _, input := range prepared {
				if !input.duplicate {
					freshEvents = append(freshEvents, input.event)
				}
			}
			if err := cronValidator.PrepareEvents(ctx, params.ProjectID, freshEvents); err != nil {
				return err
			}

			// A repeated snapshot is not stored, but the links it adds still need
			// the pushing spoke's authority over every project they touch.
			for _, winner := range repeatedWinners {
				freshEvents = append(freshEvents, winner.event)
			}
			freshEvents = append(freshEvents, history...)
			allowPartial := len(history) == 0 && params.AllowPartialNotEnrolled &&
				params.AdoptionBaseline == "" &&
				!adoptionState.allowAuthorPreservation &&
				!adoptionState.overrideSnapshotAuthors &&
				!adoptionState.duplicateOnly
			notEnrolled, err := s.authorizeFederationCurrentIssuesTx(ctx, tx, params, freshEvents, moveSnapshots, allowPartial)
			if err != nil {
				return db.FinishTransactionRollback(ctx, err, tx.Rollback())
			}
			sessionRefused, err := db.RefusedCurrentRunSessionEvents(ctx, tx, params.ProjectID, params.EventFeatures, freshEvents, allowPartial, true)
			if err != nil {
				return err
			}
			refused := feddb.MergeFederationIngestRefusals(notEnrolled, sessionRefused)
			if len(refused) > 0 {
				for _, input := range prepared {
					if input.duplicate {
						continue
					}
					if err := cronValidator.Validate(ctx, params.ProjectID, input.event); err != nil {
						return err
					}
				}
				result.RefusedEvents, result.PushCursorEventID = feddb.SummarizeRefusedFederationIngestEvents(params.Events, refused)
				filteredPrepared := make([]preparedFederationIngestEvent, 0, len(prepared))
				filteredFresh := make([]db.RemoteEvent, 0, len(freshEvents))
				result.RequiredEventFeatures = required
				for _, input := range prepared {
					if _, isRefused := refused[input.event.EventUID]; isRefused {
						if input.duplicate {
							result.Duplicates--
						}
						continue
					}
					filteredPrepared = append(filteredPrepared, input)
					if !input.duplicate {
						filteredFresh = append(filteredFresh, input.event)
					}
					feature, featureErr := db.PayloadRequiredFeatures(input.event.Type, string(input.event.Payload))
					if featureErr != nil {
						return featureErr
					}
					if feature != "" {
						result.RequiredEventFeatures = db.MergeEventFeatures(result.RequiredEventFeatures, feature)
					}
				}
				prepared = filteredPrepared
				if len(filteredFresh) > 0 {
					cronValidator = crondb.NewCronReplayValidator(tx, true)
					if err := cronValidator.PrepareEvents(ctx, params.ProjectID, filteredFresh); err != nil {
						return err
					}
				}
			}
			linksAffected := false
			cronAffected := false
			fullReplay := false
			var issueScope []string
			var batchEvents []db.FoldEvent
			seenScope := map[string]struct{}{}
			addScope := func(eventType string, issueUID *string) {
				if db.EventRequiredFeatures(eventType) == db.CronEventFeature {
					cronAffected = true
					return
				}
				uid := db.EventIssueUID(issueUID)
				if uid == "" || strings.HasPrefix(eventType, "project.") {
					fullReplay = true
					return
				}
				if _, ok := seenScope[uid]; !ok {
					seenScope[uid] = struct{}{}
					issueScope = append(issueScope, uid)
				}
			}
			for _, input := range prepared {
				if input.duplicate {
					continue
				}
				inserted, err := s.insertFederationEventTx(
					ctx, tx, params.ProjectID, projectName, input.event, cronValidator,
				)
				if err != nil {
					return err
				}
				if !inserted {
					result.Duplicates++
					continue
				}
				if input.event.Type == "issue.closed" {
					closes = append(closes, db.FoldEvent{UID: input.event.EventUID, IssueUID: db.EventIssueUID(input.event.IssueUID), Actor: input.event.Actor})
				}
				result.Accepted++
				if feddb.FederationEventAffectsLinks(input.event.Type) {
					linksAffected = true
				}
				addScope(input.event.Type, input.event.IssueUID)
				batchEvents = append(batchEvents, feddb.FoldEventFromRemoteEvent(input.event))
				result.InsertedEventUIDs = append(result.InsertedEventUIDs, input.event.EventUID)
				auditEvents, err := s.annotateFederationIngestClaimWorkTx(
					ctx, tx, params.ProjectID, input.event, db.ClaimPrincipal{
						HolderInstanceUID: params.SpokeInstanceUID,
						Holder:            params.BoundActor,
					},
				)
				if err != nil {
					return err
				}
				result.Events = append(result.Events, auditEvents...)
				for _, auditEvent := range auditEvents {
					result.InsertedEventUIDs = append(result.InsertedEventUIDs, auditEvent.UID)
				}
			}
			for _, winner := range repeatedWinners {
				clock, err := feddb.RepeatedImportClock(ctx, tx, winner.issue.UID, db.EventHLCTimestamp{PhysicalMS: winner.event.HLCPhysicalMS, Counter: winner.event.HLCCounter})
				if err != nil {
					return err
				}
				addScope(winner.event.Type, &winner.issue.UID)
				for _, delta := range winner.deltas {
					insert := eventInsert{
						ProjectID: params.ProjectID, ProjectUID: projectUID, ProjectName: projectName,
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
							return err
						}
					}
					// The change replays the pushing home's copy, not the request teammate's work.
					event, err := s.insertEventTx(db.WithoutEventTeammate(ctx), tx, insert)
					if err != nil {
						return nulEventError(err, winner.event, insert)
					}
					if feddb.FederationEventAffectsLinks(delta.Type) {
						linksAffected = true
					}
					batchEvents = append(batchEvents, feddb.FoldEventFromDBEvent(event))
					result.Events = append(result.Events, event)
					result.InsertedEventUIDs = append(result.InsertedEventUIDs, event.UID)
					// The change comes from the pushing spoke, so a claim another
					// holder has on the issue is audited as for any pushed event.
					auditEvents, err := s.annotateFederationIngestClaimWorkTx(ctx, tx, params.ProjectID, db.RemoteEvent{
						EventUID: event.UID, OriginInstanceUID: params.SpokeInstanceUID, ProjectUID: projectUID, ProjectName: projectName,
						IssueUID: insert.IssueUID, RelatedIssueUID: insert.RelatedIssueUID,
						Type: delta.Type, Actor: winner.event.Actor, Payload: delta.Payload,
					}, db.ClaimPrincipal{HolderInstanceUID: params.SpokeInstanceUID, Holder: params.BoundActor})
					if err != nil {
						return err
					}
					result.Events = append(result.Events, auditEvents...)
					for _, auditEvent := range auditEvents {
						result.InsertedEventUIDs = append(result.InsertedEventUIDs, auditEvent.UID)
					}
				}
				result.Accepted++
			}
			if result.Accepted > 0 {
				// The generated claim audit events are never link-bearing, so the
				// accepted batch alone decides whether the binding-group link fold
				// has any work to do.
				switch {
				case fullReplay || (len(issueScope) == 0 && !cronAffected):
					if err := s.materializeFederatedProjectTx(ctx, tx, params.ProjectID, linksAffected, result.InsertedEventUIDs, cronValidator); err != nil {
						return err
					}
				case len(issueScope) == 0 && cronAffected:
					if err := s.materializeCronOnlyTx(ctx, tx, params.ProjectID, cronValidator); err != nil {
						return err
					}
				default:
					if err := s.materializeFederatedProjectScopedTx(ctx, tx, params.ProjectID, federatedMaterializeOptions{
						issueScope:        issueScope,
						batchEvents:       batchEvents,
						reconcileLinks:    linksAffected,
						reconcileCron:     cronAffected,
						acceptedEventUIDs: result.InsertedEventUIDs,
						validator:         cronValidator,
					}); err != nil {
						return err
					}
				}
			}
			if err := db.ImportAdoptionCloses(ctx, tx, history, &result, func(event db.RemoteEvent) (bool, error) {
				return s.insertFederationEventTx(ctx, tx, params.ProjectID, projectName, event, cronValidator)
			}); err != nil {
				return err
			}
			// A chunk whose snapshots were all skipped still advances the adoption.
			// The retry of a consumed baseline has nothing left to advance.
			if result.Accepted > 0 || len(history) > 0 || (repeatedSkipped > 0 && !adoptionState.duplicateOnly) {
				if adoptionState.allowAuthorPreservation || adoptionState.overrideSnapshotAuthors {
					if err := feddb.ApplyAdoptionMappings(ctx, tx, params.ProjectID, params.Events); err != nil {
						return err
					}
				}
				if !adoptionState.shouldDeferMarker {
					err = consumeFederationAdoptionSnapshotAuthorMarker(ctx, tx, params.ProjectID, params.FederationEnrollmentID, params.SpokeInstanceUID)
				} else {
					err = recordFederationAdoptionBaselineProgress(ctx, tx, params.ProjectID, params.FederationEnrollmentID, params.SpokeInstanceUID, adoptionState.nextSourceEventID, adoptionState.endSourceEventID, adoptionState.deferAuthorPreservationGrant)
				}
				if err != nil {
					return err
				}
			}
			generated, err := db.AdvancePushedCloses(ctx, tx, params.ProjectID, closes, federationFoldEventsForIssues, s.materializeNextTx, eventsAfterTx)
			if err != nil {
				return err
			}
			for _, event := range generated {
				result.InsertedEventUIDs = append(result.InsertedEventUIDs, event.UID)
			}
			result.Events = append(result.Events, generated...)
			result.InsertedEventUIDs, result.Events, err = db.RetainFederationEvents(ctx, result.InsertedEventUIDs, result.Events, func(ctx context.Context, ids []string) ([]db.Event, error) {
				return eventsByUIDs(ctx, tx, params.ProjectID, ids)
			})
			if err != nil {
				return err
			}
			if err := feddb.RecordFederationCurrentProjectResets(ctx, tx, result.InsertedEventUIDs, nil); err != nil {
				return err
			}
			result.Resets = resets.Resets
			return nil
		})
	}
	err := run(moveBatch)
	if !moveBatch && errors.Is(err, errNeedsExclusiveOwnershipLock) {
		err = run(true)
	}
	return result, err
}

func (s *Store) insertFederationEventTx(
	ctx context.Context,
	tx *sql.Tx,
	projectID int64,
	projectName string,
	event db.RemoteEvent,
	validator *crondb.CronReplayValidator,
) (bool, error) {
	if err := validator.Validate(ctx, projectID, event); err != nil {
		return false, err
	}
	storedProjectName := event.ProjectName
	if storedProjectName == "" {
		storedProjectName = projectName
	}
	clock := db.EventHLCTimestamp{PhysicalMS: event.HLCPhysicalMS, Counter: event.HLCCounter}
	insert := eventInsert{
		ProjectID: projectID, ProjectUID: event.ProjectUID, ProjectName: storedProjectName,
		IssueUID: event.IssueUID, RelatedIssueUID: event.RelatedIssueUID,
		Type: event.Type, Actor: event.Actor, Payload: string(event.Payload),
		UID: event.EventUID, OriginInstanceUID: event.OriginInstanceUID, HLC: &clock,
		CreatedAt: formatStoredTime(event.CreatedAt), ContentHash: event.ContentHash,
		SkipRelay: db.IsImportedClose(event.Type, event.HLCPhysicalMS),
	}
	if _, err := s.insertEventTx(ctx, tx, insert); err != nil {
		return false, nulEventError(err, event, insert)
	}
	return true, nil
}

// negotiateEmptyFederationIngest answers a push that carries no events. It
// writes nothing, so it uses plain reads outside any transaction: no
// enrollment fence or row lock makes it wait behind a writer. The route has
// already authenticated the caller. It still refuses a peer that lacks the
// event features the project's history requires.
func (s *Store) negotiateEmptyFederationIngest(ctx context.Context, params db.FederationIngestParams) (db.FederationIngestResult, error) {
	projectUID, _, err := requireFederationIngestHub(ctx, s, params.ProjectID, false)
	if err != nil {
		return db.FederationIngestResult{}, err
	}
	required, err := db.ProjectRequiredEventFeatures(ctx, s, projectUID, true)
	if err != nil {
		return db.FederationIngestResult{}, mapSQLError(err, nil)
	}
	if err := db.RequireEventFeatures(params.EventFeatures, required); err != nil {
		return db.FederationIngestResult{}, err
	}
	return db.FederationIngestResult{RequiredEventFeatures: required}, nil
}

// requireFederationIngestHub confirms the project is an enabled hub. A batch
// that writes locks the project and binding rows; an empty batch only reads
// them.
func requireFederationIngestHub(
	ctx context.Context,
	q interface {
		QueryRowContext(context.Context, string, ...any) *sql.Row
	},
	projectID int64,
	lock bool,
) (string, string, error) {
	var projectUID, projectName, role string
	var enabled int
	query := `SELECT p.uid,p.name,fb.role,fb.enabled
FROM projects p JOIN federation_bindings fb ON fb.project_id=p.id
WHERE p.id=$1 AND p.deleted_at IS NULL`
	if lock {
		query += ` FOR UPDATE OF p,fb`
	}
	err := q.QueryRowContext(ctx, query, projectID).
		Scan(&projectUID, &projectName, &role, &enabled)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", db.ErrNotFound
	}
	if err != nil {
		return "", "", mapSQLError(err, nil)
	}
	if role != string(db.FederationRoleHub) || enabled != 1 {
		return "", "", fmt.Errorf("%w: project is not an enabled federation hub",
			db.ErrFederationIngestValidation)
	}
	return projectUID, projectName, nil
}

func federationEventHashByUID(ctx context.Context, tx *sql.Tx, projectUID, eventUID string) (string, error) {
	var hash string
	err := tx.QueryRowContext(ctx, `SELECT content_hash FROM events WHERE uid=$1`, eventUID).Scan(&hash)
	if errors.Is(err, sql.ErrNoRows) {
		if projectUID != "" {
			err = tx.QueryRowContext(ctx,
				`SELECT value FROM meta WHERE key=$1`, db.CronPrunedEventMetadataPrefix+projectUID+"."+eventUID).Scan(&hash)
			if err == nil {
				return hash, nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return "", mapSQLError(err, nil)
			}
		}
		return "", db.ErrNotFound
	}
	if err != nil {
		return "", mapSQLError(err, nil)
	}
	return hash, nil
}

func validateFederationProjectEvent(
	projectUID string,
	spokeInstanceUID string,
	event db.RemoteEvent,
	knownIssueUIDs map[string]struct{},
	allowLocalLifecycle ...bool,
) error {
	if event.ProjectUID != projectUID {
		return fmt.Errorf("%w: event %s targets project %s",
			db.ErrFederationIngestValidation, event.EventUID, event.ProjectUID)
	}
	if event.OriginInstanceUID != spokeInstanceUID {
		return fmt.Errorf("%w: event %s origin mismatch", db.ErrFederationIngestValidation, event.EventUID)
	}
	if event.EventUID == "" || event.HLCPhysicalMS <= 0 || event.HLCCounter < 0 ||
		strings.TrimSpace(event.Actor) == "" {
		return fmt.Errorf("%w: event %s has invalid envelope",
			db.ErrFederationIngestValidation, event.EventUID)
	}
	if strings.HasPrefix(event.Type, "recurrence.") {
		return fmt.Errorf("%w: event type %s unsupported in phase 2",
			db.ErrFederationIngestValidation, event.Type)
	}
	if strings.HasPrefix(event.Type, "cron.") {
		return db.ValidateCronFederationEvent(event)
	}
	payload := db.PayloadMap(event.Payload)
	// Relay lifecycle records audit one instance's local archive/restore.
	// The issue fold never applies them to another node's project catalog.
	// Legacy direct-spoke ingress retains its original strict allowlist.
	if len(allowLocalLifecycle) > 0 && allowLocalLifecycle[0] && (event.Type == "project.removed" || event.Type == "project.restored") {
		if event.IssueUID != nil || event.RelatedIssueUID != nil {
			return db.ErrFederationIngestValidation
		}
		if target, ok := db.StringValue(payload["project_uid"]); ok && target != projectUID {
			return db.ErrFederationIngestValidation
		}
		return nil
	}
	if event.Type == "project.metadata_updated" {
		if payloadProjectUID, ok := db.StringValue(payload["project_uid"]); ok && payloadProjectUID != projectUID {
			return fmt.Errorf("%w: project metadata payload targets %s",
				db.ErrFederationIngestValidation, payloadProjectUID)
		}
		return nil
	}
	issueUID, err := db.RemoteEventIssueUID(event)
	if err != nil {
		return err
	}
	switch event.Type {
	case "issue.created", "issue.snapshot":
		// A creation or snapshot may introduce its issue.
	case "issue.moved", "issue.updated", db.RepeatedImportEventType, "issue.assigned", "issue.unassigned",
		"issue.assignment_renewed", "issue.assignment_expired",
		"issue.priority_set", "issue.priority_cleared", "issue.closed", "issue.close_history", "issue.reopened",
		"issue.soft_deleted", "issue.restored", "issue.commented", "issue.comment_edited",
		"issue.labeled", "issue.unlabeled", "issue.linked", "issue.unlinked",
		"issue.links_changed", "issue.metadata_updated",
		"issue.external_root_bound", "issue.external_root_paused",
		"issue.external_root_resumed", "issue.external_root_unbound",
		"issue.external_comment_resolved", "issue.external_field_conflicted",
		"issue.external_field_resolved":
		if _, ok := knownIssueUIDs[issueUID]; !ok {
			return fmt.Errorf("%w: %s references unknown issue %s",
				db.ErrFederationIngestValidation, event.Type, issueUID)
		}
	default:
		return fmt.Errorf("%w: unsupported event type %s", db.ErrFederationIngestValidation, event.Type)
	}
	deferred, err := payloadDeferredLinkIssueUIDs(event, payload, issueUID)
	if err != nil {
		return err
	}
	references, err := payloadReferencedIssueUIDs(event, payload)
	if err != nil {
		return err
	}
	for _, reference := range references {
		if reference == issueUID {
			continue
		}
		if _, ok := knownIssueUIDs[reference]; ok {
			continue
		}
		if _, ok := deferred[reference]; ok {
			continue
		}
		return fmt.Errorf("%w: event %s references unknown issue %s",
			db.ErrFederationIngestValidation, event.EventUID, reference)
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
func repeatedAdoptionSnapshotIssueTx(ctx context.Context, tx *sql.Tx, projectID int64, event db.RemoteEvent, allowed bool) (*db.Issue, error) {
	if !allowed {
		return nil, nil
	}
	issueUID := db.EventIssueUID(event.IssueUID)
	if issueUID == "" {
		return nil, nil
	}
	if err := feddb.CheckFederationFreshIssueHolder(ctx, tx, projectID, event.Type, issueUID); err != nil {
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
func rejectFreshCreateSnapshotForKnownIssue(
	ctx context.Context,
	tx *sql.Tx,
	projectID int64,
	event db.RemoteEvent,
	knownIssueUIDs map[string]struct{},
) error {
	if event.Type != "issue.created" && event.Type != "issue.snapshot" {
		return nil
	}
	issueUID := db.EventIssueUID(event.IssueUID)
	if err := feddb.CheckFederationFreshIssueHolder(ctx, tx, projectID, event.Type, issueUID); err != nil {
		return err
	}
	if _, ok := knownIssueUIDs[issueUID]; ok {
		return fmt.Errorf("%w: fresh %s targets existing issue %s",
			db.ErrFederationIngestValidation, event.Type, issueUID)
	}
	return nil
}

func payloadReferencedIssueUIDs(
	event db.RemoteEvent,
	payload map[string]jsontext.Value,
) ([]string, error) {
	var references []string
	if event.RelatedIssueUID != nil && *event.RelatedIssueUID != "" {
		references = append(references, *event.RelatedIssueUID)
	}
	for _, key := range []string{"from_uid", "to_uid", "from_issue_uid", "to_issue_uid"} {
		if value, ok := db.StringValue(payload[key]); ok {
			references = append(references, value)
		}
	}
	changed, err := payloadLinksChangedIssueUIDs(event, payload)
	if err != nil {
		return nil, err
	}
	references = append(references, changed...)
	links, err := payloadLinks(event)
	if err != nil {
		return nil, fmt.Errorf("%w: decode links: %v", db.ErrFederationIngestValidation, err)
	}
	for _, link := range links {
		if link.ToIssueUID != "" {
			references = append(references, link.ToIssueUID)
		}
	}
	return references, nil
}

func payloadDeferredLinkIssueUIDs(
	event db.RemoteEvent,
	payload map[string]jsontext.Value,
	primaryIssueUID string,
) (map[string]struct{}, error) {
	deferred := map[string]struct{}{}
	add := func(issueUID string) {
		if issueUID != "" {
			deferred[issueUID] = struct{}{}
		}
	}
	switch event.Type {
	case "issue.commented":
		if target, ok := db.StringValue(payload["reply_to_uid"]); ok && target != "" && event.RelatedIssueUID != nil {
			add(*event.RelatedIssueUID)
		}

	case "issue.created", "issue.snapshot", "issue.moved":
		links, err := payloadLinks(event)
		if err != nil {
			return nil, fmt.Errorf("%w: decode links: %v", db.ErrFederationIngestValidation, err)
		}
		for _, link := range links {
			if err := validateFederationLinkType(link.Type); err != nil {
				return nil, err
			}
			if err := validateFederationLinkPeer(primaryIssueUID, link.ToIssueUID); err != nil {
				return nil, err
			}
			if event.Type == "issue.created" && link.Type == "parent" && link.Incoming {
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
			return nil, fmt.Errorf("%w: %s missing link endpoint uid",
				db.ErrFederationIngestValidation, event.Type)
		}
		linkType, ok := db.StringValue(payload["type"])
		if !ok {
			return nil, fmt.Errorf("%w: %s missing link type", db.ErrFederationIngestValidation, event.Type)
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
				db.ErrFederationIngestValidation, event.Type, primaryIssueUID)
		}
		if event.RelatedIssueUID != nil && *event.RelatedIssueUID != peerUID {
			return nil, fmt.Errorf("%w: %s related issue %s is not the opposite endpoint %s",
				db.ErrFederationIngestValidation, event.Type, *event.RelatedIssueUID, peerUID)
		}
		if err := validateFederationLinkPeer(primaryIssueUID, peerUID); err != nil {
			return nil, err
		}
		if err := feddb.ValidateUnlinkStorageEndpoints(
			event, payload, linkType, primaryIssueUID, fromUID, toUID,
		); err != nil {
			return nil, err
		}
		add(peerUID)
	case "issue.links_changed":
		peers, err := payloadLinksChangedIssueUIDs(event, payload)
		if err != nil {
			return nil, err
		}
		for _, peerUID := range peers {
			add(peerUID)
		}
		if event.RelatedIssueUID != nil {
			if _, ok := deferred[*event.RelatedIssueUID]; !ok {
				return nil, fmt.Errorf("%w: %s related issue %s is not a payload peer",
					db.ErrFederationIngestValidation, event.Type, *event.RelatedIssueUID)
			}
		}
		for peerUID := range deferred {
			if err := validateFederationLinkPeer(primaryIssueUID, peerUID); err != nil {
				return nil, err
			}
		}
	}
	return deferred, nil
}

func payloadLinksChangedIssueUIDs(
	event db.RemoteEvent,
	payload map[string]jsontext.Value,
) ([]string, error) {
	if event.Type != "issue.links_changed" {
		return nil, nil
	}
	var references []string
	for _, key := range []string{"parent_set_uid", "parent_removed_uid"} {
		raw, ok := payload[key]
		if !ok {
			continue
		}
		var issueUID string
		if err := json.Unmarshal(raw, &issueUID); err != nil {
			return nil, fmt.Errorf("%w: %s must be a string: %v",
				db.ErrFederationIngestValidation, key, err)
		}
		references = append(references, issueUID)
	}
	for _, key := range []string{
		"blocks_added_uids", "blocks_removed_uids", "blocked_by_added_uids",
		"blocked_by_removed_uids", "related_added_uids", "related_removed_uids",
	} {
		raw, ok := payload[key]
		if !ok {
			continue
		}
		trimmed := strings.TrimSpace(string(raw))
		if len(trimmed) == 0 || trimmed[0] != '[' {
			return nil, fmt.Errorf("%w: %s must be an array of strings",
				db.ErrFederationIngestValidation, key)
		}
		var issueUIDs []string
		if err := json.Unmarshal(raw, &issueUIDs); err != nil {
			return nil, fmt.Errorf("%w: %s must be an array of strings: %v",
				db.ErrFederationIngestValidation, key, err)
		}
		references = append(references, issueUIDs...)
	}
	return references, nil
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
	canonicalKey string,
	alternateKey string,
) (string, bool, error) {
	canonical, canonicalOK := db.StringValue(payload[canonicalKey])
	alternate, alternateOK := db.StringValue(payload[alternateKey])
	if !canonicalOK && alternateOK {
		return "", false, fmt.Errorf("%w: link endpoint must use %s",
			db.ErrFederationIngestValidation, canonicalKey)
	}
	if canonicalOK && alternateOK && canonical != alternate {
		return "", false, fmt.Errorf("%w: link endpoint uid disagreement",
			db.ErrFederationIngestValidation)
	}
	return canonical, canonicalOK, nil
}

type payloadLink struct {
	Type       string `json:"type"`
	ToIssueUID string `json:"to_issue_uid"`
	Incoming   bool   `json:"incoming"`
}

func payloadLinks(event db.RemoteEvent) ([]payloadLink, error) {
	moved := event.Type == "issue.moved"
	event = db.FederationMoveSnapshotEvent(event)
	if moved && len(event.Payload) == 0 {
		return nil, nil
	}
	var payload struct {
		Links []payloadLink `json:"links"`
	}
	if err := json.Unmarshal(event.Payload, &payload); err != nil {
		return nil, err
	}
	return payload.Links, nil
}

func federationIngestKnownIssueUIDSet(
	ctx context.Context,
	tx *sql.Tx,
	projectID int64,
	events []db.FederationIngestEvent,
) (map[string]struct{}, error) {
	candidates := map[string]struct{}{}
	for _, input := range events {
		if !strings.HasPrefix(input.Event.Type, "issue.") {
			continue
		}
		event := input.Event
		if len(event.Payload) == 0 {
			event.Payload = jsontext.Value(`{}`)
		}
		if uid := db.EventIssueUID(event.IssueUID); uid != "" {
			candidates[uid] = struct{}{}
		}
		refs, err := payloadReferencedIssueUIDs(event, db.PayloadMap(event.Payload))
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

func currentFederatedIssueUIDSet(
	ctx context.Context,
	tx *sql.Tx,
	projectID int64,
	scope ...string,
) (map[string]struct{}, error) {
	output, err := materializedIssueUIDSet(ctx, tx, projectID, scope...)
	if err != nil {
		return nil, err
	}
	query := `SELECT issue_uid FROM events
WHERE project_id=$1 AND issue_uid IS NOT NULL AND type IN ('issue.created','issue.snapshot','issue.moved')`
	args := []any{projectID}
	if len(scope) > 0 {
		query += ` AND issue_uid = ANY($2::text[])`
		args = append(args, scope)
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, mapSQLError(err, nil)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var issueUID string
		if err := rows.Scan(&issueUID); err != nil {
			return nil, mapSQLError(err, nil)
		}
		output[issueUID] = struct{}{}
	}
	return output, mapSQLError(rows.Err(), nil)
}

func materializedIssueUIDSet(
	ctx context.Context,
	tx *sql.Tx,
	projectID int64,
	scope ...string,
) (map[string]struct{}, error) {
	query := `SELECT uid FROM issues WHERE project_id=$1`
	args := []any{projectID}
	if len(scope) > 0 {
		query += ` AND uid = ANY($2::text[])`
		args = append(args, scope)
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, mapSQLError(err, nil)
	}
	defer func() { _ = rows.Close() }()
	output := map[string]struct{}{}
	for rows.Next() {
		var issueUID string
		if err := rows.Scan(&issueUID); err != nil {
			return nil, mapSQLError(err, nil)
		}
		output[issueUID] = struct{}{}
	}
	return output, mapSQLError(rows.Err(), nil)
}

func rememberIngestIssueUIDs(event db.RemoteEvent, known map[string]struct{}) {
	issueUID := db.EventIssueUID(event.IssueUID)
	if issueUID == "" {
		return
	}
	if event.Type == "issue.created" || event.Type == "issue.snapshot" {
		known[issueUID] = struct{}{}
	}
}

// A move uses the destination bearer when it covers both projects, or the
// exact source enrollment authenticated by the transport proof.
func (s *Store) authorizeFederationMoveTx(ctx context.Context, tx *sql.Tx, p db.FederationIngestParams, from, to int64, e db.RemoteEvent) error {
	m := db.PayloadMap(e.Payload)
	fromUID, _ := db.StringValue(m["from_project_uid"])
	toUID, _ := db.StringValue(m["to_project_uid"])
	if p.FederationEnrollmentID == 0 {
		if !db.ProjectAttributionVisible(ctx, fromUID) || !db.ProjectAttributionVisible(ctx, toUID) {
			return db.ErrNotFound
		}
	} else {
		admitted, err := federationEnrollmentByIDTx(ctx, tx, p.FederationEnrollmentID, false)
		if err != nil {
			return err
		}
		if admitted.SpokeInstanceUID != p.SpokeInstanceUID || admitted.Actor != p.BoundActor {
			return db.ErrNotFound
		}
		if err := s.FederationEnrollmentTransactionFence(admitted, to, "push")(ctx, tx); err != nil {
			return err
		}
		if err := s.authorizeFederationAffectedProjectTx(ctx, tx, p, from, fromUID, false); err != nil {
			return err
		}
	}
	if p.BoundActor != "" {
		return s.ProjectAccessTransactionFence(p.BoundActor, []string{fromUID, toUID})(ctx, tx)
	}
	return nil
}

// Fresh events retain their authored envelope, but authorization follows every
// affected issue's current owner. Duplicates already passed this acceptance
// boundary and must not acquire new authority merely to acknowledge a retry.
func (s *Store) authorizeFederationCurrentIssuesTx(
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
			return s.authorizeFederationAffectedProjectTx(ctx, tx, p, projectID, projectUID, reference)
		},
	)
}

// A supplemental project uses the route grant only when that grant covers it.
// An explicit peer link may use its own project actor when the host approves.
func (s *Store) authorizeFederationAffectedProjectTx(ctx context.Context, tx *sql.Tx, p db.FederationIngestParams, projectID int64, projectUID string, reference bool) error {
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
		grant, err = federationEnrollmentByIDTx(ctx, tx, grantID, false)
		if err != nil {
			return err
		}
		if grant.ProjectID != nil && *grant.ProjectID != projectID {
			grantID = p.MoveSourceEnrollmentIDs[projectUID]
			if grantID == 0 {
				return db.ErrFederationMoveSourceUnauthorized
			}
			grant, err = federationEnrollmentByIDTx(ctx, tx, grantID, false)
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
		if err := s.FederationEnrollmentTransactionFence(grant, projectID, "push")(ctx, tx); err != nil {
			if errors.Is(err, db.ErrNotFound) {
				return fmt.Errorf("%w: %w", db.ErrFederationMoveSourceUnauthorized, err)
			}
			return err
		}
	}
	if actor != "" {
		if err := s.ProjectAccessTransactionFence(actor, []string{projectUID})(ctx, tx); err != nil {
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
