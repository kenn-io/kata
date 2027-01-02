package federation

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"uuid"

	"go.kenn.io/kata/internal/activity"
	"go.kenn.io/kata/internal/api"
	clientpkg "go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federationcoord"
	"go.kenn.io/kata/internal/federationsigning"
	"go.kenn.io/kata/internal/httpurl"
	"go.kenn.io/kata/internal/lazyre"
)

const federationPollLimit = 1000

var (
	pendingClaimRetryPageLimit = federationPollLimit
	federationPushPageLimit    = federationPollLimit
)

// SetPushPageLimitForTest overrides the federation push page size for the
// duration of t and restores the previous value on cleanup.
func SetPushPageLimitForTest(t interface{ Cleanup(func()) }, limit int) {
	prev := federationPushPageLimit
	federationPushPageLimit = limit
	t.Cleanup(func() { federationPushPageLimit = prev })
}

// Keep spoke push requests below Huma's default 1 MiB mutation body cap so
// large baseline snapshots are split before the hub rejects them at transport.
const maxFederationPushIngestBodyBytes = 768 << 10

// A single snapshot can still exceed the proxy-safe soft cap, so keep that
// unsplittable event under the hub's configured federation ingest cap.
const maxFederationHubIngestBodyBytes = 64 << 20

// defaultFederationClientTimeout is the per-request budget for federation sync
// calls. These are bulk operations rather than interactive ones: a push ingests
// a whole batch and a poll can return federationPollLimit events, and the hub's
// per-request work grows with the size of the federated data rather than with
// the request. A budget sized for interactive calls turns a hub that is merely
// slow into a permanently stuck spoke, because every attempt is cancelled at the
// same point and retried from the start. KATA_HTTP_TIMEOUT overrides this.
const defaultFederationClientTimeout = 60 * time.Second

// ErrFederationResetRequired reports a hub that still requires reset after the
// spoke refreshed federation metadata and replayed from the new horizon.
var ErrFederationResetRequired = errors.New("federation reset required")

// ErrRelayEnrollmentPending defers transport until negotiated local setup has
// activated the retained candidate enrollment credential.
var ErrRelayEnrollmentPending = errors.New("relay enrollment pending")

// ErrProviderAuthorizationPending defers transport while a provider-managed
// credential is awaiting approval or re-authorization.
var ErrProviderAuthorizationPending = errors.New("federation provider authorization pending")

// ErrFederationResetBlockedByPendingPush reports that a spoke cannot safely
// reset because it still has local-origin events that the hub has not accepted.
var ErrFederationResetBlockedByPendingPush = db.ErrFederationResetBlockedByPendingPush

// ErrFederationPushQuarantined reports that changes the hub refused wait for
// explicit operator action. Other changes may have been delivered.
var ErrFederationPushQuarantined = db.ErrFederationPushQuarantined

var errFederationPushAwaitsHubUpgrade = errors.New("pending edits wait for the hub to upgrade")

var errFederationPushUnsupportedEventFeatures = errors.New("pending edits require unsupported event features; upgrade the federation peer")

// ErrFederationResetBlockedByQuarantine reports that reset is blocked by an
// unresolved poisoned federation batch.
var ErrFederationResetBlockedByQuarantine = db.ErrFederationResetBlockedByQuarantine

// ErrFederationAdoptionBaselineTooLarge reports an adoption snapshot baseline
// that cannot be split without a chunked-baseline protocol and is too large for
// the hub transport cap.
var ErrFederationAdoptionBaselineTooLarge = errors.New("federation adoption snapshot baseline exceeds hub ingest body limit")

var errFederationRunnerLeaseInvalid = errors.New("federation runner lease invalid")

// SyncFederationOnce pulls one spoke binding from its configured hub.
func SyncFederationOnce(
	ctx context.Context,
	store db.Storage,
	binding db.FederationBinding,
	creds config.FederationCredential,
	credentialStores ...config.FederationCredentialStore,
) error {
	return SyncFederationOnceWithPulledEvents(ctx, store, binding, creds, clientOptsWithDefault(clientpkg.Opts{}), nil, credentialStores...)
}

// SyncFederationOnceWithPulledEvents is SyncFederationOnce with a post-commit
// callback for freshly inserted hub-origin events and local materialization
// reset controls. The daemon publishes resets without hooks and fans ordinary
// pulled events out to SSE subscribers and hooks.
func SyncFederationOnceWithPulledEvents(
	ctx context.Context,
	store db.Storage,
	binding db.FederationBinding,
	creds config.FederationCredential,
	opts clientpkg.Opts,
	onPulledEvents func(projectID int64, events []db.Event),
	credentialStores ...config.FederationCredentialStore,
) error {
	return syncFederationOnceWithPulledEvents(ctx, store, binding, creds, opts, true, onPulledEvents, credentialStores...)
}

// SyncFederationPullOnlyOnce performs one synchronous pull without changing
// the binding's configured push capability. Reset safety still checks and
// retains local work that the hub has not acknowledged.
func SyncFederationPullOnlyOnce(
	ctx context.Context,
	store db.Storage,
	binding db.FederationBinding,
	creds config.FederationCredential,
	credentialStores ...config.FederationCredentialStore,
) error {
	return SyncFederationPullOnlyOnceWithPulledEvents(
		ctx, store, binding, creds, clientOptsWithDefault(clientpkg.Opts{}), nil, credentialStores...,
	)
}

// SyncFederationPullOnlyOnceWithPulledEvents is the pull-only form of
// SyncFederationOnceWithPulledEvents for direct spoke bindings.
func SyncFederationPullOnlyOnceWithPulledEvents(
	ctx context.Context,
	store db.Storage,
	binding db.FederationBinding,
	creds config.FederationCredential,
	opts clientpkg.Opts,
	onPulledEvents func(projectID int64, events []db.Event),
	credentialStores ...config.FederationCredentialStore,
) error {
	if binding.RelayConfig != nil {
		return errors.New("pull-only federation sync is not supported for relay bindings")
	}
	return syncFederationOnceWithPulledEvents(ctx, store, binding, creds, opts, false, onPulledEvents, credentialStores...)
}

func syncFederationOnceWithPulledEvents(
	ctx context.Context,
	store db.Storage,
	binding db.FederationBinding,
	creds config.FederationCredential,
	opts clientpkg.Opts,
	allowPush bool,
	onPulledEvents func(projectID int64, events []db.Event),
	credentialStores ...config.FederationCredentialStore,
) error {
	finish, err := federationcoord.BeginSync(
		ctx,
		federationcoord.Key(store.InstanceUID(), binding.ProjectID),
		store,
		binding.ProjectID,
	)
	if err != nil {
		return fmt.Errorf("coordinate federation sync: %w", err)
	}
	defer finish()
	// The caller read the binding before waiting for this turn. An intent
	// change can turn push on meanwhile, and a read-only copy would reset
	// the project without checking for local changes.
	current, err := store.FederationBindingByProject(ctx, binding.ProjectID)
	if err != nil {
		return fmt.Errorf("reload federation binding after waiting to sync: %w", err)
	}
	if !current.Enabled || current.Role != binding.Role || current.HubProjectUID != binding.HubProjectUID ||
		current.HubProjectID != binding.HubProjectID || (current.RelayConfig == nil) != (binding.RelayConfig == nil) {
		return errors.New("federation binding changed while waiting to sync")
	}
	binding = current
	for {
		pushThisTurn := allowPush && binding.PushEnabled
		remaining, _, err := syncFederationOnceWithFence(ctx, store, binding, creds, pushThisTurn, opts, onPulledEvents, nil, credentialStores...)
		if err != nil || !remaining {
			return err
		}
		// A turn can change the stored binding, for example by clearing a
		// recorded upstream revocation. The next turn must start from that
		// state, as the runner does, or it retries the change against a
		// configuration that no longer exists.
		binding, err = store.FederationBindingByProject(ctx, binding.ProjectID)
		if err != nil {
			return fmt.Errorf("reload federation binding between sync turns: %w", err)
		}
	}
}

// syncFederationOnceWithFence runs one sync turn. It reports remaining when a
// relay stream stopped at its turn budget with deliveries still pending, so
// the caller schedules another turn promptly instead of waiting an interval.
// It reports pushed when the turn delivered its pending events to the hub,
// even if the pull after the push failed.
// pushThisTurn controls whether this invocation may push; binding.PushEnabled
// remains the durable write capability used to guard destructive resets.
func syncFederationOnceWithFence(
	ctx context.Context,
	store db.Storage,
	binding db.FederationBinding,
	creds config.FederationCredential,
	pushThisTurn bool,
	opts clientpkg.Opts,
	onPulledEvents func(projectID int64, events []db.Event),
	validateLease func(context.Context) error,
	credentialStores ...config.FederationCredentialStore,
) (bool, bool, error) {
	if creds.RelayEnrollmentPending {
		return false, false, ErrRelayEnrollmentPending
	}
	if creds.ProviderAuthorizationPending() {
		return false, false, ErrProviderAuthorizationPending
	}
	if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
		return false, false, err
	}
	hubURL := creds.HubURL
	if hubURL == "" {
		hubURL = binding.HubURL
	}
	hubProjectID := creds.HubProjectID
	if hubProjectID == 0 {
		hubProjectID = binding.HubProjectID
	}
	if pushThisTurn {
		if err := store.RecordFederationSyncPushStarted(ctx, binding.ProjectID, time.Now().UTC()); err != nil {
			return false, false, err
		}
	} else if binding.RelayConfig != nil {
		if err := store.RecordFederationSyncPullStarted(ctx, binding.ProjectID, time.Now().UTC()); err != nil {
			return false, false, err
		}
	}
	client, err := NewClient(ctx, hubURL, creds.Token, clientOptsForCredential(opts, creds))
	if err != nil {
		if !pushThisTurn && binding.RelayConfig == nil {
			_, startedAt, startErr := startFederationPull(ctx, store, binding.ProjectID)
			if startErr != nil {
				return false, false, errors.Join(err, startErr)
			}
			at := time.Now().UTC()
			if at.Before(startedAt) {
				at = startedAt
			}
			return false, false, recordFederationSyncErrorAt(ctx, store, binding.ProjectID, err, at)
		}
		return false, false, recordFederationSyncError(ctx, store, binding.ProjectID, err)
	}
	if binding.RelayConfig != nil {
		turn := &relaySyncTurn{}
		if err := syncRelayBinding(ctx, store, binding, hubProjectID, client, onPulledEvents, validateLease, turn); err != nil {
			if leaseErr := validateFederationRunnerLease(ctx, validateLease); leaseErr != nil {
				return false, false, leaseErr
			}
			err = recordRelayUpstreamRejection(ctx, store, binding, err)
			return false, false, recordFederationSyncError(ctx, store, binding.ProjectID, err)
		}
		return turn.remaining, true, nil
	}
	credentials := config.FederationCredentialStore(config.DefaultFederationCredentialStore())
	if len(credentialStores) > 0 && credentialStores[0] != nil {
		credentials = credentialStores[0]
	}
	pushed, err := syncDirectSpoke(ctx, store, binding, pushThisTurn, hubProjectID, client, onPulledEvents, validateLease, credentials, opts)
	return false, pushed, err
}

type directPushFlight struct {
	done         chan struct{}
	progress     chan struct{}
	waiterJoined chan struct{}
	cursor       int64
	ackedIDs     map[int64]struct{}
	// outOfOrder is set when this push can deliver an event while an earlier
	// one still waits. It says why that one waits.
	outOfOrder error
	err        error
}

func (f *directPushFlight) deliverOutOfOrder(reason error) {
	directPushFlightsMu.Lock()
	f.outOfOrder = reason
	directPushFlightsMu.Unlock()
}

// resultLocked is the answer for a waiter whose event the hub has. Everything
// before the event arrived too, unless the cursor stays behind it.
func (f *directPushFlight) resultLocked(through int64) error {
	if f.cursor < through {
		return f.outOfOrder
	}
	return nil
}

func (f *directPushFlight) satisfiedLocked(through int64) bool {
	if through <= 0 {
		return false
	}
	if f.cursor >= through {
		return true
	}
	_, ok := f.ackedIDs[through]
	return ok
}

func (f *directPushFlight) notifyProgress(cursor int64) {
	f.notifyAcked(cursor, nil)
}

func (f *directPushFlight) notifyAcked(cursor int64, eventIDs []int64) {
	if f == nil {
		return
	}
	directPushFlightsMu.Lock()
	woke := false
	if cursor > f.cursor {
		f.cursor = cursor
		for id := range f.ackedIDs {
			if id <= f.cursor {
				delete(f.ackedIDs, id)
			}
		}
		woke = true
	}
	for _, id := range eventIDs {
		if id <= f.cursor {
			continue
		}
		if f.ackedIDs == nil {
			f.ackedIDs = make(map[int64]struct{})
		}
		if _, exists := f.ackedIDs[id]; !exists {
			f.ackedIDs[id] = struct{}{}
			woke = true
		}
	}
	if woke {
		close(f.progress)
		f.progress = make(chan struct{})
	}
	directPushFlightsMu.Unlock()
}

var (
	directPushFlightsMu sync.Mutex
	directPushFlights   = map[string]*directPushFlight{}
)

// WaitDirectPushWaiterForTest blocks until a second caller joins the active
// direct push flight for (instanceUID, projectID), or ctx is canceled.
func WaitDirectPushWaiterForTest(ctx context.Context, instanceUID string, projectID int64) error {
	key := federationcoord.Key(instanceUID, projectID)
	directPushFlightsMu.Lock()
	flight := directPushFlights[key]
	directPushFlightsMu.Unlock()
	if flight == nil {
		return errors.New("no active direct push flight")
	}
	select {
	case <-flight.waiterJoined:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// acquireDirectPushFlight serializes direct spoke pushes for one project inside
// this daemon process so an interactive claim push joins an in-flight
// background push instead of sending duplicate events:ingest batches.
// It returns (flight, finish, true, nil) when this caller owns the active push
// flight, or (nil, nil, false, err) when a coalesced flight already satisfied
// or resolved it. Targeted waiters (through > 0) wake as soon as the leader's
// cursor reaches through, without waiting for later pages of a background drain.
func acquireDirectPushFlight(
	ctx context.Context,
	store db.Storage,
	binding *db.FederationBinding,
	through int64,
) (*directPushFlight, func(error), bool, error) {
	key := federationcoord.Key(store.InstanceUID(), binding.ProjectID)
	for {
		directPushFlightsMu.Lock()
		inFlight := directPushFlights[key]
		if inFlight == nil {
			flight := &directPushFlight{
				done:         make(chan struct{}),
				progress:     make(chan struct{}),
				waiterJoined: make(chan struct{}, 1),
				cursor:       binding.PushCursorEventID,
			}
			directPushFlights[key] = flight
			directPushFlightsMu.Unlock()
			finish := func(err error) {
				flight.err = err
				directPushFlightsMu.Lock()
				if directPushFlights[key] == flight {
					delete(directPushFlights, key)
				}
				directPushFlightsMu.Unlock()
				close(flight.done)
			}
			current, err := store.FederationBindingByProject(ctx, binding.ProjectID)
			if err != nil {
				if errors.Is(err, db.ErrNotFound) {
					finish(nil)
					return nil, nil, false, nil
				}
				finish(err)
				return nil, nil, false, err
			}
			if current.PushCursorEventID > binding.PushCursorEventID {
				binding.PushCursorEventID = current.PushCursorEventID
				flight.notifyProgress(binding.PushCursorEventID)
			}
			if !current.Enabled || !current.PushEnabled {
				finish(nil)
				return nil, nil, false, nil
			}
			if through > 0 && binding.PushCursorEventID >= through {
				finish(nil)
				return nil, nil, false, nil
			}
			return flight, finish, true, nil
		}
		if inFlight.satisfiedLocked(through) {
			cursor, result := inFlight.cursor, inFlight.resultLocked(through)
			directPushFlightsMu.Unlock()
			if cursor > binding.PushCursorEventID {
				binding.PushCursorEventID = cursor
			}
			return nil, nil, false, result
		}
		progressCh := inFlight.progress
		select {
		case inFlight.waiterJoined <- struct{}{}:
		default:
		}
		directPushFlightsMu.Unlock()

		var done bool
		if through > 0 {
			select {
			case <-inFlight.done:
				done = true
			case <-progressCh:
			case <-ctx.Done():
				return nil, nil, false, ctx.Err()
			}
		} else {
			select {
			case <-inFlight.done:
				done = true
			case <-ctx.Done():
				return nil, nil, false, ctx.Err()
			}
		}
		if !done {
			directPushFlightsMu.Lock()
			reached := inFlight.satisfiedLocked(through)
			cursor, result := inFlight.cursor, inFlight.resultLocked(through)
			directPushFlightsMu.Unlock()
			if reached {
				if cursor > binding.PushCursorEventID {
					binding.PushCursorEventID = cursor
				}
				return nil, nil, false, result
			}
			continue
		}
		current, err := store.FederationBindingByProject(ctx, binding.ProjectID)
		if err != nil {
			if errors.Is(err, db.ErrNotFound) {
				return nil, nil, false, nil
			}
			return nil, nil, false, err
		}
		if current.PushCursorEventID > binding.PushCursorEventID {
			binding.PushCursorEventID = current.PushCursorEventID
		}
		if !current.Enabled || !current.PushEnabled {
			return nil, nil, false, nil
		}
		if through > 0 && binding.PushCursorEventID >= through {
			return nil, nil, false, nil
		}
		if inFlight.err != nil &&
			!errors.Is(inFlight.err, context.Canceled) &&
			!errors.Is(inFlight.err, context.DeadlineExceeded) &&
			!errors.Is(inFlight.err, errFederationRunnerLeaseInvalid) {
			return nil, nil, false, inFlight.err
		}
	}
}

// pushDirectSpoke sends one direct spoke's pending events. When the hub refuses
// a batch because of what an event says, it divides the batch by task,
// quarantines each task the hub refuses, and delivers the rest.
func pushDirectSpoke(
	ctx context.Context,
	store db.Storage,
	binding *db.FederationBinding,
	hubProjectID int64,
	client *Client,
	onPulledEvents func(projectID int64, events []db.Event),
	validateLease func(context.Context) error,
	credentials config.FederationCredentialStore,
	opts clientpkg.Opts,
) (retErr error) {
	opts.FederationCertificate = client.certificate
	if binding.PushEnabled {
		through := db.FederationPushThrough(ctx)
		flight, finishFlight, acquired, err := acquireDirectPushFlight(ctx, store, binding, through)
		if err != nil || !acquired || flight == nil || finishFlight == nil {
			return err
		}
		defer func() { finishFlight(retErr) }()

		retryBatchSize := 0
		singleRunRetry := false
		scanCursor := binding.PushCursorEventID
		baselineOpen := false
		stoppedEarly := false
		hasRefused := false
		var refusedEvents []api.FederationIngestRefusedEvent
		refusedDeps := db.NewFederationRefusedDependencies()
		refusedComments := newSpokeRefusedCommentChecker(store, client.baseURL)
		holds, err := loadFederationPushHolds(ctx, store, *binding)
		if err != nil {
			return recordFederationSyncError(ctx, store, binding.ProjectID, err)
		}
		// A push can end early for another reason while a move waits. The caller
		// still has to learn of the move, so it can push the old projects.
		defer func() {
			if retErr != nil && holds.move != nil && !errors.Is(retErr, holds.move) {
				retErr = recordFederationSyncError(ctx, store, binding.ProjectID, errors.Join(retErr, holds.move))
			}
		}()
		if holds.baseline {
			return recordFederationSyncError(ctx, store, binding.ProjectID, ErrFederationPushQuarantined)
		}
		if holds.active() {
			flight.deliverOutOfOrder(ErrFederationPushQuarantined)
		}
		heldErr := ErrFederationPushQuarantined
		splitRequests := 0
	pushLoop:
		for {
			if through > 0 && scanCursor >= through && !baselineOpen {
				stoppedEarly = true
				break
			}
			pending, err := store.PendingFederationPushEvents(
				ctx, binding.ProjectID, store.InstanceUID(), scanCursor, federationPushPageLimit)
			if err != nil {
				return recordFederationSyncError(ctx, store, binding.ProjectID, err)
			}
			if len(pending) == 0 {
				break
			}
			kept, err := keepFederationCommentDependentsLocal(ctx, store, binding, pending, validateLease)
			if err != nil {
				if errors.Is(err, errFederationRunnerLeaseInvalid) {
					return err
				}
				return recordFederationSyncError(ctx, store, binding.ProjectID, err)
			}
			if kept {
				scanCursor = max(scanCursor, binding.PushCursorEventID)
				continue pushLoop
			}
			scannedThrough := pending[len(pending)-1].ID
			if holds.active() {
				// An adoption baseline is one unit that replaces the project's
				// history on the hub. It waits until nothing is held.
				if hasFederationSnapshot(pending) {
					break
				}
				pending = holds.sendable(pending)
			}
			// parts is the rest of a refused batch, divided by task.
			var parts []pushPart
			for len(pending) > 0 {
				if through > 0 && scanCursor >= through && !baselineOpen {
					stoppedEarly = true
					break pushLoop
				}
				submittable := pending
				var deferred []db.Event
				if hasRefused {
					submittable, deferred, err = filterFederationPushPendingDependents(ctx, pending, refusedDeps, refusedComments)
					if err != nil {
						return recordFederationSyncError(ctx, store, binding.ProjectID, err)
					}
					if len(submittable) == 0 {
						pageEndID := pending[len(pending)-1].ID
						if err := commitFederationPushDeferredDependencies(ctx, deferred, pageEndID, refusedComments, refusedDeps); err != nil {
							return recordFederationSyncError(ctx, store, binding.ProjectID, err)
						}
						scanCursor = max(scanCursor, pageEndID)
						break
					}
				}
				var batch []db.Event
				var part pushPart
				var adoptionBaseline string
				var adoptionBaselineEndEventID int64
				splitting := false
				if len(parts) > 0 {
					splitting = true
					part, parts = nextPushPart(parts[0], parts[1:])
					if batch = part.events(submittable); len(batch) == 0 {
						continue
					}
					if splitRequests == maxFederationPushSplitRequests {
						return recordFederationSyncError(ctx, store, binding.ProjectID, errFederationPushSplitLimit())
					}
					splitRequests++
				} else {
					segment := federationContiguousBaselinePrefix(submittable)
					batchInput := federationRetryBatchInput(segment, binding.Actor, retryBatchSize, singleRunRetry)
					batch, adoptionBaseline, adoptionBaselineEndEventID, err = federationPushIngestBatch(segment, batchInput, through)
					if err != nil {
						return recordFederationSyncError(ctx, store, binding.ProjectID, err)
					}
					if len(batch) == 0 {
						stoppedEarly = true
						break pushLoop
					}
				}
				sourceTokens, err := federationMoveSourceTokens(ctx, store, credentials, *binding, client.baseURL, batch, opts)
				if err != nil {
					return recordFederationSyncError(ctx, store, binding.ProjectID, err)
				}
				ack, err := client.IngestProjectEventsWithOptions(ctx, hubProjectID,
					federationIngestEnvelopes(batch), IngestProjectEventsOptions{
						MoveSourceTokens:           sourceTokens,
						AdoptionBaseline:           adoptionBaseline,
						AdoptionBaselineEndEventID: adoptionBaselineEndEventID,
						PartialNotEnrolled:         adoptionBaseline == "",
					})
				// The next leader may have delivered this batch while the hub's
				// answer was on its way here.
				if leaseErr := validateFederationRunnerLease(ctx, validateLease); leaseErr != nil {
					return leaseErr
				}
				if err != nil {
					var statusErr *HubStatusError
					if errors.As(err, &statusErr) && statusErr.StatusCode == http.StatusBadRequest {
						runRefused := federationRunActorRefused(statusErr.Body)
						if runRefused && len(batch) > 1 {
							singleRunRetry = true
							continue pushLoop
						}
						refused := formerActorRefusedEvent(statusErr.Body, batch, binding.Actor)
						dependent := missingPrimaryRefusedEvent(statusErr.Body, batch)
						if dependent == nil {
							dependent = missingDefinitionRefusedEvent(statusErr.Body, batch, binding.Actor)
						}
						if dependent == nil && runRefused && batch[0].Type == "cron.run.observed" {
							dependent = &batch[0]
						}
						if refused != nil || dependent != nil {
							kept, keepErr := keepFederationRefusedLocal(ctx, store, binding, refused, dependent)
							if keepErr != nil {
								return recordFederationSyncError(ctx, store, binding.ProjectID, keepErr)
							}
							if kept {
								retryBatchSize = 1
								scanCursor = max(scanCursor, binding.PushCursorEventID)
								continue pushLoop
							}
						}
					}
					if statusErr != nil && isMoveNotReady(statusErr, batch) {
						early, divided, divideErr := divideAtMoves(ctx, store, batch)
						if divideErr != nil {
							return recordFederationSyncError(ctx, store, binding.ProjectID, errors.Join(err, divideErr))
						}
						parts = append(divided, parts...)
						if len(early) > 0 {
							holds.move = &moveWaitsError{err: err}
							holds.hold(early)
							pending = holds.sendable(withoutPushEvents(pending, pushEventUIDs(early)))
						}
						flight.deliverOutOfOrder(&moveWaitsError{err: err})
						continue
					}
					if statusErr != nil && isPoisonedFederationPushError(err) {
						aboutContent := isFederationContentRefusal(statusErr.Body) && !hasFederationSnapshot(batch)
						// A project that cannot hold more has no use for
						// finding out which other task the hub refuses.
						if (aboutContent || !holds.projectWide) && holds.rows >= maxActiveFederationPushQuarantines {
							return recordFederationSyncError(ctx, store, binding.ProjectID, errFederationPushHoldLimit())
						}
						if aboutContent {
							if groups := groupFederationPushEvents(batch); len(groups) > 1 {
								flight.deliverOutOfOrder(ErrFederationPushQuarantined)
								first, second := splitPushGroups(groups)
								parts = append([]pushPart{first, second}, parts...)
								continue
							}
						}
						if aboutContent || !holds.projectWide {
							if qErr := recordFederationPushQuarantine(ctx, store, binding.ProjectID, batch, err); qErr != nil {
								return recordFederationSyncError(ctx, store, binding.ProjectID, errors.Join(err, qErr))
							}
						}
						err = fmt.Errorf("%w: %w", ErrFederationPushQuarantined, err)
						if aboutContent {
							flight.deliverOutOfOrder(ErrFederationPushQuarantined)
							holds.add(batch, statusErr.Body)
							heldErr = err
							pending = holds.sendable(withoutPushEvents(pending, pushEventUIDs(batch)))
							continue
						}
					}
					if statusErr != nil && isFederationSchemaRefusal(statusErr) {
						err = fmt.Errorf("%w: %w", errFederationPushAwaitsHubUpgrade, err)
					} else if statusErr != nil && isFederationEventFeatureRefusal(statusErr) {
						err = fmt.Errorf("%w: %w", errFederationPushUnsupportedEventFeatures, err)
					}
					return recordFederationSyncError(ctx, store, binding.ProjectID, err)
				}
				baselineOpen = adoptionBaseline == api.FederationAdoptionBaselineOpen
				lastSubmittedEventID := batch[len(batch)-1].ID
				if part.first && len(parts) > 0 {
					parts[0].refused = true
				}
				if len(ack.RefusedEvents) > 0 || hasRefused || splitting || holds.active() {
					if adoptionBaseline != "" {
						return recordFederationSyncError(ctx, store, binding.ProjectID,
							errors.New("federation push returned partial refusal for adoption baseline"))
					}
					var acceptedUIDs []string
					nextScanCursor := lastSubmittedEventID
					if len(ack.RefusedEvents) > 0 {
						acceptedUIDs, err = validateFederationIngestRefusedEvents(batch, ack.RefusedEvents, ack.PushCursorEventID)
						if err != nil {
							return recordFederationSyncError(ctx, store, binding.ProjectID, err)
						}
						hasRefused = true
						refusedEvents = append(refusedEvents, ack.RefusedEvents...)
						refusedComments.recordAccepted(batch, acceptedUIDs)
						if err := recordFederationPushRefusedDependencies(
							ctx, batch, ack.RefusedEvents, refusedComments, refusedDeps,
						); err != nil {
							return recordFederationSyncError(ctx, store, binding.ProjectID, err)
						}
					} else {
						if ack.PushCursorEventID < batch[0].ID {
							return recordFederationSyncError(ctx, store, binding.ProjectID,
								errors.New("federation push cursor did not advance"))
						}
						if ack.PushCursorEventID > lastSubmittedEventID {
							return recordFederationSyncError(ctx, store, binding.ProjectID,
								errors.New("federation push cursor advanced beyond submitted batch"))
						}
						acceptedUIDs = make([]string, 0, len(batch))
						for _, ev := range batch {
							if ev.ID <= ack.PushCursorEventID {
								acceptedUIDs = append(acceptedUIDs, ev.UID)
							}
						}
						refusedComments.recordAccepted(batch, acceptedUIDs)
						nextScanCursor = ack.PushCursorEventID
					}
					if len(deferred) > 0 && !splitting {
						if err := commitFederationPushDeferredDependencies(ctx, deferred, nextScanCursor, refusedComments, refusedDeps); err != nil {
							return recordFederationSyncError(ctx, store, binding.ProjectID, err)
						}
					}
					if len(acceptedUIDs) > 0 {
						if err := federationFailpoint("before_spoke_push_cursor_advance"); err != nil {
							return recordFederationSyncError(ctx, store, binding.ProjectID, err)
						}
						if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
							return err
						}
						if err := store.AcknowledgeFederationPushEvents(ctx, binding.ProjectID, acceptedUIDs); err != nil {
							return recordFederationSyncError(ctx, store, binding.ProjectID, err)
						}
						if err := reloadFederationPushCursor(ctx, store, binding); err != nil {
							return recordFederationSyncError(ctx, store, binding.ProjectID, err)
						}
						acceptedSet := make(map[string]struct{}, len(acceptedUIDs))
						for _, uid := range acceptedUIDs {
							acceptedSet[uid] = struct{}{}
						}
						acceptedIDs := make([]int64, 0, len(acceptedUIDs))
						for _, ev := range batch {
							if _, ok := acceptedSet[ev.UID]; ok {
								acceptedIDs = append(acceptedIDs, ev.ID)
							}
						}
						flight.notifyAcked(binding.PushCursorEventID, acceptedIDs)
					}
					singleRunRetry = false
					if retryBatchSize > 0 && batch[0].Actor != binding.Actor {
						retryBatchSize = min(retryBatchSize*2, federationPollLimit)
					}
					if splitting {
						// Other tasks' events lie between these, so the scan
						// stays before them until every part is done.
						sent := slices.DeleteFunc(batch, func(ev db.Event) bool { return ev.ID > nextScanCursor })
						pending = withoutPushEvents(pending, pushEventUIDs(sent))
						continue
					}
					scanCursor = max(scanCursor, nextScanCursor)
					pending = pendingFederationEventsAfterCursor(pending, nextScanCursor)
					continue
				}
				if ack.PushCursorEventID <= binding.PushCursorEventID {
					return recordFederationSyncError(ctx, store, binding.ProjectID,
						errors.New("federation push cursor did not advance"))
				}
				if ack.PushCursorEventID > lastSubmittedEventID {
					return recordFederationSyncError(ctx, store, binding.ProjectID,
						errors.New("federation push cursor advanced beyond submitted batch"))
				}
				if err := federationFailpoint("before_spoke_push_cursor_advance"); err != nil {
					return recordFederationSyncError(ctx, store, binding.ProjectID, err)
				}
				if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
					return err
				}
				// The hub already held some of these issues and stored no
				// snapshot for them. Those snapshots go, and the project is
				// rebuilt, in the same transaction that moves the cursor.
				ackCtx, resets := db.WithFederationMoveResetCapture(ctx)
				if err := store.AcknowledgeFederationPush(ackCtx, binding.ProjectID, ack.PushCursorEventID, ack.SupersededEventUIDs); err != nil {
					// A push that waits for the hub's history is finished by the
					// next pull and the push after it. The reason is recorded
					// like any other, so a wait that does not end is visible in
					// the federation status.
					return recordFederationSyncError(ctx, store, binding.ProjectID, err)
				}
				// The rebuild changed rows without a pulled event. Open clients
				// reload on the committed reset.
				if onPulledEvents != nil {
					for _, reset := range resets.Resets {
						onPulledEvents(reset.ProjectID, []db.Event{{ID: reset.EventID, ProjectID: reset.ProjectID, Type: db.ProjectScopeResetEventType}})
					}
				}
				binding.PushCursorEventID = ack.PushCursorEventID
				flight.notifyProgress(binding.PushCursorEventID)
				scanCursor = max(scanCursor, ack.PushCursorEventID)
				refusedComments.recordAcceptedThrough(batch, ack.PushCursorEventID)
				singleRunRetry = false
				if retryBatchSize > 0 && batch[0].Actor != binding.Actor {
					retryBatchSize = min(retryBatchSize*2, federationPollLimit)
				}
				pending = pendingFederationEventsAfterCursor(pending, ack.PushCursorEventID)
			}
			scanCursor = max(scanCursor, scannedThrough)
		}
		var waiting []error
		if len(refusedEvents) > 0 {
			waiting = append(waiting, federationPartialRefusalError(hubProjectID, refusedEvents))
		}
		if holds.rows > 0 {
			waiting = append(waiting, heldErr)
		}
		if holds.move != nil {
			waiting = append(waiting, holds.move)
		}
		if len(waiting) > 0 {
			return recordFederationSyncError(ctx, store, binding.ProjectID, errors.Join(waiting...))
		}
		if stoppedEarly {
			return nil
		}
		if err := store.RecordFederationSyncPushSuccess(ctx, binding.ProjectID, time.Now().UTC()); err != nil {
			return err
		}
	}
	return nil
}

// PushDirectSpoke drains pending direct-spoke events without requiring pull authority.
// The caller holds shared federation coordination for the complete operation.
func PushDirectSpoke(ctx context.Context, store db.Storage, binding db.FederationBinding, hubProjectID int64, client *Client) error {
	return pushDirectSpoke(ctx, store, &binding, hubProjectID, client, nil, nil, config.DefaultFederationCredentialStore(), clientpkg.Opts{})
}

// CredentialHTTPClient builds a bearer-pinned, signing-aware HTTP client for
// the hub a stored credential targets.
func CredentialHTTPClient(ctx context.Context, credential config.FederationCredential) (*http.Client, error) {
	client, err := NewClient(ctx, credential.HubURL, credential.Token, clientpkg.Opts{AllowInsecure: credential.AllowInsecure, FederationSigning: credential.Signing, FederationCertificate: credential.Certificate})
	if err != nil {
		return nil, err
	}
	return client.client, nil
}

// DirectSpokePushPending returns the daemon hook that drains a direct spoke's
// pending events to its hub with the stored credential. Supplemental proofs and
// move sources use the given credential store, or the default one.
func DirectSpokePushPending(store db.Storage, onPulledEvents func(int64, []db.Event), credentialStores ...config.FederationCredentialStore) func(context.Context, db.FederationBinding, config.FederationCredential) error {
	credentials := config.FederationCredentialStore(config.DefaultFederationCredentialStore())
	if len(credentialStores) > 0 && credentialStores[0] != nil {
		credentials = credentialStores[0]
	}
	return func(ctx context.Context, binding db.FederationBinding, credential config.FederationCredential) error {
		push := directPush{store: store, onPulled: onPulledEvents, credentials: credentials, active: map[int64]bool{}}
		return push.push(db.WithoutIssueRegistries(db.WithAuthorizedProjects(ctx, nil)), &binding, credential)
	}
}

func syncDirectSpoke(
	ctx context.Context,
	store db.Storage,
	binding db.FederationBinding,
	pushThisTurn bool,
	hubProjectID int64,
	client *Client,
	onPulledEvents func(projectID int64, events []db.Event),
	validateLease func(context.Context) error,
	credentials config.FederationCredentialStore,
	opts clientpkg.Opts,
) (pushed bool, err error) {
	runStartBinding, awaited := binding, false
	var pushErr error
	if pushThisTurn {
		// A push that waits for the hub's history is finished by the pull
		// below, which a held poll does not replace, and the next push.
		err := pushDirectSpoke(ctx, store, &binding, hubProjectID, client, onPulledEvents, validateLease, credentials, opts)
		if awaited = errors.Is(err, db.ErrFederationPushAwaitsPull); err != nil && !awaited {
			if !isFederationHeldPush(err) {
				return false, err
			}
			// Keep pulling hub work while this push waits for operator action,
			// a hub upgrade, or a move into an unjoined project.
			pushErr = err
		}
	}
	pushed = pushThisTurn && pushErr == nil && !awaited
	err = pullDirectSpoke(ctx, store, binding, runStartBinding, pushErr, awaited, hubProjectID, client, onPulledEvents, validateLease, opts)
	if pushErr != nil && !errors.Is(err, pushErr) {
		err = errors.Join(pushErr, err)
	}
	return pushed, err
}

func isFederationHeldPush(err error) bool {
	if _, moveWaits := errors.AsType[*moveWaitsError](err); moveWaits {
		if reason, _, _ := classifySyncRetry(err); reason == "" {
			return true
		}
	}
	return isFederationProjectNotEnrolledError(err) ||
		errors.Is(err, ErrFederationPushQuarantined) ||
		errors.Is(err, errFederationPushAwaitsHubUpgrade) ||
		errors.Is(err, errFederationPushUnsupportedEventFeatures)
}

// pullDirectSpoke pulls one ordinary spoke binding after its push. pushErr is
// a push refusal the pull still runs after, and awaited reports a push that
// waits for the hub's history.
func pullDirectSpoke(
	ctx context.Context,
	store db.Storage,
	binding, runStartBinding db.FederationBinding,
	pushErr error,
	awaited bool,
	hubProjectID int64,
	client *Client,
	onPulledEvents func(projectID int64, events []db.Event),
	validateLease func(context.Context) error,
	opts clientpkg.Opts,
) error {
	// pollReason says why this pass polls the hub instead of leaving the
	// pull to a held poll.
	var pollReason string
	switch {
	case pushErr != nil:
		pollReason = "push refused"
	case awaited:
		pollReason = "push awaits pull"
	default:
		pollReason = hubHeldPullMiss(ctx, binding.ProjectID, binding.PullCursorEventID, client.heldPollTarget(hubProjectID))
		if pollReason == "" {
			interrupted, err := federationPullInterrupted(ctx, store, binding.ProjectID)
			if err != nil {
				return err
			}
			if !interrupted {
				// A poll at this cursor, or an older one, is out at the hub,
				// which answers it as soon as anything new is visible, and
				// that answer wakes the runner. An ordinary poll now would
				// return an empty page. The watcher records the pull when the
				// hub answers.
				return nil
			}
			pollReason = "pull interrupted"
		}
	}
	hubPull := hubPullRetriesFromContext(ctx)
	releaseProbe, allowed, _, hubProbe := hubPull.acquire(client.baseURL, opts.Timeout)
	if !allowed {
		hubPull.markSkipped()
		return nil
	}
	defer releaseProbe()
	resumePull, pullStartedAt, err := startFederationPull(ctx, store, binding.ProjectID)
	if err != nil {
		return err
	}
	pullVersion := hubProbe.version
	recordPullError := func(pullErr error) error {
		if hubCapacityUnavailable(pullErr) {
			_, status, retryAfter := classifySyncRetry(pullErr)
			hubPull.recordUnavailable(client.baseURL, pullVersion, status, retryAfter)
		}
		releaseProbe()
		if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
			return err
		}
		at := time.Now().UTC()
		if at.Before(pullStartedAt) {
			at = pullStartedAt
		}
		if pushErr != nil {
			// Keep the refused push visible in status when the pull fails too.
			pullErr = errors.Join(pushErr, pullErr)
		}
		return recordFederationSyncErrorAt(ctx, store, binding.ProjectID, pullErr, at)
	}
	// An operator logging at debug level can see why a spoke that holds polls
	// still sent this one.
	slog.DebugContext(ctx, "federation pass polls the hub",
		"project_id", binding.ProjectID, "cursor", binding.PullCursorEventID, "reason", pollReason)
	body, advertised, err := client.pollProjectEvents(ctx, hubProjectID, "", binding.PullCursorEventID, federationPollLimit, 0)
	if err != nil {
		return recordPullError(err)
	}
	hubPull.clear(client.baseURL, hubProbe)
	pullVersion = 0
	releaseProbe()
	// The pull tells the held-poll watchers whether this hub takes one
	// watch for all of its bindings before any of them holds a poll there.
	learnHubFromContext(ctx, client.baseURL, advertised)
	if body.ResetRequired {
		// A pull-only turn may still carry a writable binding. Reset safety
		// follows that durable capability, not this turn's push decision.
		if binding.PushEnabled {
			if _, err := store.ActiveFederationQuarantine(ctx, binding.ProjectID, db.FederationQuarantineDirectionPush); err == nil {
				return recordPullError(ErrFederationResetBlockedByQuarantine)
			} else if err != nil && !errors.Is(err, db.ErrNotFound) {
				return recordPullError(err)
			}
		}
		meta, err := client.ProjectFederation(ctx, hubProjectID)
		if err != nil {
			return recordPullError(err)
		}
		if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
			return err
		}
		cursor := max(meta.ReplayHorizonEventID-1, 0)
		var resetErr error
		if binding.PushEnabled {
			resetErr = store.ResetFederatedProjectIfNoPendingPush(
				ctx, binding.ProjectID, meta.ReplayHorizonEventID, cursor, store.InstanceUID(), binding.PushCursorEventID)
		} else {
			resetErr = store.ResetFederatedProject(ctx, binding.ProjectID, meta.ReplayHorizonEventID, cursor)
		}
		if resetErr != nil {
			return recordPullError(resetErr)
		}
		reloaded, err := store.FederationBindingByProject(ctx, binding.ProjectID)
		if err != nil {
			return recordPullError(err)
		}
		binding = reloaded
		body, err = client.PollProjectEvents(ctx, hubProjectID, binding.PullCursorEventID, federationPollLimit)
		if err != nil {
			return recordPullError(err)
		}
		if body.ResetRequired {
			return recordPullError(ErrFederationResetRequired)
		}
		if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
			return err
		}
		if err := store.RecordFederationSyncReset(ctx, binding.ProjectID, time.Now().UTC()); err != nil {
			return err
		}
	}
	rawPageLen := len(body.Events)
	body.Events, err = backfillFederationMoveHistory(ctx, client, hubProjectID, body)
	if err != nil {
		return recordPullError(err)
	}
	var pulledEvents []db.Event
	insertedThisPull := map[string]bool{}
	if err := store.RetryTransient(ctx, func() error {
		if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
			return err
		}
		currentBinding, err := store.FederationBindingByProject(ctx, binding.ProjectID)
		if err != nil {
			return err
		}
		if currentBinding.ReplayHorizonEventID != binding.ReplayHorizonEventID || currentBinding.ReplayGeneration != binding.ReplayGeneration {
			return ErrFederationResetRequired
		}
		guard := db.FederationReplayGuard{
			ReplayHorizonEventID: binding.ReplayHorizonEventID,
			ReplayGeneration:     binding.ReplayGeneration,
		}
		horizonCtx := db.WithFederationReplayGuard(ctx, guard)
		shouldDeliverPage := len(body.Events) > 0 && body.NextAfterID > currentBinding.PullCursorEventID
		recovery := newPulledDuplicateRecovery(store, currentBinding, body.Events, resumePull)
		localInstanceUID := store.InstanceUID()
		// Local echoes are reconciled one at a time. Every other event in the
		// page is inserted in one batch so cron run history is validated once
		// per page rather than once per event.
		deliver := make([]bool, len(body.Events))
		repairEcho := make([]bool, len(body.Events))
		duplicate := make([]bool, len(body.Events))
		historicalLocalEcho := make([]bool, len(body.Events))
		pending := make([]int, 0, len(body.Events))
		projectsByUID := map[string]int64{binding.HubProjectUID: binding.ProjectID}
		retainedByUID := map[string]bool{binding.HubProjectUID: false}
		projectID := func(ev api.EventEnvelope) (int64, error) {
			if id := projectsByUID[ev.ProjectUID]; id != 0 {
				return id, nil
			}
			project, err := store.ProjectByUID(ctx, ev.ProjectUID)
			if err != nil {
				return 0, err
			}
			projectsByUID[ev.ProjectUID] = project.ID
			return project.ID, nil
		}
		isRetainedPlaceholder := func(projectUID string) (bool, error) {
			if retained, ok := retainedByUID[projectUID]; ok {
				return retained, nil
			}
			retained, err := store.IsFederationRetainedProject(ctx, projectUID)
			if err != nil {
				return false, err
			}
			retainedByUID[projectUID] = retained
			return retained, nil
		}
		for i, ev := range body.Events {
			if ev.OriginInstanceUID == localInstanceUID && !db.IsImportedClose(ev.Type, ev.HLCPhysicalMS) && ev.Type != "issue.close_history" {
				id, err := projectID(ev)
				if errors.Is(err, db.ErrNotFound) {
					// Backfilled move history can include events this spoke
					// authored in a project that has since been purged or
					// adopted under another UID. That project does not exist
					// locally, so insert the event via InsertRemoteEvents,
					// which creates the retained placeholder project, without
					// re-delivering this spoke's own historical events to
					// hooks or SSE.
					historicalLocalEcho[i] = true
					pending = append(pending, i)
					continue
				}
				if err != nil {
					return err
				}
				exists, err := store.ReconcileLocalFederationEcho(ctx, id, remoteEventFromEnvelope(ev))
				if err != nil {
					return err
				}
				if exists {
					duplicate[i] = true
					// Snapshots can have canonical payloads committed before projection.
					// Global and envelope-less echoes can also be acknowledged reset
					// replays; conservatively repair them until this page advances.
					// Push acknowledgment and notification delivery are not proof.
					if shouldDeliverPage {
						repairEcho[i] = ev.Type == "issue.snapshot" ||
							strings.HasPrefix(ev.Type, "project.") || strings.HasPrefix(ev.Type, "cron.") ||
							ev.IssueUID == nil || *ev.IssueUID == ""
					}
					continue
				}
				if ev.ProjectUID != binding.HubProjectUID {
					// A later pull can backfill additional local-origin events
					// for a retired source project whose retained placeholder
					// was already created on an earlier pull.
					retained, err := isRetainedPlaceholder(ev.ProjectUID)
					if err != nil {
						return err
					}
					if retained {
						historicalLocalEcho[i] = true
					}
				}
			}
			pending = append(pending, i)
		}
		if len(pending) > 0 {
			batch := make([]db.RemoteEvent, len(pending))
			for j, i := range pending {
				remote := remoteEventFromEnvelope(body.Events[i])
				if remote.Type == "issue.close_history" {
					if _, _, err := db.ValidateRemoteEventContentHash(remote); err != nil {
						return err
					}
					unwrapped, err := db.AdoptionCloseEvent(remote)
					if err != nil {
						return err
					}
					remote = unwrapped
				}
				batch[j] = remote
			}
			inserted, err := store.InsertRemoteEvents(db.WithFederationHubPulled(horizonCtx), binding.ProjectID, batch)
			if err != nil {
				if errors.Is(err, db.ErrFederationReplayHorizonChanged) {
					return ErrFederationResetRequired
				}
				return err
			}
			for j, i := range pending {
				if historicalLocalEcho[i] {
					duplicate[i] = !inserted[j]
					repairEcho[i] = shouldDeliverPage
					continue
				}
				deliver[i] = inserted[j]
				duplicate[i] = !inserted[j]
				insertedThisPull[body.Events[i].EventUID] = insertedThisPull[body.Events[i].EventUID] || inserted[j]
			}
		}
		deliverUIDs := map[int64][]string{}
		var deliverProjects []int64
		materializeUIDs := make([]string, 0, len(body.Events))
		var applyUIDs []string
		for i, ev := range body.Events {
			if db.IsImportedClose(ev.Type, ev.HLCPhysicalMS) || ev.Type == "issue.close_history" {
				deliver[i] = false
				continue
			}
			var invalidate bool
			if duplicate[i] && shouldDeliverPage {
				var err error
				if ev.OriginInstanceUID == localInstanceUID {
					deliver[i], err = shouldDeliverDuplicateLocalEcho(ctx, store, currentBinding, runStartBinding, ev)
				} else if insertedThisPull[ev.EventUID] {
					deliver[i] = true
				} else {
					deliver[i], invalidate, err = recovery.recover(ctx, ev)
				}
				if err != nil {
					return err
				}
			}
			if deliver[i] || invalidate {
				applyUIDs = append(applyUIDs, ev.EventUID)
			}
			if deliver[i] {
				project, err := projectID(ev)
				if err != nil {
					return err
				}
				if _, ok := deliverUIDs[project]; !ok {
					deliverProjects = append(deliverProjects, project)
				}
				deliverUIDs[project] = append(deliverUIDs[project], ev.EventUID)
			}
			// Include unadvanced remote duplicates (such as events downloaded
			// before a failed materialization and a leave/rejoin that cleared
			// sync status), duplicate closes (so a live close that replaced a
			// historical copy materializes without refiring hooks), plus move
			// and foreign-project envelopes, so materialization still applies
			// them without repeating notifications.
			if deliver[i] || invalidate || repairEcho[i] || (shouldDeliverPage && (ev.ProjectUID != binding.HubProjectUID || ev.Type == "issue.moved" || (duplicate[i] && (ev.OriginInstanceUID != localInstanceUID || ev.Type == "issue.closed")))) {
				materializeUIDs = append(materializeUIDs, ev.EventUID)
			}
		}
		if len(body.Events) > 0 {
			if err := federationFailpoint("during_spoke_pull_apply_before_materialize"); err != nil {
				return err
			}
			applyCtx, resets := db.WithFederationMoveResetCapture(ctx)
			applyCtx = db.WithFederationPulledEventUIDs(applyCtx, applyUIDs)
			// Unadvanced remote duplicates remain candidates: their
			// insertion may have committed before an interrupted materialization.
			// Ordinary reconciled local issue echoes already have their projection.
			if err := db.MaterializeFederatedEvents(applyCtx, store, binding.ProjectID, materializeUIDs); err != nil {
				return err
			}
			if onPulledEvents != nil {
				for _, reset := range resets.Resets {
					onPulledEvents(reset.ProjectID, []db.Event{{ID: reset.EventID, ProjectID: reset.ProjectID, Type: db.ProjectScopeResetEventType}})
				}
			}
		}
		if shouldDeliverPage && len(deliverUIDs) > 0 {
			byUID := map[string]db.Event{}
			for _, project := range deliverProjects {
				events, err := store.EventsByUIDs(ctx, project, deliverUIDs[project])
				if err != nil {
					return err
				}
				for _, event := range events {
					byUID[event.UID] = event
				}
			}
			pulledEvents = nil
			for i, event := range body.Events {
				if deliver[i] {
					pulledEvents = append(pulledEvents, byUID[event.EventUID])
				}
			}
		}
		if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
			return err
		}
		cursorCtx := horizonCtx
		if rawPageLen < federationPollLimit {
			completion := db.FederationBaselineCompletion{
				ReplayHorizonEventID: binding.ReplayHorizonEventID,
				ReplayGeneration:     binding.ReplayGeneration,
				ExpectedCursor:       binding.PullCursorEventID,
				RequireCursorMatch:   len(body.Events) == 0,
			}
			cursorCtx = db.WithFederationBaselineComplete(horizonCtx, completion)
		}
		if err := store.AdvanceFederationPullCursor(cursorCtx, binding.ProjectID, body.NextAfterID); err != nil {
			if errors.Is(err, db.ErrFederationReplayHorizonChanged) {
				return ErrFederationResetRequired
			}
			return err
		}
		return nil
	}); err != nil {
		return recordPullError(err)
	}
	if onPulledEvents != nil && len(pulledEvents) > 0 {
		if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
			return err
		}
		// Preserve page order while routing each contiguous group to its project.
		for start := 0; start < len(pulledEvents); {
			end := start + 1
			for end < len(pulledEvents) && pulledEvents[end].ProjectID == pulledEvents[start].ProjectID {
				end++
			}
			onPulledEvents(pulledEvents[start].ProjectID, pulledEvents[start:end])
			start = end
		}
	}
	completedAt := time.Now().UTC()
	if completedAt.Before(pullStartedAt) {
		completedAt = pullStartedAt
	}
	return store.RecordFederationSyncPullSuccess(ctx, binding.ProjectID, completedAt)
}

func startFederationPull(ctx context.Context, store db.Storage, projectID int64) (bool, time.Time, error) {
	resumePull, err := federationPullInterrupted(ctx, store, projectID)
	if err != nil {
		return false, time.Time{}, err
	}
	startedAt := time.Now().UTC().Truncate(time.Millisecond)
	if err := store.RecordFederationSyncPullStarted(ctx, projectID, startedAt); err != nil {
		return false, time.Time{}, err
	}
	startedAt, err = storedPullStart(ctx, store, projectID, startedAt)
	return resumePull, startedAt, err
}

// storedPullStart returns the start the store kept, which it moves past any
// earlier success. A binding left since the write has no status, so the
// caller's own start stands.
func storedPullStart(ctx context.Context, store db.Storage, projectID int64, startedAt time.Time) (time.Time, error) {
	status, err := store.FederationSyncStatusByProject(ctx, projectID)
	if errors.Is(err, db.ErrNotFound) || (err == nil && status.LastPullStartedAt == nil) {
		return startedAt, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	return *status.LastPullStartedAt, nil
}

// federationPullInterrupted reports whether the binding's last pull started
// and never completed.
func federationPullInterrupted(ctx context.Context, store db.Storage, projectID int64) (bool, error) {
	status, err := store.FederationSyncStatusByProject(ctx, projectID)
	if errors.Is(err, db.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return pullInterrupted(status), nil
}

func pullInterrupted(status db.FederationSyncStatus) bool {
	return status.LastPullStartedAt != nil &&
		(status.LastPullSuccessAt == nil || status.LastPullStartedAt.After(*status.LastPullSuccessAt))
}

func validateFederationRunnerLease(ctx context.Context, validate func(context.Context) error) error {
	if validate == nil {
		return nil
	}
	if err := validate(ctx); err != nil {
		return errors.Join(errFederationRunnerLeaseInvalid, err)
	}
	return nil
}

func shouldDeliverDuplicateLocalEcho(
	ctx context.Context,
	store db.Storage,
	binding db.FederationBinding,
	runStartBinding db.FederationBinding,
	ev api.EventEnvelope,
) (bool, error) {
	projectID := binding.ProjectID
	if ev.ProjectUID != binding.HubProjectUID {
		project, err := store.ProjectByUID(ctx, ev.ProjectUID)
		if errors.Is(err, db.ErrNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		projectID = project.ID
	}
	events, err := store.EventsByUIDs(ctx, projectID, []string{ev.EventUID})
	if err != nil {
		return false, err
	}
	if len(events) != 1 {
		return false, nil
	}
	event := events[0]
	// Duplicate local history uses its own stream's acknowledgement boundary.
	// Its former source's cursor cannot tell whether the move was pushed.
	if projectID != binding.ProjectID {
		actualBinding, err := store.FederationBindingByProject(ctx, projectID)
		if errors.Is(err, db.ErrNotFound) {
			// This local event was already applied before its source left.
			// Backfilling it through a destination needs no new delivery or
			// acknowledgement from the retired source stream.
			return false, nil
		}
		if err != nil {
			return false, err
		}
		binding, runStartBinding = actualBinding, actualBinding
	}
	acknowledged, err := store.IsFederationEventAcknowledged(ctx, binding.ProjectID, event.UID)
	if err != nil {
		return false, err
	}
	if event.ID > binding.PushCursorEventID && !acknowledged {
		return true, nil
	}
	if acknowledged && event.Type == "issue.closed" {
		// Reconciling a restored historical close to its live copy upgrades
		// local history without refiring already-completed close automation.
		return false, nil
	}
	if event.IssueID == nil && event.IssueUID != nil {
		return true, nil
	}
	if event.ID <= runStartBinding.PushCursorEventID {
		return false, nil
	}
	if runStartBinding.PullCursorEventID != runStartBinding.ReplayHorizonEventID-1 {
		return false, nil
	}
	status, err := store.FederationSyncStatusByProject(ctx, binding.ProjectID)
	if errors.Is(err, db.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if status.LastResetAt == nil {
		return false, nil
	}
	if !event.CreatedAt.Before(*status.LastResetAt) {
		return false, nil
	}
	if status.LastPullSuccessAt != nil && !status.LastPullSuccessAt.Before(*status.LastResetAt) {
		return false, nil
	}
	return true, nil
}

func federationIngestEnvelopes(events []db.Event) []api.FederationIngestEventEnvelope {
	out := make([]api.FederationIngestEventEnvelope, 0, len(events))
	for _, ev := range events {
		out = append(out, federationIngestEnvelope(ev))
	}
	return out
}

func nextFederationPushIngestBatch(events []db.Event) ([]db.Event, string, int64, error) {
	events = federationContiguousBaselinePrefix(events)
	if shape := federationPushAdoptionBaselineShape(events); len(events) > 0 && shape.valid && shape.hasSnapshot {
		return nextFederationPushAdoptionBaselineIngestBatch(events)
	}
	size, err := federationIngestRequestOverhead("", 0)
	if err != nil {
		return nil, "", 0, err
	}
	for i, ev := range events {
		eventSize, err := federationIngestEventSize(ev)
		if err != nil {
			return nil, "", 0, err
		}
		size += eventSize
		if i > 0 {
			size++
		}
		if size > maxFederationPushIngestBodyBytes && i > 0 {
			return events[:i], "", 0, nil
		}
	}
	return events, "", 0, nil
}

// federationPushIngestBatch shapes one ingest batch from a pending segment. A
// bounded push ends an ordinary batch at its target. An adoption baseline keeps
// its whole segment and end marker, so the cut never reclassifies it.
func federationPushIngestBatch(segment, input []db.Event, through int64) ([]db.Event, string, int64, error) {
	batch, baseline, endEventID, err := nextFederationPushIngestBatch(input)
	if err != nil {
		return nil, "", 0, err
	}
	if shape := federationPushAdoptionBaselineShape(segment); shape.valid && shape.hasSnapshot {
		if len(input) < len(segment) {
			baseline, endEventID = api.FederationAdoptionBaselineOpen, segment[len(segment)-1].ID
		}
		return batch, baseline, endEventID, nil
	}
	if i := slices.IndexFunc(batch, func(event db.Event) bool { return event.ID > through }); through > 0 && i >= 0 {
		batch = batch[:i]
	}
	return batch, baseline, endEventID, nil
}

// federationRetryBatchInput narrows a page after a refusal so one retry never
// resends events the hub already refused or accepted.
func federationRetryBatchInput(segment []db.Event, actor string, retryBatchSize int, singleRunRetry bool) []db.Event {
	switch {
	case singleRunRetry:
		return segment[:1]
	case retryBatchSize == 0:
		return segment
	case segment[0].Actor != actor:
		return segment[:min(retryBatchSize, len(segment))]
	}
	if i := slices.IndexFunc(segment, func(event db.Event) bool { return event.Actor != actor }); i >= 0 {
		return segment[:i]
	}
	return segment
}

func reloadFederationPushCursor(ctx context.Context, store db.Storage, binding *db.FederationBinding) error {
	current, err := store.FederationBindingByProject(ctx, binding.ProjectID)
	if err == nil {
		binding.PushCursorEventID = current.PushCursorEventID
	}
	return err
}

// keepFederationCommentDependentsLocal keeps edits and replies to local comments local.
func keepFederationCommentDependentsLocal(ctx context.Context, store db.Storage, binding *db.FederationBinding, pending []db.Event, validateLease func(context.Context) error) (bool, error) {
	kept, err := store.HasKeptFederationEvents(ctx, binding.ProjectID)
	if err != nil || !kept {
		return false, err
	}
	for _, event := range pending {
		if event.Type != "issue.comment_edited" && event.Type != "issue.commented" {
			continue
		}
		if event.Type == "issue.commented" {
			target, _ := db.StringValue(db.PayloadMap([]byte(event.Payload))["reply_to_uid"])
			if target == "" {
				continue
			}
		}
		if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
			return false, err
		}
		kept, err := store.KeepFederationCommentDependentLocal(ctx, binding.ProjectID, event.ID)
		if err != nil {
			return false, err
		}
		if kept {
			return true, reloadFederationPushCursor(ctx, store, binding)
		}
	}
	return false, nil
}

const federationRunActorRefusal = "federation ingest validation: run actor differs from bound actor"

func federationRunActorRefused(raw string) bool {
	_, hubError, ok := api.ParsePrefixedErrorEnvelope(raw)
	return ok && hubError.Code == "validation" && hubError.Message == federationRunActorRefusal
}

// keepFederationRefusedLocal keeps the event the hub refused, or else its
// dependent, and reloads the cursor the keep moved.
func keepFederationRefusedLocal(ctx context.Context, store db.Storage, binding *db.FederationBinding, refused, dependent *db.Event) (bool, error) {
	var kept bool
	var err error
	if refused != nil {
		kept, err = store.KeepFederationEventLocal(ctx, binding.ProjectID, refused.ID)
	} else if dependent != nil {
		kept, err = store.KeepFederationDependentLocal(ctx, binding.ProjectID, dependent.ID)
	}
	if err != nil || !kept {
		return false, err
	}
	return true, reloadFederationPushCursor(ctx, store, binding)
}

func federationContiguousBaselinePrefix(events []db.Event) []db.Event {
	shape := federationPushAdoptionBaselineShape(events)
	if !shape.valid || !shape.hasSnapshot {
		return events
	}
	for i := 1; i < len(events); i++ {
		if events[i].ID != events[i-1].ID+1 {
			return events[:i]
		}
	}
	return events
}

func nextFederationPushAdoptionBaselineIngestBatch(events []db.Event) ([]db.Event, string, int64, error) {
	endEventID := events[len(events)-1].ID
	openOverhead, err := federationIngestRequestOverhead(api.FederationAdoptionBaselineOpen, endEventID)
	if err != nil {
		return nil, "", 0, err
	}
	completeOverhead, err := federationIngestRequestOverhead(api.FederationAdoptionBaselineComplete, endEventID)
	if err != nil {
		return nil, "", 0, err
	}
	eventsSize := 0
	for i, ev := range events {
		eventSize, err := federationIngestEventSize(ev)
		if err != nil {
			return nil, "", 0, err
		}
		overhead := completeOverhead
		if i < len(events)-1 {
			overhead = openOverhead
		}
		eventsSize += eventSize
		if i > 0 {
			eventsSize++
		}
		size := overhead + eventsSize
		if size > maxFederationPushIngestBodyBytes && i > 0 {
			singleSize := overhead + eventSize
			if singleSize > maxFederationHubIngestBodyBytes {
				return nil, "", 0, fmt.Errorf("%w: request body %d bytes exceeds %d bytes",
					ErrFederationAdoptionBaselineTooLarge, singleSize, maxFederationHubIngestBodyBytes)
			}
			return events[:i], api.FederationAdoptionBaselineOpen, endEventID, nil
		}
		if size > maxFederationHubIngestBodyBytes {
			return nil, "", 0, fmt.Errorf("%w: request body %d bytes exceeds %d bytes",
				ErrFederationAdoptionBaselineTooLarge, size, maxFederationHubIngestBodyBytes)
		}
	}
	return events, api.FederationAdoptionBaselineComplete, endEventID, nil
}

func pendingFederationEventsAfterCursor(events []db.Event, cursor int64) []db.Event {
	for i, ev := range events {
		if ev.ID > cursor {
			return events[i:]
		}
	}
	return nil
}

type federationPushBaselineShape struct {
	valid       bool
	hasSnapshot bool
}

func federationPushAdoptionBaselineShape(events []db.Event) federationPushBaselineShape {
	shape := federationPushBaselineShape{valid: true}
	for _, ev := range events {
		switch ev.Type {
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

func federationIngestRequestOverhead(adoptionBaseline string, adoptionBaselineEndEventID int64) (int, error) {
	envelope := api.FederationIngestEventEnvelope{}
	event, err := json.Marshal(envelope)
	if err != nil {
		return 0, fmt.Errorf("marshal federation ingest batch for size check: %w", err)
	}
	body, err := json.Marshal(api.FederationIngestEventsRequestBody{
		SchemaVersion:              db.CurrentSchemaVersion(),
		AdoptionBaseline:           adoptionBaseline,
		AdoptionBaselineEndEventID: adoptionBaselineEndEventID,
		Events:                     []api.FederationIngestEventEnvelope{envelope},
	})
	if err != nil {
		return 0, fmt.Errorf("marshal federation ingest batch for size check: %w", err)
	}
	return len(body) - len(event), nil
}

func federationIngestEventSize(ev db.Event) (int, error) {
	body, err := json.Marshal(federationIngestEnvelope(ev))
	if err != nil {
		return 0, fmt.Errorf("marshal federation ingest batch for size check: %w", err)
	}
	return len(body), nil
}

func federationIngestEnvelope(ev db.Event) api.FederationIngestEventEnvelope {
	return api.FederationIngestEventEnvelope{
		EventID:           ev.ID,
		EventUID:          ev.UID,
		OriginInstanceUID: ev.OriginInstanceUID,
		ProjectUID:        ev.ProjectUID,
		ProjectName:       ev.ProjectName,
		IssueUID:          ev.IssueUID,
		RelatedIssueUID:   ev.RelatedIssueUID,
		Type:              ev.Type,
		Actor:             ev.Actor,
		HLCPhysicalMS:     ev.HLCPhysicalMS,
		HLCCounter:        ev.HLCCounter,
		ContentHash:       ev.ContentHash,
		Payload:           jsontext.Value(ev.Payload),
		CreatedAt:         ev.CreatedAt,
	}
}

func isPoisonedFederationPushError(err error) bool {
	var statusErr *HubStatusError
	if !errors.As(err, &statusErr) {
		return false
	}
	if isFederationSchemaRefusal(statusErr) || isFederationEventFeatureRefusal(statusErr) {
		return false
	}
	return statusErr.StatusCode == http.StatusBadRequest || statusErr.StatusCode == http.StatusConflict
}

func isFederationSchemaRefusal(err *HubStatusError) bool {
	return federationHubErrorCode(err.Body) == "unsupported_federation_schema"
}

func isFederationEventFeatureRefusal(err *HubStatusError) bool {
	return federationHubErrorCode(err.Body) == db.UnsupportedEventFeaturesCode
}

func isFederationProjectNotEnrolledError(err error) bool {
	statusErr, ok := errors.AsType[*HubStatusError](err)
	return ok && statusErr.StatusCode == http.StatusForbidden && federationHubErrorCode(statusErr.Body) == db.FederationProjectNotEnrolledCode
}

func federationDependencyEvent(ev db.Event) db.RemoteEvent {
	return db.RemoteEvent{
		EventUID: ev.UID,
		IssueUID: ev.IssueUID,
		Type:     ev.Type,
		Payload:  jsontext.Value(ev.Payload),
	}
}

type spokeRefusedCommentChecker struct {
	store              db.Storage
	hubBaseURL         string
	canonicalHub       string
	refusedEventUIDs   map[string]bool
	acceptedComments   map[string]bool
	hubCommentsByIssue map[string]map[string]bool
	bindingsByProject  map[int64]*db.FederationBinding
}

func newSpokeRefusedCommentChecker(store db.Storage, hubBaseURL string) *spokeRefusedCommentChecker {
	return &spokeRefusedCommentChecker{
		store:              store,
		hubBaseURL:         hubBaseURL,
		refusedEventUIDs:   map[string]bool{},
		acceptedComments:   map[string]bool{},
		hubCommentsByIssue: map[string]map[string]bool{},
		bindingsByProject:  map[int64]*db.FederationBinding{},
	}
}

func (c *spokeRefusedCommentChecker) recordAccepted(batch []db.Event, acceptedUIDs []string) {
	if len(acceptedUIDs) == 0 {
		return
	}
	acceptedSet := make(map[string]bool, len(acceptedUIDs))
	for _, uid := range acceptedUIDs {
		acceptedSet[uid] = true
	}
	for _, ev := range batch {
		if !acceptedSet[ev.UID] {
			continue
		}
		for _, commentUID := range db.FederationEventCommentUIDs(federationDependencyEvent(ev)) {
			c.acceptedComments[commentUID] = true
		}
	}
}

func (c *spokeRefusedCommentChecker) recordAcceptedThrough(batch []db.Event, cursor int64) {
	for _, ev := range batch {
		if ev.ID > cursor {
			continue
		}
		for _, commentUID := range db.FederationEventCommentUIDs(federationDependencyEvent(ev)) {
			c.acceptedComments[commentUID] = true
		}
	}
}

func (c *spokeRefusedCommentChecker) commentAlreadyPresentFunc(ctx context.Context, issueUID string) func(string) (bool, error) {
	return func(commentUID string) (bool, error) {
		if c.acceptedComments[commentUID] {
			return true, nil
		}
		if issueUID == "" {
			return false, nil
		}
		if c.canonicalHub == "" {
			canonical, err := httpurl.CanonicalHTTPBaseURL(c.hubBaseURL)
			if err != nil {
				return false, err
			}
			c.canonicalHub = canonical
		}
		present, cached := c.hubCommentsByIssue[issueUID]
		if !cached {
			var err error
			present, err = spokeIssueCommentsOnHub(
				ctx, c.store, c.canonicalHub, issueUID, c.refusedEventUIDs, c.bindingsByProject,
			)
			if err != nil {
				return false, err
			}
			c.hubCommentsByIssue[issueUID] = present
		}
		return present[commentUID], nil
	}
}

func recordFederationPushRefusedDependencies(
	ctx context.Context,
	batch []db.Event,
	refused []api.FederationIngestRefusedEvent,
	checker *spokeRefusedCommentChecker,
	deps *db.FederationRefusedDependencies,
) error {
	byUID := make(map[string]db.Event, len(batch))
	for _, ev := range batch {
		byUID[ev.UID] = ev
	}
	for _, item := range refused {
		checker.refusedEventUIDs[item.EventUID] = true
	}
	for _, item := range refused {
		ev, ok := byUID[item.EventUID]
		if !ok {
			continue
		}
		if err := deps.Record(
			federationDependencyEvent(ev),
			&db.FederationProjectNotEnrolledError{
				IssueUID: item.IssueUID,
				Err:      db.ErrFederationMoveSourceUnauthorized,
			},
			checker.commentAlreadyPresentFunc(ctx, db.EventIssueUID(ev.IssueUID)),
		); err != nil {
			return err
		}
	}
	return nil
}

func spokeIssueCommentsOnHub(
	ctx context.Context,
	store db.Storage,
	canonicalHub string,
	issueUID string,
	refusedEventUIDs map[string]bool,
	bindingsByProject map[int64]*db.FederationBinding,
) (map[string]bool, error) {
	present := map[string]bool{}
	types := []string{"issue.commented", "issue.created", "issue.snapshot", "issue.moved", db.RepeatedImportEventType}
	var afterID int64
	for {
		history, err := store.EventsAfter(ctx, db.EventsAfterParams{
			AfterID:  afterID,
			IssueUID: issueUID,
			Types:    types,
			Limit:    federationPollLimit,
		})
		if err != nil {
			return nil, err
		}
		if len(history) == 0 {
			return present, nil
		}
		for _, hist := range history {
			if hist.ID > afterID {
				afterID = hist.ID
			}
			if refusedEventUIDs[hist.UID] {
				continue
			}
			projBinding, known := bindingsByProject[hist.ProjectID]
			if !known {
				b, err := store.FederationBindingByProject(ctx, hist.ProjectID)
				if errors.Is(err, db.ErrNotFound) {
					bindingsByProject[hist.ProjectID] = nil
					continue
				}
				if err != nil {
					return nil, err
				}
				if b.Role != db.FederationRoleSpoke {
					bindingsByProject[hist.ProjectID] = nil
					continue
				}
				base, err := httpurl.CanonicalHTTPBaseURL(b.HubURL)
				if err != nil || base != canonicalHub {
					bindingsByProject[hist.ProjectID] = nil
					continue
				}
				projBinding = &b
				bindingsByProject[hist.ProjectID] = projBinding
			}
			if projBinding == nil {
				continue
			}
			onHub, err := store.IsFederationEventAcknowledged(ctx, hist.ProjectID, hist.UID)
			if err != nil {
				return nil, err
			}
			if !onHub {
				continue
			}
			for _, commentUID := range db.FederationEventCommentUIDs(federationDependencyEvent(hist)) {
				present[commentUID] = true
			}
		}
		if len(history) < federationPollLimit {
			return present, nil
		}
	}
}

func filterFederationPushPendingDependents(
	ctx context.Context,
	pending []db.Event,
	deps *db.FederationRefusedDependencies,
	checker *spokeRefusedCommentChecker,
) ([]db.Event, []db.Event, error) {
	// Evaluate the pending slice on a working copy so earlier surviving events
	// keep their comments available to later replies without mutating confirmed
	// dependencies until a batch is actually submitted and advanced past.
	localDeps := deps.Clone()
	stagedComments := map[string]bool{}
	out := make([]db.Event, 0, len(pending))
	var deferred []db.Event
	for _, ev := range pending {
		remote := federationDependencyEvent(ev)
		if depErr := localDeps.Dependency(remote); depErr != nil {
			deferred = append(deferred, ev)
			baseCheck := checker.commentAlreadyPresentFunc(ctx, db.EventIssueUID(ev.IssueUID))
			commentAlreadyPresent := func(commentUID string) (bool, error) {
				if stagedComments[commentUID] {
					return true, nil
				}
				return baseCheck(commentUID)
			}
			if err := localDeps.Record(remote, depErr, commentAlreadyPresent); err != nil {
				return nil, nil, err
			}
			continue
		}
		for _, commentUID := range db.FederationEventCommentUIDs(remote) {
			stagedComments[commentUID] = true
		}
		out = append(out, ev)
	}
	return out, deferred, nil
}

func commitFederationPushDeferredDependencies(
	ctx context.Context,
	deferred []db.Event,
	throughEventID int64,
	checker *spokeRefusedCommentChecker,
	deps *db.FederationRefusedDependencies,
) error {
	for _, ev := range deferred {
		if ev.ID > throughEventID {
			break
		}
		remote := federationDependencyEvent(ev)
		depErr := deps.Dependency(remote)
		if depErr == nil {
			continue
		}
		checker.refusedEventUIDs[ev.UID] = true
		if err := deps.Record(remote, depErr, checker.commentAlreadyPresentFunc(ctx, db.EventIssueUID(ev.IssueUID))); err != nil {
			return err
		}
	}
	return nil
}

func validateFederationIngestRefusedEvents(batch []db.Event, refused []api.FederationIngestRefusedEvent, pushCursor int64) ([]string, error) {
	batchByUID := make(map[string]int64, len(batch))
	for _, ev := range batch {
		batchByUID[ev.UID] = ev.ID
	}
	refusedSet := make(map[string]bool, len(refused))
	for _, item := range refused {
		id, ok := batchByUID[item.EventUID]
		if !ok || id != item.EventID {
			return nil, fmt.Errorf("federation push refused unknown event %s (%d)", item.EventUID, item.EventID)
		}
		if item.Code != db.FederationProjectNotEnrolledCode && item.Code != db.UnsupportedEventFeaturesCode {
			return nil, fmt.Errorf("federation push refused event %s with unsupported code %q", item.EventUID, item.Code)
		}
		if refusedSet[item.EventUID] {
			return nil, fmt.Errorf("federation push repeated refused event %s", item.EventUID)
		}
		refusedSet[item.EventUID] = true
	}
	var expectedPrefixCursor int64
	prefixOpen := true
	acceptedUIDs := make([]string, 0, len(batch)-len(refusedSet))
	for _, ev := range batch {
		if refusedSet[ev.UID] {
			prefixOpen = false
			continue
		}
		if prefixOpen && ev.ID > expectedPrefixCursor {
			expectedPrefixCursor = ev.ID
		}
		acceptedUIDs = append(acceptedUIDs, ev.UID)
	}
	if pushCursor < 0 || pushCursor > expectedPrefixCursor {
		return nil, fmt.Errorf("federation push cursor %d advanced past refused event (max prefix %d)", pushCursor, expectedPrefixCursor)
	}
	return acceptedUIDs, nil
}

func isUnsupportedEventFeaturesRefusal(item api.FederationIngestRefusedEvent) bool {
	if item.Code == db.UnsupportedEventFeaturesCode {
		return true
	}
	return item.Code == db.FederationProjectNotEnrolledCode &&
		item.IssueUID == "" &&
		strings.Contains(item.Message, db.ErrUnsupportedEventFeatures.Error())
}

func federationPartialRefusalError(hubProjectID int64, refused []api.FederationIngestRefusedEvent) error {
	var unsupported, notEnrolled []api.FederationIngestRefusedEvent
	for _, item := range refused {
		if isUnsupportedEventFeaturesRefusal(item) {
			unsupported = append(unsupported, item)
		} else {
			notEnrolled = append(notEnrolled, item)
		}
	}
	switch {
	case len(unsupported) == 0:
		return federationPartialNotEnrolledError(hubProjectID, notEnrolled)
	case len(notEnrolled) == 0:
		return federationPartialUnsupportedFeaturesError(hubProjectID, unsupported)
	default:
		return errors.Join(
			federationPartialUnsupportedFeaturesError(hubProjectID, unsupported),
			federationPartialNotEnrolledError(hubProjectID, notEnrolled),
		)
	}
}

func federationPartialUnsupportedFeaturesError(hubProjectID int64, refused []api.FederationIngestRefusedEvent) error {
	message := db.ErrUnsupportedEventFeatures.Error()
	for _, item := range refused {
		if strings.TrimSpace(item.Message) != "" {
			message = item.Message
			break
		}
	}
	envelope := api.ErrorEnvelope{
		Status: http.StatusConflict,
		Error: api.ErrorBody{
			Code:    db.UnsupportedEventFeaturesCode,
			Message: message,
			Hint:    "Upgrade the peer to support the required event features listed in this error",
		},
	}
	body, err := json.Marshal(envelope)
	if err != nil {
		body = []byte(`{"status":409,"error":{"code":"` + db.UnsupportedEventFeaturesCode + `","message":` + strconv.Quote(message) + `}}`)
	}
	return fmt.Errorf("%w: %w", errFederationPushUnsupportedEventFeatures, &HubStatusError{
		Path:       fmt.Sprintf("/api/v1/projects/%d/federation/events:ingest", hubProjectID),
		StatusCode: http.StatusConflict,
		Body:       string(body),
	})
}

func federationPartialNotEnrolledError(hubProjectID int64, refused []api.FederationIngestRefusedEvent) error {
	var issueUIDs []string
	seen := map[string]bool{}
	hasAnonymous := false
	for _, item := range refused {
		if item.IssueUID == "" {
			hasAnonymous = true
			continue
		}
		if !seen[item.IssueUID] {
			seen[item.IssueUID] = true
			issueUIDs = append(issueUIDs, item.IssueUID)
		}
	}
	var message string
	switch {
	case len(issueUIDs) == 1 && !hasAnonymous:
		message = fmt.Sprintf("issue %s now belongs to a project where this spoke has no push enrollment with the same actor", issueUIDs[0])
	case len(issueUIDs) > 0:
		message = fmt.Sprintf("issues %s now belong to projects where this spoke has no push enrollment with the same actor", strings.Join(issueUIDs, ", "))
	default:
		message = "This spoke needs push access to the affected issue's project with the same actor"
	}
	envelope := api.ErrorEnvelope{
		Status: http.StatusForbidden,
		Error: api.ErrorBody{
			Code:    db.FederationProjectNotEnrolledCode,
			Message: message,
			Hint:    "ask the hub operator which project holds this issue, join it from this spoke with push access and the same actor, then sync again",
		},
	}
	body, err := json.Marshal(envelope)
	if err != nil {
		body = []byte(`{"status":403,"error":{"code":"` + db.FederationProjectNotEnrolledCode + `","message":` + strconv.Quote(message) + `}}`)
	}
	return &HubStatusError{
		Path:       fmt.Sprintf("/api/v1/projects/%d/federation/events:ingest", hubProjectID),
		StatusCode: http.StatusForbidden,
		Body:       string(body),
	}
}

func federationHubErrorCode(body string) string {
	_, hubError, _ := api.ParsePrefixedErrorEnvelope(body)
	return hubError.Code
}

var formerPeerReferenceQuarantine = lazyre.New(
	`^federation ingest validation: event ([0-9A-HJKMNP-TV-Z]{26}) references unknown issue ([0-9A-HJKMNP-TV-Z]{26})$`,
)

var formerActorQuarantine = lazyre.New(`^federation ingest validation: event ([0-9A-HJKMNP-TV-Z]{26}) actor (".*") does not match bound actor$`)

var missingPrimaryQuarantine = lazyre.New(`^federation ingest validation: (issue\.[a-z_]+) references unknown issue ([0-9A-HJKMNP-TV-Z]{26})$`)

var missingDefinitionQuarantine = lazyre.New(`^federation ingest validation: event ([0-9A-HJKMNP-TV-Z]{26}) (cron\.(?:workflow|job)\.(?:updated|deleted|restored)) payload author (".*") does not match bound actor$`)

func missingDefinitionRefusedEvent(raw string, events []db.Event, actor string) *db.Event {
	_, hubError, ok := api.ParsePrefixedErrorEnvelope(raw)
	if !ok || hubError.Code != "validation" {
		return nil
	}
	match := missingDefinitionQuarantine.FindStringSubmatch(hubError.Message)
	if len(match) != 4 {
		return nil
	}
	author, err := strconv.Unquote(match[3])
	if err != nil || strings.TrimSpace(author) == actor {
		return nil
	}
	for i := range events {
		event := &events[i]
		payloadAuthor, _ := db.StringValue(db.PayloadMap([]byte(event.Payload))["author"])
		if event.UID == match[1] && event.Type == match[2] && event.Actor == actor && payloadAuthor == author {
			return event
		}
	}
	return nil
}

func missingPrimaryRefusedEvent(raw string, events []db.Event) *db.Event {
	_, hubError, ok := api.ParsePrefixedErrorEnvelope(raw)
	if !ok || hubError.Code != "validation" {
		return nil
	}
	match := missingPrimaryQuarantine.FindStringSubmatch(hubError.Message)
	if len(match) == 3 {
		for i := range events {
			if events[i].Type == match[1] && events[i].IssueUID != nil && *events[i].IssueUID == match[2] {
				return &events[i]
			}
		}
	}
	return nil
}

func formerActorRefusedEvent(raw string, events []db.Event, actor string) *db.Event {
	_, hubError, ok := api.ParsePrefixedErrorEnvelope(raw)
	if !ok || hubError.Code != "validation" {
		return nil
	}
	match := formerActorQuarantine.FindStringSubmatch(hubError.Message)
	if len(match) != 3 {
		return nil
	}
	oldActor, err := strconv.Unquote(match[2])
	if err == nil && oldActor != actor {
		for i := range events {
			if events[i].UID == match[1] && events[i].Actor == oldActor {
				return &events[i]
			}
		}
	}
	return nil
}

func autoRetryFederationQuarantine(q db.FederationQuarantine, events []db.Event, actor string) (bool, string) {
	if q.Direction != db.FederationQuarantineDirectionPush {
		return false, ""
	}
	if strings.Contains(q.Error, `"code":"unsupported_federation_schema"`) {
		return true, "auto-retry after transient schema skew"
	}
	_, hubError, ok := api.ParsePrefixedErrorEnvelope(q.Error)
	if !ok || hubError.Code != "validation" {
		return false, ""
	}
	if formerActorRefusedEvent(q.Error, events, actor) != nil {
		return true, "auto-retry after rejoin actor change"
	}
	match := formerPeerReferenceQuarantine.FindStringSubmatch(hubError.Message)
	if len(match) != 3 {
		return false, ""
	}
	for _, event := range events {
		if event.UID == match[1] && federationQuarantineEventDefersLinkPeer(event, match[2]) {
			return true, "auto-retry after deferred link peer fix"
		}
	}
	return false, ""
}

func federationQuarantineEventDefersLinkPeer(event db.Event, peerUID string) bool {
	if event.IssueUID == nil || *event.IssueUID == "" || *event.IssueUID == peerUID {
		return false
	}
	var payload map[string]jsontext.Value
	if err := json.Unmarshal([]byte(event.Payload), &payload); err != nil {
		return false
	}
	supportedType := func(linkType string) bool {
		return linkType == "parent" || linkType == "blocks" || linkType == "related"
	}
	switch event.Type {
	case "issue.created", "issue.snapshot":
		var links []struct {
			Type       string `json:"type"`
			ToIssueUID string `json:"to_issue_uid"`
			Incoming   bool   `json:"incoming"`
		}
		if err := json.Unmarshal(payload["links"], &links); err != nil {
			return false
		}
		for _, link := range links {
			if supportedType(link.Type) && link.ToIssueUID == peerUID &&
				(event.Type != "issue.created" || link.Type != "parent" || !link.Incoming) {
				return true
			}
		}
	case "issue.linked", "issue.unlinked":
		fromUID, fromOK := federationQuarantinePayloadString(payload, "from_uid", "from_issue_uid")
		toUID, toOK := federationQuarantinePayloadString(payload, "to_uid", "to_issue_uid")
		linkType, typeOK := db.StringValue(payload["type"])
		if !fromOK || !toOK || !typeOK || !supportedType(linkType) {
			return false
		}
		var eventPeer string
		switch *event.IssueUID {
		case fromUID:
			eventPeer = toUID
		case toUID:
			eventPeer = fromUID
		default:
			return false
		}
		if eventPeer != peerUID || (event.RelatedIssueUID != nil && *event.RelatedIssueUID != peerUID) {
			return false
		}
		if event.Type == "issue.unlinked" && (linkType == "parent" || linkType == "blocks") {
			linkFromUID, linkFromOK := db.StringValue(payload["link_from_uid"])
			linkToUID, linkToOK := db.StringValue(payload["link_to_uid"])
			matchesEndpoints := (linkFromUID == fromUID && linkToUID == toUID) ||
				(linkFromUID == toUID && linkToUID == fromUID)
			if !linkFromOK || !linkToOK || !matchesEndpoints {
				return false
			}
		}
		return true
	case "issue.links_changed":
		found := false
		for _, key := range []string{"parent_set_uid", "parent_removed_uid"} {
			if value, ok := db.StringValue(payload[key]); ok && value == peerUID {
				found = true
			}
		}
		for _, key := range federationLinkListKeys {
			if raw, ok := payload[key]; ok {
				var uids []string
				if err := json.Unmarshal(raw, &uids); err != nil {
					return false
				}
				for _, uid := range uids {
					found = found || uid == peerUID
				}
			}
		}
		return found && (event.RelatedIssueUID == nil || *event.RelatedIssueUID == peerUID)
	}
	return false
}

func federationQuarantinePayloadString(payload map[string]jsontext.Value, keys ...string) (string, bool) {
	for _, key := range keys {
		if value, ok := db.StringValue(payload[key]); ok {
			return value, true
		}
	}
	return "", false
}

func recordFederationPushQuarantine(
	ctx context.Context,
	store db.Storage,
	projectID int64,
	events []db.Event,
	syncErr error,
) error {
	if len(events) == 0 {
		return nil
	}
	uids := make([]string, 0, len(events))
	for _, ev := range events {
		uids = append(uids, ev.UID)
	}
	_, err := store.RecordFederationQuarantine(ctx, db.RecordFederationQuarantineParams{
		ProjectID:    projectID,
		Direction:    db.FederationQuarantineDirectionPush,
		FirstEventID: events[0].ID,
		LastEventID:  events[len(events)-1].ID,
		EventUIDs:    uids,
		Error:        syncErr.Error(),
		CreatedAt:    time.Now().UTC(),
	})
	return err
}

func remoteEventFromEnvelope(ev api.EventEnvelope) db.RemoteEvent {
	return db.RemoteEvent{
		EventUID:          ev.EventUID,
		OriginInstanceUID: ev.OriginInstanceUID,
		ProjectUID:        ev.ProjectUID,
		ProjectName:       ev.ProjectName,
		IssueUID:          ev.IssueUID,
		RelatedIssueUID:   ev.RelatedIssueUID,
		Type:              ev.Type,
		Actor:             ev.Actor,
		HLCPhysicalMS:     ev.HLCPhysicalMS,
		HLCCounter:        ev.HLCCounter,
		ContentHash:       ev.ContentHash,
		Payload:           ev.Payload,
		CreatedAt:         ev.CreatedAt,
	}
}

// Runner quietly pulls every enabled spoke binding.
type Runner struct {
	DB          db.Storage
	Credentials config.FederationCredentialStore
	Opts        clientpkg.Opts
	Interval    time.Duration
	// Wake carries wakes that ask for a pass before the next interval: for
	// every spoke, or for the spokes of the projects that changed. Nil leaves
	// only the interval.
	Wake          *WakeQueue
	Debounce      time.Duration
	OnError       func(error)
	OnSpokeResult func(projectID int64, err error)
	// OnProviderRefused notifies the config reconciler when the hub refuses a
	// provider-managed spoke credential with 401 or 403, so ended requests can
	// be confirmed and replaced automatically.
	OnProviderRefused func(projectName string, requestID uuid.UUID)
	// OnSyncComplete wakes local reconciliation after a sync attempt. A failed
	// acknowledgement can leave valid artifacts durably committed.
	OnSyncComplete func()
	OnPulledEvents func(projectID int64, events []db.Event)
	// OnPulledEventsFrom takes precedence over OnPulledEvents and receives the
	// fork source for hook jobs caused by this admitted spoke pass. The source
	// is nil when the pass has no parent activity lease.
	OnPulledEventsFrom func(projectID int64, events []db.Event, fork activity.Admission)
	DrainAdmission     activity.WaitableAdmission
	// Retries holds the automatic runner's per-binding retry schedules so a
	// status reader can show them. Nil gives Run a private set. Run clears it
	// when it starts.
	Retries *SyncRetries
	// refusalClock reads the time that schedules sync retries. Nil means
	// time.Now.
	refusalClock func() time.Time
	// debounceTimer starts the wait between a wake and the pass it causes. Nil
	// means a real timer.
	debounceTimer func(time.Duration) Timer
	// longPolls holds polls at hubs that support them while Run leads.
	longPolls *hubLongPolls
}

func (r *Runner) newDebounceTimer(delay time.Duration) Timer {
	if r.debounceTimer != nil {
		return r.debounceTimer(delay)
	}
	return wallTimer{timer: time.NewTimer(delay)}
}

func (r *Runner) refusalNow() time.Time {
	if r.refusalClock != nil {
		return r.refusalClock()
	}
	return time.Now()
}

type runnerLeaseStore interface {
	AcquireFederationRunnerLease(context.Context) (func() error, bool, error)
	ValidateFederationRunnerLease(context.Context) error
}

func (r *Runner) clientOpts() clientpkg.Opts {
	return clientOptsWithDefault(r.Opts)
}

func clientOptsWithDefault(opts clientpkg.Opts) clientpkg.Opts {
	if opts.Timeout == 0 {
		// An unparseable value falls back to the default; the CLI already warns
		// about that on stderr and the sync runner has no interactive channel.
		timeout, _ := clientpkg.ParseHTTPTimeout(
			os.Getenv(clientpkg.HTTPTimeoutEnvVar), defaultFederationClientTimeout)
		opts.Timeout = timeout
	}
	return opts
}

type activeSpokeBinding struct {
	binding db.FederationBinding
	project db.Project
}

// RunOnce executes one pull pass. With no spoke bindings it returns without
// reading credentials or making network requests.
func (r *Runner) RunOnce(ctx context.Context) error {
	_, _, _, err := r.runOnce(ctx, nil, nil, nil, true)
	return err
}

// runOnce gives every active spoke one sync turn, or only the spokes in only
// when it is non-empty. It reports the projects whose relay turn stopped at
// its budget with work remaining.
func (r *Runner) runOnce(
	ctx context.Context,
	validateLease func(context.Context) error,
	only map[int64]bool,
	retries *SyncRetries,
	regular bool,
) (retry <-chan struct{}, denied bool, remaining map[int64]bool, err error) {
	var scan *activity.Lease
	if r.DrainAdmission != nil {
		var admitted bool
		scan, admitted, retry = r.DrainAdmission()
		if !admitted {
			return retry, true, nil, nil
		}
	}
	// A pass that serves every spoke covers the wakes queued so far. Take them
	// before listing bindings, so a wake that arrives during the listing, such
	// as a join the listing missed, stays queued for another pass.
	var woken bool
	if len(only) == 0 {
		woken, _ = r.Wake.take()
	}
	spokes, err := func() ([]activeSpokeBinding, error) {
		if scan != nil {
			defer scan.Release()
		}
		bindings, err := r.DB.ListFederationBindings(ctx)
		if err != nil {
			return nil, err
		}
		active := make([]activeSpokeBinding, 0, len(bindings))
		for _, binding := range bindings {
			if !binding.Enabled || binding.Role != db.FederationRoleSpoke {
				continue
			}
			project, err := r.DB.ProjectByID(ctx, binding.ProjectID)
			if err != nil {
				return nil, err
			}
			if project.DeletedAt != nil {
				continue
			}
			active = append(active, activeSpokeBinding{binding: binding, project: project})
		}
		return active, nil
	}()
	if err != nil {
		return nil, false, nil, &spokeListingError{err: err, woken: woken}
	}
	active := make(map[int64]bool, len(spokes))
	for _, spoke := range spokes {
		active[spoke.binding.ProjectID] = true
	}
	retries.retain(active)
	r.longPolls.reconcile(spokes)
	if len(spokes) == 0 {
		return nil, false, nil, nil
	}
	credentialStore := r.Credentials
	if credentialStore == nil {
		credentialStore = config.DefaultFederationCredentialStore()
	}
	var errs []error
	// awaiting holds the turns the hub refused because a move they push
	// arrived before the hub had the moved issue's creation from the source
	// project. A source that pushes cleanly later in this pass delivers that
	// creation, so the refused turn runs again after the others.
	var awaiting []*awaitingMoveSource
	for _, spoke := range spokes {
		if len(only) > 0 && !only[spoke.binding.ProjectID] {
			continue
		}
		var drain *activity.Lease
		if r.DrainAdmission != nil {
			var admitted bool
			drain, admitted, retry = r.DrainAdmission()
			if !admitted {
				return retry, true, remaining, errors.Join(append(errs, unresolvedMoveErrors(awaiting)...)...)
			}
		}
		sweepErr := r.sweepStalePendingClaims(ctx, spoke.binding.ProjectID, validateLease, drain)
		if drain != nil {
			drain.Release()
		}
		if err := sweepErr; err != nil {
			errs = append(errs, err)
		}
		started := retries.version(spoke.binding.ProjectID)
		if r.retryBlocked(ctx, retries, spoke, credentialStore, regular) {
			continue
		}
		turn := r.runSpokeTurn(ctx, spoke, credentialStore, validateLease, retries, started)
		if turn.denied {
			return turn.retry, true, remaining, errors.Join(append(errs, unresolvedMoveErrors(awaiting)...)...)
		}
		if endsFederationPass(turn.err) {
			return nil, false, nil, turn.err
		}
		if turn.pushed && !turn.remaining {
			markSourcePushed(awaiting, spoke.binding.HubProjectUID)
		}
		if turn.err != nil {
			if errors.Is(turn.err, ErrProviderAuthorizationPending) {
				continue
			}
			sources, err := pendingMoveSources(ctx, r.DB, spoke.binding.ProjectID, turn.err)
			if err != nil {
				errs = append(errs, err)
			}
			if len(sources) > 0 {
				awaiting = append(awaiting, &awaitingMoveSource{spoke: spoke, sources: sources, err: turn.err})
				continue
			}
			errs = append(errs, turn.err)
			// A turn that failed anywhere, including its claim retries, waits
			// for the interval like a drained project; only a clean turn that
			// used its budget runs again at once.
			continue
		}
		if turn.remaining {
			remaining = withProject(remaining, spoke.binding.ProjectID)
		}
	}
	// A retry that pushes cleanly is itself a source another refused turn may
	// wait on, as in a chain of moves. A refused turn runs again each time one
	// of its sources pushes after its last attempt, until a round retries
	// nothing. Only a turn whose own push the hub refused waits on sources,
	// so a project pushes at most once per pass and every retry needs a new
	// push. The loop ends even when moves form a cycle.
	for progress := true; progress; {
		progress = false
		for _, refused := range awaiting {
			if refused.err == nil || !refused.sourcePushed {
				continue
			}
			refused.sourcePushed, progress = false, true
			turn := r.runSpokeTurn(ctx, refused.spoke, credentialStore, validateLease, retries, retries.version(refused.spoke.binding.ProjectID))
			if turn.denied {
				return turn.retry, true, remaining, errors.Join(append(errs, unresolvedMoveErrors(awaiting)...)...)
			}
			if endsFederationPass(turn.err) {
				return nil, false, nil, turn.err
			}
			refused.err = turn.err
			if turn.pushed && !turn.remaining {
				markSourcePushed(awaiting, refused.spoke.binding.HubProjectUID)
			}
			if turn.err != nil {
				sources, err := pendingMoveSources(ctx, r.DB, refused.spoke.binding.ProjectID, turn.err)
				if err != nil {
					errs = append(errs, err)
				}
				refused.sources = sources
				continue
			}
			if turn.remaining {
				remaining = withProject(remaining, refused.spoke.binding.ProjectID)
			}
		}
	}
	return nil, false, remaining, errors.Join(append(errs, unresolvedMoveErrors(awaiting)...)...)
}

func (r *Runner) pulledEventsCallback(drain *activity.Lease) func(int64, []db.Event) {
	if r.OnPulledEventsFrom == nil {
		return r.OnPulledEvents
	}
	return func(projectID int64, events []db.Event) {
		var fork activity.Admission
		if drain != nil {
			fork = drain.Fork
		}
		r.OnPulledEventsFrom(projectID, events, fork)
	}
}

func setAsideStalePendingClaims(ctx context.Context, store db.Storage, projectID int64, validateLease func(context.Context) error) (err error) {
	pending, err := store.ListPendingClaimRequests(ctx, projectID, 0)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	for _, request := range pending {
		if !db.PendingClaimExpired(request, now) {
			continue
		}
		if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
			return err
		}
		if err := store.RejectPendingClaim(ctx, request.RequestUID, "set aside: waited past limit", now); err != nil {
			return err
		}
	}
	return nil
}

func (r *Runner) sweepStalePendingClaims(ctx context.Context, projectID int64, validateLease func(context.Context) error, drain *activity.Lease) error {
	err := setAsideStalePendingClaims(ctx, r.DB, projectID, validateLease)
	requests, listErr := r.DB.ClaimCleanupRequests(ctx, projectID)
	if listErr != nil || len(requests) == 0 {
		return errors.Join(err, listErr)
	}
	if leaseErr := validateFederationRunnerLease(ctx, validateLease); leaseErr != nil {
		return errors.Join(err, leaseErr)
	}
	sweepCtx, resets := db.WithFederationMoveResetCapture(ctx)
	if rebuildErr := r.DB.MaterializeFederatedProject(sweepCtx, projectID); rebuildErr != nil {
		return errors.Join(err, rebuildErr)
	}
	if publish := r.pulledEventsCallback(drain); publish != nil {
		for _, reset := range resets.Resets {
			publish(reset.ProjectID, []db.Event{{ID: reset.EventID, ProjectID: reset.ProjectID, Type: db.ProjectScopeResetEventType}})
		}
	}
	return errors.Join(err, r.DB.FinishClaimCleanup(ctx, requests))
}

// retryBlocked reports whether a retry schedule holds the spoke back from this
// pass. It reads the stored credential only for a spoke whose schedule depends
// on it, so a changed credential or binding is noticed on the next pass. A read
// failure lets the turn run: the turn reads the credential again and records
// the error without contacting the hub.
func (r *Runner) retryBlocked(
	ctx context.Context,
	retries *SyncRetries,
	spoke activeSpokeBinding,
	credentialStore config.FederationCredentialStore,
	regular bool,
) bool {
	switch retries.waiting(spoke.binding.ProjectID, regular) {
	case "":
		return false
	case syncRetryRelayCrossProjectLinks:
		return retries.blocked(spoke.binding.ProjectID, [32]byte{}, r.refusalNow())
	}
	version := retries.version(spoke.binding.ProjectID)
	binding, err := r.DB.FederationBindingByProject(ctx, spoke.binding.ProjectID)
	if err != nil {
		return false
	}
	credential, _, err := credentialStore.FederationCredential(ctx, spoke.project.UID)
	if err != nil {
		return false
	}
	return retries.blockedFor(ctx, spoke.binding.ProjectID, binding, credential, r.refusalNow(), version)
}

type retryTurnIdentity struct {
	full, target      [32]byte
	providerRequestID uuid.UUID
}

type hubPullRetriesContextKey struct{}

// hubPullRetryContext scopes the shared hub pull/watch cooldown to direct
// pull requests inside syncDirectSpoke so per-credential ingest or claim
// throttles never pause unrelated pulls, and pull cooldowns never block claims
// or pushes.
type hubPullRetryContext struct {
	retries     *SyncRetries
	interval    time.Duration
	now         func() time.Time
	pullSkipped atomic.Bool
}

func withHubPullRetries(ctx context.Context, pull *hubPullRetryContext) context.Context {
	if pull == nil || pull.retries == nil {
		return ctx
	}
	return context.WithValue(ctx, hubPullRetriesContextKey{}, pull)
}

func hubPullRetriesFromContext(ctx context.Context) *hubPullRetryContext {
	pull, _ := ctx.Value(hubPullRetriesContextKey{}).(*hubPullRetryContext)
	return pull
}

func (c *hubPullRetryContext) currentNow() time.Time {
	if c != nil && c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *hubPullRetryContext) acquire(hubURL string, timeout time.Duration) (func(), bool, time.Time, hubProbe) {
	if c == nil || c.retries == nil {
		return func() {}, true, time.Time{}, hubProbe{}
	}
	return c.retries.acquireHubProbe(hubURL, c.currentNow(), max(2*timeout, 30*time.Second))
}

func (c *hubPullRetryContext) clear(hubURL string, probe hubProbe) {
	if c == nil || c.retries == nil {
		return
	}
	c.retries.clearHubUnavailable(hubURL, probe)
}

func (c *hubPullRetryContext) recordUnavailable(hubURL string, started uint64, status int, retryAfter time.Duration) {
	if c == nil || c.retries == nil {
		return
	}
	c.retries.recordHubUnavailable(hubURL, started, status, retryAfter, c.interval, c.currentNow())
}

func (c *hubPullRetryContext) markSkipped() {
	if c != nil {
		c.pullSkipped.Store(true)
	}
}

// retryIdentityAfterTurn fingerprints a refused or throttled turn, so the next
// pass can tell whether anything changed since. The binding is read as the
// turn left it, because a turn can change it, for example by recording an
// upstream relay revocation. runSpoke calls this while it still holds the
// project's sync lock, so a rebind that waits on that lock lands after the
// fingerprint. The credential is the one the turn sent: a join that stores a
// new token without the lock, while a request with the old token is in flight,
// still differs from it, and the next pass tries the new token at once.
func (r *Runner) retryIdentityAfterTurn(
	ctx context.Context,
	spoke activeSpokeBinding,
	credential config.FederationCredential,
	turnErr error,
) (retryTurnIdentity, error) {
	if reason, _, _ := classifySyncRetry(turnErr); reason == "" {
		return retryTurnIdentity{}, nil
	}
	binding, err := r.DB.FederationBindingByProject(ctx, spoke.binding.ProjectID)
	if err != nil {
		return retryTurnIdentity{}, fmt.Errorf("reload federation binding for retry: %w", err)
	}
	full, err := syncRetryIdentity(binding, credential)
	if err != nil {
		return retryTurnIdentity{}, err
	}
	target, err := heldRetryIdentity(binding, credential)
	id := retryTurnIdentity{full: full, target: target}
	if binding.RelayConfig == nil && credential.Provider != nil && !credential.LeavePending {
		id.providerRequestID = credential.Provider.RequestID
	}
	return id, err
}

// markSourcePushed records that the project with this hub UID pushed its
// events, so every refused turn waiting on it may run again.
func markSourcePushed(awaiting []*awaitingMoveSource, hubProjectUID string) {
	for _, refused := range awaiting {
		refused.sourcePushed = refused.sourcePushed || refused.sources[hubProjectUID]
	}
}

// unresolvedMoveErrors returns the errors of the refused turns whose latest
// attempt in this pass failed.
func unresolvedMoveErrors(awaiting []*awaitingMoveSource) []error {
	var errs []error
	for _, refused := range awaiting {
		if refused.err != nil {
			errs = append(errs, refused.err)
		}
	}
	return errs
}

func withProject(projects map[int64]bool, projectID int64) map[int64]bool {
	if projects == nil {
		projects = map[int64]bool{}
	}
	projects[projectID] = true
	return projects
}

func endsFederationPass(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, errFederationRunnerLeaseInvalid)
}

// isMovePushRefusal reports whether the hub answered an event push with 404
// Not Found. Other requests in a turn, such as claim retries, can return 404
// for unrelated reasons.
func isMovePushRefusal(hubErr *HubStatusError) bool {
	return hubErr.StatusCode == http.StatusNotFound && strings.HasSuffix(hubErr.Path, federationIngestPathSuffix)
}

// federationIngestPathSuffix ends the hub route that ingests pushed events.
const federationIngestPathSuffix = "/federation/events:ingest"

// awaitingMoveSource is a spoke turn the hub refused until a move's source
// project pushes the moved issue's creation.
type awaitingMoveSource struct {
	spoke activeSpokeBinding
	// sources holds the hub project UIDs the refused moves came from.
	sources map[string]bool
	// err is the error of the project's latest turn, nil once a retry
	// succeeds.
	err error
	// sourcePushed reports that a source pushed its events after the turn's
	// latest attempt.
	sourcePushed bool
}

// spokeTurn is the outcome of one spoke's sync turn. denied reports that the
// drain admission refused the turn, and retry fires when it may admit one.
type spokeTurn struct {
	remaining bool
	// pushed reports that the turn delivered its pending events to the hub,
	// even when err holds a failed pull or claim retry.
	pushed bool
	err    error
	denied bool
	retry  <-chan struct{}
}

// runSpokeTurn gives one spoke a sync turn under the drain admission, records
// its retry schedule against the schedule version read at started, and starts
// or stops the spoke's long poll.
func (r *Runner) runSpokeTurn(
	ctx context.Context,
	spoke activeSpokeBinding,
	credentialStore config.FederationCredentialStore,
	validateLease func(context.Context) error,
	retries *SyncRetries,
	started uint64,
) spokeTurn {
	var drain *activity.Lease
	if r.DrainAdmission != nil {
		var admitted bool
		var retry <-chan struct{}
		drain, admitted, retry = r.DrainAdmission()
		if !admitted {
			return spokeTurn{denied: true, retry: retry}
		}
	}
	var turn spokeTurn
	var identity retryTurnIdentity
	pullCtx := &hubPullRetryContext{retries: retries, interval: r.effectiveInterval(), now: r.refusalNow}
	func() {
		if drain != nil {
			defer drain.Release()
		}
		turn.remaining, turn.pushed, identity, turn.err = r.runSpoke(withHubPullRetries(ctx, pullCtx), spoke, credentialStore, validateLease, drain)
	}()
	if errors.Is(turn.err, ErrProviderAuthorizationPending) {
		r.longPolls.stop(spoke.binding.ProjectID)
		return turn
	}
	now := r.refusalNow()
	pullSkipped := pullCtx.pullSkipped.Load()
	if turn.err != nil || !pullSkipped {
		retries.recordSchedule(spoke.binding.ProjectID, identity.full, identity.target, false, turn.err, r.effectiveInterval(), now, &started, time.Time{})
	}
	switch {
	case endsFederationPass(turn.err):
	case turn.err == nil:
		if !pullSkipped {
			r.longPolls.start(spoke)
		}
	default:
		r.longPolls.stop(spoke.binding.ProjectID)
		if reason, _, _ := classifySyncRetry(turn.err); reason == syncRetryRefused &&
			r.OnProviderRefused != nil && identity.providerRequestID != (uuid.UUID{}) {
			r.OnProviderRefused(spoke.project.Name, identity.providerRequestID)
		}
	}
	return turn
}

// pendingMoveSources returns the hub project UIDs that the project's pending
// moves came from when the hub refused its push with 404 Not Found, the
// answer for a move whose source creation has not arrived. A turn the hub
// also refused or asked to wait returns none, so its retry schedule decides
// when it runs again.
func pendingMoveSources(ctx context.Context, store db.Storage, projectID int64, turnErr error) (map[string]bool, error) {
	if reason, _, _ := classifySyncRetry(turnErr); reason != "" {
		return nil, nil
	}
	if !slices.ContainsFunc(hubStatusErrors(turnErr), isMovePushRefusal) {
		return nil, nil
	}
	binding, err := store.FederationBindingByProject(ctx, projectID)
	if err != nil {
		return nil, err
	}
	pending, err := store.PendingFederationPushEvents(ctx, projectID, store.InstanceUID(), binding.PushCursorEventID, federationPushPageLimit)
	if err != nil {
		return nil, err
	}
	var sources map[string]bool
	for _, event := range pending {
		if event.Type != "issue.moved" {
			continue
		}
		fromUID, _ := db.StringValue(db.PayloadMap([]byte(event.Payload))["from_project_uid"])
		if fromUID == "" {
			continue
		}
		if sources == nil {
			sources = map[string]bool{}
		}
		sources[fromUID] = true
	}
	return sources, nil
}

// runSpoke gives one spoke a sync turn and reports whether that turn stopped
// at its budget with deliveries still pending. pushed reports that the turn
// delivered its pending events to the hub, even when its pull or claim
// retries failed. A turn that ends with a retryable hub refusal also returns
// the retry identity it used, read while the turn still holds the project's
// sync lock.
func (r *Runner) runSpoke(
	ctx context.Context,
	spoke activeSpokeBinding,
	credentialStore config.FederationCredentialStore,
	validateLease func(context.Context) error,
	drain *activity.Lease,
) (remaining, pushed bool, identity retryTurnIdentity, resultErr error) {
	if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
		return false, false, identity, err
	}
	finishSync, err := federationcoord.BeginSync(ctx,
		federationcoord.Key(r.DB.InstanceUID(), spoke.binding.ProjectID), r.DB, spoke.binding.ProjectID)
	if err != nil {
		return false, false, identity, fmt.Errorf("coordinate federation sync: %w", err)
	}
	defer finishSync()
	binding, err := r.DB.FederationBindingByProject(ctx, spoke.binding.ProjectID)
	if err != nil {
		return false, false, identity, err
	}
	if !binding.Enabled || binding.Role != db.FederationRoleSpoke {
		return false, false, identity, nil
	}
	// turnCredential is the stored credential this turn sends to the hub.
	var turnCredential config.FederationCredential
	defer func() {
		if errors.Is(resultErr, ErrProviderAuthorizationPending) {
			return
		}
		// Fingerprint before the result hook so the schedule belongs to
		// the turn, not to a change made after it.
		var identityErr error
		identity, identityErr = r.retryIdentityAfterTurn(ctx, spoke, turnCredential, resultErr)
		if identityErr != nil {
			resultErr = errors.Join(resultErr, identityErr)
		}
		pullCtx := hubPullRetriesFromContext(ctx)
		pullSkipped := pullCtx != nil && pullCtx.pullSkipped.Load()
		if r.OnSpokeResult != nil && (resultErr != nil || !pullSkipped) && (!remaining || resultErr != nil) && !errors.Is(resultErr, errFederationRunnerLeaseInvalid) {
			r.OnSpokeResult(spoke.binding.ProjectID, resultErr)
		}
	}()

	ctx = withHubLongPolls(ctx, r.longPolls)
	cred, _, err := credentialStore.FederationCredential(ctx, spoke.project.UID)
	if err != nil {
		return false, false, identity, errors.Join(err, r.DB.RecordFederationSyncError(ctx, binding.ProjectID, err, time.Now().UTC()))
	}
	if cred.ProviderAuthorizationPending() {
		return false, false, identity, ErrProviderAuthorizationPending
	}
	turnCredential = cred
	cred = config.FederationTransportCredential(
		binding.HubURL, binding.HubProjectID, binding.AllowInsecure, cred,
	)
	opts := r.clientOpts()
	var errs []error
	onPulledEvents := r.pulledEventsCallback(drain)
	remaining, pushed, syncErr := syncFederationOnceWithFence(ctx, r.DB, binding, cred, binding.PushEnabled, opts, onPulledEvents, validateLease, credentialStore)
	if r.OnSyncComplete != nil {
		r.OnSyncComplete()
	}
	retryReason, _, _ := classifySyncRetry(syncErr)
	if !noAnswer(syncErr) && retryReason != syncRetryUnavailable {
		claimCtx, resets := db.WithFederationMoveResetCapture(ctx)
		err := retryPendingClaimsOnceWithFence(claimCtx, r.DB, binding, cred, opts, validateLease)
		if onPulledEvents != nil {
			for _, reset := range resets.Resets {
				onPulledEvents(reset.ProjectID, []db.Event{{ID: reset.EventID, ProjectID: reset.ProjectID, Type: db.ProjectScopeResetEventType}})
			}
		}
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, errFederationRunnerLeaseInvalid) {
				return false, false, identity, err
			}
			errs = append(errs, err)
		}
	}
	if err := syncErr; err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, errFederationRunnerLeaseInvalid) {
			return false, false, identity, err
		}
		errs = append(errs, err)
	}
	pullCtx := hubPullRetriesFromContext(ctx)
	if len(errs) == 0 && (pullCtx == nil || !pullCtx.pullSkipped.Load()) {
		if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
			return false, false, identity, err
		}
		if err := r.DB.ClearFederationSyncError(ctx, binding.ProjectID); err != nil {
			errs = append(errs, err)
		}
	}
	return remaining, pushed, identity, errors.Join(errs...)
}

// RetryPendingClaimsOnce retries offline spoke claim requests against their
// authoritative hub.
func RetryPendingClaimsOnce(
	ctx context.Context,
	store db.Storage,
	binding db.FederationBinding,
	creds config.FederationCredential,
	opts clientpkg.Opts,
) error {
	finish, err := federationcoord.BeginSync(
		ctx,
		federationcoord.Key(store.InstanceUID(), binding.ProjectID),
		store,
		binding.ProjectID,
	)
	if err != nil {
		return fmt.Errorf("coordinate pending federation claims: %w", err)
	}
	defer finish()
	return retryPendingClaimsOnceWithFence(ctx, store, binding, creds, opts, nil)
}

func retryPendingClaimsOnceWithFence(
	ctx context.Context,
	store db.Storage,
	binding db.FederationBinding,
	creds config.FederationCredential,
	opts clientpkg.Opts,
	validateLease func(context.Context) error,
) error {
	if creds.RelayEnrollmentPending {
		return ErrRelayEnrollmentPending
	}
	if creds.ProviderAuthorizationPending() {
		return ErrProviderAuthorizationPending
	}
	if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
		return err
	}
	if !binding.Enabled || binding.Role != db.FederationRoleSpoke || strings.TrimSpace(creds.Token) == "" {
		return nil
	}
	pending, err := store.ListPendingClaimRequests(ctx, binding.ProjectID, 0)
	if leaseErr := validateFederationRunnerLease(ctx, validateLease); leaseErr != nil {
		return leaseErr
	}
	if err != nil {
		return recordFederationSyncError(ctx, store, binding.ProjectID, err)
	}
	if len(pending) == 0 {
		return nil
	}
	if strings.TrimSpace(creds.Capabilities) != "" && !federationCredentialHasCapability(creds.Capabilities, "claim") {
		rejected := false
		for _, req := range pending {
			if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
				return err
			}
			if !req.AcceptedUpstream {
				if err := store.RejectPendingClaim(ctx, req.RequestUID, "lease capability unavailable", time.Now().UTC()); err != nil {
					return recordFederationSyncError(ctx, store, binding.ProjectID, err)
				}
				rejected = true
			}
		}
		if rejected {
			if err := store.MaterializeFederatedProject(ctx, binding.ProjectID); err != nil {
				return recordFederationSyncError(ctx, store, binding.ProjectID, err)
			}
		}
		pending = slices.DeleteFunc(pending, func(req db.PendingClaimRequest) bool {
			return !req.AcceptedUpstream
		})
	}
	due := make([]db.PendingClaimRequest, 0, min(len(pending), pendingClaimRetryPageLimit))
	for _, req := range pending {
		if req.LastAttemptAt != nil && req.LastError != nil && time.Since(*req.LastAttemptAt) < pendingClaimRetryDelay(*req.LastError) {
			continue
		}
		if req.LastAttemptAt != nil && time.Since(*req.LastAttemptAt) < refusedRetryMaxDelay {
			continue
		}
		if len(due) < pendingClaimRetryPageLimit {
			due = append(due, req)
		}
	}
	pending = due
	if len(pending) == 0 {
		return nil
	}
	if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
		return err
	}
	hubURL := creds.HubURL
	if hubURL == "" {
		hubURL = binding.HubURL
	}
	hubProjectID := creds.HubProjectID
	if hubProjectID == 0 {
		hubProjectID = binding.HubProjectID
	}
	client, err := NewClient(ctx, hubURL, creds.Token, clientOptsForCredential(opts, creds))
	if leaseErr := validateFederationRunnerLease(ctx, validateLease); leaseErr != nil {
		return leaseErr
	}
	if err != nil {
		return recordFederationSyncError(ctx, store, binding.ProjectID, err)
	}
	var errs []error
	rejected := false
	for _, req := range pending {
		terminal, err := retryPendingClaim(ctx, store, client, hubProjectID, binding, req, validateLease)
		rejected = rejected || terminal
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, errFederationRunnerLeaseInvalid) {
				errs = append(errs, err)
				break
			}
			if statusErr, ok := errors.AsType[*HubStatusError](err); ok && hubUnavailable(statusErr.StatusCode) {
				if err != statusErr {
					errs = append(errs, err)
				}
				break
			}
			if noAnswer(err) {
				break
			}
			errs = append(errs, err)
		}
	}
	if rejected {
		if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
			return err
		}
		if err := store.MaterializeFederatedProject(ctx, binding.ProjectID); err != nil {
			errs = append(errs, err)
		}
	}
	if err := errors.Join(errs...); err != nil {
		if leaseErr := validateFederationRunnerLease(ctx, validateLease); leaseErr != nil {
			return leaseErr
		}
		return recordFederationSyncError(ctx, store, binding.ProjectID, err)
	}
	if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
		return err
	}
	return nil
}

const pendingClaimRetryPrefix = "claim retry after "

func pendingClaimRetryDelay(message string) time.Duration {
	if value, ok := strings.CutPrefix(message, pendingClaimRetryPrefix); ok {
		if delay, _, found := strings.Cut(value, ": "); found {
			parsed, _ := time.ParseDuration(delay)
			return parsed
		}
	}
	return 0
}

func recordFederationSyncError(ctx context.Context, store db.Storage, projectID int64, syncErr error) error {
	return recordFederationSyncErrorAt(ctx, store, projectID, syncErr, time.Now().UTC())
}

func recordFederationSyncErrorAt(ctx context.Context, store db.Storage, projectID int64, syncErr error, at time.Time) error {
	if syncErr == nil {
		return nil
	}
	if errors.Is(syncErr, context.Canceled) || errors.Is(syncErr, errFederationRunnerLeaseInvalid) {
		return syncErr
	}
	if err := store.RecordFederationSyncError(ctx, projectID, syncErr, at); err != nil {
		return errors.Join(syncErr, err)
	}
	return syncErr
}

func clientOptsForCredential(opts clientpkg.Opts, creds config.FederationCredential) clientpkg.Opts {
	opts.FederationSigning = creds.Signing
	opts.FederationCertificate = creds.Certificate
	opts = clientOptsWithDefault(opts)
	if creds.AllowInsecure {
		opts.AllowInsecure = true
	}
	return opts
}

func retryPendingClaim(
	ctx context.Context,
	store db.Storage,
	client *Client,
	hubProjectID int64,
	binding db.FederationBinding,
	pending db.PendingClaimRequest,
	validateLease func(context.Context) error,
) (bool, error) {
	now := time.Now().UTC()
	if db.PendingClaimExpired(pending, now) {
		if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
			return false, err
		}
		return rejectPendingClaim(ctx, store, pending.RequestUID, "set aside: waited past limit", now)
	}
	incoming := db.ClaimPrincipal{
		HolderInstanceUID: pending.HolderInstanceUID,
		Holder:            pending.Holder,
		ClientKind:        pending.ClientKind,
	}
	upstream := incoming
	alreadyForwarded := binding.RelayConfig != nil &&
		incoming.HolderInstanceUID == store.InstanceUID() &&
		incoming.Holder == binding.Actor && strings.HasPrefix(incoming.ClientKind, "relay:v1:")
	if binding.Role == db.FederationRoleSpoke && !alreadyForwarded {
		upstream = db.BoundSpokeClaimPrincipal(binding, incoming, store.InstanceUID())
	}
	remapToIncoming := binding.Role == db.FederationRoleSpoke && binding.RelayConfig != nil &&
		incoming.HolderInstanceUID != store.InstanceUID()
	req := ClaimRequest{
		Holder:     upstream.Holder,
		ClientKind: upstream.ClientKind,
		ClaimKind:  pending.ClaimKind,
		Purpose:    pending.Purpose,
	}
	if pending.TTLSeconds != nil {
		req.TTLSeconds = *pending.TTLSeconds
	}
	if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
		return false, err
	}
	req.QueuedAgeSeconds = max(1, db.ClaimAgeSeconds(time.Since(pending.RequestedAt)))
	resp, err := client.AcquireClaim(ctx, hubProjectID, pending.IssueUID, req)
	if leaseErr := validateFederationRunnerLease(ctx, validateLease); leaseErr != nil {
		return false, leaseErr
	}
	now = time.Now().UTC()
	if err != nil {
		message := err.Error()
		if statusErr, ok := errors.AsType[*HubStatusError](err); ok {
			waiting := statusErr.StatusCode == http.StatusUnauthorized || statusErr.StatusCode == http.StatusNotFound || (statusErr.StatusCode == http.StatusForbidden && federationHubErrorCode(statusErr.Body) == "auth_invalid") || (statusErr.StatusCode == http.StatusBadGateway && federationHubErrorCode(statusErr.Body) == "hub_credential_rejected")
			otherRefusal := statusErr.StatusCode >= 400 && statusErr.StatusCode < 500 && statusErr.StatusCode != http.StatusForbidden && statusErr.StatusCode != http.StatusConflict && statusErr.StatusCode != http.StatusTooManyRequests && !waiting
			waiting = waiting || otherRefusal
			if !waiting && (statusErr.StatusCode == http.StatusForbidden || statusErr.StatusCode == http.StatusConflict) {
				return rejectPendingClaim(ctx, store, pending.RequestUID, statusErr.Error(), now)
			}
			if hubUnavailable(statusErr.StatusCode) {
				if statusErr.RetryAfter > 0 {
					message = pendingClaimRetryPrefix + min(statusErr.RetryAfter, maxHonoredRetryAfter).String() + ": " + message
				}
				if markErr := store.MarkPendingClaimAttempt(ctx, pending.RequestUID, message, now); markErr != nil {
					return false, errors.Join(statusErr, markErr)
				}
				return false, statusErr
			}
			if otherRefusal {
				return false, errors.Join(statusErr, store.MarkPendingClaimAttempt(ctx, pending.RequestUID, message, now))
			}
		}
		if markErr := store.MarkPendingClaimAttempt(ctx, pending.RequestUID, message, now); markErr != nil {
			return false, markErr
		}
		if noAnswer(err) {
			return false, err
		}
		return false, nil
	}
	lease := resp.canonicalLease()
	if resp.Pending && !resp.Granted && lease == nil {
		return false, store.MarkPendingClaimAccepted(ctx, pending.RequestUID, db.PendingClaimAcceptedPrefix, now)
	}
	if resp.Granted && lease != nil {
		resolved := issueClaimFromAPI(lease)
		if remapToIncoming && lease.HolderInstanceUID == upstream.HolderInstanceUID &&
			lease.Holder == upstream.Holder && lease.ClientKind == upstream.ClientKind {
			resolved.HolderInstanceUID = incoming.HolderInstanceUID
			resolved.Holder = incoming.Holder
			resolved.ClientKind = incoming.ClientKind
		}
		return false, store.ResolvePendingClaim(ctx, pending.RequestUID, resolved)
	}
	return rejectPendingClaim(ctx, store, pending.RequestUID, "lease denied by hub", now)
}

func rejectPendingClaim(ctx context.Context, store db.Storage, requestUID, reason string, now time.Time) (bool, error) {
	if err := store.RejectPendingClaim(ctx, requestUID, reason, now); err != nil {
		return false, err
	}
	return true, nil
}

func federationCredentialHasCapability(capabilities, capability string) bool {
	for part := range strings.SplitSeq(capabilities, ",") {
		if strings.TrimSpace(part) == capability {
			return true
		}
	}
	return false
}

func issueClaimFromAPI(claim *api.IssueClaimOut) db.IssueClaim {
	if claim == nil {
		return db.IssueClaim{}
	}
	return db.IssueClaim{
		ClaimUID:          claim.ClaimUID,
		ProjectID:         claim.ProjectID,
		IssueUID:          claim.IssueUID,
		Holder:            claim.Holder,
		HolderInstanceUID: claim.HolderInstanceUID,
		ClientKind:        claim.ClientKind,
		Purpose:           claim.Purpose,
		ClaimKind:         claim.ClaimKind,
		AcquiredAt:        claim.AcquiredAt,
		ExpiresAt:         claim.ExpiresAt,
		ReleasedAt:        claim.ReleasedAt,
		ReleaseReason:     claim.ReleaseReason,
		Revision:          claim.Revision,
		UpdatedAt:         claim.UpdatedAt,
	}
}

// Run executes pull passes until ctx is cancelled. PostgreSQL stores elect one
// runner per database/schema pair before any pull work begins; SQLite remains
// process-local and needs no cross-daemon lease.
func (r *Runner) Run(ctx context.Context) (runErr error) {
	store, ok := r.DB.(runnerLeaseStore)
	if !ok {
		return r.run(ctx, nil)
	}
	const runnerLeaseRetryMax = time.Minute
	delay := initialRetryDelay
	for {
		release, standby, err := store.AcquireFederationRunnerLease(ctx)
		if standby {
			delay = initialRetryDelay
		}
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if r.OnError != nil {
				r.OnError(fmt.Errorf("federation runner lease: %w; trying again in %s", err, delay))
			}
			if !sleepContext(ctx, delay) {
				return ctx.Err()
			}
			delay = doubledDelayTo(delay, runnerLeaseRetryMax)
			continue
		}
		delay = initialRetryDelay
		runErr = r.runAsFederationLeader(ctx, store.ValidateFederationRunnerLease)
		releaseErr := release()
		if ctx.Err() != nil {
			return errors.Join(ctx.Err(), releaseErr)
		}
		if leadershipErr := errors.Join(runErr, releaseErr); leadershipErr != nil && r.OnError != nil {
			r.OnError(fmt.Errorf("federation runner leadership: %w", leadershipErr))
		}
	}
}

func (r *Runner) runAsFederationLeader(ctx context.Context, validateLease func(context.Context) error) error {
	leaderCtx, cancelLeader := context.WithCancelCause(ctx)
	// The monitor copies the holds for the other daemons because a pass can
	// wait on a slow hub long after it recorded one. The copy runs beside the
	// lease checks, never in them.
	var afterCheck func(context.Context)
	if store, ok := r.DB.(syncRetryStore); ok && r.Retries != nil {
		afterCheck = newSyncRetryCopier(store, r.Retries, r.OnError)
	}
	monitorDone := make(chan error, 1)
	go func() {
		monitorDone <- monitorFederationRunnerLease(leaderCtx, cancelLeader, validateLease, afterCheck)
	}()
	runErr := r.run(leaderCtx, validateLease)
	cancelLeader(context.Canceled)
	return errors.Join(runErr, <-monitorDone)
}

// federationRunnerLeaseCheckInterval bounds how long a leader that lost its
// lease can wait on a hub. Writes that follow a hub answer check the lease
// themselves, so a check this rare delays only the next leader's first pass.
const federationRunnerLeaseCheckInterval = time.Second

func monitorFederationRunnerLease(
	ctx context.Context,
	cancel context.CancelCauseFunc,
	validateLease func(context.Context) error,
	afterCheck func(context.Context),
) error {
	defer startSyncRetryCopier(ctx, afterCheck)()
	ticker := time.NewTicker(federationRunnerLeaseCheckInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if err := validateLease(ctx); err != nil {
				cancel(err)
				return err
			}
		}
	}
}

// startSyncRetryCopier runs save every second until ctx ends, off
// the lease checks, so a slow save never delays one. The returned function
// waits for the last copy to return. Each project's latest hold is saved
// eventually; a snapshot that changes again before its save may never be saved.
func startSyncRetryCopier(ctx context.Context, save func(context.Context)) (wait func()) {
	if save == nil {
		return func() {}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				save(ctx)
			}
		}
	}()
	return func() { <-done }
}

func (r *Runner) run(ctx context.Context, validateLease func(context.Context) error) error {
	interval := r.effectiveInterval()
	retries := r.Retries
	if retries == nil {
		retries = NewSyncRetries()
	}
	retries.reset()
	// A runner that stops, such as a PostgreSQL leader waiting to win the
	// lease back, no longer owns these schedules, so status stops showing
	// them.
	defer retries.reset()
	debounce := r.Debounce
	if debounce <= 0 {
		debounce = 50 * time.Millisecond
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	credentials := r.Credentials
	if credentials == nil {
		credentials = config.DefaultFederationCredentialStore()
	}
	polls := newHubLongPolls(ctx, r.DB, credentials, r.clientOpts(), interval, r.DrainAdmission, r.OnError, retries, r.refusalNow)
	r.longPolls = polls
	defer func() {
		polls.stopAll()
		r.longPolls = nil
	}()
	// only names the spokes the next pass serves; nil serves every spoke. The
	// first pass and every tick serve every spoke, a project wake serves the
	// projects it names, and a budgeted turn that left deliveries pending
	// serves those spokes again at once.
	var only map[int64]bool
	// woken reports that wakes started the next pass. retrying reports that
	// it retries wakes a failed listing queued again.
	var woken, retrying bool
	for {
		if validateLease != nil {
			if err := validateLease(ctx); err != nil {
				return err
			}
		}
		retry, denied, remaining, err := r.runOnce(ctx, validateLease, only, retries, !woken && len(only) == 0)
		polls.passCompleted()
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, errFederationRunnerLeaseInvalid) {
				return err
			}
			if r.OnError != nil {
				r.OnError(err)
			}
		}
		if denied && retry != nil {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-retry:
				continue
			}
		}
		if denied {
			<-ctx.Done()
			return ctx.Err()
		}
		listing, listFailed := errors.AsType[*spokeListingError](err)
		if listFailed && (woken || listing.woken) && !retrying {
			// The pass reached no spoke, so its wakes are still owed. Queue
			// them again so they retry after the debounce, not the interval.
			// A retry that fails too waits for the interval, so a broken
			// database does not keep the runner retrying.
			r.Wake.requeue(only)
			retrying = true
		} else {
			retrying = false
		}
		woken = false
		if len(remaining) > 0 {
			// A budgeted turn left deliveries pending. Serve those spokes again
			// now instead of after an interval, together with any wake or
			// held-poll answer that has already arrived; a tick widens the
			// pass to every spoke.
			only = remaining
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-ticker.C:
				only = nil
			case <-polls.changed:
				only = polls.takeChanged(only)
			case <-r.Wake.readyC():
				only, woken = mergeWake(only, r.Wake)
			default:
			}
			continue
		}
		next, nextWoken, err := r.awaitPass(ctx, ticker.C, polls, debounce)
		if err != nil {
			return err
		}
		only, woken = next, nextWoken
	}
}

// spokeListingError reports that a pass could not list its spoke bindings, so
// it reached no spoke. woken reports that the pass took queued wakes.
type spokeListingError struct {
	err   error
	woken bool
}

func (e *spokeListingError) Error() string { return e.err.Error() }

func (e *spokeListingError) Unwrap() error { return e.err }

// awaitPass waits for the next tick, wake, or held-poll answer and returns
// the spokes the pass it causes serves; nil or empty means every spoke.
// woken reports that a wake caused the pass.
func (r *Runner) awaitPass(ctx context.Context, tick <-chan time.Time, polls *hubLongPolls, debounce time.Duration) (only map[int64]bool, woken bool, err error) {
	for {
		select {
		case <-ctx.Done():
			return nil, false, ctx.Err()
		case <-tick:
			return nil, false, nil
		case <-polls.changed:
			return polls.takeChanged(nil), false, nil
		case <-r.Wake.readyC():
			timer := r.newDebounceTimer(debounce)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, false, ctx.Err()
			case <-timer.C():
			}
			if woken, only := r.Wake.take(); woken {
				return only, true, nil
			}
		}
	}
}

// mergeWake adds the pending wakes to only and reports whether any were
// pending. A wake for every spoke widens the pass to every spoke.
func mergeWake(only map[int64]bool, wake *WakeQueue) (map[int64]bool, bool) {
	woken, projects := wake.take()
	if !woken {
		return only, false
	}
	if projects == nil {
		return nil, true
	}
	merged := maps.Clone(only)
	maps.Copy(merged, projects)
	return merged, true
}

// Supplemental proofs use joined credentials without crossing their configured
// hub origins. Offline events and concurrent moves can encounter an ownership
// change the sender has not pulled, so proofs include eligible same-hub projects.
func federationMoveSourceTokens(ctx context.Context, store db.Storage, credentials config.FederationCredentialStore, destination db.FederationBinding, hubURL string, events []db.Event, opts clientpkg.Opts) (map[string]string, error) {
	var tokens map[string]string
	var projectUIDs []string
	requiredSources := map[string]bool{}
	issueWork := false
	for _, event := range events {
		if event.Type != "issue.moved" {
			issueWork = issueWork || strings.HasPrefix(event.Type, "issue.")
			if event.Type == "cron.run.observed" || event.Type == "cron.run.snapshot" {
				issueUID, _ := db.StringValue(db.PayloadMap([]byte(event.Payload))["issue_uid"])
				issueWork = issueWork || issueUID != ""
			}
			continue
		}
		issueWork = true
		fromUID, _ := db.StringValue(db.PayloadMap([]byte(event.Payload))["from_project_uid"])
		if fromUID == "" {
			return nil, db.ErrFederationIngestValidation
		}
		projectUIDs = append(projectUIDs, fromUID)
		requiredSources[fromUID] = true
	}
	destinationBase, err := httpurl.CanonicalHTTPBaseURL(hubURL)
	if err != nil {
		return nil, err
	}
	var linkProjects map[int64]bool
	if issueWork {
		bindings, err := store.ListFederationBindings(ctx)
		if err != nil {
			return nil, err
		}
		for _, binding := range bindings {
			if binding.ProjectID == destination.ProjectID || binding.Role != db.FederationRoleSpoke || binding.RelayConfig != nil || !binding.Enabled || !binding.PushEnabled || binding.HubProjectUID == "" {
				continue
			}
			base, err := httpurl.CanonicalHTTPBaseURL(binding.HubURL)
			if err != nil || base != destinationBase {
				continue
			}
			if binding.Actor != destination.Actor {
				if linkProjects == nil {
					linkProjects, err = directLinkProjects(ctx, store, events)
					if err != nil {
						return nil, err
					}
				}
				if !linkProjects[binding.ProjectID] {
					continue
				}
			}
			project, err := store.ProjectByUID(ctx, binding.HubProjectUID)
			if err != nil {
				return nil, err
			}
			if project.DeletedAt == nil {
				projectUIDs = append(projectUIDs, project.UID)
			}
		}
	}
	for _, fromUID := range projectUIDs {
		if _, known := tokens[fromUID]; known {
			continue
		}
		project, err := store.ProjectByUID(ctx, fromUID)
		if err != nil {
			return nil, err
		}
		source, err := store.FederationBindingByProject(ctx, project.ID)
		if err != nil {
			return nil, err
		}
		if project.DeletedAt != nil || source.Role != db.FederationRoleSpoke || !source.Enabled || !source.PushEnabled || source.HubProjectUID != fromUID || (source.Actor != destination.Actor && (requiredSources[fromUID] || source.RelayConfig != nil || !linkProjects[source.ProjectID])) {
			return nil, db.ErrFederationMoveSourceUnauthorized
		}
		sourceURL, err := httpurl.CanonicalHTTPBaseURL(source.HubURL)
		if err != nil || sourceURL != destinationBase {
			return nil, errors.New("move source binding origin or path differs from destination")
		}
		credential, found, err := credentials.FederationCredential(ctx, fromUID)
		if err != nil {
			return nil, err
		}
		if !found || credential.Token == "" {
			continue
		}
		// Supplemental grants ride on the destination's connection. Do not
		// send one when its project selected a different TLS trust bundle.
		if credential.Certificate != opts.FederationCertificate || credential.LeavePending || credential.RelayEnrollmentPending || credential.ProviderAuthorizationPending() {
			if requiredSources[fromUID] {
				return nil, db.ErrFederationMoveSourceUnauthorized
			}
			continue
		}
		if credential.HubProjectID != 0 && credential.HubProjectID != source.HubProjectID {
			return nil, errors.New("move source credential project differs from binding")
		}
		if credential.Actor != "" && credential.Actor != source.Actor {
			return nil, db.ErrFederationMoveSourceUnauthorized
		}
		credentialURL := credential.HubURL
		if credentialURL == "" {
			credentialURL = source.HubURL
		}
		credentialBase, err := httpurl.CanonicalHTTPBaseURL(credentialURL)
		if err != nil {
			return nil, errors.New("move source credential origin is invalid")
		}
		if credentialBase != sourceURL {
			return nil, errors.New("move source credential origin or path differs from binding")
		}
		// Validate the source's own plaintext policy before including its token.
		// The destination credential's opt-in does not authorize source transport.
		sourceCredential := config.FederationTransportCredential(source.HubURL, source.HubProjectID, source.AllowInsecure, credential)
		sourceClient, err := clientpkg.NewHTTPClientForTarget(ctx, sourceURL, clientpkg.TargetAuth{
			Token: sourceCredential.Token, AllowInsecure: sourceCredential.AllowInsecure,
			TrustPrivateNetwork: config.ResolvedBearerTrustPrivateNetwork(),
		}, opts)
		if err != nil {
			return nil, err
		}
		if sourceCredential.Signing != nil {
			if err := federationsigning.ConfigureClient(sourceClient, sourceURL, sourceCredential.Token, *sourceCredential.Signing); err != nil {
				return nil, err
			}
		}
		if tokens == nil {
			tokens = map[string]string{}
		}
		tokens[fromUID] = credential.Token
	}
	return tokens, nil
}

// Only explicit link peers can use credentials with a different project actor.
func directLinkProjects(ctx context.Context, store db.Storage, events []db.Event) (map[int64]bool, error) {
	peers := map[string]bool{}
	for _, event := range events {
		additions, err := db.DirectLinkPeers(db.FoldEvent{Type: event.Type, UID: event.UID, IssueUID: db.EventIssueUID(event.IssueUID), Payload: []byte(event.Payload)})
		if err != nil {
			return nil, err
		}
		maps.Copy(peers, additions)
	}
	projects := map[int64]bool{}
	for uid := range peers {
		// Ingest checks the project of a retained issue even after a soft delete.
		issue, err := store.IssueByUID(ctx, uid, db.IncludeDeletedYes)
		if errors.Is(err, db.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		projects[issue.ProjectID] = true
	}
	return projects, nil
}
