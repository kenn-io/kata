package daemon

import (
	"context"
	"sync"
	"time"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/jsonlog"
)

type cronDispatchKey struct {
	projectID int64
	jobUID    string
}
type cronDispatchObservation struct {
	decision api.CronDispatchDecision
	nonIdle  *api.CronDispatchDecision
	seen     bool
}

type cronDispatchLog struct {
	Version    int    `json:"version"`
	Kind       string `json:"kind"`
	ProjectUID string `json:"project_uid"`
	JobUID     string `json:"job_uid"`
	api.CronDispatchDecision
}

// CronDispatchRecorder retains committed decisions and best-effort local history.
// Its cycle spans enumeration pages; only a successful final page prunes state.
type CronDispatchRecorder struct {
	// logMu serializes records and Close without holding observation reads behind I/O.
	logMu          sync.Mutex
	mu             sync.Mutex
	last           map[cronDispatchKey]cronDispatchObservation
	appender       *jsonlog.Appender
	health         api.CronHealth
	observingSince time.Time
}

// NewCronDispatchRecorder opens its log lazily so startup tolerates log failures.
func NewCronDispatchRecorder(path string) *CronDispatchRecorder {
	return &CronDispatchRecorder{last: make(map[cronDispatchKey]cronDispatchObservation), health: api.CronHealth{LogPath: path}, observingSince: time.Now().UTC()}
}

// Record accepts committed batches or failures, never tentative planner output.
// Active deliveries and skips also log.
func (r *CronDispatchRecorder) Record(ctx context.Context, c db.RecurringCronCandidate, out db.DispatchRecurringCronOut, dispatchErr error, now time.Time) error {
	// Keep committed counts even if the caller was canceled after commit.
	// Shutdown failures do not create error or log-failure observations.
	if ctx.Err() != nil && dispatchErr != nil {
		r.mu.Lock()
		key := cronDispatchKey{c.ProjectID, c.JobUID}
		if prev, exists := r.last[key]; exists {
			// The candidate was enumerated even though dispatch was canceled.
			prev.seen = true
			r.last[key] = prev
		}
		r.mu.Unlock()
		return nil
	}
	r.logMu.Lock()
	defer r.logMu.Unlock()
	r.mu.Lock()
	d := api.CronDispatchDecision{At: now.UTC(), DefinitionEventUID: c.ExpectedEventUID, Reason: out.Reason, Delivered: out.Delivered, More: out.More, Skipped: out.Skipped}
	if dispatchErr != nil {
		d.Delivered, d.More, d.Skipped = 0, false, cron.RecurringSkip{}
		d.Detail = dispatchErr.Error()
		if d.Reason == "" {
			d.Reason = cron.DispatchError
		}
		r.health.ErrorsSinceStart++
	}
	key := cronDispatchKey{c.ProjectID, c.JobUID}
	prev, exists := r.last[key]
	changed := cronDispatchChanged(prev.decision, exists, d)
	nonIdle := prev.nonIdle
	if d.Reason != cron.DispatchIdle {
		nonIdle = &d
	}
	r.last[key] = cronDispatchObservation{decision: d, nonIdle: nonIdle, seen: true}
	r.health.DeliveredSinceStart += int64(d.Delivered)
	r.health.SkippedSinceStart += int64(d.Skipped.Count)
	r.health.SkippedCountIsLowerBound = r.health.SkippedCountIsLowerBound || d.Skipped.Capped
	if !changed && d.Delivered == 0 && d.Skipped.Count == 0 {
		r.mu.Unlock()
		return nil
	}
	logPath := r.health.LogPath
	r.mu.Unlock()
	kind := "decision"
	if d.Skipped.Count > 0 {
		kind = "skipped"
	}
	err := r.appendLocked(ctx, logPath, cronDispatchLog{1, kind, c.ProjectUID, c.JobUID, d})
	r.mu.Lock()
	defer r.mu.Unlock()
	r.health.LogErrorPresent = err != nil
	if err != nil {
		r.health.LogErrorsSinceStart++
	}
	return err
}

// cronDispatchChanged reports whether d is a transition worth history. A first
// idle observation seeds diagnostics without a transition on every restart.
// Delivered, skipped and scanning batches return to idle silently; failures
// and other pauses keep a recovery record.
func cronDispatchChanged(prev api.CronDispatchDecision, exists bool, d api.CronDispatchDecision) bool {
	if !exists {
		return d.Reason != cron.DispatchIdle
	}
	if prev.DefinitionEventUID != d.DefinitionEventUID || prev.Detail != d.Detail {
		return true
	}
	switch prev.Reason {
	case cron.DispatchDelivered, cron.DispatchSkipped, cron.DispatchScanning:
		if d.Reason == cron.DispatchIdle {
			return false
		}
	}
	return prev.Reason != d.Reason
}

// appendLocked opens the log on demand; callers hold logMu.
func (r *CronDispatchRecorder) appendLocked(ctx context.Context, logPath string, record cronDispatchLog) error {
	if r.appender == nil {
		appender, err := jsonlog.Open(logPath, 50<<20, 5)
		if err != nil {
			return err
		}
		r.appender = appender
	}
	return r.appender.Append(ctx, record)
}

// FinishCycle records sweep timing. Failed enumeration resets seen flags but
// retains observations; callers must restart pagination after that failure.
func (r *CronDispatchRecorder) FinishCycle(now time.Time, complete, failed bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.health.LastSweepAt = now.UTC()
	if failed {
		r.health.EnumerationErrorsSinceStart++
	} else {
		r.health.LastEnumerationAt = now.UTC()
	}
	if !complete && !failed {
		return
	}
	for key, obs := range r.last {
		if complete && !failed && !obs.seen {
			delete(r.last, key)
		} else {
			obs.seen = false
			r.last[key] = obs
		}
	}
}

// Health returns candidate aggregates after the first sweep.
func (r *CronDispatchRecorder) Health() *api.CronHealth {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.health.LastSweepAt.IsZero() {
		return nil
	}
	h := r.health
	h.Jobs, h.ByReason = len(r.last), make(map[string]int)
	for _, obs := range r.last {
		h.ByReason[string(obs.decision.Reason)]++
	}
	return &h
}

// Last returns project-scoped copies of the latest batch and non-idle batch.
func (r *CronDispatchRecorder) Last(projectID int64, jobUID string) (*api.CronDispatchDecision, *api.CronDispatchDecision) {
	r.mu.Lock()
	defer r.mu.Unlock()
	obs, ok := r.last[cronDispatchKey{projectID, jobUID}]
	if !ok {
		return nil, nil
	}
	return api.PublicCronDispatchDecision(&obs.decision), api.PublicCronDispatchDecision(obs.nonIdle)
}

// Close releases the log after the sweeper has stopped.
func (r *CronDispatchRecorder) Close() error {
	r.logMu.Lock()
	defer r.logMu.Unlock()
	if r.appender == nil {
		return nil
	}
	return r.appender.Close()
}

// ObservingSince is the start of this recorder lifetime.
func (r *CronDispatchRecorder) ObservingSince() time.Time { return r.observingSince }
