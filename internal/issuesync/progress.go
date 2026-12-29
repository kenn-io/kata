// Package issuesync owns shared built-in issue sync orchestration and progress.
package issuesync

import (
	"context"
	"maps"
	"slices"
	"sync"
	"time"

	"go.kenn.io/kata/internal/db"
)

// Progress is a live, phase-local count for one daemon-owned sync claim.
// Total is zero when the upstream cannot supply a reliable total.
type Progress struct {
	Phase     string
	Completed int
	Total     int
	StartedAt time.Time
	UpdatedAt time.Time
}

// ProgressTracker holds active runs and finished runs whose end the database
// has not recorded yet. It never persists progress.
type ProgressTracker struct {
	mu         sync.RWMutex
	active     map[int64]Progress
	unrecorded map[int64]db.IssueSyncErrorParams
	// OnResult receives each acquired pass result; set before runners start.
	OnResult func(string, int64, error)
}

// NewProgressTracker creates a daemon-owned registry shared by its runners.
func NewProgressTracker() *ProgressTracker {
	return &ProgressTracker{active: make(map[int64]Progress), unrecorded: make(map[int64]db.IssueSyncErrorParams)}
}

// Begin starts a claim without replacing a newer run that has already started.
func (t *ProgressTracker) Begin(id int64, at time.Time) {
	t.BeginWithPhase(id, at, "repository")
}

// BeginWithPhase starts an owned claim at its provider-specific initial phase.
func (t *ProgressTracker) BeginWithPhase(id int64, at time.Time, phase string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if old, ok := t.active[id]; ok && !at.After(old.StartedAt) {
		return
	}
	t.active[id] = Progress{Phase: phase, StartedAt: at, UpdatedAt: at}
}

// Update publishes completed work only for the entry owned by this claim. An
// empty phase keeps the displayed counts.
func (t *ProgressTracker) Update(id int64, at time.Time, phase string, completed, total int, updatedAt time.Time) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	old, ok := t.active[id]
	if !ok || !old.StartedAt.Equal(at) {
		return
	}
	if phase != "" {
		old.Phase, old.Completed, old.Total = phase, completed, total
	}
	old.UpdatedAt = updatedAt
	t.active[id] = old
}

// Finish removes only the caller's claim, preserving any successor.
func (t *ProgressTracker) Finish(id int64, at time.Time) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if old, ok := t.active[id]; ok && old.StartedAt.Equal(at) {
		delete(t.active, id)
	}
}

// keepUnrecorded remembers a finished run whose end could not be saved, so
// that any runner sharing this tracker can save it later.
func (t *ProgressTracker) keepUnrecorded(p db.IssueSyncErrorParams) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if old, ok := t.unrecorded[p.BindingID]; !ok || p.StartedAt.After(old.StartedAt) {
		t.unrecorded[p.BindingID] = p
	}
}

func (t *ProgressTracker) unrecordedRuns() []db.IssueSyncErrorParams {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return slices.Collect(maps.Values(t.unrecorded))
}

func (t *ProgressTracker) forgetUnrecorded(p db.IssueSyncErrorParams) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if old, ok := t.unrecorded[p.BindingID]; ok && old.StartedAt.Equal(p.StartedAt) {
		delete(t.unrecorded, p.BindingID)
	}
}

// Snapshot returns a copy only when the persisted active claim matches.
func (t *ProgressTracker) Snapshot(id int64, at time.Time) *Progress {
	if t == nil {
		return nil
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	old, ok := t.active[id]
	if !ok || !old.StartedAt.Equal(at) {
		return nil
	}
	return &old
}

type progressReporterKey struct{}
type progressReporter func(string, int, int)

// WithProgressReporter attaches a reporter for this run to the context.
func WithProgressReporter(ctx context.Context, report func(string, int, int)) context.Context {
	return context.WithValue(ctx, progressReporterKey{}, progressReporter(report))
}

// ReportProgress publishes phase-local progress when a reporter is attached.
func ReportProgress(ctx context.Context, phase string, completed, total int) {
	if report, ok := ctx.Value(progressReporterKey{}).(progressReporter); ok {
		report(phase, completed, total)
	}
}

// ReportActivity shows that a long phase is alive without changing its counts.
// Call it after each successful page, request, or saved item, because a claim
// expires when its run stays silent for too long.
func ReportActivity(ctx context.Context) { ReportProgress(ctx, "", 0, 0) }
