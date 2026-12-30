package issuesync

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"go.kenn.io/kata/internal/activity"
	"go.kenn.io/kata/internal/db"
)

const (
	// DefaultStaleLockTTL is the recovery horizon for an abandoned sync claim.
	DefaultStaleLockTTL = 30 * time.Minute
	// DefaultInitialBatchSize limits the number of issues per import chunk.
	// Smaller chunks release SQLite's single writer more often.
	DefaultInitialBatchSize = 200
)

const (
	runnerDueLimit       = 100
	runnerCleanupTimeout = 10 * time.Second
	// unrecordedRunRetry paces attempts to end a finished run after the
	// database was unavailable.
	unrecordedRunRetry = 30 * time.Second
)

// Runner runs durable issue sync bindings through the import pipeline.
type Runner struct {
	config RunnerConfig
}

// RunnerConfig configures an issue sync runner.
type RunnerConfig struct {
	Progress *ProgressTracker
	Store    db.Storage
	Adapter  Adapter
	// RunTimeout bounds preparation, imports, and finalization after claim.
	// Zero preserves detached GitHub finalization after caller cancellation.
	RunTimeout time.Duration
	Clock      func() time.Time
	EventSink  func(context.Context, int64, []db.Event) error
	// EventSinkFrom takes precedence over EventSink when set. Its fork source
	// is nil when the pass has no parent activity lease.
	EventSinkFrom    func(context.Context, int64, []db.Event, activity.Admission) error
	Logger           *slog.Logger
	Interval         time.Duration
	Wake             <-chan struct{}
	StaleLockTTL     time.Duration
	InitialBatchSize int
	DrainAdmission   activity.WaitableAdmission
}

// RunResult summarizes one completed sync attempt.
type RunResult struct {
	Binding       db.IssueSyncBinding
	Status        db.IssueSyncStatus
	Import        db.ImportBatchResult
	StatusUpdated int
}

type contentPreparationFailure struct {
	cause error
}

func (e *contentPreparationFailure) Error() string { return e.cause.Error() }
func (e *contentPreparationFailure) Unwrap() error { return e.cause }

// Adapter prepares provider data after the engine acquires a durable claim.
type Adapter interface {
	Provider() string
	InitialPhase() string
	Prepare(context.Context, db.IssueSyncBinding, time.Time) (Prepared, error)
}

// Prepared contains the complete batch and optional post-import finalizer.
// Finalize must fence provider-owned binding updates with the claimed timestamp.
type Prepared struct {
	Binding  db.IssueSyncBinding
	Batch    db.ImportBatchParams
	Locators []db.IssueStatusLocator
	Finalize func(context.Context, db.ImportBatchResult) (db.IssueSyncBinding, error)
}

// NewRunner returns a runner with defaults applied.
func NewRunner(config RunnerConfig) *Runner {
	if config.Clock == nil {
		config.Clock = time.Now
	}
	if config.Logger == nil {
		config.Logger = slog.Default()
	}
	if config.StaleLockTTL <= 0 {
		config.StaleLockTTL = DefaultStaleLockTTL
	}
	if config.InitialBatchSize <= 0 {
		config.InitialBatchSize = DefaultInitialBatchSize
	}
	if config.Progress == nil {
		config.Progress = NewProgressTracker()
	}
	if config.Adapter != nil {
		config.Logger = config.Logger.With("provider", config.Adapter.Provider())
	}
	return &Runner{config: config}
}

// RunOnce syncs one binding if it can claim the binding lock.
func (r *Runner) RunOnce(ctx context.Context, bindingID int64) (RunResult, error) {
	return r.runOnce(ctx, bindingID, nil)
}

func (r *Runner) runOnce(
	ctx context.Context,
	bindingID int64,
	eventFork activity.Admission,
) (RunResult, error) {
	if err := r.validate(); err != nil {
		return RunResult{}, err
	}
	r.recordFinishedRuns(ctx)
	syncStartedAt := r.now().Truncate(time.Millisecond)
	binding, claimed, err := r.config.Store.ClaimIssueSyncBinding(ctx, bindingID, r.config.Adapter.Provider(), syncStartedAt, syncStartedAt.Add(-r.staleLockTTL()))
	if err != nil {
		return RunResult{}, err
	}
	if !claimed {
		return RunResult{Binding: binding}, db.ErrIssueSyncAlreadyRunning
	}

	r.config.Progress.BeginWithPhase(bindingID, syncStartedAt, r.config.Adapter.InitialPhase())
	defer r.config.Progress.Finish(bindingID, syncStartedAt)
	if r.config.RunTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, r.config.RunTimeout)
		defer cancel()
	}
	ctx = WithProgressReporter(ctx, func(phase string, completed, total int) {
		r.config.Progress.Update(bindingID, syncStartedAt, phase, completed, total, r.now())
	})
	result, err := r.runClaimed(ctx, binding, syncStartedAt, eventFork)
	if r.config.Progress != nil && r.config.Progress.OnResult != nil {
		r.config.Progress.OnResult(binding.Provider, binding.ID, err)
	}
	if err != nil {
		return result, err
	}
	return result, nil
}

// Run processes due bindings serially. Interval caps the wait between scans
// unless a settings change wakes the runner sooner. With Interval <= 0 it runs once;
// reversible admission denial waits for reopening before that one scan.
func (r *Runner) Run(ctx context.Context) error {
	if err := r.validate(); err != nil {
		return err
	}
	for start := r.now(); ; start = r.now() {
		retry, denied, err := r.runDue(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if r.config.Interval <= 0 {
				return err
			}
			r.config.Logger.Warn("issue sync due pass failed", "error", err)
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
			if r.config.Interval <= 0 {
				return nil
			}
			<-ctx.Done()
			return ctx.Err()
		}
		if r.config.Interval <= 0 {
			return nil
		}
		delay := r.config.Interval
		if len(r.config.Progress.unrecordedRuns()) > 0 {
			delay = min(delay, unrecordedRunRetry)
		}
		next, scheduleErr := r.nextDue(ctx)
		if scheduleErr != nil {
			r.config.Logger.Warn("issue sync scheduling failed", "error", scheduleErr)
		} else if !next.IsZero() {
			delay = min(delay, next.Sub(r.now()))
			if delay <= 0 && err != nil && !next.After(start) {
				// A failed claim leaves a binding due since before this pass.
				delay = min(r.config.Interval, 30*time.Second)
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		case <-r.config.Wake:
		}
	}
}

func (r *Runner) nextDue(ctx context.Context) (time.Time, error) {
	if r.config.DrainAdmission != nil {
		scan, admitted, _ := r.config.DrainAdmission()
		if !admitted {
			return r.now(), nil
		}
		defer scan.Release()
	}
	return r.config.Store.NextIssueSyncDue(ctx, r.config.Adapter.Provider(), r.now().Add(-r.staleLockTTL()))
}

func (r *Runner) runDue(ctx context.Context) (<-chan struct{}, bool, error) {
	var scan *activity.Lease
	if r.config.DrainAdmission != nil {
		var admitted bool
		var retry <-chan struct{}
		scan, admitted, retry = r.config.DrainAdmission()
		if !admitted {
			return retry, true, nil
		}
	}
	now := r.now()
	bindings, err := func() ([]db.IssueSyncBinding, error) {
		if scan != nil {
			defer scan.Release()
		}
		r.recordFinishedRuns(ctx)
		return r.config.Store.ListDueIssueSyncBindings(
			ctx, r.config.Adapter.Provider(), now, now.Add(-r.staleLockTTL()), runnerDueLimit,
		)
	}()
	if err != nil {
		return nil, false, err
	}
	var errs []error
	for _, binding := range bindings {
		select {
		case <-ctx.Done():
			return nil, false, ctx.Err()
		default:
		}
		var drain *activity.Lease
		if r.config.DrainAdmission != nil {
			var admitted bool
			var retry <-chan struct{}
			drain, admitted, retry = r.config.DrainAdmission()
			if !admitted {
				return retry, true, errors.Join(errs...)
			}
		}
		_, runErr := func() (RunResult, error) {
			if drain != nil {
				defer drain.Release()
				return r.runOnce(ctx, binding.ID, drain.Fork)
			}
			return r.runOnce(ctx, binding.ID, nil)
		}()
		if runErr != nil {
			err := runErr
			if errorsIsAlreadyRunning(err) {
				continue
			}
			if ctx.Err() != nil {
				return nil, false, ctx.Err()
			}
			r.config.Logger.Warn("issue sync binding failed", "binding_id", binding.ID, "error", err)
			errs = append(errs, err)
		}
	}
	return nil, false, errors.Join(errs...)
}

func (r *Runner) runClaimed(ctx context.Context, binding db.IssueSyncBinding, syncStartedAt time.Time, eventFork activity.Admission) (result RunResult, runErr error) {
	statusUpdated := 0
	defer func() { result.StatusUpdated = statusUpdated }()
	binding, separateStatus, statusErr := r.runStatuses(ctx, binding, syncStartedAt, eventFork, &statusUpdated)
	// After an uncertain provider write the claim must expire on its original
	// schedule, so that recovery reads the provider only once the write settled.
	if !ambiguousStatusError(statusErr) {
		var stop context.CancelFunc
		ctx, stop = r.renewClaimOnProgress(ctx, binding.ID, syncStartedAt)
		defer stop()
	}
	prepared, err := r.config.Adapter.Prepare(ctx, binding, syncStartedAt)
	if err != nil {
		// A provider may have refreshed mutable metadata before a later read failed.
		if sameBindingIdentity(binding, prepared.Binding) {
			binding = prepared.Binding
		}
		return r.recordError(ctx, binding, syncStartedAt, errors.Join(statusErr, &contentPreparationFailure{cause: err}), db.ImportBatchResult{})
	}
	if !sameBindingIdentity(binding, prepared.Binding) {
		return r.recordError(ctx, binding, syncStartedAt, errors.Join(statusErr, fmt.Errorf("issue sync adapter returned a different binding identity")), db.ImportBatchResult{})
	}
	binding = prepared.Binding
	batch := prepared.Batch
	batch.ManageStatusSeparately = separateStatus
	batch.ProjectID = binding.ProjectID
	batch.Source = binding.SourceKey
	batch.IssueSyncGuard = &db.IssueSyncImportGuard{BindingID: binding.ID, Provider: binding.Provider, StartedAt: syncStartedAt, BindingUpdatedAt: new(binding.UpdatedAt)}
	importResult, err := r.importChunks(ctx, binding, batch, eventFork)
	if err != nil {
		return r.recordError(ctx, binding, syncStartedAt, errors.Join(statusErr, err), importResult)
	}
	for _, item := range importResult.Items {
		if item.Reason != "" {
			r.config.Logger.Warn("issue sync skipped parent link", "binding_id", binding.ID, "source", batch.Source, "external_id", item.ExternalID, "issue", item.IssueShortID, "reason", item.Reason)
		}
	}
	if separateStatus && len(prepared.Locators) > 0 {
		if err := r.saveStatusLocators(ctx, *batch.IssueSyncGuard, prepared.Locators); err != nil {
			return r.recordError(ctx, binding, syncStartedAt, errors.Join(statusErr, err), importResult)
		}
	}
	ReportProgress(ctx, "finalizing", 0, 0)
	// GitHub keeps one detached cleanup budget shared by its finalizer and
	// success record. Bounded providers finalize within their run context.
	finalizeCtx := ctx
	if r.config.RunTimeout <= 0 {
		cleanupCtx, cleanupCancel := r.cleanupContext(ctx)
		defer cleanupCancel()
		finalizeCtx = cleanupCtx
	} else if err := ctx.Err(); err != nil {
		return r.recordError(ctx, binding, syncStartedAt, errors.Join(statusErr, err), importResult)
	}
	if prepared.Finalize != nil {
		refreshed, err := prepared.Finalize(finalizeCtx, importResult)
		if err != nil {
			return r.recordError(ctx, binding, syncStartedAt, errors.Join(statusErr, err), importResult)
		}
		if !sameBindingIdentity(binding, refreshed) {
			return r.recordError(ctx, binding, syncStartedAt, errors.Join(statusErr, fmt.Errorf("issue sync finalizer returned a different binding identity")), importResult)
		}
		binding = refreshed
	}
	successCtx := finalizeCtx
	if r.config.RunTimeout > 0 {
		if err := ctx.Err(); err != nil {
			return r.recordError(ctx, binding, syncStartedAt, errors.Join(statusErr, err), importResult)
		}
		// Start the success-recording budget after finalization, clipped to the
		// remaining run deadline so an expired run cannot advance its cursor.
		var cleanupCancel context.CancelFunc
		successCtx, cleanupCancel = r.cleanupContext(ctx)
		defer cleanupCancel()
		if deadline, ok := ctx.Deadline(); ok {
			var cancel context.CancelFunc
			successCtx, cancel = context.WithDeadline(successCtx, deadline)
			defer cancel()
		}
	}
	if statusErr != nil && !blockedStatusError(statusErr) {
		return r.recordError(ctx, binding, syncStartedAt, statusErr, importResult)
	}
	statusWarning := ""
	if statusErr != nil {
		statusWarning = storedErrorText(statusErr)
	}
	status, err := r.config.Store.RecordIssueSyncSuccess(successCtx, db.IssueSyncSuccessParams{
		StatusError:      statusWarning,
		BindingID:        binding.ID,
		BindingUpdatedAt: new(binding.UpdatedAt),
		StartedAt:        syncStartedAt,
		At:               r.now(),
		CursorAt:         syncStartedAt,
		LastCreated:      importResult.Created,
		LastUpdated:      importResult.Updated,
		LastUnchanged:    importResult.Unchanged,
		LastComments:     importResult.Comments,
	})
	if err != nil {
		return r.recordError(ctx, binding, syncStartedAt, errors.Join(statusErr, err), importResult)
	}
	binding.LastCursorAt = &syncStartedAt
	return RunResult{Binding: binding, Status: status, Import: importResult}, statusErr
}

func sameBindingIdentity(a, b db.IssueSyncBinding) bool {
	return a.ID == b.ID && a.ProjectID == b.ProjectID && a.Provider == b.Provider && a.SourceKey == b.SourceKey && a.RemoteID == b.RemoteID
}

func (r *Runner) importChunks(
	ctx context.Context,
	binding db.IssueSyncBinding,
	batch db.ImportBatchParams,
	eventFork activity.Admission,
) (db.ImportBatchResult, error) {
	ReportProgress(ctx, "importing", 0, len(batch.Items))
	chunkSize := r.initialBatchSize()
	aggregate := db.ImportBatchResult{Source: batch.Source, Errors: []string{}}
	if len(batch.Items) == 0 {
		res, events, err := r.config.Store.ImportBatch(ctx, batch)
		if err != nil {
			return aggregate, err
		}
		mergeImportResult(&aggregate, res)
		r.emitEvents(ctx, binding.ProjectID, events, eventFork)
		return aggregate, nil
	}
	for start := 0; start < len(batch.Items); start += chunkSize {
		end := min(start+chunkSize, len(batch.Items))
		chunk := batch
		chunk.Items = append([]db.ImportItem(nil), batch.Items[start:end]...)
		if batch.ImportStatusObservations != nil {
			// Keep acknowledgement keys aligned with this chunk's items.
			chunk.ImportStatusObservations = make(map[string]db.IssueStatusObservation)
			for _, item := range chunk.Items {
				if observation, ok := batch.ImportStatusObservations[item.ExternalID]; ok {
					chunk.ImportStatusObservations[item.ExternalID] = observation
				}
			}
		}
		res, events, err := r.config.Store.ImportBatch(ctx, chunk)
		if err != nil {
			return aggregate, err
		}
		mergeImportResult(&aggregate, res)
		r.emitEvents(ctx, binding.ProjectID, events, eventFork)
		ReportProgress(ctx, "importing", end, len(batch.Items))
	}
	return aggregate, nil
}

func (r *Runner) emitEvents(
	ctx context.Context,
	projectID int64,
	events []db.Event,
	eventFork activity.Admission,
) {
	if len(events) == 0 {
		return
	}
	var err error
	if r.config.EventSinkFrom != nil {
		err = r.config.EventSinkFrom(ctx, projectID, events, eventFork)
	} else if r.config.EventSink != nil {
		err = r.config.EventSink(ctx, projectID, events)
	}
	if err != nil {
		r.config.Logger.Warn("issue sync event sink failed", "error", err)
	}
}

func (r *Runner) recordError(ctx context.Context, binding db.IssueSyncBinding, startedAt time.Time, cause error, importResult db.ImportBatchResult) (RunResult, error) {
	cleanupCtx, cleanupCancel := r.cleanupContext(ctx)
	defer cleanupCancel()
	params := db.IssueSyncErrorParams{
		RetainClaim: ambiguousStatusError(cause),
		BindingID:   binding.ID,
		StartedAt:   startedAt,
		At:          r.now(),
		Error:       storedErrorText(cause),
	}
	status, recordErr := r.config.Store.RecordIssueSyncError(cleanupCtx, params)
	if recordErr != nil {
		if !runAlreadyEnded(recordErr) {
			r.config.Progress.keepUnrecorded(params)
		}
		return RunResult{Binding: binding, Import: importResult}, recordErr
	}
	return RunResult{Binding: binding, Status: status, Import: importResult}, cause
}

// runAlreadyEnded reports that the run no longer holds a claim to end.
func runAlreadyEnded(err error) bool {
	return errors.Is(err, db.ErrIssueSyncAlreadyRunning) || errors.Is(err, db.ErrNotFound)
}

// recordFinishedRuns ends runs whose own attempt failed, for example because
// the database was away. Otherwise their claims block the project until they
// go stale. A run that still cannot be ended stays for the next attempt.
func (r *Runner) recordFinishedRuns(ctx context.Context) {
	runs := r.config.Progress.unrecordedRuns()
	if len(runs) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, runnerCleanupTimeout)
	defer cancel()
	for _, run := range runs {
		if _, err := r.config.Store.RecordIssueSyncError(ctx, run); err != nil && !runAlreadyEnded(err) {
			r.config.Logger.Warn("issue sync run end not recorded", "binding_id", run.BindingID, "error", err)
			continue
		}
		r.config.Progress.forgetUnrecorded(run)
	}
}

// renewClaimOnProgress keeps the claim fresh while the run reports progress. A
// hung run reports none, so its claim still goes stale. The returned context is
// canceled once another run has taken the claim.
func (r *Runner) renewClaimOnProgress(parent context.Context, bindingID int64, startedAt time.Time) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	var mu sync.Mutex
	last := startedAt
	return WithProgressReporter(ctx, func(phase string, completed, total int) {
		ReportProgress(parent, phase, completed, total)
		mu.Lock()
		defer mu.Unlock()
		now := r.now()
		if now.Sub(last) < r.staleLockTTL()/10 {
			return
		}
		last = now
		renewCtx, renewCancel := context.WithTimeout(ctx, runnerCleanupTimeout)
		defer renewCancel()
		err := r.config.Store.RenewIssueSyncClaim(renewCtx, bindingID, startedAt, now)
		if errors.Is(err, db.ErrIssueSyncAlreadyRunning) {
			r.config.Logger.Warn("issue sync claim lost to another run", "binding_id", bindingID)
			cancel()
		} else if err != nil {
			r.config.Logger.Warn("issue sync claim not renewed", "binding_id", bindingID, "error", err)
		}
	}), cancel
}

const maxStoredErrorLines = 3

// storedErrorText keeps a binding's last error readable when a status lap
// joins one failure per item.
func storedErrorText(err error) string {
	lines := strings.Split(err.Error(), "\n")
	if len(lines) <= maxStoredErrorLines {
		return err.Error()
	}
	return fmt.Sprintf("%s\n... and %d more", strings.Join(lines[:maxStoredErrorLines], "\n"), len(lines)-maxStoredErrorLines)
}

func (r *Runner) cleanupContext(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(parent), runnerCleanupTimeout)
}

func (r *Runner) now() time.Time {
	return r.config.Clock().UTC()
}

func (r *Runner) validate() error {
	if r.config.Store == nil {
		return fmt.Errorf("issue sync runner requires store")
	}
	if r.config.Adapter == nil {
		return fmt.Errorf("issue sync runner requires adapter")
	}
	return nil
}

func (r *Runner) staleLockTTL() time.Duration {
	if r.config.StaleLockTTL <= 0 {
		return DefaultStaleLockTTL
	}
	return r.config.StaleLockTTL
}

func (r *Runner) initialBatchSize() int {
	if r.config.InitialBatchSize <= 0 {
		return DefaultInitialBatchSize
	}
	return r.config.InitialBatchSize
}

func mergeImportResult(dst *db.ImportBatchResult, src db.ImportBatchResult) {
	dst.Created += src.Created
	dst.Updated += src.Updated
	dst.Unchanged += src.Unchanged
	dst.Comments += src.Comments
	dst.Links += src.Links
	dst.Items = append(dst.Items, src.Items...)
	dst.Errors = append(dst.Errors, src.Errors...)
}

func errorsIsAlreadyRunning(err error) bool {
	return errors.Is(err, db.ErrIssueSyncAlreadyRunning)
}
