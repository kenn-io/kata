package daemon

import (
	"context"
	"sync"
	"time"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
)

type cronDispatchKey struct {
	projectID int64
	jobUID    string
}

type cronDispatchObservation struct {
	decision api.CronDispatchDecision
	nonIdle  *api.CronDispatchDecision
}

// CronDispatchRecorder retains each recurring job's latest batch decision and
// latest non-idle decision in memory for this daemon lifetime.
type CronDispatchRecorder struct {
	mu             sync.Mutex
	last           map[cronDispatchKey]cronDispatchObservation
	observingSince time.Time
}

// NewCronDispatchRecorder initializes an in-memory dispatch observation table.
func NewCronDispatchRecorder() *CronDispatchRecorder {
	return &CronDispatchRecorder{
		last:           make(map[cronDispatchKey]cronDispatchObservation),
		observingSince: time.Now().UTC(),
	}
}

// Record stores a committed batch outcome or failure. Shutdown cancellations
// leave prior observations untouched.
func (r *CronDispatchRecorder) Record(ctx context.Context, c db.RecurringCronCandidate, out db.DispatchRecurringCronOut, dispatchErr error, now time.Time) {
	if ctx.Err() != nil && dispatchErr != nil {
		return
	}
	d := api.CronDispatchDecision{
		At:                 now.UTC(),
		DefinitionEventUID: c.ExpectedEventUID,
		Reason:             out.Reason,
		Delivered:          out.Delivered,
		More:               out.More,
	}
	if dispatchErr != nil {
		d.Delivered, d.More = 0, false
		if d.Reason == "" {
			d.Reason = cron.DispatchError
		}
	}
	key := cronDispatchKey{c.ProjectID, c.JobUID}
	r.mu.Lock()
	defer r.mu.Unlock()
	nonIdle := r.last[key].nonIdle
	if d.Reason != cron.DispatchIdle {
		nonIdle = &d
	}
	r.last[key] = cronDispatchObservation{decision: d, nonIdle: nonIdle}
}

// Last returns project-scoped sanitized copies of the latest batch and non-idle batch.
func (r *CronDispatchRecorder) Last(projectID int64, jobUID string) (*api.CronDispatchDecision, *api.CronDispatchDecision) {
	r.mu.Lock()
	defer r.mu.Unlock()
	obs, ok := r.last[cronDispatchKey{projectID, jobUID}]
	if !ok {
		return nil, nil
	}
	return api.PublicCronDispatchDecision(&obs.decision), api.PublicCronDispatchDecision(obs.nonIdle)
}

// ObservingSince is the start of this recorder lifetime.
func (r *CronDispatchRecorder) ObservingSince() time.Time { return r.observingSince }
