package replica

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/crondb"
	"go.kenn.io/kata/internal/federationcoord"
	"go.kenn.io/kata/internal/federationsigning/signingpolicy"
	"go.kenn.io/kata/internal/httpurl"
	katauid "go.kenn.io/kata/internal/uid"
	"go.kenn.io/kata/pkg/federationprovider"
)

var (
	// ErrFederationReplicaInvalidInput classifies invalid service parameters.
	ErrFederationReplicaInvalidInput = errors.New("invalid federation replica input")
	// ErrFederationReplicaBindingConflict classifies an incompatible existing binding.
	ErrFederationReplicaBindingConflict = errors.New("federation replica binding conflict")
	// ErrFederationReplicaCredentialConflict classifies a credential targeting another hub.
	ErrFederationReplicaCredentialConflict = errors.New("federation replica credential conflict")
	// ErrFederationReplicaReservationChanged identifies an exact managed
	// reservation removed or replaced while its hub request was in flight.
	ErrFederationReplicaReservationChanged = fmt.Errorf(
		"%w: managed reservation changed",
		ErrFederationReplicaCredentialConflict,
	)
	// ErrFederationReplicaLeavePending identifies a project whose explicit
	// leave intent blocks new config-driven hub operations.
	ErrFederationReplicaLeavePending = fmt.Errorf(
		"%w: explicit leave pending",
		ErrFederationReplicaCredentialConflict,
	)
	// ErrFederationReplicaCredentialIO classifies bounded credential-store failures.
	ErrFederationReplicaCredentialIO = errors.New("federation replica credential I/O")

	errFederationReplicaCapabilityMismatch = fmt.Errorf(
		"%w: capability mismatch", ErrFederationReplicaInvalidInput,
	)
	errFederationReplicaProjectCollision     = errors.New("federation replica project collision")
	errFederationReplicaProjectNotFound      = errors.New("federation replica project not found")
	errFederationReplicaRejoinNameMismatch   = errors.New("federation replica rejoin name mismatch")
	errFederationReplicaIssueSyncConflict    = errors.New("federation replica issue-sync conflict")
	errFederationReplicaExternalRootConflict = errors.New("federation replica external-root conflict")
)

// EnsureFederationReplicaMu serializes replica ensure, reservation, and leave
// state transitions. The lock is process-wide because a replica may be
// discovered through either its shared UID or an adoption target name, so
// there is no single stable key before the lookups complete. Credential stores
// do not call this service, so the lock order (service, then credential store)
// has no reverse edge.
var EnsureFederationReplicaMu sync.Mutex

// FederationReplicaError is a classified application error returned by
// EnsureFederationReplica. HTTP handlers translate it into the public wire
// status and error code at the transport boundary.
type FederationReplicaError struct {
	kind    error
	message string
	hint    string
}

// Error implements error.
func (e *FederationReplicaError) Error() string {
	return e.message
}

// Unwrap exposes the stable sentinel category to errors.Is.
func (e *FederationReplicaError) Unwrap() error {
	return e.kind
}

// Hint returns the actionable recovery guidance associated with the error.
func (e *FederationReplicaError) Hint() string {
	return e.hint
}

// FederationReplicaManagedReservation identifies the managed credential that
// must still exist unchanged after the caller finishes hub I/O.
type FederationReplicaManagedReservation struct {
	ProjectUID string
	Expected   config.FederationCredential
}

// EnsureFederationReplicaParams describes a local spoke replica to create,
// rejoin, or adopt without depending on HTTP request types.
type EnsureFederationReplicaParams struct {
	HubURL, HubProjectUID, ProjectName string
	HubProjectID                       int64
	ReplayHorizonEventID               int64
	Credential                         config.FederationCredential
	// ExpectedCredential fences a manual enrollment response against the exact
	// local candidate retained before network I/O.
	ExpectedCredential         *config.FederationCredential
	CredentialRekey            *FederationReplicaCredentialRekeySource
	ManagedReservation         *FederationReplicaManagedReservation
	ProjectEventSink           func(db.Event)
	ProjectResetSink           func(projectID, cursor int64)
	HubClientFactory           FederationHubClientFactory
	hubEventFeatures           string
	preflightCredential        *config.FederationCredential
	PushEnabled, AdoptExisting bool
	AttachEmpty                bool
	// StopPush turns push off on an attached replica. Without it, PushEnabled
	// false leaves the replica's push setting as it is.
	StopPush bool
	// drained reports that no sync of the attached replica is running.
	drained bool
	// ReplacesBoundActor names the bound actor an approval for a changed
	// intent replaces. Only that exact actor moves to Credential.Actor, and
	// only once no work tied to it remains open. Every other caller leaves it
	// empty, so a changed actor still conflicts.
	ReplacesBoundActor   string
	Relay                *api.RelayHandshake
	RelayLocalActor      string
	RelayServeDownstream bool
}

// FederationReplicaCredentialRekeySource identifies the standalone credential
// that must be moved to the hub UID before UID-changing adoption.
type FederationReplicaCredentialRekeySource struct {
	ProjectUID string
	Expected   config.FederationCredential
}

// ReserveFederationReplicaCredentialParams describes one config-managed
// credential reservation that must serialize with manual replica joins.
type ReserveFederationReplicaCredentialParams struct {
	HubProjectUID string
	ProjectName   string
	Credential    config.FederationCredential
	ExpectedBound bool
}

// PrepareFederationReplicaLeaveResult reports the durable managed leave marker
// after every earlier hub operation for the project has drained.
type PrepareFederationReplicaLeaveResult struct {
	ManagedReservation      config.FederationManagedCredentialReservation
	ManagedReservationFound bool
	// PreparationID identifies this preparation to AbortFederationReplicaLeave.
	PreparationID string
}

// FinishFederationReplicaHubOperation records a completed enrollment for
// durable leave cleanup before releasing the operation drain.
type FinishFederationReplicaHubOperation func(context.Context, int64) (bool, error)

// BeginFederationReplicaHubOperation registers one config-driven enrollment
// or rotation before network I/O. The returned function must always be called.
func BeginFederationReplicaHubOperation(
	ctx context.Context,
	store db.Storage,
	credentials config.FederationCredentialStore,
	projectName string,
	baseline config.FederationManagedCredentialReservation,
) (FinishFederationReplicaHubOperation, error) {
	return beginFederationReplicaHubOperation(
		ctx, store, credentials, projectName, baseline, false,
	)
}

// BeginFederationReplicaLeaveRecovery registers exact-token replay used to
// recover an enrollment ID after a crash interrupted explicit leave.
func BeginFederationReplicaLeaveRecovery(
	ctx context.Context,
	store db.Storage,
	credentials config.FederationCredentialStore,
	projectName string,
	baseline config.FederationManagedCredentialReservation,
) (FinishFederationReplicaHubOperation, error) {
	return beginFederationReplicaHubOperation(
		ctx, store, credentials, projectName, baseline, true,
	)
}

func beginFederationReplicaHubOperation(
	ctx context.Context,
	store db.Storage,
	credentials config.FederationCredentialStore,
	projectName string,
	baseline config.FederationManagedCredentialReservation,
	recoverPendingLeave bool,
) (FinishFederationReplicaHubOperation, error) {
	managed, err := managedCredentialStore(credentials)
	if err != nil {
		return nil, err
	}
	EnsureFederationReplicaMu.Lock()
	defer EnsureFederationReplicaMu.Unlock()

	key := FederationReplicaOperationKey(store, projectName, baseline.Credential)
	if err := FederationReplicaTransitions.LeaveBlockedError(key); err != nil {
		return nil, err
	}
	current, found, err := credentials.FederationCredential(ctx, baseline.ProjectUID)
	if err != nil {
		return nil, CredentialIOError("read federation credential before hub operation")
	}
	validPendingState := recoverPendingLeave &&
		current.LeavePending &&
		current.PendingEnrollmentID == 0
	if !found || !current.Equal(baseline.Credential) ||
		(recoverPendingLeave && !validPendingState) ||
		(!recoverPendingLeave && current.LeavePending) {
		return nil, NewFederationReplicaError(
			ErrFederationReplicaReservationChanged,
			"federation credential changed before contacting the hub",
			"",
		)
	}
	finishOperation := FederationReplicaTransitions.RegisterHubOperationLocked(key)
	var once sync.Once
	var (
		leavePending bool
		finishErr    error
	)
	return func(finishCtx context.Context, enrollmentID int64) (bool, error) {
		once.Do(func() {
			EnsureFederationReplicaMu.Lock()
			defer EnsureFederationReplicaMu.Unlock()
			var pendingFound bool
			var recordErr error
			if baseline.Credential.Provider != nil {
				current, found, err := config.FindProjectManagedCredential(finishCtx, managed, baseline.Credential.Provider.LocalProjectUID, projectName)
				recordErr = err
				if err == nil {
					if !found || current.Credential.Provider == nil || current.Credential.Provider.RequestID != baseline.Credential.Provider.RequestID {
						recordErr = ErrFederationReplicaReservationChanged
					} else {
						pendingFound = current.Credential.LeavePending
					}
				}
			} else {
				pendingFound, recordErr = recordFederationReplicaPendingEnrollmentLocked(
					finishCtx, managed, projectName, enrollmentID,
				)
			}
			leavePending = pendingFound
			finishErr = recordErr
			if !pendingFound && recordErr == nil {
				leavePending = FederationReplicaTransitions.State(key) ==
					FederationReplicaLeavePending
			}
			finishOperation()
		})
		return leavePending, finishErr
	}, nil
}

// PrepareFederationReplicaLeave durably marks a managed reservation as leaving
// and waits until every earlier hub operation for the project has completed.
//
// preparationID names the preparation for AbortFederationReplicaLeave; empty
// picks a random ID. A client chooses it before calling so it can abort the
// preparation even when the response is lost. Repeating prepare with the same
// ID holds the same preparation, which one abort releases.
func PrepareFederationReplicaLeave(
	ctx context.Context,
	store db.Storage,
	credentials config.FederationCredentialStore,
	projectID int64,
	preparationID string,
) (PrepareFederationReplicaLeaveResult, error) {
	managed, err := managedCredentialStore(credentials)
	if err != nil {
		return PrepareFederationReplicaLeaveResult{}, err
	}
	project, err := store.ProjectByID(ctx, projectID)
	if err != nil {
		return PrepareFederationReplicaLeaveResult{}, fmt.Errorf(
			"read federation replica project before leave preparation: %w", err,
		)
	}
	return PrepareFederationReplicaLeaveForProject(ctx, store, managed, project, preparationID, true)
}

// PrepareFederationReplicaLeaveForProject is PrepareFederationReplicaLeave for
// a project the caller already resolved. With detach, it also accepts a
// project that other relays depend on.
func PrepareFederationReplicaLeaveForProject(ctx context.Context, store db.Storage, managed config.FederationManagedCredentialStore, project db.Project, preparationID string, detach bool) (PrepareFederationReplicaLeaveResult, error) {
	var endedReservation config.FederationManagedCredentialReservation
	ended := false
	// Refuse known source credential dependencies before marking leave pending
	// or allowing the caller to revoke that credential at the hub.
	if project.ID > 0 {
		if lifecycle, ok := store.(db.RelayLifecycleStore); ok {
			if err := ValidateFederationLeaveDisposition(ctx, lifecycle, project.ID, detach); err != nil {
				if detach {
					endedReservation, ended, err = ProviderAccessEnded(ctx, store, managed, project, err)
				}
				if !ended {
					return PrepareFederationReplicaLeaveResult{}, err
				}
			}
		}
	}
	key := FederationReplicaTransitionKey(store, project.Name)
	preparation := NewFederationReplicaPreparation(store, project.ID, preparationID)

	EnsureFederationReplicaMu.Lock()
	match, found, err := config.FindProjectManagedCredential(ctx, managed, project.UID, project.Name)
	if err != nil {
		EnsureFederationReplicaMu.Unlock()
		if errors.Is(err, config.ErrFederationCredentialConflict) {
			return PrepareFederationReplicaLeaveResult{}, err
		}
		return PrepareFederationReplicaLeaveResult{}, CredentialIOError(
			"read managed reservation before leave preparation",
		)
	}
	if ended && (!found || match.ProjectUID != endedReservation.ProjectUID || !match.Credential.Equal(endedReservation.Credential)) {
		EnsureFederationReplicaMu.Unlock()
		return PrepareFederationReplicaLeaveResult{}, config.ErrFederationCredentialConflict
	}
	if found && match.Credential.Provider != nil {
		key = FederationReplicaOperationKey(store, project.Name, match.Credential)
	}
	// Native moves need the source credential at their destination. Fence both
	// move endpoints in the DB before the durable credential marker can permit
	// hub revocation; the earlier read-only preflight cannot close this race.
	// Providers and relay hops retain their existing drain/teardown protocol.
	nativeFenced := false
	nativeLeaveRecorded := false
	nativeLeaveAddedPreparation := false
	var nativeFence *federationReplicaNativeFence
	if project.ID > 0 && (!found || match.Credential.Provider == nil) {
		binding, bindingErr := store.FederationBindingByProject(ctx, project.ID)
		if bindingErr != nil && !errors.Is(bindingErr, db.ErrNotFound) {
			EnsureFederationReplicaMu.Unlock()
			return PrepareFederationReplicaLeaveResult{}, bindingErr
		}
		if bindingErr == nil && binding.Role == db.FederationRoleSpoke && binding.RelayConfig == nil {
			fencer, ok := store.(db.RelayDisconnectFenceStore)
			if !ok {
				EnsureFederationReplicaMu.Unlock()
				return PrepareFederationReplicaLeaveResult{}, fmt.Errorf("native federation leave fence is unavailable")
			}
			nativeFence = &federationReplicaNativeFence{
				instanceUID: store.InstanceUID(), projectID: project.ID,
				enabled: binding.Enabled, pushEnabled: binding.PushEnabled,
			}
			if !found {
				nativeCredential, credentialFound, credentialErr := managed.FederationCredential(ctx, project.UID)
				if credentialErr != nil {
					EnsureFederationReplicaMu.Unlock()
					return PrepareFederationReplicaLeaveResult{}, CredentialIOError("read native leave credential")
				}
				if nativeCredential.NativeLeave != nil {
					nativeFence.enabled = nativeCredential.NativeLeave.Enabled
					nativeFence.pushEnabled = nativeCredential.NativeLeave.PushEnabled
				} else if previousFence := FederationReplicaTransitions.nativeFenceForProject(store.InstanceUID(), project.ID); previousFence != nil {
					nativeFence.enabled = previousFence.enabled
					nativeFence.pushEnabled = previousFence.pushEnabled
				}
				nativeLeaveAddedPreparation = !federationNativeLeaveHasPreparation(nativeCredential.NativeLeave, preparation.id)
				replacement := addFederationNativeLeavePreparation(
					nativeCredential, credentialFound, binding, preparation.id, key,
					nativeFence.enabled, nativeFence.pushEnabled,
				)
				if err := replaceFederationCredential(ctx, managed, project.UID, nativeCredential, credentialFound, replacement); err != nil {
					EnsureFederationReplicaMu.Unlock()
					return PrepareFederationReplicaLeaveResult{}, CredentialIOError("persist native leave preparation")
				}
				nativeLeaveRecorded = true
			}
			if err := fenceFederationLeaveDisposition(ctx, fencer, project.ID, detach); err != nil {
				EnsureFederationReplicaMu.Unlock()
				if nativeLeaveRecorded && nativeLeaveAddedPreparation {
					if restoreErr := rollbackFailedNativeLeavePreparation(
						ctx, store, managed, project, preparation,
					); restoreErr != nil {
						err = errors.Join(err, fmt.Errorf("restore native federation binding after failed fence: %w", restoreErr))
					}
				}
				return PrepareFederationReplicaLeaveResult{}, err
			}
			nativeFenced = true
		}
	}
	if found && !match.Credential.LeavePending {
		replacement := match
		replacement.Credential.LeavePending = true
		replacement.Credential.PendingEnrollmentID = 0
		if err := managed.ReplaceManagedFederationCredential(ctx, match, replacement); err != nil {
			EnsureFederationReplicaMu.Unlock()
			if !errors.Is(err, config.ErrFederationCredentialConflict) {
				err = CredentialIOError("mark managed reservation for leave")
			}
			if nativeFenced {
				// Keep the committed safe fence, including across restarts. A
				// retry can finish preparation without restoring stale cursors.
				err = fmt.Errorf("%w; native federation writes remain paused; retry leave preparation", err)
			}
			return PrepareFederationReplicaLeaveResult{}, err
		}
		match = replacement
	}
	// Publish the in-memory leave state only after the durable mark succeeded.
	// Suppression reads are lock-free, so an earlier publish would let a
	// concurrent reconciler record success for a leave that then fails to
	// prepare, and rolling the publish back would erase a completed leave's
	// suppression when a retried prepare fails.
	FederationReplicaTransitions.MarkLeavePending(key, preparation, nativeFence)
	EnsureFederationReplicaMu.Unlock()

	// A prepare call that fails from here on never answers its client. Drop
	// its hold, unless a durable leave marker keeps the mapping blocked until
	// the leave finishes anyway.
	durablyMarked := found
	fail := func(err error) (PrepareFederationReplicaLeaveResult, error) {
		if !durablyMarked {
			if cleanupErr := releaseFailedFederationReplicaPrepare(
				ctx, store, managed, project, key, preparation,
				nativeLeaveRecorded, nativeLeaveAddedPreparation,
			); cleanupErr != nil {
				return PrepareFederationReplicaLeaveResult{}, errors.Join(err, cleanupErr)
			}
		}
		return PrepareFederationReplicaLeaveResult{}, err
	}
	for {
		EnsureFederationReplicaMu.Lock()
		drained, waiting := FederationReplicaTransitions.drainSignal(key)
		if !waiting {
			match, found, err = config.FindProjectManagedCredential(ctx, managed, project.UID, project.Name)
			EnsureFederationReplicaMu.Unlock()
			if err != nil {
				if errors.Is(err, config.ErrFederationCredentialConflict) {
					return fail(err)
				}
				return fail(CredentialIOError("read prepared managed reservation"))
			}
			if ended {
				expected := endedReservation.Credential
				expected.LeavePending = true
				expected.PendingEnrollmentID = 0
				if !found || match.ProjectUID != endedReservation.ProjectUID || !match.Credential.Equal(expected) {
					return fail(config.ErrFederationCredentialConflict)
				}
			}
			if found && match.Credential.Provider != nil && project.ID != 0 {
				if err := stopProviderFederationTransport(ctx, store, project.ID); err != nil {
					return fail(err)
				}
				if detach {
					fencer, ok := store.(db.RelayDisconnectFenceStore)
					if !ok {
						return fail(fmt.Errorf("federation leave fence is unavailable"))
					}
					var err error
					if ended {
						endedFencer, ok := store.(db.EndedFederationLeaveFenceStore)
						if !ok {
							return fail(fmt.Errorf("ended federation leave fence is unavailable"))
						}
						err = endedFencer.FenceEndedFederationLeave(ctx, project.ID)
					} else {
						err = fencer.FenceFederationLeave(ctx, project.ID)
					}
					if err != nil {
						return fail(err)
					}
				}
			}
			return PrepareFederationReplicaLeaveResult{
				ManagedReservation:      match,
				ManagedReservationFound: found,
				PreparationID:           preparation.id,
			}, nil
		}
		EnsureFederationReplicaMu.Unlock()
		select {
		case <-ctx.Done():
			return fail(ctx.Err())
		case <-drained:
		}
	}
}

// ErrFederationReplicaLeaveStarted identifies a leave that can only be
// finished: it holds a durable leave marker or has begun local teardown.
var ErrFederationReplicaLeaveStarted = errors.New("federation leave has started")

// AbortFederationReplicaLeave releases the PrepareFederationReplicaLeave
// identified by preparationID after its leave stopped before local teardown,
// such as when the hub revoke failed. Once no other preparation remains,
// rebind, join, and config reconciliation work again without a daemon restart.
// An unknown or already released preparation, or one that another project or
// daemon store prepared, is a successful no-op, so a retried abort never
// releases another leave's preparation. A rename after prepare does not hide
// the preparation.
//
// A durable leave marker, a detached binding, or an archived project keeps the
// leave pending and returns ErrFederationReplicaLeaveStarted: those leaves must
// be finished. The durable markers are checked first, so a restart that emptied
// the in-memory registry still reports them.
func AbortFederationReplicaLeave(
	ctx context.Context,
	store db.Storage,
	credentials config.FederationCredentialStore,
	projectID int64,
	preparationID string,
) error {
	managed, err := managedCredentialStore(credentials)
	if err != nil {
		return err
	}
	project, err := store.ProjectByID(ctx, projectID)
	if err != nil {
		return fmt.Errorf("read federation replica project before releasing leave: %w", err)
	}
	finish, err := federationcoord.BeginRebind(
		ctx,
		federationcoord.Key(store.InstanceUID(), projectID),
		store,
		projectID,
	)
	if err != nil {
		return fmt.Errorf("coordinate federation replica leave abort: %w", err)
	}
	defer finish()

	EnsureFederationReplicaMu.Lock()
	defer EnsureFederationReplicaMu.Unlock()
	project, err = store.ProjectByID(ctx, projectID)
	if err != nil {
		return fmt.Errorf("recheck federation replica project before releasing leave: %w", err)
	}
	match, found, err := config.FindProjectManagedCredential(ctx, managed, project.UID, project.Name)
	if err != nil {
		if errors.Is(err, config.ErrFederationCredentialConflict) {
			return err
		}
		return CredentialIOError("read managed reservation before releasing leave")
	}
	if found && match.Credential.LeavePending {
		return fmt.Errorf("%w: the managed reservation is marked for leave", ErrFederationReplicaLeaveStarted)
	}
	credential, credentialFound, err := credentials.FederationCredential(ctx, project.UID)
	if err != nil {
		return CredentialIOError("read federation credential before releasing leave")
	}
	if credentialFound && credential.LeavePending {
		return fmt.Errorf("%w: the credential is marked for leave", ErrFederationReplicaLeaveStarted)
	}
	// Find the preparation's own keys: the project may have been renamed since
	// it prepared, and a provider-backed key names the provider request.
	preparation := NewFederationReplicaPreparation(store, project.ID, preparationID)
	if credentialFound && federationNativeLeaveHasPreparation(credential.NativeLeave, preparationID) {
		state := cloneFederationNativeLeaveState(credential.NativeLeave)
		index := 0
		for state.Preparations[index].ID != preparationID {
			index++
		}
		prepared := state.Preparations[index]
		if project.DeletedAt != nil {
			return fmt.Errorf("%w: the project is archived", ErrFederationReplicaLeaveStarted)
		}
		binding, err := store.FederationBindingByProject(ctx, project.ID)
		if errors.Is(err, db.ErrNotFound) {
			return fmt.Errorf("%w: the binding is detached", ErrFederationReplicaLeaveStarted)
		}
		if err != nil {
			return fmt.Errorf("read federation replica binding before releasing leave: %w", err)
		}
		if binding.Role != db.FederationRoleSpoke {
			return db.ErrFederationNotSpoke
		}
		final := len(state.Preparations) == 1
		fence := &federationReplicaNativeFence{
			instanceUID: store.InstanceUID(), projectID: project.ID,
			enabled: state.Enabled, pushEnabled: state.PushEnabled,
		}
		if final {
			if err := restoreNativeFederationBindingUnderGate(ctx, store, project.ID, fence); err != nil {
				return fmt.Errorf("restore native federation binding after leave abort: %w", err)
			}
		}
		replacement, _, removed, _, err := removeFederationNativeLeavePreparation(
			ctx, credentials, project.UID, credential, preparationID,
		)
		if err != nil {
			return fmt.Errorf("clear native leave preparation after abort: %w", err)
		}
		if !removed {
			return nil
		}
		inMemoryKeys := FederationReplicaTransitions.preparationKeys(preparation)
		keys := slices.Clone(inMemoryKeys)
		for _, key := range prepared.Keys {
			if !slices.Contains(keys, key) {
				keys = append(keys, key)
			}
		}
		for _, key := range keys {
			FederationReplicaTransitions.releasePreparedLeave(key, preparation)
		}
		if !final && len(inMemoryKeys) == 0 && replacement.NativeLeave != nil {
			for _, remaining := range replacement.NativeLeave.Preparations {
				remainingPreparation := NewFederationReplicaPreparation(store, project.ID, remaining.ID)
				for _, key := range remaining.Keys {
					FederationReplicaTransitions.MarkLeavePending(key, remainingPreparation, fence)
				}
			}
		}
		if final {
			FederationReplicaTransitions.clearNativeFenceForProject(store.InstanceUID(), project.ID)
		}
		return nil
	}
	keys := FederationReplicaTransitions.preparationKeys(preparation)
	if len(keys) == 0 {
		return nil
	}
	if project.DeletedAt != nil {
		return fmt.Errorf("%w: the project is archived", ErrFederationReplicaLeaveStarted)
	}
	binding, err := store.FederationBindingByProject(ctx, project.ID)
	if errors.Is(err, db.ErrNotFound) {
		return fmt.Errorf("%w: the binding is detached", ErrFederationReplicaLeaveStarted)
	}
	if err != nil {
		return fmt.Errorf("read federation replica binding before releasing leave: %w", err)
	}
	if binding.Role != db.FederationRoleSpoke {
		return db.ErrFederationNotSpoke
	}
	fence, final := FederationReplicaTransitions.nativeFenceForFinalRelease(preparation, "", false)
	if final && fence != nil {
		if err := restoreNativeFederationBindingUnderGate(ctx, store, project.ID, fence); err != nil {
			return fmt.Errorf("restore native federation binding after leave abort: %w", err)
		}
	}
	for _, key := range keys {
		FederationReplicaTransitions.releasePreparedLeave(key, preparation)
	}
	if final && fence != nil {
		FederationReplicaTransitions.clearNativeFenceForProject(store.InstanceUID(), project.ID)
	}
	return nil
}

// restoreNativeFederationBindingUnderGate releases only the enabled/push
// fence. The caller acquires the project gate before EnsureFederationReplicaMu
// so rollback never waits for project work while holding the replica mutex.
func restoreNativeFederationBindingUnderGate(
	ctx context.Context,
	store db.Storage,
	projectID int64,
	fence *federationReplicaNativeFence,
) error {
	binding, err := store.FederationBindingByProject(ctx, projectID)
	if err != nil {
		return err
	}
	if binding.Role != db.FederationRoleSpoke || binding.RelayConfig != nil {
		return db.ErrFederationRebindConflict
	}
	binding.Enabled = fence.enabled
	binding.PushEnabled = fence.pushEnabled
	_, err = store.UpsertFederationBinding(ctx, binding)
	return err
}

// federationReplicaCleanupContext keeps leave rollback bounded but allows it
// to restore the pre-leave write state after the caller has cancelled.
func federationReplicaCleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx.Err() == nil {
		return ctx, func() {}
	}
	return context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
}

func rollbackFailedNativeLeavePreparation(
	ctx context.Context,
	store db.Storage,
	managed config.FederationManagedCredentialStore,
	project db.Project,
	preparation FederationReplicaPreparation,
) error {
	cleanupCtx, cancel := federationReplicaCleanupContext(ctx)
	defer cancel()
	finish, err := federationcoord.BeginRebind(
		cleanupCtx,
		federationcoord.Key(store.InstanceUID(), project.ID),
		store,
		project.ID,
	)
	if err != nil {
		return err
	}
	defer finish()

	EnsureFederationReplicaMu.Lock()
	defer EnsureFederationReplicaMu.Unlock()
	credential, found, err := managed.FederationCredential(cleanupCtx, project.UID)
	if err != nil {
		return err
	}
	if !found || !federationNativeLeaveHasPreparation(credential.NativeLeave, preparation.id) {
		return nil
	}
	if FederationReplicaTransitions.preparationHoldCount(preparation) > 0 {
		// A concurrent retry already published this durable preparation.
		return nil
	}
	if len(credential.NativeLeave.Preparations) == 1 {
		fence := &federationReplicaNativeFence{
			instanceUID: store.InstanceUID(), projectID: project.ID,
			enabled: credential.NativeLeave.Enabled, pushEnabled: credential.NativeLeave.PushEnabled,
		}
		if err := restoreNativeFederationBindingUnderGate(cleanupCtx, store, project.ID, fence); err != nil {
			return err
		}
	}
	_, _, _, _, err = removeFederationNativeLeavePreparation(
		cleanupCtx, managed, project.UID, credential, preparation.id,
	)
	return err
}

func releaseFailedFederationReplicaPrepare(
	ctx context.Context,
	store db.Storage,
	managed config.FederationManagedCredentialStore,
	project db.Project,
	key string,
	preparation FederationReplicaPreparation,
	nativeLeaveRecorded bool,
	nativeLeaveAddedPreparation bool,
) error {
	cleanupCtx, cancel := federationReplicaCleanupContext(ctx)
	defer cancel()

	for {
		EnsureFederationReplicaMu.Lock()
		fence, _ := FederationReplicaTransitions.nativeFenceForFinalRelease(preparation, key, true)
		EnsureFederationReplicaMu.Unlock()

		var finish func()
		if fence != nil {
			var err error
			finish, err = federationcoord.BeginRebind(
				cleanupCtx,
				federationcoord.Key(store.InstanceUID(), project.ID),
				store,
				project.ID,
			)
			if err != nil {
				return fmt.Errorf("coordinate native federation leave rollback: %w", err)
			}
		}

		EnsureFederationReplicaMu.Lock()
		currentFence, final := FederationReplicaTransitions.nativeFenceForFinalRelease(
			preparation, key, true,
		)
		if currentFence != nil && finish == nil {
			EnsureFederationReplicaMu.Unlock()
			continue
		}
		if final && currentFence != nil {
			if err := restoreNativeFederationBindingUnderGate(
				cleanupCtx, store, project.ID, currentFence,
			); err != nil {
				EnsureFederationReplicaMu.Unlock()
				if finish != nil {
					finish()
				}
				return fmt.Errorf("restore native federation binding after failed leave preparation: %w", err)
			}
		}
		if nativeLeaveRecorded && nativeLeaveAddedPreparation &&
			FederationReplicaTransitions.preparationHoldCount(preparation) == 1 {
			credential, found, readErr := managed.FederationCredential(cleanupCtx, project.UID)
			if readErr == nil && found {
				_, _, _, _, readErr = removeFederationNativeLeavePreparation(
					cleanupCtx, managed, project.UID, credential, preparation.id,
				)
			} else if readErr == nil {
				readErr = config.ErrFederationCredentialConflict
			}
			if readErr != nil {
				EnsureFederationReplicaMu.Unlock()
				if finish != nil {
					finish()
				}
				return fmt.Errorf("clear failed native leave preparation: %w", readErr)
			}
		}
		if final && currentFence != nil {
			FederationReplicaTransitions.clearNativeFenceForProject(store.InstanceUID(), project.ID)
		}
		FederationReplicaTransitions.releaseFailedPrepare(key, preparation)
		EnsureFederationReplicaMu.Unlock()
		if finish != nil {
			finish()
		}
		return nil
	}
}

// LeavePending blocks attachment first. Drain the existing project transport
// gate before disabling the binding, so sync and claim forwarding stay stopped
// across restarts even while the credential provider is unavailable.
func stopProviderFederationTransport(ctx context.Context, store db.Storage, projectID int64) error {
	finish, err := federationcoord.BeginRebind(ctx, federationcoord.Key(store.InstanceUID(), projectID), store, projectID)
	if err != nil {
		return err
	}
	defer finish()
	binding, err := store.FederationBindingByProject(ctx, projectID)
	if errors.Is(err, db.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if binding.Role != db.FederationRoleSpoke {
		return db.ErrFederationNotSpoke
	}
	if !binding.Enabled {
		return nil
	}
	binding.Enabled = false
	_, err = store.UpsertFederationBinding(ctx, binding)
	return err
}

// RecordFederationReplicaPendingEnrollment stamps a completed hub enrollment
// onto a managed reservation that is already marked for leave, so durable
// leave cleanup can revoke it after a crash. It reports whether a leave-pending
// reservation was found, and serializes with EnsureFederationReplica and
// PrepareFederationReplicaLeave.
//
// The config reconciler needs this after its hub operation has already
// finished, so it cannot go through the finish closure, which fires once.
func RecordFederationReplicaPendingEnrollment(
	ctx context.Context,
	credentials config.FederationCredentialStore,
	projectName string,
	enrollmentID int64,
) (bool, error) {
	managed, err := managedCredentialStore(credentials)
	if err != nil {
		return false, err
	}
	EnsureFederationReplicaMu.Lock()
	defer EnsureFederationReplicaMu.Unlock()
	return recordFederationReplicaPendingEnrollmentLocked(
		ctx, managed, projectName, enrollmentID,
	)
}

// recordFederationReplicaPendingEnrollmentLocked is the single implementation
// of the stamp. The caller must hold EnsureFederationReplicaMu, which is what
// keeps this read-modify-write atomic against PrepareFederationReplicaLeave.
// PendingEnrollmentID is only ever written on a credential that is already
// LeavePending, which the credential store's write-path guard requires.
func recordFederationReplicaPendingEnrollmentLocked(
	ctx context.Context,
	managed config.FederationManagedCredentialStore,
	projectName string,
	enrollmentID int64,
) (bool, error) {
	match, found, err := managed.FindManagedFederationCredential(ctx, projectName)
	if err != nil {
		return false, CredentialIOError("read managed reservation after hub operation")
	}
	if !found || !match.Credential.LeavePending {
		return false, nil
	}
	if enrollmentID <= 0 || match.Credential.PendingEnrollmentID == enrollmentID {
		return true, nil
	}
	replacement := match
	replacement.Credential.PendingEnrollmentID = enrollmentID
	if err := managed.ReplaceManagedFederationCredential(ctx, match, replacement); err != nil {
		return true, CredentialIOError("record pending enrollment after hub operation")
	}
	return true, nil
}

// FederationReplicaTransitionKey names a project's leave state within one
// store.
func FederationReplicaTransitionKey(store db.Storage, projectName string) string {
	return store.InstanceUID() + "\x00" + strings.TrimSpace(projectName)
}

// FederationReplicaOperationKey names the hub operations that a leave must wait
// for. Provider requests survive renames. Their drain must not stop a different
// project that later takes the old name.
func FederationReplicaOperationKey(store db.Storage, projectName string, credential config.FederationCredential) string {
	if credential.Provider != nil {
		return store.InstanceUID() + "\x00provider\x00" + credential.Provider.RequestID.String()
	}
	return FederationReplicaTransitionKey(store, projectName)
}

// FederationReplicaMappingSuppressed reports whether explicit leave was
// prepared or completed for this mapping in the current daemon process.
func FederationReplicaMappingSuppressed(store db.Storage, projectName string) bool {
	return FederationReplicaTransitions.State(
		FederationReplicaTransitionKey(store, projectName),
	) != FederationReplicaIdle
}

// LeaveFederationReplica detaches a spoke replica and removes its local
// credential. A retry after a successful detach still attempts credential
// cleanup, and wake fires only after both steps succeed.
func LeaveFederationReplica(
	ctx context.Context,
	store db.Storage,
	credentials config.FederationCredentialStore,
	wake func(),
	projectID int64,
) (db.LeaveFederationResult, error) {
	result, err := leaveFederationReplicaState(ctx, store, credentials, projectID)
	if err != nil {
		return db.LeaveFederationResult{}, err
	}
	if wake != nil {
		wake()
	}
	return result, nil
}

func leaveFederationReplicaState(
	ctx context.Context,
	store db.Storage,
	credentials config.FederationCredentialStore,
	projectID int64,
) (db.LeaveFederationResult, error) {
	managed, err := managedCredentialStore(credentials)
	if err != nil {
		return db.LeaveFederationResult{}, err
	}

	EnsureFederationReplicaMu.Lock()
	defer EnsureFederationReplicaMu.Unlock()

	project, err := store.ProjectByID(ctx, projectID)
	if err != nil {
		return db.LeaveFederationResult{}, fmt.Errorf(
			"read federation replica project before leave: %w", err,
		)
	}
	match, managedReservationFound, err := config.FindProjectManagedCredential(
		ctx, managed, project.UID, project.Name,
	)
	if err != nil {
		if errors.Is(err, config.ErrFederationCredentialConflict) {
			return db.LeaveFederationResult{}, err
		}
		return db.LeaveFederationResult{}, CredentialIOError(
			"read managed reservation before leave",
		)
	}

	if managedReservationFound && match.Credential.Provider != nil && match.Credential.Provider.Status != federationprovider.StatusReleased {
		return db.LeaveFederationResult{}, ErrFederationReplicaLeavePending
	}

	// The handler's early role check protects archive-before-detach. Repeat it
	// in the serialized state transition so an ensure or another leave cannot
	// change the binding between validation, detach, and credential cleanup.
	binding, err := store.FederationBindingByProject(ctx, projectID)
	switch {
	case err == nil && binding.Role != db.FederationRoleSpoke:
		return db.LeaveFederationResult{}, db.ErrFederationNotSpoke
	case err != nil && !errors.Is(err, db.ErrNotFound):
		return db.LeaveFederationResult{}, fmt.Errorf(
			"read federation replica binding before leave: %w", err,
		)
	}

	result, err := store.LeaveFederationReplica(ctx, projectID)
	if err != nil {
		return db.LeaveFederationResult{}, err
	}
	if managedReservationFound {
		// Keep a released, secret-free provider reservation until configuration
		// removal, so restarting cannot reopen a still-configured mapping.
		if match.Credential.Provider == nil {
			if err := managed.DeleteManagedFederationCredential(ctx, match); err != nil {
				if errors.Is(err, config.ErrFederationCredentialConflict) {
					return db.LeaveFederationResult{}, err
				}
				return db.LeaveFederationResult{}, CredentialIOError(
					"delete managed reservation after leave",
				)
			}
		}
	} else if result.ProjectUID != "" {
		if err := credentials.DeleteFederationCredential(ctx, result.ProjectUID); err != nil {
			if errors.Is(err, config.ErrFederationCredentialConflict) {
				return db.LeaveFederationResult{}, err
			}
			return db.LeaveFederationResult{}, CredentialIOError(
				"delete federation replica credential after leave",
			)
		}
	}
	FederationReplicaTransitions.MarkLeft(FederationReplicaOperationKey(store, project.Name, match.Credential))
	return result, nil
}

// EnsureFederationReplicaResult describes the resulting local project and
// federation binding.
type EnsureFederationReplicaResult struct {
	Project               db.Project
	Binding               db.FederationBinding
	CreatedEvent          *db.Event
	Adopted               bool
	AdoptionSnapshotCount int64
	PushTurnedOff         bool
	ResetProjectIDs       []int64 `json:"-"`
	ResetAfterEventID     int64   `json:"-"`
}

// EnsureFederationReplica creates or reuses a local spoke binding, optionally
// adopting an existing standalone project. Credentials are written only after
// the binding succeeds, push is enabled after credential persistence, and wake
// fires exactly once after every successful call.
func EnsureFederationReplica(
	ctx context.Context,
	store db.Storage,
	credentials config.FederationCredentialStore,
	wake func(),
	p EnsureFederationReplicaParams,
) (EnsureFederationReplicaResult, error) {
	normalized, err := normalizeFederationReplicaParams(p)
	if err != nil {
		return EnsureFederationReplicaResult{}, err
	}
	p = normalized
	if p.Relay != nil {
		if err := replicaRelayConfig(p).Validate(store.InstanceUID()); err != nil {
			return EnsureFederationReplicaResult{}, NewFederationReplicaError(ErrFederationReplicaInvalidInput, "invalid relay hop enrollment", "")
		}
		if err := federationcoord.ValidateRelayRootAuthority(ctx, store, *p.Relay); err != nil {
			return EnsureFederationReplicaResult{}, NewFederationReplicaError(ErrFederationReplicaInvalidInput, "invalid relay root enrollment", "")
		}
	}
	result, err := ensureFederationReplicaState(ctx, store, credentials, p)
	if err != nil {
		return result, err
	}
	if wake != nil {
		wake()
	}
	return result, nil
}

func replicaRelayConfig(p EnsureFederationReplicaParams) db.RelayBindingConfig {
	return db.RelayBindingConfig{
		ProtocolVersion:     p.Relay.ProtocolVersion,
		BindingUID:          p.Relay.BindingUID,
		UpstreamInstanceUID: p.Relay.UpstreamInstanceUID,
		AuthorityUID:        p.Relay.Root.AuthorityUID,
		HubPath:             p.Relay.HubPath,
		LocalActor:          p.RelayLocalActor,
		ServeDownstream:     p.RelayServeDownstream,
		ResetEpoch:          p.Relay.ResetEpoch,
	}
}

// ReserveFederationReplicaCredential reserves an initial credential while
// holding the same local critical section as manual replica joins. The lock is
// released before the caller performs any hub network operation.
func ReserveFederationReplicaCredential(
	ctx context.Context,
	store db.Storage,
	credentials config.FederationCredentialStore,
	p ReserveFederationReplicaCredentialParams,
) error {
	p.ProjectName = strings.TrimSpace(p.ProjectName)
	if !katauid.Valid(p.HubProjectUID) || p.ProjectName == "" ||
		p.Credential.Token == "" || p.Credential.HubProjectID <= 0 {
		return NewFederationReplicaError(
			ErrFederationReplicaInvalidInput,
			"hub_project_uid, project_name, and credential are required for reservation",
			"",
		)
	}
	if err := config.ValidateProjectName(p.ProjectName); err != nil {
		return NewFederationReplicaError(ErrFederationReplicaInvalidInput, err.Error(), "")
	}
	if _, err := httpurl.CanonicalHTTPOrigin(p.Credential.HubURL); err != nil {
		return NewFederationReplicaError(
			ErrFederationReplicaInvalidInput,
			fmt.Sprintf("credential hub_url must be a valid HTTP(S) origin: %v", err),
			"",
		)
	}

	managed, err := managedCredentialStore(credentials)
	if err != nil {
		return err
	}

	EnsureFederationReplicaMu.Lock()
	defer EnsureFederationReplicaMu.Unlock()

	if err := prevalidateFederationReplicaReservation(ctx, store, p); err != nil {
		return err
	}
	if err := managed.ReserveManagedFederationCredential(
		ctx,
		config.FederationManagedCredentialReservation{
			ProjectUID: p.HubProjectUID,
			Credential: p.Credential,
		},
	); err != nil {
		if errors.Is(err, config.ErrFederationCredentialConflict) {
			return NewFederationReplicaError(
				ErrFederationReplicaCredentialConflict,
				"federation credential reservation lost a concurrent update",
				"",
			)
		}
		return CredentialIOError("reserve managed federation credential")
	}
	return nil
}

func prevalidateFederationReplicaReservation(
	ctx context.Context,
	store db.Storage,
	p ReserveFederationReplicaCredentialParams,
) error {
	project, err := store.ProjectByNameIncludingArchived(ctx, p.ProjectName)
	if errors.Is(err, db.ErrNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("prevalidate federation credential reservation project: %w", err)
	}
	if project.DeletedAt != nil {
		retained, err := store.IsFederationRetainedProject(ctx, project.UID)
		if err != nil {
			return fmt.Errorf("check retained federation project: %w", err)
		}
		if project.UID != p.HubProjectUID || !retained {
			return NewFederationReplicaError(ErrFederationReplicaBindingConflict, "local federation project changed before credential reservation", "")
		}
	}
	binding, err := store.FederationBindingByProject(ctx, project.ID)
	if errors.Is(err, db.ErrNotFound) {
		if p.ExpectedBound {
			return NewFederationReplicaError(
				ErrFederationReplicaBindingConflict,
				"local federation binding disappeared before credential reservation",
				"",
			)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("prevalidate federation credential reservation binding: %w", err)
	}
	if !p.ExpectedBound {
		return NewFederationReplicaError(
			ErrFederationReplicaBindingConflict,
			"local federation binding appeared before credential reservation",
			"",
		)
	}
	expected := EnsureFederationReplicaParams{
		HubURL:        p.Credential.HubURL,
		HubProjectID:  p.Credential.HubProjectID,
		HubProjectUID: p.HubProjectUID,
		Credential:    p.Credential,
	}
	expected.Credential.Actor = strings.TrimSpace(binding.Actor)
	if details := replicaBindingConflictDetails(binding, expected); len(details) > 0 {
		return NewFederationReplicaError(
			ErrFederationReplicaBindingConflict,
			"local federation binding changed before credential reservation",
			"",
		)
	}
	return validateExistingReplicaCredentialCapabilities(binding, expected)
}

// preflightFederationAdoption runs under the project rebind gate, but never
// holds the process-wide replica mutex across the hub request.
func preflightFederationAdoption(ctx context.Context, store db.Storage, credentials config.FederationCredentialStore, p EnsureFederationReplicaParams, projectID int64) (string, *config.FederationCredential, error) {
	project, err := store.ProjectByID(ctx, projectID)
	if err != nil {
		return "", nil, err
	}
	// A bound rejoin, archived project, or UID collision follows its existing path.
	if project.DeletedAt != nil || project.Name != p.ProjectName {
		return "", nil, nil
	}
	_, err = store.FederationBindingByProject(ctx, projectID)
	if err == nil {
		return "", nil, nil
	}
	if !errors.Is(err, db.ErrNotFound) {
		return "", nil, err
	}
	var required string
	var baseline []db.CronEvent
	if !p.AdoptExisting && (!p.AttachEmpty || project.UID == p.HubProjectUID) {
		if !p.PushEnabled || p.Relay != nil || project.UID != p.HubProjectUID {
			return "", nil, nil
		}
		// A direct rejoin re-offers local-origin history from cursor zero.
		// Query only cron events in SQL instead of paging unrelated history.
		beginner, ok := store.(interface {
			BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error)
		})
		if !ok {
			return "", nil, CredentialIOError("read rejoin cron history")
		}
		tx, err := beginner.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return "", nil, err
		}
		pendingFeatures, err := db.ProjectPendingCronEventFeatures(ctx, tx, project.ID, store.InstanceUID())
		if err != nil {
			return "", nil, db.FinishTransactionRollback(ctx, err, tx.Rollback())
		}
		if err = tx.Commit(); err != nil {
			return "", nil, err
		}
		if pendingFeatures == "" {
			return "", nil, nil
		}
		required = pendingFeatures
	} else {
		beginner, ok := store.(interface {
			BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error)
		})
		if !ok {
			return "", nil, CredentialIOError("read adoption baseline")
		}
		tx, err := beginner.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return "", nil, err
		}
		baseline, err = crondb.PrepareCronAdoption(ctx, tx, project, p.HubProjectUID, p.AttachEmpty)
		if err != nil {
			return "", nil, db.FinishTransactionRollback(ctx, err, tx.Rollback())
		}
		required, err = db.AdoptionCloseFeatures(ctx, tx, project.ID)
		if err != nil {
			return "", nil, db.FinishTransactionRollback(ctx, err, tx.Rollback())
		}
		hasMappings, err := db.HasAdoptionMappings(ctx, tx, project.ID)
		if err != nil {
			return "", nil, db.FinishTransactionRollback(ctx, err, tx.Rollback())
		}
		if hasMappings {
			required += "," + db.AdoptionMappingsFeature
		}
		if err = tx.Commit(); err != nil {
			return "", nil, err
		}
		if required == "" && db.RequireAdoptionEventFeatures("", baseline) == nil {
			return "", nil, nil
		}
		if p.Relay != nil {
			return "", nil, NewFederationReplicaError(ErrFederationReplicaBindingConflict,
				"adoption baseline contains sync mappings, session evidence, or argv workflows and cannot be adopted through a relay",
				"adopt the project through a compatible direct hub")
		}
	}
	credential, err := adoptionEffectiveCredential(ctx, credentials, p, projectID, store)
	if err != nil {
		return "", nil, err
	}
	features, err := fetchFederationAdoptionMetadata(ctx, p.HubURL, p.HubProjectID, p.HubProjectUID, credential, p.HubClientFactory)
	if err != nil {
		return "", nil, err
	}
	if err = db.RequireAdoptionEventFeatures(features, baseline); err != nil {
		return "", nil, err
	}
	if err = db.RequireEventFeatures(features, required); err != nil {
		return "", nil, err
	}
	return features, &credential, nil
}

// Mirror the signing selection after rekey without changing either credential.
func adoptionEffectiveCredential(ctx context.Context, credentials config.FederationCredentialStore, p EnsureFederationReplicaParams, projectID int64, store db.Storage) (config.FederationCredential, error) {
	credential := p.Credential
	if credentials != nil && credential.Token == "" {
		saved, found, err := credentials.FederationCredential(ctx, p.HubProjectUID)
		if err != nil {
			return credential, CredentialIOError("read federation credential for adoption preflight")
		}
		if found {
			return saved, nil
		}
	}
	if credentials == nil || credential.Token == "" || credential.Signing != nil {
		return credential, nil
	}
	project, err := store.ProjectByID(ctx, projectID)
	if err != nil {
		return credential, err
	}
	sourceUID := project.UID
	if p.CredentialRekey != nil {
		sourceUID = p.CredentialRekey.ProjectUID
	}
	if sourceUID != p.HubProjectUID {
		_, found, err := credentials.FederationCredential(ctx, sourceUID)
		if err != nil {
			return credential, CredentialIOError("read federation credential adoption source")
		}
		if found {
			return credential, nil
		}
	}
	existing, found, err := credentials.FederationCredential(ctx, p.HubProjectUID)
	if err != nil {
		return credential, CredentialIOError("read federation signing selection")
	}
	if found {
		credential.Signing = existing.Signing
	}
	return credential, nil
}

func ensureFederationReplicaState(
	ctx context.Context,
	store db.Storage,
	credentials config.FederationCredentialStore,
	p EnsureFederationReplicaParams,
) (EnsureFederationReplicaResult, error) {
	// Adoption or rejoin can turn a standalone project into a spoke. Drain observations
	// before taking the replica mutex, matching the rebind lock order.
	var adoptionProjectID int64
	var selectedProject db.Project
	var releaseAdoption func()
	lookupProject := func() (db.Project, error) {
		project, err := store.ProjectByUID(ctx, p.HubProjectUID)
		if errors.Is(err, db.ErrNotFound) {
			return store.ProjectByNameIncludingArchived(ctx, p.ProjectName)
		}
		return project, err
	}
	revalidateProject := p.AdoptExisting || p.AttachEmpty
	if revalidateProject || (p.PushEnabled && p.Relay == nil) {
		project, err := lookupProject()
		if err != nil && !errors.Is(err, db.ErrNotFound) {
			return EnsureFederationReplicaResult{}, err
		}
		guard := false
		if err == nil {
			_, bindErr := store.FederationBindingByProject(ctx, project.ID)
			if bindErr != nil && !errors.Is(bindErr, db.ErrNotFound) {
				return EnsureFederationReplicaResult{}, bindErr
			}
			guard = errors.Is(bindErr, db.ErrNotFound)
			if !guard {
				revalidateProject = false
			}
		}
		if err == nil && guard {
			revalidateProject = true
			adoptionProjectID = project.ID
			selectedProject = project
			releaseAdoption, err = federationcoord.BeginRebind(ctx, federationcoord.Key(store.InstanceUID(), project.ID), store, project.ID)
			if err != nil {
				return EnsureFederationReplicaResult{}, err
			}
			defer func() {
				if releaseAdoption != nil {
					releaseAdoption()
				}
			}()
		}
	}
	if adoptionProjectID != 0 {
		features, credential, err := preflightFederationAdoption(ctx, store, credentials, p, adoptionProjectID)
		if err != nil {
			return EnsureFederationReplicaResult{}, err
		}
		p.hubEventFeatures = features
		p.preflightCredential = credential
	}

	// Taken before the replica mutex, the same order as rebind.
	p.drained = releaseAdoption != nil || p.Relay != nil
	if !p.drained {
		finishDrain, err := drainSyncForAccessChange(ctx, store, p)
		if err != nil {
			return EnsureFederationReplicaResult{}, err
		}
		if finishDrain != nil {
			p.drained = true
			defer finishDrain()
		}
	}
	EnsureFederationReplicaMu.Lock()
	defer EnsureFederationReplicaMu.Unlock()
	if revalidateProject {
		project, err := lookupProject()
		if err != nil && !errors.Is(err, db.ErrNotFound) {
			return EnsureFederationReplicaResult{}, err
		}
		if (err == nil && (project.ID != adoptionProjectID || (adoptionProjectID != 0 && (project.UID != selectedProject.UID || project.Name != selectedProject.Name || (project.DeletedAt == nil) != (selectedProject.DeletedAt == nil))))) || (errors.Is(err, db.ErrNotFound) && adoptionProjectID != 0) {
			return EnsureFederationReplicaResult{}, ErrFederationReplicaBindingConflict
		}
	}

	if adoptionProjectID != 0 {
		_, err := store.FederationBindingByProject(ctx, adoptionProjectID)
		if err == nil {
			return EnsureFederationReplicaResult{}, ErrFederationReplicaBindingConflict
		}
		if !errors.Is(err, db.ErrNotFound) {
			return EnsureFederationReplicaResult{}, err
		}
	}
	if p.preflightCredential != nil {
		credential, err := adoptionEffectiveCredential(ctx, credentials, p, adoptionProjectID, store)
		if err != nil {
			return EnsureFederationReplicaResult{}, err
		}
		if !credential.Equal(*p.preflightCredential) {
			return EnsureFederationReplicaResult{}, NewFederationReplicaError(ErrFederationReplicaCredentialConflict, "federation credential changed while contacting the hub", "retry adoption")
		}
	}

	if p.ExpectedCredential != nil {
		if _, ok := credentials.(config.FederationCredentialReplacer); !ok {
			return EnsureFederationReplicaResult{}, CredentialIOError("exact enrollment candidate activation is unavailable")
		}
		if credentials == nil {
			return EnsureFederationReplicaResult{}, CredentialIOError("read enrollment candidate before setup")
		}
		current, found, err := credentials.FederationCredential(ctx, p.HubProjectUID)
		if err != nil {
			return EnsureFederationReplicaResult{}, CredentialIOError("read enrollment candidate before setup")
		}
		if !found || !current.Equal(*p.ExpectedCredential) {
			return EnsureFederationReplicaResult{}, NewFederationReplicaError(ErrFederationReplicaReservationChanged, "enrollment candidate changed while contacting the hub", "retry after resolving the current credential")
		}
	}
	if err := revalidateManagedReservation(ctx, credentials, p); err != nil {
		return EnsureFederationReplicaResult{}, err
	}
	if err := rejectConflictingManagedReservation(ctx, credentials, p); err != nil {
		return EnsureFederationReplicaResult{}, err
	}
	if err := ensureFederationReplicaCredentialTarget(ctx, store, credentials, p); err != nil {
		return EnsureFederationReplicaResult{}, err
	}
	if err := ensureFederationReplicaCredentialRekey(ctx, store, credentials, p); err != nil {
		return EnsureFederationReplicaResult{}, err
	}
	// Rejoin without new source references retains the explicit signing choice.
	// Target conflicts have already been rejected above.
	if credentials != nil && p.Credential.Token != "" && p.Credential.Signing == nil {
		existing, found, err := credentials.FederationCredential(ctx, p.HubProjectUID)
		if err != nil {
			return EnsureFederationReplicaResult{}, CredentialIOError("read federation signing selection")
		}
		if found && existing.Signing != nil {
			p.Credential.Signing = existing.Signing
		}
	}

	if err := replaceProviderBoundActor(ctx, store, p); err != nil {
		return EnsureFederationReplicaResult{}, err
	}
	result, err := ensureReplicaBindingOrAdopt(ctx, store, p)
	if releaseAdoption != nil {
		releaseAdoption()
		releaseAdoption = nil
	}
	if p.ProjectResetSink != nil {
		for _, projectID := range result.ResetProjectIDs {
			p.ProjectResetSink(projectID, result.ResetAfterEventID)
		}
	}
	if result.CreatedEvent != nil && p.ProjectEventSink != nil {
		p.ProjectEventSink(*result.CreatedEvent)
	}
	if err != nil {
		return result, err
	}
	if p.Relay != nil {
		var beforeCredential config.FederationCredential
		var hadCredential bool
		if credentials != nil {
			beforeCredential, hadCredential, err = credentials.FederationCredential(ctx, result.Project.UID)
			if err != nil {
				return result, CredentialIOError("read relay credential before drain")
			}
			if beforeCredential.LeavePending {
				return result, NewFederationReplicaError(ErrFederationReplicaLeavePending, "explicit federation leave is pending", "finish the pending leave before reconnecting")
			}
		}
		key := FederationReplicaOperationKey(store, p.ProjectName, p.Credential)
		beforeLeave := FederationReplicaTransitions.State(key)
		// Rebind acquires the project gate before the global replica mutex.
		// Match that order while waiting for network-bound sync to drain.
		EnsureFederationReplicaMu.Unlock()
		finish, gateErr := federationcoord.BeginRebind(ctx, federationcoord.Key(store.InstanceUID(), result.Project.ID), store, result.Project.ID)
		EnsureFederationReplicaMu.Lock()
		if gateErr != nil {
			return result, gateErr
		}
		defer finish()
		if FederationReplicaTransitions.State(key) != beforeLeave {
			return result, NewFederationReplicaError(ErrFederationReplicaLeavePending, "explicit federation leave is pending", "finish the pending leave before reconnecting")
		}
		currentProject, currentErr := store.ProjectByUID(ctx, p.HubProjectUID)
		if currentErr != nil || currentProject.ID != result.Project.ID || currentProject.Name != p.ProjectName || currentProject.DeletedAt != nil {
			return result, ErrFederationReplicaBindingConflict
		}
		currentBinding, currentErr := store.FederationBindingByProject(ctx, currentProject.ID)
		if currentErr != nil || !currentBinding.Enabled || len(replicaBindingConflictDetails(currentBinding, p)) > 0 {
			return result, ErrFederationReplicaBindingConflict
		}
		result.Project, result.Binding = currentProject, currentBinding
		if credentials != nil {
			current, found, readErr := credentials.FederationCredential(ctx, currentProject.UID)
			if readErr != nil {
				return result, CredentialIOError("read relay credential after drain")
			}
			if found != hadCredential || (found && !current.Equal(beforeCredential)) || (p.ExpectedCredential != nil && (!found || !current.Equal(*p.ExpectedCredential))) {
				return result, NewFederationReplicaError(ErrFederationReplicaReservationChanged, "enrollment candidate changed during transport drain", "retry after resolving the current credential")
			}
		}
		if err := revalidateManagedReservation(ctx, credentials, p); err != nil {
			return result, err
		}
		if err := federationcoord.PinRelayRootAuthority(ctx, store, *p.Relay); err != nil {
			return result, err
		}
		if !result.Binding.PushEnabled {
			result.Binding, err = enableReplicaPush(ctx, store, result.Project.ID)
			if err != nil {
				return result, err
			}
		}
		result.Binding, err = store.SetRelayBindingConfig(ctx, result.Project.ID, replicaRelayConfig(p))
		if err != nil {
			return result, err
		}
	}
	if p.Credential.Token != "" {
		if credentials == nil {
			return result, CredentialIOError(
				"store federation replica credential",
			)
		}
		var credentialErr error
		if p.ExpectedCredential != nil {
			credentialErr = credentials.(config.FederationCredentialReplacer).ReplaceFederationCredential(ctx, config.FederationCredentialReplacement{
				ProjectUID: result.Project.UID, Expected: *p.ExpectedCredential, Replacement: p.Credential,
			})
		} else {
			credentialErr = credentials.StoreFederationCredential(ctx, result.Project.UID, p.Credential)
		}
		if credentialErr != nil {
			if errors.Is(credentialErr, config.ErrFederationCredentialConflict) {
				if p.ExpectedCredential != nil {
					return result, NewFederationReplicaError(ErrFederationReplicaReservationChanged, "enrollment candidate changed before activation", "retry after resolving the current credential")
				}
				return result, credentialErr
			}
			return result, CredentialIOError("store federation replica credential")
		}
	}
	if p.PushEnabled && !result.Binding.PushEnabled {
		result.Binding, err = enableReplicaPush(ctx, store, result.Project.ID)
		if err != nil {
			return result, err
		}
	}
	FederationReplicaTransitions.ClearLeave(
		FederationReplicaOperationKey(store, p.ProjectName, p.Credential),
	)
	return result, nil
}

// drainSyncForAccessChange waits for running syncs and holds new ones while
// an attached replica's bound actor moves or push turns on or off. A sync
// turn reads the binding once; one that started read-only resets the project
// without checking for local changes, which would delete changes made after
// writes turn on. A request to stop pushing always waits, because another join
// can turn push on before it finishes. It returns nil when the join need not
// wait. Everything after the drain rereads the binding. A relay binding drains
// later, after its binding is ensured.
func drainSyncForAccessChange(ctx context.Context, store db.Storage, p EnsureFederationReplicaParams) (func(), error) {
	// The binding is ensured by the hub project's UID, even when the request
	// names another local project.
	project, err := store.ProjectByUID(ctx, p.HubProjectUID)
	if errors.Is(err, db.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	binding, err := store.FederationBindingByProject(ctx, project.ID)
	if errors.Is(err, db.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	startsPush := p.PushEnabled && !binding.PushEnabled
	// A binding for another hub project conflicts later; it has no sync to
	// drain for this one.
	if binding.HubProjectUID != p.HubProjectUID ||
		!p.StopPush && !startsPush && strings.TrimSpace(binding.Actor) == strings.TrimSpace(p.Credential.Actor) {
		return nil, nil
	}
	return federationcoord.BeginRebind(ctx, federationcoord.Key(store.InstanceUID(), project.ID), store, project.ID)
}

// replaceProviderBoundActor moves an attached replica to the actor of the
// approval that replaced its earlier one. The binding must still name the
// replaced actor and the same hub project.
func replaceProviderBoundActor(ctx context.Context, store db.Storage, p EnsureFederationReplicaParams) error {
	from, to := strings.TrimSpace(p.ReplacesBoundActor), strings.TrimSpace(p.Credential.Actor)
	if from == "" || from == to {
		return nil
	}
	project, err := store.ProjectByUID(ctx, p.HubProjectUID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return ErrFederationReplicaBindingConflict
		}
		return err
	}
	binding, err := store.FederationBindingByProject(ctx, project.ID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return ErrFederationReplicaBindingConflict
		}
		return err
	}
	if binding.HubProjectUID != p.HubProjectUID || binding.HubProjectID != p.HubProjectID {
		return ErrFederationReplicaBindingConflict
	}
	_, err = store.ReplaceFederationBoundActorWhenSettled(ctx, project.ID, store.InstanceUID(), from, to)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, db.ErrFederationBoundActorChanged):
		return ErrFederationReplicaBindingConflict
	case federationReplicaWorkOpen(err):
		return errors.Join(ErrFederationProviderIntentChangeBlocked, err)
	default:
		return err
	}
}

func federationReplicaWorkOpen(err error) bool {
	return errors.Is(err, db.ErrFederationPushPending) || errors.Is(err, db.ErrFederationClaimsHeld) ||
		errors.Is(err, db.ErrFederationRunsActive) || errors.Is(err, db.ErrFederationResetBlockedByPendingPush)
}

func revalidateManagedReservation(
	ctx context.Context,
	credentials config.FederationCredentialStore,
	p EnsureFederationReplicaParams,
) error {
	if p.ManagedReservation == nil {
		return nil
	}
	managed, err := managedCredentialStore(credentials)
	if err != nil {
		return err
	}
	var match config.FederationManagedCredentialReservation
	var found bool
	if p.ManagedReservation.Expected.Provider != nil {
		match, found, err = config.FindProjectManagedCredential(ctx, managed, p.ManagedReservation.ProjectUID, p.ProjectName)
	} else {
		match, found, err = managed.FindManagedFederationCredential(ctx, p.ProjectName)
	}
	if err != nil {
		if errors.Is(err, config.ErrFederationCredentialConflict) {
			return NewFederationReplicaError(
				ErrFederationReplicaCredentialConflict,
				"managed federation reservations for the project disagree",
				"resolve the credential conflict, then retry reconciliation",
			)
		}
		return CredentialIOError("read managed reservation")
	}
	if !found ||
		match.ProjectUID != p.ManagedReservation.ProjectUID ||
		!match.Credential.Equal(p.ManagedReservation.Expected) {
		return NewFederationReplicaError(
			ErrFederationReplicaReservationChanged,
			"managed federation reservation changed while contacting the hub",
			"retry reconciliation or run kata federation leave for the project",
		)
	}
	return nil
}

func rejectConflictingManagedReservation(
	ctx context.Context,
	credentials config.FederationCredentialStore,
	p EnsureFederationReplicaParams,
) error {
	finder, ok := credentials.(config.FederationManagedCredentialStore)
	if !ok {
		return nil
	}
	var match config.FederationManagedCredentialReservation
	var found bool
	var err error
	if p.Credential.Provider != nil {
		match, found, err = config.FindProjectManagedCredential(ctx, finder, p.Credential.Provider.LocalProjectUID, p.ProjectName)
	} else {
		match, found, err = finder.FindManagedFederationCredential(ctx, p.ProjectName)
	}
	if err != nil {
		if errors.Is(err, config.ErrFederationCredentialConflict) {
			return NewFederationReplicaError(
				ErrFederationReplicaCredentialConflict,
				"managed federation reservations for the project disagree",
				"",
			)
		}
		return CredentialIOError("read managed federation reservation")
	}
	if !found {
		return nil
	}
	reservation := match.Credential
	reservationOrigin, reservationOriginErr := httpurl.CanonicalHTTPOrigin(reservation.HubURL)
	requestedOrigin, requestedOriginErr := httpurl.CanonicalHTTPOrigin(p.HubURL)
	if reservationOriginErr != nil ||
		requestedOriginErr != nil ||
		reservationOrigin != requestedOrigin ||
		reservation.HubProjectID != p.HubProjectID ||
		reservation.Token != p.Credential.Token {
		return NewFederationReplicaError(
			ErrFederationReplicaCredentialConflict,
			"managed federation reservation conflicts with requested adoption",
			"",
		)
	}
	return nil
}

func validateExistingReplicaCredentialCapabilities(
	binding db.FederationBinding,
	p EnsureFederationReplicaParams,
) error {
	if binding.PushEnabled && p.Credential.Token != "" &&
		!FederationCapabilitiesContain(p.Credential.Capabilities, "push") {
		return NewFederationReplicaError(
			errFederationReplicaCapabilityMismatch,
			"push-enabled federation replica credentials require push capability",
			"",
		)
	}
	return nil
}

func normalizeFederationReplicaParams(
	p EnsureFederationReplicaParams,
) (EnsureFederationReplicaParams, error) {
	p.ProjectName = strings.TrimSpace(p.ProjectName)
	if strings.TrimSpace(p.HubURL) == "" || p.HubProjectID <= 0 || p.HubProjectUID == "" ||
		p.ProjectName == "" || p.ReplayHorizonEventID <= 0 {
		return EnsureFederationReplicaParams{}, NewFederationReplicaError(
			ErrFederationReplicaInvalidInput,
			"hub_url, hub_project_id, hub_project_uid, project_name, and replay_horizon_event_id are required",
			"",
		)
	}
	hubBaseURL, err := normalizeFederationHubBaseURL(p.HubURL)
	if err != nil {
		return EnsureFederationReplicaParams{}, NewFederationReplicaError(
			ErrFederationReplicaInvalidInput,
			err.Error(),
			"",
		)
	}
	p.HubURL = hubBaseURL
	if source := p.Credential.Signing; source != nil {
		canonicalSource := *source
		if canonicalSource.HubURL != "" {
			canonicalSource.HubURL, err = normalizeFederationHubBaseURL(canonicalSource.HubURL)
		}
		if err != nil || (canonicalSource.HubURL != "" && canonicalSource.HubURL != hubBaseURL) || signingpolicy.ValidatePolicy(hubBaseURL, []signingpolicy.Key{{Source: canonicalSource, EnrollmentID: 1}}) != nil {
			return EnsureFederationReplicaParams{}, NewFederationReplicaError(ErrFederationReplicaInvalidInput, "invalid or unavailable federation signing source", "")
		}
		p.Credential.Signing = &canonicalSource
	}

	if !katauid.Valid(p.HubProjectUID) {
		return EnsureFederationReplicaParams{}, NewFederationReplicaError(
			ErrFederationReplicaInvalidInput, "hub_project_uid must be a valid UID", "",
		)
	}
	if err := config.ValidateProjectName(p.ProjectName); err != nil {
		return EnsureFederationReplicaParams{}, NewFederationReplicaError(
			ErrFederationReplicaInvalidInput, err.Error(), "",
		)
	}

	p.Credential.Actor = strings.TrimSpace(p.Credential.Actor)
	if err := db.ValidateTokenActor(p.Credential.Actor); err != nil {
		return EnsureFederationReplicaParams{}, NewFederationReplicaError(
			ErrFederationReplicaInvalidInput, err.Error(), "",
		)
	}
	capabilities, err := normalizedReplicaCapabilities(p.Credential.Capabilities)
	if err != nil {
		return EnsureFederationReplicaParams{}, err
	}
	p.Credential.Capabilities = capabilities
	if p.Relay != nil {
		if !p.PushEnabled || !FederationCapabilitiesContain(capabilities, "pull") || !FederationCapabilitiesContain(capabilities, "push") || p.Relay.Root.ProjectUID != p.HubProjectUID {
			return EnsureFederationReplicaParams{}, NewFederationReplicaError(ErrFederationReplicaInvalidInput, "relay requires a matching project and bidirectional grant", "")
		}
		if err := db.ValidateTokenActor(p.RelayLocalActor); err != nil {
			return EnsureFederationReplicaParams{}, NewFederationReplicaError(ErrFederationReplicaInvalidInput, "invalid local relay account", "")
		}
	}
	if p.PushEnabled && !FederationCapabilitiesContain(capabilities, "push") {
		return EnsureFederationReplicaParams{}, NewFederationReplicaError(
			errFederationReplicaCapabilityMismatch,
			"push-enabled federation replica requires push capability",
			"",
		)
	}
	if p.AdoptExisting {
		if p.AttachEmpty {
			return EnsureFederationReplicaParams{}, NewFederationReplicaError(
				ErrFederationReplicaInvalidInput, "choose empty attachment or adoption, not both", "",
			)
		}
		if !p.PushEnabled {
			return EnsureFederationReplicaParams{}, NewFederationReplicaError(
				errFederationReplicaCapabilityMismatch,
				"adopting an existing project requires push to be enabled",
				"",
			)
		}
		if !FederationCapabilitiesContain(capabilities, "pull") ||
			!FederationCapabilitiesContain(capabilities, "push") {
			return EnsureFederationReplicaParams{}, NewFederationReplicaError(
				errFederationReplicaCapabilityMismatch,
				"adopting an existing project requires pull and push capabilities",
				"",
			)
		}
	}
	if p.CredentialRekey != nil {
		if (!p.AdoptExisting && !p.AttachEmpty) ||
			!katauid.Valid(p.CredentialRekey.ProjectUID) ||
			p.CredentialRekey.ProjectUID == p.HubProjectUID {
			return EnsureFederationReplicaParams{}, NewFederationReplicaError(
				ErrFederationReplicaInvalidInput,
				"credential rekey requires a distinct valid attachment source project UID",
				"",
			)
		}
	}
	if p.Credential.Token != "" {
		credentialBaseURL, err := normalizeFederationHubBaseURL(p.Credential.HubURL)
		if err != nil {
			return EnsureFederationReplicaParams{}, NewFederationReplicaError(
				ErrFederationReplicaInvalidInput,
				err.Error(),
				"",
			)
		}
		if credentialBaseURL != hubBaseURL || p.Credential.HubProjectID != p.HubProjectID {
			return EnsureFederationReplicaParams{}, NewFederationReplicaError(
				ErrFederationReplicaInvalidInput,
				"credential hub target must match the requested federation hub",
				"",
			)
		}
		p.Credential.HubURL = credentialBaseURL
	}
	effectiveAllowInsecure, err := httpurl.EffectiveHTTPAllowInsecure(
		p.HubURL, p.Credential.AllowInsecure,
	)
	if err != nil {
		return EnsureFederationReplicaParams{}, NewFederationReplicaError(
			ErrFederationReplicaInvalidInput,
			"hub_url must be a valid HTTP(S) base URL",
			"",
		)
	}
	p.Credential.AllowInsecure = effectiveAllowInsecure
	return p, nil
}

func normalizeFederationHubBaseURL(raw string) (string, error) {
	baseURL, err := httpurl.CanonicalHTTPBaseURL(raw)
	if err != nil {
		return "", errors.New(
			"hub_url must be an HTTP(S) base URL without user info, query, or fragment",
		)
	}
	return baseURL, nil
}

func normalizedReplicaCapabilities(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", nil
	}
	capabilities, err := db.CanonicalFederationCapabilities(raw)
	if err != nil {
		return "", NewFederationReplicaError(ErrFederationReplicaInvalidInput, err.Error(), "")
	}
	return capabilities, nil
}

// FederationCapabilitiesContain reports whether a comma-separated capability
// list has want.
func FederationCapabilitiesContain(capabilities, want string) bool {
	for part := range strings.SplitSeq(capabilities, ",") {
		if strings.TrimSpace(part) == want {
			return true
		}
	}
	return false
}

func ensureFederationReplicaCredentialTarget(
	ctx context.Context,
	store db.Storage,
	credentials config.FederationCredentialStore,
	p EnsureFederationReplicaParams,
) error {
	if credentials == nil {
		if p.Credential.Token == "" {
			return nil
		}
		return CredentialIOError("read federation replica credential")
	}
	existing, ok, err := credentials.FederationCredential(ctx, p.HubProjectUID)
	if err != nil {
		if errors.Is(err, config.ErrFederationCredentialConflict) {
			return err
		}
		return CredentialIOError("read federation replica credential")
	}
	if !ok {
		return nil
	}
	if existing.NativeLeave != nil {
		return NewFederationReplicaError(
			ErrFederationReplicaLeavePending,
			"explicit federation leave is pending",
			"abort or finish the leave before reconnecting",
		)
	}
	if existing.Provider != nil && !existing.Equal(p.Credential) {
		return federationReplicaCredentialTargetConflict(
			ctx, store, p,
			"existing provider operation differs from the requested credential",
		)
	}
	existingBaseURL, err := httpurl.CanonicalHTTPBaseURL(existing.HubURL)
	if err != nil {
		return federationReplicaCredentialTargetConflict(
			ctx, store, p,
			"existing federation credential has an invalid hub_url",
		)
	}
	requestedBaseURL, _ := httpurl.CanonicalHTTPBaseURL(p.Credential.HubURL)
	existingAllowInsecure, existingPolicyErr := httpurl.EffectiveHTTPAllowInsecure(
		existing.HubURL, existing.AllowInsecure,
	)
	requestedAllowInsecure, requestedPolicyErr := httpurl.EffectiveHTTPAllowInsecure(
		p.Credential.HubURL, p.Credential.AllowInsecure,
	)
	if existingBaseURL != requestedBaseURL || existingPolicyErr != nil || requestedPolicyErr != nil ||
		existingAllowInsecure != requestedAllowInsecure {
		return federationReplicaCredentialTargetConflict(
			ctx, store, p,
			"existing federation credential targets another hub endpoint",
		)
	}
	if existing.HubProjectID != p.Credential.HubProjectID ||
		(p.Credential.Token != "" && existing.ManagedByConfig && existing.Token != p.Credential.Token) {
		return federationReplicaCredentialTargetConflict(
			ctx, store, p,
			"existing federation credential differs from the requested hub",
		)
	}
	return nil
}

func federationReplicaCredentialTargetConflict(
	ctx context.Context,
	store db.Storage,
	p EnsureFederationReplicaParams,
	credentialMessage string,
) error {
	project, err := store.ProjectByUID(ctx, p.HubProjectUID)
	if err == nil {
		binding, bindingErr := store.FederationBindingByProject(ctx, project.ID)
		if bindingErr == nil {
			if details := replicaBindingConflictDetails(binding, p); len(details) > 0 {
				return NewFederationReplicaError(
					ErrFederationReplicaBindingConflict,
					"existing federation binding differs from the requested hub: "+
						strings.Join(details, ", "),
					"",
				)
			}
		} else if !errors.Is(bindingErr, db.ErrNotFound) {
			return fmt.Errorf(
				"read existing federation binding after credential conflict: %w",
				bindingErr,
			)
		}
	} else if !errors.Is(err, db.ErrNotFound) {
		return fmt.Errorf(
			"read existing federation project after credential conflict: %w",
			err,
		)
	}
	return NewFederationReplicaError(
		ErrFederationReplicaCredentialConflict,
		credentialMessage,
		"",
	)
}

func ensureFederationReplicaCredentialRekey(
	ctx context.Context,
	store db.Storage,
	credentials config.FederationCredentialStore,
	p EnsureFederationReplicaParams,
) error {
	source := p.CredentialRekey
	if source == nil && (p.AdoptExisting || p.AttachEmpty) {
		project, err := store.ProjectByNameIncludingArchived(ctx, p.ProjectName)
		if err != nil && !errors.Is(err, db.ErrNotFound) {
			return fmt.Errorf("resolve federation credential adoption source: %w", err)
		}
		if err == nil && project.UID != p.HubProjectUID {
			if credentials == nil {
				return CredentialIOError("read federation credential adoption source")
			}
			existing, ok, readErr := credentials.FederationCredential(ctx, project.UID)
			if readErr != nil {
				if errors.Is(readErr, config.ErrFederationCredentialConflict) {
					return readErr
				}
				return CredentialIOError("read federation credential adoption source")
			}
			if ok {
				if !existing.Equal(p.Credential) {
					return NewFederationReplicaError(
						ErrFederationReplicaCredentialConflict,
						"standalone project credential differs from the requested credential",
						"",
					)
				}
				source = &FederationReplicaCredentialRekeySource{
					ProjectUID: project.UID,
					Expected:   existing,
				}
			}
		}
	}
	if source == nil {
		return nil
	}
	sourceProject, err := store.ProjectByUID(ctx, source.ProjectUID)
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		return fmt.Errorf("resolve federation credential rekey source: %w", err)
	}
	if err == nil {
		if _, bindingErr := store.FederationBindingByProject(ctx, sourceProject.ID); bindingErr == nil {
			return NewFederationReplicaError(
				ErrFederationReplicaBindingConflict,
				"federation credential adoption source is already bound",
				"",
			)
		} else if !errors.Is(bindingErr, db.ErrNotFound) {
			return fmt.Errorf("read federation credential rekey source binding: %w", bindingErr)
		}
	}
	managed, err := managedCredentialStore(credentials)
	if err != nil {
		return err
	}
	if err := managed.RekeyFederationCredential(ctx, config.FederationCredentialRekey{
		FromProjectUID: source.ProjectUID,
		ToProjectUID:   p.HubProjectUID,
		Expected:       source.Expected,
		Replacement:    p.Credential,
	}); err != nil {
		if errors.Is(err, config.ErrFederationCredentialConflict) {
			return NewFederationReplicaError(
				ErrFederationReplicaCredentialConflict,
				"federation credential rekey lost a concurrent update",
				"",
			)
		}
		return CredentialIOError("rekey federation replica credential")
	}
	return nil
}

func managedCredentialStore(
	credentials config.FederationCredentialStore,
) (config.FederationManagedCredentialStore, error) {
	managed, ok := credentials.(config.FederationManagedCredentialStore)
	if !ok {
		return nil, fmt.Errorf(
			"%w: credential store lacks managed federation operations",
			ErrFederationReplicaCredentialIO,
		)
	}
	return managed, nil
}

// CredentialIOError reports that the credential store failed during operation.
func CredentialIOError(operation string) error {
	return fmt.Errorf("%w: %s", ErrFederationReplicaCredentialIO, operation)
}

func ensureReplicaBindingOrAdopt(
	ctx context.Context,
	store db.Storage,
	p EnsureFederationReplicaParams,
) (EnsureFederationReplicaResult, error) {
	if p.AdoptExisting || p.AttachEmpty {
		if result, adopted, err := adoptExistingReplica(ctx, store, p); err != nil {
			return EnsureFederationReplicaResult{}, err
		} else if adopted {
			return EnsureFederationReplicaResult{
				Project:               result.Project,
				Binding:               result.Binding,
				Adopted:               p.AdoptExisting,
				AdoptionSnapshotCount: result.AdoptionSnapshotCount,
				CreatedEvent:          result.CreatedEvent,
				ResetProjectIDs:       result.ResetProjectIDs,
				ResetAfterEventID:     result.ResetAfterEventID,
			}, nil
		}
	}
	ensured, err := ensureReplicaBinding(ctx, store, p, false)
	if err != nil {
		return EnsureFederationReplicaResult{
			Project: ensured.Project, Binding: ensured.Binding, CreatedEvent: ensured.CreatedEvent,
		}, err
	}
	return EnsureFederationReplicaResult{
		Project: ensured.Project, Binding: ensured.Binding, CreatedEvent: ensured.CreatedEvent,
		PushTurnedOff: ensured.PushTurnedOff,
	}, nil
}

func adoptExistingReplica(
	ctx context.Context,
	store db.Storage,
	p EnsureFederationReplicaParams,
) (db.AdoptProjectIntoFederationResult, bool, error) {
	projectName := p.ProjectName
	if project, err := store.ProjectByUID(ctx, p.HubProjectUID); err == nil {
		retained, err := store.IsFederationRetainedProject(ctx, project.UID)
		if err != nil {
			return db.AdoptProjectIntoFederationResult{}, false, fmt.Errorf("check retained federation project: %w", err)
		}
		if project.DeletedAt != nil || retained {
			if !retained {
				return db.AdoptProjectIntoFederationResult{}, false, NewFederationReplicaError(
					errFederationReplicaProjectCollision,
					"hub project UID belongs to an archived local project",
					"",
				)
			}
			if project.Name != projectName {
				if _, err := store.ProjectByNameIncludingArchived(ctx, projectName); err == nil {
					return db.AdoptProjectIntoFederationResult{}, false, NewFederationReplicaError(errFederationReplicaProjectCollision, "local project name already exists", "")
				} else if !errors.Is(err, db.ErrNotFound) {
					return db.AdoptProjectIntoFederationResult{}, false, fmt.Errorf("lookup local project name: %w", err)
				}
				var event *db.Event
				project, event, _, err = store.RenameProjectAndEvent(ctx, project.ID, projectName, p.Credential.Actor)
				if err != nil {
					return db.AdoptProjectIntoFederationResult{}, false, fmt.Errorf("rename retained federation project: %w", err)
				}
				if event != nil && p.ProjectEventSink != nil {
					p.ProjectEventSink(*event)
				}
			}
			ensured, err := ensureReplicaBinding(ctx, store, p, true)
			if err != nil {
				return db.AdoptProjectIntoFederationResult{}, false, err
			}
			var event *db.Event
			project, event, _, err = store.RestoreProject(ctx, project.ID, p.Credential.Actor)
			if err != nil {
				return db.AdoptProjectIntoFederationResult{}, false, fmt.Errorf("restore retained federation project: %w", err)
			}
			if event != nil && p.ProjectEventSink != nil {
				p.ProjectEventSink(*event)
			}
			// Restore clears the placeholder marker only once the project is bound.
			return db.AdoptProjectIntoFederationResult{Project: project, Binding: ensured.Binding}, true, nil
		}
		binding, bindErr := store.FederationBindingByProject(ctx, project.ID)
		if bindErr != nil {
			if errors.Is(bindErr, db.ErrNotFound) {
				if project.Name != projectName {
					return db.AdoptProjectIntoFederationResult{}, false, NewFederationReplicaError(
						errFederationReplicaProjectCollision,
						fmt.Sprintf(
							"hub project UID belongs to local project %q; cannot adopt local project %q",
							project.Name, projectName,
						),
						"",
					)
				}
				// An explicit adoption on an unbound UID-holder is the
				// actor-safe transmission path for existing local events.
				result, err := store.AdoptProjectIntoFederation(ctx, db.AdoptProjectIntoFederationParams{
					ProjectID:            project.ID,
					HubURL:               p.HubURL,
					HubProjectID:         p.HubProjectID,
					HubProjectUID:        p.HubProjectUID,
					ReplayHorizonEventID: p.ReplayHorizonEventID,
					Actor:                p.Credential.Actor,
					AllowInsecure:        p.Credential.AllowInsecure,
					EmptyOnly:            p.AttachEmpty,
					HubEventFeatures:     p.hubEventFeatures,
				})
				if err != nil {
					if p.AttachEmpty && errors.Is(err, db.ErrFederationProjectNotEmpty) {
						// The unbound same-UID project is a rejoin, so retain its history.
						return db.AdoptProjectIntoFederationResult{}, false, nil
					}
					if errors.Is(err, db.ErrIssueSyncFederationBinding) {
						return db.AdoptProjectIntoFederationResult{}, false, NewFederationReplicaError(
							errFederationReplicaIssueSyncConflict,
							"project has issue sync enabled; run GitHub sync on the federation hub, or disable issue sync before joining this project as a spoke",
							"",
						)
					}
					if errors.Is(err, db.ErrExternalRootFederationConflict) {
						return db.AdoptProjectIntoFederationResult{}, false, externalRootFederationReplicaError()
					}
					return db.AdoptProjectIntoFederationResult{}, false,
						fmt.Errorf("adopt existing federation replica: %w", err)
				}
				return result, true, nil
			}
			return db.AdoptProjectIntoFederationResult{}, false,
				fmt.Errorf("read existing federation binding: %w", bindErr)
		}
		if details := replicaBindingConflictDetails(binding, p); len(details) > 0 {
			return db.AdoptProjectIntoFederationResult{}, false, NewFederationReplicaError(
				ErrFederationReplicaBindingConflict,
				"existing federation binding differs from the requested hub: "+strings.Join(details, ", "),
				"",
			)
		}
		if project.Name != projectName {
			return db.AdoptProjectIntoFederationResult{}, false, NewFederationReplicaError(
				errFederationReplicaProjectCollision,
				fmt.Sprintf(
					"hub project UID is already bound to local project %q; cannot adopt local project %q",
					project.Name, projectName,
				),
				"",
			)
		}
		return db.AdoptProjectIntoFederationResult{}, false, nil
	} else if !errors.Is(err, db.ErrNotFound) {
		return db.AdoptProjectIntoFederationResult{}, false,
			fmt.Errorf("lookup federation project UID: %w", err)
	}
	existing, err := store.ProjectByNameIncludingArchived(ctx, projectName)
	if errors.Is(err, db.ErrNotFound) {
		return db.AdoptProjectIntoFederationResult{}, false, NewFederationReplicaError(
			errFederationReplicaProjectNotFound,
			"adoption requested but no local project exists with this name",
			"",
		)
	}
	if err != nil {
		return db.AdoptProjectIntoFederationResult{}, false,
			fmt.Errorf("lookup federation project name: %w", err)
	}
	if existing.UID == p.HubProjectUID {
		return db.AdoptProjectIntoFederationResult{}, false, NewFederationReplicaError(
			errFederationReplicaProjectCollision,
			"hub project UID already exists locally but is not bound to federation",
			"",
		)
	}
	if existing.DeletedAt != nil {
		return db.AdoptProjectIntoFederationResult{}, true, NewFederationReplicaError(
			errFederationReplicaProjectCollision,
			"a deleted project with this name cannot be adopted into federation",
			"",
		)
	}
	if binding, err := store.FederationBindingByProject(ctx, existing.ID); err == nil {
		return db.AdoptProjectIntoFederationResult{}, true, NewFederationReplicaError(
			ErrFederationReplicaBindingConflict,
			fmt.Sprintf("project already has %q federation binding", binding.Role),
			"",
		)
	} else if !errors.Is(err, db.ErrNotFound) {
		return db.AdoptProjectIntoFederationResult{}, true,
			fmt.Errorf("read adoption target federation binding: %w", err)
	}
	result, err := store.AdoptProjectIntoFederation(ctx, db.AdoptProjectIntoFederationParams{
		ProjectID:            existing.ID,
		HubURL:               p.HubURL,
		HubProjectID:         p.HubProjectID,
		HubProjectUID:        p.HubProjectUID,
		ReplayHorizonEventID: p.ReplayHorizonEventID,
		Actor:                p.Credential.Actor,
		AllowInsecure:        p.Credential.AllowInsecure,
		EmptyOnly:            p.AttachEmpty,
		HubEventFeatures:     p.hubEventFeatures,
	})
	if err != nil {
		if errors.Is(err, db.ErrIssueSyncFederationBinding) {
			return db.AdoptProjectIntoFederationResult{}, true, NewFederationReplicaError(
				errFederationReplicaIssueSyncConflict,
				"project has issue sync enabled; run GitHub sync on the federation hub, or disable issue sync before joining this project as a spoke",
				"",
			)
		}
		if errors.Is(err, db.ErrExternalRootFederationConflict) {
			return db.AdoptProjectIntoFederationResult{}, true, externalRootFederationReplicaError()
		}
		return db.AdoptProjectIntoFederationResult{}, true,
			fmt.Errorf("adopt federation replica: %w", err)
	}
	return result, true, nil
}

type ensuredReplicaBinding struct {
	Project       db.Project
	Binding       db.FederationBinding
	CreatedEvent  *db.Event
	PushTurnedOff bool
}

func ensureReplicaBinding(
	ctx context.Context,
	store db.Storage,
	p EnsureFederationReplicaParams,
	allowRetained bool,
) (ensuredReplicaBinding, error) {
	projectName := p.ProjectName
	project, err := store.ProjectByUID(ctx, p.HubProjectUID)
	createdProject := false
	var createdEvent *db.Event
	if errors.Is(err, db.ErrNotFound) {
		if existing, lookupErr := store.ProjectByNameIncludingArchived(ctx, projectName); lookupErr == nil {
			if existing.UID != p.HubProjectUID {
				return ensuredReplicaBinding{}, NewFederationReplicaError(
					errFederationReplicaProjectCollision,
					"a project with this name already has a different UID; rerun with --adopt-existing --push to adopt it into federation",
					"",
				)
			}
		} else if !errors.Is(lookupErr, db.ErrNotFound) {
			return ensuredReplicaBinding{},
				fmt.Errorf("lookup federation project name: %w", lookupErr)
		}
		var event db.Event
		project, event, err = store.CreateProjectWithUIDAndEvent(
			ctx, projectName, p.HubProjectUID, p.Credential.Actor,
		)
		if err != nil {
			return ensuredReplicaBinding{},
				fmt.Errorf("create federation replica project: %w", err)
		}
		createdEvent = &event
		createdProject = true
	} else if err != nil {
		return ensuredReplicaBinding{},
			fmt.Errorf("lookup federation project UID: %w", err)
	} else if project.DeletedAt != nil && !allowRetained {
		return ensuredReplicaBinding{}, NewFederationReplicaError(
			errFederationReplicaProjectCollision,
			fmt.Sprintf(
				"an archived local project %q already has the hub project UID; restore it with `kata projects restore` first",
				project.Name,
			),
			"",
		)
	}
	partial := ensuredReplicaBinding{Project: project, CreatedEvent: createdEvent}

	replayHorizon := p.ReplayHorizonEventID
	cursor := max(replayHorizon-1, 0)
	pushEnabled, pushTurnedOff := false, false
	existing, err := store.FederationBindingByProject(ctx, project.ID)
	attached := err == nil
	if attached {
		if details := replicaBindingConflictDetails(existing, p); len(details) > 0 {
			return ensuredReplicaBinding{}, NewFederationReplicaError(
				ErrFederationReplicaBindingConflict,
				"existing federation binding differs from the requested hub: "+strings.Join(details, ", "),
				"",
			)
		}
		if !p.drained && (p.StopPush || p.PushEnabled && !existing.PushEnabled) {
			return ensuredReplicaBinding{}, concurrentJoinReplicaError()
		}
		if existing.PushEnabled && p.StopPush {
			if existing.RelayConfig != nil {
				return ensuredReplicaBinding{}, NewFederationReplicaError(
					ErrFederationReplicaBindingConflict,
					"push is still on: this project is connected with a bridge, which always sends local edits",
					"run `kata federation bridge disconnect` to stop sending",
				)
			}
			pushTurnedOff = true
		} else if err := validateExistingReplicaCredentialCapabilities(existing, p); err != nil {
			return ensuredReplicaBinding{}, err
		}
	} else if !errors.Is(err, db.ErrNotFound) {
		return partial,
			fmt.Errorf("read federation replica binding: %w", err)
	} else if !createdProject {
		// An unbound local project holding the hub project UID is the normal
		// post-leave state: leave removes the binding but the project keeps the
		// shared identity. A join naming that project is a rejoin — rebind it.
		// Pull restarts just below the replay horizon (event-UID dedup absorbs
		// the overlap) and a push-enabled rejoin re-offers local-origin events
		// from cursor 0 so the hub dedups what it already has and absorbs edits
		// made while the project was standalone.
		//
		// Trust model: a spoke and the hubs it federates with trust each other
		// (docs/design/federation.md "Tokens And Trust Boundaries" / "No
		// Multi-Tenant Authorization Model"). The UID is an unguessable ULID, so
		// a hub reporting it as a project identity means it IS the project that
		// federated there; we do not defend against a hostile hub forging a known
		// UID to capture local data (out of scope). The operator-facing rejoin
		// preview (CLI/TUI) is the confirmation surface.
		if project.Name != projectName {
			return ensuredReplicaBinding{}, NewFederationReplicaError(
				errFederationReplicaRejoinNameMismatch,
				fmt.Sprintf(
					"hub project UID is held by local project %q, which previously left this federation; rerun join with --project %q to rejoin it",
					project.Name, project.Name,
				),
				"",
			)
		}
		if p.PushEnabled {
			pushEnabled = true
		}
	}

	next := db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               p.HubURL,
		HubProjectID:         p.HubProjectID,
		HubProjectUID:        p.HubProjectUID,
		ReplayHorizonEventID: replayHorizon,
		PullCursorEventID:    cursor,
		PushEnabled:          pushEnabled,
		Actor:                p.Credential.Actor,
		AllowInsecure:        p.Credential.AllowInsecure,
		Enabled:              true,
	}
	var binding db.FederationBinding
	if attached {
		// A sync or another daemon can have moved the progress or stopped push
		// since the read above, so this leaves both as stored.
		binding, err = store.RefreshFederationBinding(ctx, next, p.StopPush)
		if errors.Is(err, db.ErrNotFound) || err == nil && p.PushEnabled && existing.PushEnabled && !binding.PushEnabled {
			return ensuredReplicaBinding{}, concurrentJoinReplicaError()
		}
	} else {
		binding, err = store.UpsertFederationBinding(ctx, next)
	}
	if err != nil {
		if errors.Is(err, db.ErrIssueSyncFederationBinding) {
			return partial, NewFederationReplicaError(
				errFederationReplicaIssueSyncConflict,
				"project has issue sync enabled; run GitHub sync on the federation hub, or disable issue sync before joining this project as a spoke",
				"",
			)
		}
		if errors.Is(err, db.ErrExternalRootFederationConflict) {
			return partial, externalRootFederationReplicaError()
		}
		if pushTurnedOff && errors.Is(err, db.ErrFederationResetBlockedByPendingPush) {
			return partial, NewFederationReplicaError(
				ErrFederationReplicaBindingConflict,
				"push is still on: the hub has not received an issue you moved out of this project",
				"make sure the project that now has the issue still pushes, wait until both projects have synced, then join again without --push",
			)
		}
		return partial,
			fmt.Errorf("upsert federation replica binding: %w", err)
	}
	return ensuredReplicaBinding{Project: project, Binding: binding, CreatedEvent: createdEvent, PushTurnedOff: pushTurnedOff}, nil
}

func concurrentJoinReplicaError() *FederationReplicaError {
	return NewFederationReplicaError(ErrFederationReplicaBindingConflict, "another join changed this project at the same time", "run the join again")
}

func externalRootFederationReplicaError() *FederationReplicaError {
	return NewFederationReplicaError(
		errFederationReplicaExternalRootConflict,
		"project has an active external root binding; unbind it before joining this project as a read-only spoke",
		"",
	)
}

func enableReplicaPush(
	ctx context.Context, store db.Storage, projectID int64,
) (db.FederationBinding, error) {
	localCursor, err := store.MaxLocalOriginEventID(ctx, projectID)
	if err != nil {
		return db.FederationBinding{}, fmt.Errorf("read local federation push cursor: %w", err)
	}
	binding, err := store.EnableFederationPush(ctx, projectID, localCursor)
	if err != nil {
		return db.FederationBinding{}, fmt.Errorf("enable federation replica push: %w", err)
	}
	return binding, nil
}

func replicaBindingConflictDetails(
	existing db.FederationBinding, p EnsureFederationReplicaParams,
) []string {
	existingActor := strings.TrimSpace(existing.Actor)
	requestedActor := p.Credential.Actor
	actorCompatible := existingActor == requestedActor || (existingActor == "" && requestedActor != "")
	details := make([]string, 0, 5)
	if existing.Role != db.FederationRoleSpoke {
		details = append(details, fmt.Sprintf(
			"role existing=%s requested=%s", existing.Role, db.FederationRoleSpoke,
		))
	}
	existingBaseURL, existingBaseURLErr := httpurl.CanonicalHTTPBaseURL(existing.HubURL)
	requestedBaseURL, requestedBaseURLErr := httpurl.CanonicalHTTPBaseURL(p.HubURL)
	switch {
	case existingBaseURLErr != nil:
		details = append(details, fmt.Sprintf("hub_url existing=%s invalid=%v", existing.HubURL, existingBaseURLErr))
	case requestedBaseURLErr != nil:
		details = append(details, fmt.Sprintf("hub_url requested=%s invalid=%v", p.HubURL, requestedBaseURLErr))
	case existingBaseURL != requestedBaseURL:
		details = append(details, fmt.Sprintf(
			"hub_url existing=%s requested=%s", existing.HubURL, p.HubURL,
		))
	}
	existingAllowInsecure, existingPolicyErr := httpurl.EffectiveHTTPAllowInsecure(
		existing.HubURL, existing.AllowInsecure,
	)
	requestedAllowInsecure, requestedPolicyErr := httpurl.EffectiveHTTPAllowInsecure(
		p.HubURL, p.Credential.AllowInsecure,
	)
	if existingPolicyErr == nil && requestedPolicyErr == nil &&
		existingAllowInsecure != requestedAllowInsecure {
		details = append(details, fmt.Sprintf(
			"allow_insecure existing=%t requested=%t",
			existingAllowInsecure, requestedAllowInsecure,
		))
	}
	if existing.HubProjectID != p.HubProjectID {
		details = append(details, fmt.Sprintf(
			"hub_project_id existing=%d requested=%d", existing.HubProjectID, p.HubProjectID,
		))
	}
	if existing.HubProjectUID != p.HubProjectUID {
		details = append(details, fmt.Sprintf(
			"hub_project_uid existing=%s requested=%s", existing.HubProjectUID, p.HubProjectUID,
		))
	}
	if !actorCompatible {
		details = append(details, fmt.Sprintf(
			"actor existing=%s requested=%s", existingActor, requestedActor,
		))
	}
	return details
}

// FederationProviderReplicaConverged reports whether projectName's spoke
// binding already matches a ready provider reservation. Reconciling such a
// mapping again would read the same hub metadata and rewrite the same binding.
// Any difference reports false so the full path applies or rejects it.
func FederationProviderReplicaConverged(
	ctx context.Context,
	store db.Storage,
	projectName string,
	reservation config.FederationManagedCredentialReservation,
) (bool, error) {
	credential := reservation.Credential
	decision := credential.Provider
	if decision == nil || decision.Status != federationprovider.StatusReady || decision.EndedConfirmed ||
		decision.HubProjectUID == "" || reservation.ProjectUID != decision.HubProjectUID {
		return false, nil
	}
	project, err := store.ProjectByName(ctx, projectName)
	if errors.Is(err, db.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if project.UID != decision.HubProjectUID {
		return false, nil
	}
	binding, err := store.FederationBindingByProject(ctx, project.ID)
	if errors.Is(err, db.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	p := EnsureFederationReplicaParams{
		HubURL: credential.HubURL, HubProjectID: credential.HubProjectID, HubProjectUID: decision.HubProjectUID,
		Credential: credential, PushEnabled: FederationCapabilitiesContain(credential.Capabilities, "push"),
	}
	actor := strings.TrimSpace(credential.Actor)
	return binding.Enabled && binding.RelayConfig == nil &&
		len(replicaBindingConflictDetails(binding, p)) == 0 &&
		binding.PushEnabled == p.PushEnabled &&
		actor != "" && strings.TrimSpace(binding.Actor) == actor, nil
}

// NewFederationReplicaError classifies a failure by kind, with a message and
// hint for the user.
func NewFederationReplicaError(kind error, message, hint string) *FederationReplicaError {
	return &FederationReplicaError{kind: kind, message: message, hint: hint}
}

func fenceFederationLeaveDisposition(ctx context.Context, fencer db.RelayDisconnectFenceStore, projectID int64, detach bool) error {
	if detach {
		return fencer.FenceFederationLeave(ctx, projectID)
	}
	return fencer.FenceRelayDisconnect(ctx, projectID)
}

// ValidateFederationLeaveDisposition checks that the project may leave now, or
// detach when detach is set.
func ValidateFederationLeaveDisposition(ctx context.Context, lifecycle db.RelayLifecycleStore, projectID int64, detach bool) error {
	if detach {
		return lifecycle.ValidateFederationLeave(ctx, projectID)
	}
	return lifecycle.ValidateRelayLifecycle(ctx, projectID)
}
