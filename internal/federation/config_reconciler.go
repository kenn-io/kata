package federation

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"
	"uuid"

	"go.kenn.io/kata/internal/activity"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/replica"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/httpurl"
	katauid "go.kenn.io/kata/internal/uid"
	"go.kenn.io/kata/pkg/federationprovider"
)

const configCapabilities = "pull,push,lease"

const (
	initialRetryDelay = time.Second
	maxRetryDelay     = 5 * time.Minute
)

var (
	// ErrConfigurationConflict classifies an incompatible managed or manual credential.
	ErrConfigurationConflict = errors.New("federation configuration conflict")
	// ErrBindingConflict classifies an incompatible existing local binding.
	ErrBindingConflict = errors.New("federation binding conflict")
	// ErrCredentialIO classifies failures reading or persisting local credentials.
	ErrCredentialIO = errors.New("federation credential I/O")
	// ErrLocalStorage classifies local project and binding storage failures.
	ErrLocalStorage = errors.New("federation local storage")
	// ErrProviderFailed classifies external credential provider execution or protocol failures.
	ErrProviderFailed = errors.New("federation credential provider failed")
)

type reconciliationError struct {
	kind    error
	message string
}

func (e *reconciliationError) Error() string { return e.message }
func (e *reconciliationError) Unwrap() error { return e.kind }

// Timer is the cancellable timer contract used by the reconciler scheduler.
type Timer interface {
	C() <-chan time.Time
	Stop() bool
}

// Clock supplies process-local time and timers to the reconciler scheduler.
type Clock interface {
	Now() time.Time
	NewTimer(time.Duration) Timer
}

// Target binds one normalized project mapping to its selected daemon catalog
// entry. Authentication remains scoped to that one catalog entry.
type Target struct {
	Catalog        config.CatalogDaemonConfig
	Mapping        config.FederationProjectConfig
	removeProvider *config.FederationManagedCredentialReservation
}

// HubFactory constructs an origin-pinned hub client for one attempt.
type HubFactory func(context.Context, config.CatalogDaemonConfig) (Hub, error)

// ReconcilerConfig contains the process-local controller dependencies.
type ReconcilerConfig struct {
	Store            db.Storage
	Credentials      config.FederationCredentialStore
	Targets          []Target
	HubFactory       HubFactory
	Clock            Clock
	Wake             func()
	ProjectEventSink func(db.Event)
	ProjectResetSink func(projectID, cursor int64)
	// ProjectEventSinkFrom takes precedence over ProjectEventSink when set.
	// Its fork source is nil when the attempt has no parent activity lease.
	ProjectEventSinkFrom func(db.Event, activity.Admission)
	DrainAdmission       activity.WaitableAdmission
	Logger               *log.Logger
}

// Health is the sanitized aggregate state of configured federation mappings.
type Health struct {
	Configured        int
	Reconciled        int
	Pending           int
	Conflicted        int
	LastAttemptAt     *time.Time
	LastSuccessAt     *time.Time
	LastErrorCategory string
	LastErrorStatus   int
}

// ProjectReconciliationStatus is the sanitized process-local convergence state
// for one configured spoke project mapping.
type ProjectReconciliationStatus struct {
	State             string
	LastAttemptAt     *time.Time
	NextAttemptAt     *time.Time
	LastErrorCategory string
	LastErrorStatus   int
}

type reconciliationState struct {
	state               string
	terminal            bool
	checkEndedRequestID uuid.UUID
	nextAttempt         time.Time
	nextDelay           time.Duration
	lastAttempt         *time.Time
	lastSuccess         *time.Time
	lastErrorCategory   string
	lastErrorStatus     int
}

// Reconciler serially reconciles due mappings while maintaining independent
// retry state for each mapping.
type Reconciler struct {
	store                db.Storage
	credentials          config.FederationCredentialStore
	targets              []Target
	hubFactory           HubFactory
	clock                Clock
	wake                 func()
	projectEventSink     func(db.Event)
	projectResetSink     func(projectID, cursor int64)
	projectEventSinkFrom func(db.Event, activity.Admission)
	drainAdmission       activity.WaitableAdmission
	logger               *log.Logger
	recheck              chan struct{}

	mu           sync.Mutex
	states       []reconciliationState
	startupError error
}

// NewReconciler constructs a process-local federation configuration
// reconciler. Run owns scheduling; Health may be called concurrently.
func NewReconciler(cfg ReconcilerConfig) *Reconciler {
	clock := cfg.Clock
	if clock == nil {
		clock = wallClock{}
	}
	targets := append([]Target(nil), cfg.Targets...)
	return &Reconciler{
		store:                cfg.Store,
		credentials:          cfg.Credentials,
		targets:              targets,
		hubFactory:           cfg.HubFactory,
		clock:                clock,
		wake:                 cfg.Wake,
		projectEventSink:     cfg.ProjectEventSink,
		projectResetSink:     cfg.ProjectResetSink,
		projectEventSinkFrom: cfg.ProjectEventSinkFrom,
		drainAdmission:       cfg.DrainAdmission,
		logger:               cfg.Logger,
		recheck:              make(chan struct{}, 1),
		states:               make([]reconciliationState, len(targets)),
	}
}

// Run attempts due mappings in configuration order until ctx is cancelled.
func (r *Reconciler) Run(ctx context.Context) error {
	if err := r.findRemovedProviderMappings(ctx); err != nil {
		r.mu.Lock()
		r.startupError = err
		r.mu.Unlock()
		return err
	}
	for {
		// Drain any wakeup queued before this scan; targets modified before
		// this point are visited in the loop below, while a concurrent
		// NotifyProviderRefused after this point re-arms r.recheck.
		select {
		case <-r.recheck:
		default:
		}
		now := r.clock.Now()
		attempted := false
		admissionReopened := false
		for i := range r.targets {
			if !r.due(i, now) {
				continue
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			var drain *activity.Lease
			if r.drainAdmission != nil {
				var admitted bool
				var retry <-chan struct{}
				drain, admitted, retry = r.drainAdmission()
				if !admitted {
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-retry:
						admissionReopened = true
					}
					break
				}
			}
			attempted = true
			attemptAt := r.clock.Now()
			refusedRequestID := r.startAttempt(i, attemptAt)
			err := func() error {
				if drain != nil {
					defer drain.Release()
				}
				return r.reconcile(ctx, r.targets[i], drain, refusedRequestID)
			}()
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			r.recordAttempt(i, attemptAt, err)
		}
		if admissionReopened {
			continue
		}
		if attempted {
			continue
		}

		next, ok := r.nextDue()
		if !ok {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-r.recheck:
				continue
			}
		}
		delay := next.Sub(r.clock.Now())
		if delay <= 0 {
			continue
		}
		timer := r.clock.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-r.recheck:
			timer.Stop()
			continue
		case <-timer.C():
			timer.Stop()
		}
	}
}

// Health returns a mutex-safe, coordinate-free aggregate snapshot.
func (r *Reconciler) Health() Health {
	r.mu.Lock()
	defer r.mu.Unlock()

	health := Health{Configured: len(r.states)}
	if r.startupError != nil {
		health.Pending = max(1, len(r.states))
		health.LastErrorCategory, health.LastErrorStatus = classifyReconciliationError(r.startupError)
		return health
	}
	var lastErrorAt time.Time
	for i := range r.states {
		state := &r.states[i]
		switch state.state {
		case "reconciled":
			health.Reconciled++
		case "conflict":
			health.Conflicted++
		default:
			health.Pending++
		}
		health.LastAttemptAt = laterTime(health.LastAttemptAt, state.lastAttempt)
		health.LastSuccessAt = laterTime(health.LastSuccessAt, state.lastSuccess)
		if state.lastErrorCategory != "" && state.lastAttempt != nil &&
			(lastErrorAt.IsZero() || !state.lastAttempt.Before(lastErrorAt)) {
			lastErrorAt = *state.lastAttempt
			health.LastErrorCategory = state.lastErrorCategory
			health.LastErrorStatus = state.lastErrorStatus
		}
	}
	return health
}

// ProjectStatus returns the latest sanitized reconciliation state for one
// configured spoke project. It reports false for a project no mapping names.
func (r *Reconciler) ProjectStatus(spokeProject string) (ProjectReconciliationStatus, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()

	for i := range r.targets {
		if r.targets[i].removeProvider != nil || r.targets[i].Mapping.SpokeProject != spokeProject {
			continue
		}
		if r.startupError != nil {
			// Run stopped before it attempted any mapping.
			category, status := classifyReconciliationError(r.startupError)
			return ProjectReconciliationStatus{State: "pending", LastErrorCategory: category, LastErrorStatus: status}, true
		}
		state := r.states[i]
		stateName := state.state
		if stateName == "" {
			stateName = "pending"
		}
		var nextAttempt *time.Time
		if !state.nextAttempt.IsZero() {
			nextAttempt = new(state.nextAttempt)
		}
		return ProjectReconciliationStatus{
			State:             stateName,
			LastAttemptAt:     laterTime(nil, state.lastAttempt),
			NextAttemptAt:     nextAttempt,
			LastErrorCategory: state.lastErrorCategory,
			LastErrorStatus:   state.lastErrorStatus,
		}, true
	}
	return ProjectReconciliationStatus{}, false
}

// NotifyProviderRefused wakes reconciliation for a provider-managed spoke
// whose hub rejected requestID with 401 or 403, so Kata can confirm whether
// that request ended and replace it without manual teardown.
func (r *Reconciler) NotifyProviderRefused(spokeProject string, requestID uuid.UUID) {
	if r == nil || requestID == (uuid.UUID{}) {
		return
	}
	r.mu.Lock()
	signaled := false
	for i := range r.targets {
		if r.targets[i].removeProvider != nil ||
			len(r.targets[i].Mapping.CredentialProvider) == 0 ||
			r.targets[i].Mapping.SpokeProject != spokeProject {
			continue
		}
		state := &r.states[i]
		if state.terminal {
			continue
		}
		state.checkEndedRequestID = requestID
		if state.state == "reconciled" {
			state.nextAttempt = time.Time{}
		}
		signaled = true
	}
	r.mu.Unlock()
	if signaled && r.recheck != nil {
		select {
		case r.recheck <- struct{}{}:
		default:
		}
	}
}

func (r *Reconciler) reconcile(ctx context.Context, target Target, drain *activity.Lease, refusedRequestID uuid.UUID) error {
	if target.removeProvider != nil {
		if retained, err := r.providerMappingRetained(ctx, *target.removeProvider); err != nil || retained {
			return err
		}
		_, err := reconcileProviderLeave(ctx, r.store, r.credentials, target.Mapping.SpokeProject, target.removeProvider)
		if err == nil && r.wake != nil {
			r.wake()
		}
		return err
	}
	var hub Hub
	if target.Mapping.CredentialProvider == nil {
		if r.hubFactory == nil {
			return reconcileError(ErrConfigurationConflict, "missing federation hub factory")
		}
		var err error
		hub, err = r.hubFactory(ctx, target.Catalog)
		if err != nil {
			return err
		}
	}
	projectEventSink := r.projectEventSink
	if r.projectEventSinkFrom != nil {
		projectEventSink = func(event db.Event) {
			var fork activity.Admission
			if drain != nil {
				fork = drain.Fork
			}
			r.projectEventSinkFrom(event, fork)
		}
	}
	return reconcileMapping(
		ctx, r.store, r.credentials, hub, target.Catalog, target.Mapping, r.wake,
		projectEventSink, r.projectResetSink, refusedRequestID,
	)
}

func (r *Reconciler) due(index int, now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	state := r.states[index]
	if state.terminal {
		return false
	}
	if state.state == "reconciled" {
		return state.checkEndedRequestID != (uuid.UUID{})
	}
	return state.nextAttempt.IsZero() || !state.nextAttempt.After(now)
}

func (r *Reconciler) nextDue() (time.Time, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var next time.Time
	for i := range r.states {
		state := &r.states[i]
		if state.terminal {
			continue
		}
		if state.state == "reconciled" {
			if state.checkEndedRequestID != (uuid.UUID{}) {
				return r.clock.Now(), true
			}
			continue
		}
		if next.IsZero() || state.nextAttempt.Before(next) {
			next = state.nextAttempt
		}
	}
	return next, !next.IsZero()
}

func (r *Reconciler) startAttempt(index int, attemptAt time.Time) uuid.UUID {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.states[index].lastAttempt = new(attemptAt)
	refusedRequestID := r.states[index].checkEndedRequestID
	r.states[index].checkEndedRequestID = uuid.UUID{}
	return refusedRequestID
}

func (r *Reconciler) recordAttempt(index int, attemptAt time.Time, err error) {
	category, status := classifyReconciliationError(err)
	stateName := "reconciled"
	terminal := false
	completedAt := r.clock.Now()
	if err != nil {
		stateName = "pending"
		if category == "configuration_conflict" || category == "binding_conflict" {
			stateName = "conflict"
		}
		if decision, ok := errors.AsType[*providerDecisionError](err); ok &&
			decision.status == federationprovider.StatusConflict {
			stateName = "conflict"
			terminal = true
		}
	}

	r.mu.Lock()
	state := &r.states[index]
	catalogName := r.targets[index].Catalog.Name
	spokeProject := r.targets[index].Mapping.SpokeProject
	hubProject := r.targets[index].Mapping.HubProject
	transitioned := state.state != stateName ||
		state.lastErrorCategory != category ||
		state.lastErrorStatus != status
	state.state = stateName
	state.terminal = terminal
	state.lastAttempt = new(attemptAt)
	state.lastErrorCategory = category
	state.lastErrorStatus = status
	if err == nil {
		state.lastSuccess = new(completedAt)
	}
	if err == nil || terminal {
		state.nextAttempt = time.Time{}
		state.nextDelay = initialRetryDelay
	} else {
		delay := state.nextDelay
		if delay == 0 {
			delay = initialRetryDelay
		}
		state.nextAttempt = completedAt.Add(delay)
		state.nextDelay = doubledDelay(delay)
	}
	r.mu.Unlock()

	if transitioned && r.logger != nil {
		r.logger.Printf(
			"federation config reconciliation hub=%s spoke_project=%s hub_project=%s state=%s category=%s status=%d",
			catalogName, spokeProject, hubProject, stateName, category, status,
		)
	}
}

func classifyReconciliationError(err error) (string, int) {
	if err == nil {
		return "", 0
	}
	if decision, ok := errors.AsType[*providerDecisionError](err); ok {
		return string(decision.status), 0
	}
	var hubErr *HubError
	status := 0
	if errors.As(err, &hubErr) && hubErr != nil {
		status = hubErr.StatusCode
	}
	switch {
	case errors.Is(err, ErrConfigurationConflict):
		return "configuration_conflict", status
	case errors.Is(err, ErrBindingConflict):
		return "binding_conflict", status
	case errors.Is(err, ErrCredentialIO):
		return "credential_io", status
	case errors.Is(err, ErrLocalStorage):
		return "local_storage", status
	case errors.Is(err, ErrProviderFailed):
		return "provider_failed", status
	case errors.Is(err, ErrHubUnavailable):
		return "hub_unavailable", status
	case errors.Is(err, ErrHubAuthentication):
		return "hub_authentication", status
	case errors.Is(err, ErrHubValidation):
		return "hub_validation", status
	default:
		return "internal", status
	}
}

func laterTime(current, candidate *time.Time) *time.Time {
	if candidate == nil {
		return current
	}
	if current == nil || candidate.After(*current) {
		return new(*candidate)
	}
	return current
}

func doubledDelay(delay time.Duration) time.Duration {
	return doubledDelayTo(delay, maxRetryDelay)
}

// doubledDelayTo doubles delay without passing limit or overflowing.
func doubledDelayTo(delay, limit time.Duration) time.Duration {
	if delay >= limit/2 {
		return limit
	}
	return min(delay*2, limit)
}

type wallClock struct{}

func (wallClock) Now() time.Time { return time.Now().UTC() }

func (wallClock) NewTimer(delay time.Duration) Timer {
	return wallTimer{timer: time.NewTimer(delay)}
}

type wallTimer struct {
	timer *time.Timer
}

func (t wallTimer) C() <-chan time.Time { return t.timer.C }
func (t wallTimer) Stop() bool          { return t.timer.Stop() }

// ReconcileMapping performs one restart-safe attempt for a single normalized
// mapping. Scheduling, retry, and health aggregation are layered on this
// operation by the process controller.
// Provider mappings use their configured helper and need no Hub. Other mappings
// require a Hub with project and enrollment administration access.
func ReconcileMapping(
	ctx context.Context,
	store db.Storage,
	credentials config.FederationCredentialStore,
	hub Hub,
	catalog config.CatalogDaemonConfig,
	mapping config.FederationProjectConfig,
	wake func(),
) error {
	return reconcileMapping(ctx, store, credentials, hub, catalog, mapping, wake, nil, nil, uuid.UUID{})
}

func reconcileMapping(
	ctx context.Context,
	store db.Storage,
	credentials config.FederationCredentialStore,
	hub Hub,
	catalog config.CatalogDaemonConfig,
	mapping config.FederationProjectConfig,
	wake func(),
	projectEventSink func(db.Event),
	projectResetSink func(projectID, cursor int64),
	refusedRequestID uuid.UUID,
) error {
	if mapping.CredentialProvider != nil {
		return reconcileProviderMapping(ctx, store, credentials, catalog, mapping, wake, projectEventSink, projectResetSink, refusedRequestID)
	}
	if store == nil || credentials == nil || hub == nil ||
		mapping.Hub != catalog.Name ||
		strings.TrimSpace(mapping.SpokeProject) == "" ||
		strings.TrimSpace(mapping.HubProject) == "" ||
		strings.TrimSpace(mapping.Actor) == "" {
		return reconcileError(ErrConfigurationConflict, "invalid federation mapping dependencies")
	}
	managed, ok := credentials.(config.FederationManagedCredentialStore)
	if !ok {
		return reconcileError(
			ErrCredentialIO,
			"credential store does not support managed federation operations",
		)
	}
	if replica.FederationReplicaMappingSuppressed(store, mapping.SpokeProject) {
		return nil
	}
	if handled, err := reconcilePendingLeave(
		ctx, store, managed, hub, catalog, mapping,
	); handled {
		return err
	}
	preflight, err := preflightMapping(
		ctx, store, credentials, managed, hub, catalog, mapping, projectEventSink,
	)
	if err != nil {
		return err
	}
	endHubOperation, err := replica.BeginFederationReplicaHubOperation(
		ctx,
		store,
		credentials,
		mapping.SpokeProject,
		config.FederationManagedCredentialReservation{
			ProjectUID: preflight.credential.key,
			Credential: preflight.credential.credential,
		},
	)
	if err != nil {
		switch {
		case errors.Is(err, replica.ErrFederationReplicaLeavePending):
			return nil
		case errors.Is(err, replica.ErrFederationReplicaCredentialIO):
			return reconcileError(ErrCredentialIO, "read federation credential before enrollment")
		default:
			return reconcileError(
				ErrConfigurationConflict,
				"federation credential changed before enrollment",
			)
		}
	}
	enrollment, err := ensureMappingEnrollment(
		ctx, store, hub, catalog, mapping, preflight,
	)
	enrollmentID := int64(0)
	if err == nil {
		enrollmentID = enrollment.id
	}
	leavePending, finishErr := endHubOperation(ctx, enrollmentID)
	if finishErr != nil {
		return reconcileError(ErrCredentialIO, "finish federation hub operation")
	}
	if leavePending {
		// The finish closure already confirmed the leave, so its observation
		// result is irrelevant here: the leave wins over an enrollment error,
		// and enrollmentID is zero when the hub call failed.
		_, compensateErr := compensateEnrollment(
			ctx, store, credentials, managed, hub, mapping, enrollmentID,
		)
		return compensateErr
	}
	if err != nil {
		return err
	}
	reservationChanged, err := convergeLocalMapping(
		ctx, store, credentials, wake, mapping, preflight, enrollment.credential,
		projectEventSink, projectResetSink,
	)
	if !reservationChanged || err == nil {
		return err
	}
	leaveObserved, compensateErr := compensateEnrollment(
		ctx, store, credentials, managed, hub, mapping, enrollment.id,
	)
	if compensateErr != nil {
		return compensateErr
	}
	if leaveObserved {
		// The leave wins over the convergence failure, so err is discarded.
		return nil
	}
	// No leave explains the reservation change, so the convergence conflict
	// must keep failing: the controller stops retrying a mapping whose
	// reconciliation reports success.
	return err
}

// compensateEnrollment revokes a hub enrollment whose local reservation went
// away. It serves both mid-flight leave windows: the daemon observed the leave
// before the hub operation finished, or a leave landed while local convergence
// ran. The returned bool reports whether an explicit leave was observed — a
// leave-pending reservation stamp or in-process leave state — so the
// convergence caller can tell a leave, which wins over its conflict, from an
// unrelated reservation change, which must keep failing.
//
// Suppression policy (design decision D3): a mapping whose leave was prepared
// or completed in this process never fails reconciliation for hub cleanup it
// deliberately skips, so a missing reservation short-circuits and a failed
// revoke or confirmation is tolerated. An unsuppressed mapping must retry.
func compensateEnrollment(
	ctx context.Context,
	store db.Storage,
	credentials config.FederationCredentialStore,
	managed config.FederationManagedCredentialStore,
	hub Hub,
	mapping config.FederationProjectConfig,
	enrollmentID int64,
) (bool, error) {
	suppressed := func() bool {
		return replica.FederationReplicaMappingSuppressed(store, mapping.SpokeProject)
	}
	if enrollmentID <= 0 {
		return suppressed(), nil
	}
	pendingFound, err := replica.RecordFederationReplicaPendingEnrollment(
		ctx, credentials, mapping.SpokeProject, enrollmentID,
	)
	if err != nil {
		return false, reconcileError(ErrCredentialIO, "record pending enrollment after hub operation")
	}
	if !pendingFound && suppressed() {
		// A prepared or completed local-only leave with no reservation
		// deliberately skips hub cleanup. The process-local suppression still
		// prevents this mapping from being recreated until restart.
		return true, nil
	}
	if revokeErr := hub.RevokeEnrollment(ctx, enrollmentID); revokeErr != nil {
		if suppressed() {
			return true, nil
		}
		return pendingFound, safeHubError(revokeErr)
	}
	if !pendingFound {
		// A leave can land while the revocation is in flight; re-check so it
		// still wins over the caller's convergence conflict.
		return suppressed(), nil
	}
	if confirmErr := confirmPendingEnrollmentCleanup(
		ctx, managed, mapping.SpokeProject, enrollmentID,
	); confirmErr != nil && !suppressed() {
		return true, confirmErr
	}
	return true, nil
}

func confirmPendingEnrollmentCleanup(
	ctx context.Context,
	managed config.FederationManagedCredentialStore,
	projectName string,
	enrollmentID int64,
) error {
	pending, found, err := managed.FindManagedFederationCredential(ctx, projectName)
	if err != nil {
		return reconcileError(ErrCredentialIO, "read pending enrollment cleanup")
	}
	if !found || !pending.Credential.LeavePending ||
		pending.Credential.PendingEnrollmentID == 0 {
		return nil
	}
	if pending.Credential.PendingEnrollmentID != enrollmentID {
		return reconcileError(
			ErrConfigurationConflict,
			"pending enrollment cleanup changed during revocation",
		)
	}
	return nil
}

func reconcilePendingLeave(
	ctx context.Context,
	store db.Storage,
	managed config.FederationManagedCredentialStore,
	hub Hub,
	catalog config.CatalogDaemonConfig,
	mapping config.FederationProjectConfig,
) (bool, error) {
	pending, found, err := managed.FindManagedFederationCredential(ctx, mapping.SpokeProject)
	if err != nil {
		if errors.Is(err, config.ErrFederationCredentialConflict) {
			return true, reconcileError(
				ErrConfigurationConflict,
				"managed federation reservations disagree during leave",
			)
		}
		return true, reconcileError(ErrCredentialIO, "read pending federation leave")
	}
	if !found || !pending.Credential.LeavePending {
		return false, nil
	}
	if !credentialManagementMatches(pending.Credential, catalog, mapping) {
		return true, reconcileError(
			ErrConfigurationConflict,
			"pending federation leave belongs to another mapping",
		)
	}
	storedBaseURL, storedBaseURLErr := httpurl.CanonicalHTTPBaseURL(
		pending.Credential.HubURL,
	)
	catalogBaseURL, catalogBaseURLErr := httpurl.CanonicalHTTPBaseURL(catalog.URL)
	if storedBaseURLErr != nil || catalogBaseURLErr != nil ||
		storedBaseURL != catalogBaseURL {
		return true, reconcileError(
			ErrConfigurationConflict,
			"pending federation leave targets another hub endpoint",
		)
	}
	if pending.Credential.PendingEnrollmentID == 0 {
		endRecovery, beginErr := replica.BeginFederationReplicaLeaveRecovery(
			ctx,
			store,
			managed,
			mapping.SpokeProject,
			pending,
		)
		if beginErr != nil {
			switch {
			case errors.Is(beginErr, replica.ErrFederationReplicaLeavePending):
				return true, nil
			case errors.Is(beginErr, replica.ErrFederationReplicaCredentialIO):
				return true, reconcileError(
					ErrCredentialIO,
					"read pending enrollment recovery credential",
				)
			default:
				return true, reconcileError(
					ErrConfigurationConflict,
					"pending federation leave changed before recovery",
				)
			}
		}
		enrollment, err := recoverPendingLeaveEnrollment(
			ctx, store, hub, mapping, pending.Credential,
		)
		enrollmentID := int64(0)
		if err == nil {
			enrollmentID = enrollment.ID
		}
		_, finishErr := endRecovery(ctx, enrollmentID)
		if finishErr != nil {
			return true, reconcileError(
				ErrCredentialIO,
				"finish pending enrollment recovery",
			)
		}
		if err != nil {
			return true, err
		}
		pending, found, err = managed.FindManagedFederationCredential(
			ctx, mapping.SpokeProject,
		)
		if err != nil {
			return true, reconcileError(
				ErrCredentialIO,
				"read recovered pending enrollment",
			)
		}
		if !found || !pending.Credential.LeavePending ||
			pending.Credential.PendingEnrollmentID != enrollment.ID {
			return true, reconcileError(
				ErrConfigurationConflict,
				"pending federation leave changed during recovery",
			)
		}
	}
	if err := hub.RevokeEnrollment(ctx, pending.Credential.PendingEnrollmentID); err != nil {
		return true, safeHubError(err)
	}
	return true, nil
}

func recoverPendingLeaveEnrollment(
	ctx context.Context,
	store db.Storage,
	hub Hub,
	mapping config.FederationProjectConfig,
	credential config.FederationCredential,
) (Enrollment, error) {
	if credential.HubProjectID <= 0 || strings.TrimSpace(credential.Token) == "" {
		return Enrollment{}, reconcileError(
			ErrConfigurationConflict,
			"pending federation leave has invalid enrollment metadata",
		)
	}
	capabilities, err := NormalizeCapabilities(credential.Capabilities)
	if err != nil {
		return Enrollment{}, reconcileError(
			ErrConfigurationConflict,
			"pending federation leave has invalid capabilities",
		)
	}
	project, err := store.ProjectByName(ctx, mapping.SpokeProject)
	if err != nil {
		return Enrollment{}, reconcileError(
			ErrLocalStorage,
			"read local project during pending federation leave",
		)
	}
	_, bindingErr := store.FederationBindingByProject(ctx, project.ID)
	if bindingErr != nil && !errors.Is(bindingErr, db.ErrNotFound) {
		return Enrollment{}, reconcileError(
			ErrLocalStorage,
			"read local binding during pending federation leave",
		)
	}
	request := EnrollmentRequest{
		ProjectID:                    credential.HubProjectID,
		SpokeInstanceUID:             store.InstanceUID(),
		Token:                        credential.Token,
		Capabilities:                 capabilities.API,
		Actor:                        mapping.Actor,
		AllowAdoptionSnapshotAuthors: true,
	}
	var enrollment Enrollment
	if bindingErr == nil {
		enrollment, err = hub.RotateEnrollment(ctx, request)
	} else {
		enrollment, err = hub.EnsureEnrollment(ctx, request)
	}
	if err != nil {
		return Enrollment{}, safeHubError(err)
	}
	if enrollment.ID <= 0 {
		return Enrollment{}, reconcileError(
			ErrHubValidation,
			"federation hub returned invalid enrollment metadata",
		)
	}
	return enrollment, nil
}

type mappingPreflight struct {
	localProject       db.Project
	binding            db.FederationBinding
	hasBinding         bool
	hubProject         HubProject
	credential         credentialLookup
	managedReservation config.FederationManagedCredentialReservation
	hasReservation     bool
	hubBaseURL         string
	allowInsecure      bool
	capabilities       Capabilities
}

func preflightMapping(
	ctx context.Context,
	store db.Storage,
	credentials config.FederationCredentialStore,
	managed config.FederationManagedCredentialStore,
	hub Hub,
	catalog config.CatalogDaemonConfig,
	mapping config.FederationProjectConfig,
	projectEventSink func(db.Event),
) (mappingPreflight, error) {
	var preflight mappingPreflight
	hubBaseURL, err := httpurl.CanonicalHTTPBaseURL(catalog.URL)
	if err != nil {
		return preflight,
			reconcileError(ErrConfigurationConflict, "invalid federation hub endpoint")
	}
	allowInsecure, err := httpurl.EffectiveHTTPAllowInsecure(catalog.URL, catalog.AllowInsecure)
	if err != nil {
		return preflight,
			reconcileError(ErrConfigurationConflict, "invalid federation hub transport policy")
	}
	capabilities, err := NormalizeCapabilities(configCapabilities)
	if err != nil {
		return preflight,
			reconcileError(ErrConfigurationConflict, "invalid federation capability configuration")
	}
	preflight.hubBaseURL = hubBaseURL
	preflight.allowInsecure = allowInsecure
	preflight.capabilities = capabilities

	localProject, err := store.ProjectByName(ctx, mapping.SpokeProject)
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		return preflight, reconcileError(ErrLocalStorage, "resolve local federation project")
	}
	var resolvedHubProject HubProject
	var resolveErr error
	hubResolved := localProject.ID == 0
	if hubResolved {
		resolvedHubProject, resolveErr = hub.ResolveProject(ctx, mapping.HubProject)
		if resolveErr != nil && !hubProjectNotFound(resolveErr) {
			return preflight, safeHubError(resolveErr)
		}
		if resolveErr == nil {
			if err := validateResolvedHubProject(resolvedHubProject); err != nil {
				return preflight, err
			}
			localProject, err = retainedMappingProject(ctx, store, resolvedHubProject.UID, mapping.SpokeProject)
			if err != nil {
				return preflight, err
			}
		}
	}
	var createdEvent *db.Event
	if localProject.ID == 0 {
		localProject, createdEvent, err = resolveOrCreateLocalProject(ctx, store, mapping.SpokeProject)
	}
	if err != nil {
		return preflight, err
	}
	if createdEvent != nil && projectEventSink != nil {
		projectEventSink(*createdEvent)
	}
	preflight.localProject = localProject
	binding, hasBinding, err := readCompatibleBindingBaseURL(
		ctx, store, localProject.ID, hubBaseURL,
	)
	if err != nil {
		return preflight, err
	}
	preflight.binding = binding
	preflight.hasBinding = hasBinding
	_, hasLocalCredential, err := credentials.FederationCredential(ctx, localProject.UID)
	if err != nil {
		return preflight, reconcileError(ErrCredentialIO, "read federation credential")
	}
	managedReservation, hasManagedReservation, err := readManagedReservation(
		ctx, managed, catalog, mapping,
	)
	if err != nil {
		return preflight, err
	}
	preflight.managedReservation = managedReservation
	preflight.hasReservation = hasManagedReservation

	if !hubResolved {
		resolvedHubProject, resolveErr = hub.ResolveProject(ctx, mapping.HubProject)
	}
	hubProjectExists := resolveErr == nil
	if resolveErr != nil && !hubProjectNotFound(resolveErr) {
		return preflight, safeHubError(resolveErr)
	}
	var credentialState credentialLookup
	credentialStateRead := false
	if !hubProjectExists {
		if hasBinding {
			return preflight,
				reconcileError(ErrBindingConflict, "bound federation project is missing from hub")
		}
		if hasLocalCredential || hasManagedReservation {
			return preflight,
				reconcileError(ErrConfigurationConflict, "credentialed federation project is missing from hub")
		}
	} else {
		if err := validateResolvedHubProject(resolvedHubProject); err != nil {
			return preflight, err
		}
		if hasBinding &&
			(binding.HubProjectUID != resolvedHubProject.UID ||
				binding.HubProjectID != resolvedHubProject.ID) {
			return preflight,
				reconcileError(ErrBindingConflict, "existing federation binding targets another project")
		}
		if hasManagedReservation {
			if !credentialMatchesTarget(
				managedReservation.Credential, hubBaseURL, resolvedHubProject.ID,
				allowInsecure, capabilities.API,
			) {
				return preflight, reconcileError(
					ErrConfigurationConflict,
					"managed federation reservation targets a different hub",
				)
			}
			if managedReservation.ProjectUID != resolvedHubProject.UID {
				return preflight, reconcileError(
					ErrConfigurationConflict,
					"managed federation reservation uses another hub project UID",
				)
			}
		}
		credentialState, err = readCredentialState(
			ctx, credentials, localProject.UID, resolvedHubProject.UID,
		)
		if err != nil {
			return preflight, err
		}
		credentialStateRead = true
		if hasManagedReservation &&
			(!credentialState.found ||
				credentialState.key != managedReservation.ProjectUID ||
				!credentialState.credential.Equal(managedReservation.Credential)) {
			return preflight, reconcileError(
				ErrConfigurationConflict,
				"managed federation reservation differs from credential state",
			)
		}
		if credentialState.found &&
			!credentialMatchesTarget(
				credentialState.credential, hubBaseURL, resolvedHubProject.ID,
				allowInsecure, capabilities.API,
			) {
			return preflight, reconcileError(
				ErrConfigurationConflict,
				"existing federation credential targets a different hub",
			)
		}
		if err := validateHubProjectOwnership(ctx, store, localProject.ID, resolvedHubProject.UID); err != nil {
			return preflight, err
		}
	}

	if !hasBinding && localProject.ID != 0 {
		if _, err := store.LocallyMovedIssues(ctx, localProject.ID); err != nil {
			if pe, ok := errors.AsType[*db.PrivateIssuesError](err); ok {
				if pe.OfflineMove || pe.HomeConnected || pe.HeldElsewhere || (hubProjectExists && localProject.UID == resolvedHubProject.UID) {
					return preflight, reconcileError(ErrBindingConflict, privateIssuesReconcileMessage(pe))
				}
			} else {
				return preflight, reconcileError(ErrLocalStorage, "check local moved issues before federation")
			}
		}
	}

	hubProject, err := hub.EnsureProject(ctx, mapping.HubProject, mapping.Actor)
	if err != nil {
		return preflight, safeHubError(err)
	}
	if hubProject.ID <= 0 ||
		!katauid.Valid(hubProject.UID) ||
		hubProject.ReplayHorizonEventID <= 0 {
		return preflight,
			reconcileError(ErrHubValidation, "federation hub returned invalid project metadata")
	}
	if hubProjectExists &&
		(hubProject.ID != resolvedHubProject.ID ||
			hubProject.UID != resolvedHubProject.UID ||
			hubProject.Name != resolvedHubProject.Name) {
		return preflight,
			reconcileError(ErrHubValidation, "federation hub project changed during enable")
	}
	if !hubProjectExists {
		if err := validateHubProjectOwnership(ctx, store, localProject.ID, hubProject.UID); err != nil {
			return preflight, err
		}
	}
	preflight.hubProject = hubProject

	if !credentialStateRead {
		credentialState, err = readCredentialState(
			ctx, credentials, localProject.UID, hubProject.UID,
		)
		if err != nil {
			return preflight, err
		}
	}
	if credentialState.found &&
		!credentialMatchesTarget(
			credentialState.credential, hubBaseURL, hubProject.ID,
			allowInsecure, capabilities.API,
		) {
		return preflight, reconcileError(
			ErrConfigurationConflict,
			"existing federation credential targets a different hub",
		)
	}

	if credentialState.found && credentialState.credential.ManagedByConfig {
		if !hasManagedReservation {
			return preflight, reconcileError(
				ErrConfigurationConflict,
				"managed federation credential is not reserved for this mapping",
			)
		}
		if !credentialManagementMatches(credentialState.credential, catalog, mapping) {
			return preflight, reconcileError(
				ErrConfigurationConflict,
				"existing managed federation credential belongs to another mapping",
			)
		}
	}

	if !credentialState.found {
		token, tokenErr := db.NewFederationToken()
		if tokenErr != nil {
			return preflight,
				reconcileError(ErrCredentialIO, "generate federation enrollment credential")
		}
		pendingCredential := config.FederationCredential{
			HubURL:       hubBaseURL,
			Certificate:  catalog.CertificatePEM(),
			HubProjectID: hubProject.ID,
			Token:        token,
			Capabilities: capabilities.API,
			// Empty marks a durable token whose authoritative actor has not
			// yet been returned by the hub. This distinguishes an exact
			// lost-response replay from a conflicting established identity.
			Actor:            "",
			AllowInsecure:    allowInsecure,
			ManagedByConfig:  true,
			HubCatalog:       catalog.Name,
			HubProjectName:   mapping.HubProject,
			RequestedActor:   mapping.Actor,
			SpokeProjectName: mapping.SpokeProject,
		}
		if err := reserveManagedFederationCredential(
			ctx, store, managed, mapping.SpokeProject, hubProject.UID,
			pendingCredential, preflight.hasBinding,
		); err != nil {
			return preflight, err
		}
		preflight.managedReservation = config.FederationManagedCredentialReservation{
			ProjectUID: hubProject.UID,
			Credential: pendingCredential,
		}
		preflight.hasReservation = true
		credentialState = credentialLookup{
			credential: pendingCredential,
			key:        hubProject.UID,
			found:      true,
		}
	}
	preflight.credential = credentialState
	return preflight, nil
}

type mappingEnrollment struct {
	credential config.FederationCredential
	id         int64
}

func ensureMappingEnrollment(
	ctx context.Context,
	store db.Storage,
	hub Hub,
	catalog config.CatalogDaemonConfig,
	mapping config.FederationProjectConfig,
	preflight mappingPreflight,
) (mappingEnrollment, error) {
	credential := preflight.credential.credential
	if preflight.hasBinding {
		pendingReplacement := credential.ManagedByConfig &&
			strings.TrimSpace(credential.Actor) == ""
		if !pendingReplacement {
			if strings.TrimSpace(preflight.binding.Actor) != "" &&
				strings.TrimSpace(preflight.binding.Actor) != strings.TrimSpace(credential.Actor) {
				return mappingEnrollment{}, reconcileError(
					ErrBindingConflict,
					"existing federation binding actor differs from credential",
				)
			}
			return mappingEnrollment{
				credential: withManagementMetadata(credential, catalog, mapping),
			}, nil
		}
	}

	enrollmentRequest := EnrollmentRequest{
		ProjectID:                    preflight.hubProject.ID,
		SpokeInstanceUID:             store.InstanceUID(),
		Token:                        credential.Token,
		Capabilities:                 preflight.capabilities.API,
		Actor:                        mapping.Actor,
		AllowAdoptionSnapshotAuthors: true,
	}
	var enrollment Enrollment
	var err error
	if preflight.hasBinding {
		enrollment, err = hub.RotateEnrollment(ctx, enrollmentRequest)
	} else {
		enrollment, err = hub.EnsureEnrollment(ctx, enrollmentRequest)
	}
	if err != nil {
		return mappingEnrollment{}, safeHubError(err)
	}
	enrollmentActor := strings.TrimSpace(enrollment.Actor)
	if enrollment.ID <= 0 || db.ValidateTokenActor(enrollmentActor) != nil {
		return mappingEnrollment{},
			reconcileError(ErrHubValidation, "federation hub returned invalid enrollment metadata")
	}

	credential.HubURL = preflight.hubBaseURL
	credential.HubProjectID = preflight.hubProject.ID
	credential.Capabilities = preflight.capabilities.API
	credential.Actor = enrollmentActor
	credential.AllowInsecure = preflight.allowInsecure
	credential = withManagementMetadata(credential, catalog, mapping)
	return mappingEnrollment{credential: credential, id: enrollment.ID}, nil
}

func convergeLocalMapping(
	ctx context.Context,
	store db.Storage,
	credentials config.FederationCredentialStore,
	wake func(),
	mapping config.FederationProjectConfig,
	preflight mappingPreflight,
	credential config.FederationCredential,
	projectEventSink func(db.Event),
	projectResetSink func(projectID, cursor int64),
) (bool, error) {
	if preflight.hasBinding &&
		preflight.credential.credential.ManagedByConfig &&
		preflight.credential.credential.Certificate == credential.Certificate &&
		bindingOperational(preflight.binding, preflight.credential.credential) {
		return false, nil
	}

	// When an unbound active local project already shares the hub project's UID
	// (the normal state after `kata federation leave`), rejoin it instead of
	// re-adopting so local history stays intact and the hub is not sent a
	// second adoption baseline. Existing bindings (which still need the
	// binding-name check in adoptExistingReplica) and retained placeholders
	// (including restored ones carrying the retained marker) keep AdoptExisting
	// true without re-running AdoptProjectIntoFederation.
	adoptExisting := preflight.hasBinding ||
		preflight.localProject.UID != preflight.hubProject.UID ||
		preflight.localProject.DeletedAt != nil
	if !adoptExisting {
		retained, err := store.IsFederationRetainedProject(ctx, preflight.localProject.UID)
		if err != nil {
			return false, reconcileError(ErrLocalStorage, "check retained federation project")
		}
		adoptExisting = retained
	}
	params := replica.EnsureFederationReplicaParams{
		HubClientFactory:     CredentialHTTPClient,
		HubURL:               preflight.hubBaseURL,
		HubProjectID:         preflight.hubProject.ID,
		HubProjectUID:        preflight.hubProject.UID,
		ProjectName:          mapping.SpokeProject,
		ReplayHorizonEventID: preflight.hubProject.ReplayHorizonEventID,
		Credential:           credential,
		PushEnabled:          true,
		AdoptExisting:        adoptExisting,
		ProjectEventSink:     projectEventSink,
		ProjectResetSink:     projectResetSink,
	}
	if preflight.credential.key != "" &&
		preflight.credential.key != preflight.hubProject.UID {
		params.CredentialRekey = &replica.FederationReplicaCredentialRekeySource{
			ProjectUID: preflight.credential.key,
			Expected:   preflight.credential.credential,
		}
	} else if preflight.hasReservation {
		params.ManagedReservation = &replica.FederationReplicaManagedReservation{
			ProjectUID: preflight.managedReservation.ProjectUID,
			Expected:   preflight.managedReservation.Credential,
		}
	}

	localWake := wake
	if preflight.hasBinding &&
		bindingOperational(preflight.binding, preflight.credential.credential) {
		localWake = nil
	}
	_, err := replica.EnsureFederationReplica(ctx, store, credentials, localWake, params)
	if err != nil {
		switch {
		case errors.Is(err, replica.ErrFederationReplicaReservationChanged):
			return true, reconcileError(
				ErrConfigurationConflict,
				"federation credential changed during local convergence",
			)
		case errors.Is(err, replica.ErrFederationReplicaCredentialIO):
			return false, reconcileError(ErrCredentialIO, "update local federation credential")
		case errors.Is(err, replica.ErrFederationReplicaCredentialConflict),
			errors.Is(err, config.ErrFederationCredentialConflict):
			return false, reconcileError(
				ErrConfigurationConflict,
				"federation credential changed during local convergence",
			)
		case errors.Is(err, replica.ErrFederationReplicaBindingConflict):
			return false, reconcileError(ErrBindingConflict, "existing federation binding is incompatible")
		case errors.Is(err, db.ErrPrivateIssues):
			if pe, ok := errors.AsType[*db.PrivateIssuesError](err); ok {
				return false, reconcileError(ErrBindingConflict, privateIssuesReconcileMessage(pe))
			}
			return false, reconcileError(ErrBindingConflict, err.Error())
		case errors.Is(err, db.ErrUnsupportedEventFeatures):
			return false, reconcileError(ErrBindingConflict, err.Error())
		case errors.Is(err, replica.ErrFederationReplicaHubUnavailable):
			return false, reconcileError(ErrHubUnavailable, "hub metadata is unavailable during local convergence")
		default:
			return false, reconcileError(ErrLocalStorage, "ensure local federation replica")
		}
	}
	return false, nil
}

func privateIssuesReconcileMessage(err *db.PrivateIssuesError) string {
	msg := err.Error()
	if !err.Connected {
		if hint := err.Hint(); hint != "" {
			return msg + "; " + hint
		}
	}
	return msg
}

func readManagedReservation(
	ctx context.Context,
	managed config.FederationManagedCredentialStore,
	catalog config.CatalogDaemonConfig,
	mapping config.FederationProjectConfig,
) (config.FederationManagedCredentialReservation, bool, error) {
	match, found, err := managed.FindManagedFederationCredential(ctx, mapping.SpokeProject)
	if err != nil {
		if errors.Is(err, config.ErrFederationCredentialConflict) {
			return config.FederationManagedCredentialReservation{}, false,
				reconcileError(ErrConfigurationConflict, "managed federation reservations disagree")
		}
		return config.FederationManagedCredentialReservation{}, false,
			reconcileError(ErrCredentialIO, "read managed federation reservation")
	}
	if !found {
		return config.FederationManagedCredentialReservation{}, false, nil
	}
	if strings.TrimSpace(match.ProjectUID) == "" ||
		!match.Credential.ManagedByConfig ||
		match.Credential.SpokeProjectName != mapping.SpokeProject ||
		!credentialManagementMatches(match.Credential, catalog, mapping) {
		return config.FederationManagedCredentialReservation{}, false,
			reconcileError(ErrConfigurationConflict, "managed federation reservation metadata differs")
	}
	return match, true, nil
}

func reserveManagedFederationCredential(
	ctx context.Context,
	store db.Storage,
	managed config.FederationManagedCredentialStore,
	projectName, hubProjectUID string,
	credential config.FederationCredential,
	expectedBound bool,
) error {
	err := replica.ReserveFederationReplicaCredential(
		ctx,
		store,
		managed,
		replica.ReserveFederationReplicaCredentialParams{
			HubProjectUID: hubProjectUID,
			ProjectName:   projectName,
			Credential:    credential,
			ExpectedBound: expectedBound,
		},
	)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, replica.ErrFederationReplicaCredentialIO):
		return reconcileError(ErrCredentialIO, "reserve federation enrollment credential")
	case errors.Is(err, replica.ErrFederationReplicaCredentialConflict):
		return reconcileError(ErrConfigurationConflict, "federation credential reservation conflict")
	case errors.Is(err, replica.ErrFederationReplicaBindingConflict):
		return reconcileError(ErrBindingConflict, "local federation binding changed before credential reservation")
	default:
		return reconcileError(ErrLocalStorage, "reserve federation enrollment credential")
	}
}

func retainedMappingProject(ctx context.Context, store db.Storage, uid, name string) (db.Project, error) {
	named, err := store.ProjectByNameIncludingArchived(ctx, name)
	if err == nil && named.UID != uid {
		return db.Project{}, nil
	}
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		return db.Project{}, reconcileError(ErrLocalStorage, "resolve local federation project")
	}
	project, err := store.ProjectByUID(ctx, uid)
	if errors.Is(err, db.ErrNotFound) {
		return db.Project{}, nil
	}
	if err != nil {
		return db.Project{}, reconcileError(ErrLocalStorage, "check local federation project UID ownership")
	}
	retained, err := store.IsFederationRetainedProject(ctx, uid)
	if err != nil {
		return db.Project{}, reconcileError(ErrLocalStorage, "check retained federation project")
	}
	// The marker stays until the placeholder is bound, so it may be restored.
	if retained {
		return project, nil
	}
	return db.Project{}, reconcileError(ErrBindingConflict, "hub project UID belongs to another local project")
}

func resolveOrCreateLocalProject(
	ctx context.Context, store db.Storage, name string,
) (db.Project, *db.Event, error) {
	project, err := store.ProjectByName(ctx, name)
	if err == nil {
		return project, nil, nil
	}
	if !errors.Is(err, db.ErrNotFound) {
		return db.Project{}, nil, reconcileError(ErrLocalStorage, "resolve local federation project")
	}
	project, event, err := store.CreateProjectAndEvent(ctx, name, db.SystemActor)
	if err == nil {
		return project, &event, nil
	}
	// A concurrent local creator can win the name after the first read.
	project, retryErr := store.ProjectByName(ctx, name)
	if retryErr == nil {
		return project, nil, nil
	}
	return db.Project{}, nil, reconcileError(ErrLocalStorage, "create local federation project")
}

func readCompatibleBindingBaseURL(
	ctx context.Context,
	store db.Storage,
	projectID int64,
	hubBaseURL string,
) (db.FederationBinding, bool, error) {
	binding, err := store.FederationBindingByProject(ctx, projectID)
	if errors.Is(err, db.ErrNotFound) {
		return db.FederationBinding{}, false, nil
	}
	if err != nil {
		return db.FederationBinding{}, false,
			reconcileError(ErrLocalStorage, "read local federation binding")
	}
	if binding.Role != db.FederationRoleSpoke {
		return db.FederationBinding{}, false,
			reconcileError(ErrBindingConflict, "existing federation binding has another role")
	}
	existingBaseURL, err := httpurl.CanonicalHTTPBaseURL(binding.HubURL)
	if err != nil || existingBaseURL != hubBaseURL {
		return db.FederationBinding{}, false,
			reconcileError(ErrBindingConflict, "existing federation binding targets another endpoint")
	}
	return binding, true, nil
}

func hubProjectNotFound(err error) bool {
	var hubErr *HubError
	return errors.As(err, &hubErr) && hubErr != nil && hubErr.StatusCode == http.StatusNotFound
}

func validateResolvedHubProject(project HubProject) error {
	if project.ID <= 0 || !katauid.Valid(project.UID) || strings.TrimSpace(project.Name) == "" {
		return reconcileError(ErrHubValidation, "federation hub returned invalid project metadata")
	}
	return nil
}

func validateHubProjectOwnership(
	ctx context.Context,
	store db.Storage,
	localProjectID int64,
	hubProjectUID string,
) error {
	project, err := store.ProjectByUID(ctx, hubProjectUID)
	if errors.Is(err, db.ErrNotFound) {
		return nil
	}
	if err != nil {
		return reconcileError(ErrLocalStorage, "check local federation project UID ownership")
	}
	if project.ID != localProjectID {
		return reconcileError(ErrBindingConflict, "hub project UID belongs to another local project")
	}
	return nil
}

type credentialLookup struct {
	credential config.FederationCredential
	key        string
	found      bool
}

func readCredentialState(
	ctx context.Context,
	credentials config.FederationCredentialStore,
	localProjectUID, hubProjectUID string,
) (credentialLookup, error) {
	finalCredential, finalFound, err := credentials.FederationCredential(ctx, hubProjectUID)
	if err != nil {
		return credentialLookup{}, reconcileError(ErrCredentialIO, "read federation credential")
	}
	if localProjectUID == hubProjectUID {
		return credentialLookup{
			credential: finalCredential,
			key:        hubProjectUID,
			found:      finalFound,
		}, nil
	}
	localCredential, localFound, err := credentials.FederationCredential(ctx, localProjectUID)
	if err != nil {
		return credentialLookup{}, reconcileError(ErrCredentialIO, "read federation credential")
	}
	if finalFound && localFound && !finalCredential.Equal(localCredential) {
		return credentialLookup{}, reconcileError(
			ErrConfigurationConflict,
			"multiple federation credentials disagree for one local project",
		)
	}
	if localFound {
		return credentialLookup{
			credential: localCredential,
			key:        localProjectUID,
			found:      true,
		}, nil
	}
	return credentialLookup{
		credential: finalCredential,
		key:        hubProjectUID,
		found:      finalFound,
	}, nil
}

func credentialMatchesTarget(
	credential config.FederationCredential,
	hubBaseURL string,
	hubProjectID int64,
	allowInsecure bool,
	apiCapabilities string,
) bool {
	credentialBaseURL, err := httpurl.CanonicalHTTPBaseURL(credential.HubURL)
	credentialAllowInsecure, policyErr := httpurl.EffectiveHTTPAllowInsecure(
		credential.HubURL, credential.AllowInsecure,
	)
	if err != nil || credentialBaseURL != hubBaseURL ||
		credential.HubProjectID != hubProjectID ||
		credential.Token == "" ||
		policyErr != nil || credentialAllowInsecure != allowInsecure {
		return false
	}
	capabilities, err := db.CanonicalFederationCapabilities(credential.Capabilities)
	return err == nil && capabilities == apiCapabilities
}

func bindingOperational(
	binding db.FederationBinding,
	credential config.FederationCredential,
) bool {
	bindingActor := strings.TrimSpace(binding.Actor)
	return binding.Enabled &&
		binding.PushEnabled &&
		bindingActor != "" &&
		bindingActor == strings.TrimSpace(credential.Actor)
}

func credentialManagementMatches(
	credential config.FederationCredential,
	catalog config.CatalogDaemonConfig,
	mapping config.FederationProjectConfig,
) bool {
	return credential.HubCatalog == catalog.Name &&
		credential.HubProjectName == mapping.HubProject &&
		credential.RequestedActor == mapping.Actor &&
		(credential.SpokeProjectName == "" ||
			credential.SpokeProjectName == mapping.SpokeProject)
}

func withManagementMetadata(
	credential config.FederationCredential,
	catalog config.CatalogDaemonConfig,
	mapping config.FederationProjectConfig,
) config.FederationCredential {
	credential.ManagedByConfig = true
	credential.HubCatalog = catalog.Name
	credential.Certificate = catalog.CertificatePEM()
	credential.HubProjectName = mapping.HubProject
	credential.RequestedActor = mapping.Actor
	credential.SpokeProjectName = mapping.SpokeProject
	return credential
}

func safeHubError(err error) error {
	switch {
	case errors.Is(err, ErrHubAuthentication),
		errors.Is(err, ErrHubValidation),
		errors.Is(err, ErrHubUnavailable):
		return err
	default:
		return reconcileError(ErrHubUnavailable, "federation hub request failed")
	}
}

func reconcileError(kind error, message string) *reconciliationError {
	return &reconciliationError{kind: kind, message: message}
}
