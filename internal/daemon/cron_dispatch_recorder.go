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
	// unlisted marks a job the sweeper no longer enumerates; its decisions
	// still explain it, but health stops counting it.
	unlisted bool
}

// cronDispatchLogCap bounds the daemon-wide dispatch log in memory: about
// 200 bytes an entry, so roughly 200 KB.
const cronDispatchLogCap = 1000

// CronDispatchRecorder retains each recurring job's latest batch decision and
// latest non-idle decision, plus a bounded log of decision changes, in memory
// for this daemon lifetime.
type CronDispatchRecorder struct {
	mu             sync.Mutex
	last           map[cronDispatchKey]cronDispatchObservation
	log            []api.CronDispatchLogEntry
	logCap         int
	observingSince time.Time
}

// NewCronDispatchRecorder initializes an in-memory dispatch observation table.
func NewCronDispatchRecorder() *CronDispatchRecorder {
	return &CronDispatchRecorder{
		last:           make(map[cronDispatchKey]cronDispatchObservation),
		logCap:         cronDispatchLogCap,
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
	prev, seen := r.last[key]
	nonIdle := prev.nonIdle
	if d.Reason != cron.DispatchIdle {
		nonIdle = &d
	}
	r.last[key] = cronDispatchObservation{decision: d, nonIdle: nonIdle}
	// Log deliveries, skips, and reason changes; a job first seen idle and
	// repeated identical decisions add nothing an operator needs.
	changed := prev.decision.Reason != d.Reason && (seen || d.Reason != cron.DispatchIdle)
	if changed || d.Delivered > 0 || d.Reason == cron.DispatchSkipped {
		r.log = append(r.log, api.CronDispatchLogEntry{ProjectID: c.ProjectID, JobUID: c.JobUID, Decision: d})
		if len(r.log) > r.logCap {
			r.log = r.log[len(r.log)-r.logCap:]
		}
	}
}

// Unlist marks jobs the sweeper no longer enumerates, so health counts only
// jobs it still evaluates. page is one successful listing of the job UIDs
// after `after`; it covers up to its last UID, or to the end when final.
func (r *CronDispatchRecorder) Unlist(after string, page []db.RecurringCronCandidate, final bool) {
	listed := make(map[cronDispatchKey]bool, len(page))
	upper := ""
	for _, c := range page {
		listed[cronDispatchKey{c.ProjectID, c.JobUID}] = true
		upper = c.JobUID
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for key, obs := range r.last {
		if key.jobUID > after && (final || key.jobUID <= upper) && !listed[key] {
			obs.unlisted = true
			r.last[key] = obs
		}
	}
}

// Health counts the listed jobs with a retained decision by its reason.
func (r *CronDispatchRecorder) Health() *api.CronHealth {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := &api.CronHealth{ObservingSince: r.observingSince, ByReason: map[string]int{}}
	for _, obs := range r.last {
		if !obs.unlisted {
			out.Jobs++
			out.ByReason[string(obs.decision.Reason)]++
		}
	}
	return out
}

// Log returns sanitized copies of the retained dispatch changes, oldest first.
func (r *CronDispatchRecorder) Log() []api.CronDispatchLogEntry {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]api.CronDispatchLogEntry, len(r.log))
	for i, entry := range r.log {
		entry.Decision = *api.PublicCronDispatchDecision(&entry.Decision)
		out[i] = entry
	}
	return out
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
