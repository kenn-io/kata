package reminderssync

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"go.kenn.io/kata/internal/activity"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/issuesync"
)

const runTimeout = 20 * time.Minute

// Adapter stages one complete, validated list snapshot before the shared
// guarded importer mutates Kata.
type Adapter struct {
	store   db.Storage
	fetcher Fetcher
	now     func() time.Time
}

var _ issuesync.Adapter = (*Adapter)(nil)
var _ issuesync.StatusAdapter = (*Adapter)(nil)

// NewAdapter connects daemon-owned native reads to shared issue-sync storage.
func NewAdapter(store db.Storage, fetcher Fetcher) *Adapter {
	return &Adapter{store: store, fetcher: fetcher, now: time.Now}
}

// Provider identifies the Apple Reminders sync provider.
func (*Adapter) Provider() string { return "apple-reminders" }

// InitialPhase names the first progress phase shown for a Reminders run.
func (*Adapter) InitialPhase() string { return "list" }

func bindingConfig(binding db.IssueSyncBinding) (Config, error) {
	c, err := DecodeConfig(binding.Config)
	if err != nil {
		return c, err
	}
	if binding.Provider != "apple-reminders" || binding.SourceKey != c.SourceKey() || binding.RemoteID != c.RemoteID() {
		return c, fmt.Errorf("reminders binding identity does not match config")
	}
	return c, nil
}

// Prepare validates a complete native snapshot and stages its content
// checkpoint before import. A failed chunk is retried with the same source
// versions; unchanged source content must not be promoted over local edits.
func (a *Adapter) Prepare(ctx context.Context, binding db.IssueSyncBinding, startedAt time.Time) (issuesync.Prepared, error) {
	prepared := issuesync.Prepared{Binding: binding}
	if a.store == nil || a.fetcher == nil {
		return prepared, fmt.Errorf("reminders adapter requires store and fetcher")
	}
	c, err := bindingConfig(binding)
	if err != nil {
		return prepared, err
	}
	old, err := DecodeCheckpoint(binding.Config)
	if err != nil {
		return prepared, err
	}
	session, err := a.fetcher.ForRun(ctx, c)
	if err != nil {
		return prepared, err
	}
	issuesync.ReportProgress(ctx, "apple-reminders", 0, 0)
	snapshot, err := session.Snapshot(ctx, c.ListID)
	if err != nil {
		return prepared, err
	}
	if c.StatusSync == "two-way" && !snapshot.List.CanWrite {
		return prepared, blocked("Reminders two-way sync requires write permission for the selected list")
	}
	now := a.now()
	for i := range snapshot.Reminders {
		snapshot.Reminders[i].observedAt = now
	}
	if err := a.seedPublished(ctx, binding, snapshot, old); err != nil {
		return prepared, err
	}
	batch, next, err := BuildImportBatch(c, snapshot, old, now)
	if err != nil {
		return prepared, err
	}
	// A complete Reminders snapshot has no bounded missing-item recovery
	// window. Keep its source versions unchanged in the checkpoint so a retry
	// recognizes unchanged observations and preserves local edits made after
	// an earlier import chunk committed.
	staged := next
	staged.Published = old.Published
	stagedRaw, err := WithCheckpoint(binding.Config, staged)
	if err != nil {
		return prepared, err
	}
	name := strings.TrimSpace(snapshot.List.Name)
	if name == "" {
		name = "Reminders list " + c.ListID
	}
	if string(binding.Config) != string(stagedRaw) || binding.DisplayName != name {
		binding, err = a.store.RefreshIssueSyncBinding(ctx, db.IssueSyncBindingUpdateParams{
			BindingID: binding.ID, DisplayName: name, Config: stagedRaw, StartedAt: &startedAt,
			BindingUpdatedAt: new(binding.UpdatedAt), ReplaceProviderCheckpoint: true,
		})
		if err != nil {
			return prepared, err
		}
		prepared.Binding = binding
	}
	// Only a committed import consumes the revisions of visible, included items.
	if len(next.Published) != len(old.Published) {
		finalRaw, err := WithCheckpoint(binding.Config, next)
		if err != nil {
			return prepared, err
		}
		prepared.Finalize = func(ctx context.Context) (db.IssueSyncBinding, error) {
			return a.store.RefreshIssueSyncBinding(ctx, db.IssueSyncBindingUpdateParams{
				BindingID: binding.ID, DisplayName: name, Config: finalRaw, StartedAt: &startedAt,
				BindingUpdatedAt: new(binding.UpdatedAt), ReplaceProviderCheckpoint: true,
			})
		}
	}
	prepared.Batch = batch
	issuesync.ReportProgress(ctx, "apple-reminders", len(batch.Items), len(batch.Items))
	return prepared, nil
}

// seedPublished protects native edits made after publication. Give the first
// unchanged snapshot a version older than the edit, as TickTick does. A
// committed chunk already has a source version and must keep it on retry.
func (a *Adapter) seedPublished(ctx context.Context, b db.IssueSyncBinding, snapshot Snapshot, cp Checkpoint) error {
	for _, r := range snapshot.Reminders {
		externalID := "reminder:" + r.ID
		revision, ok := cp.Published[externalID]
		if !ok {
			continue
		}
		m, err := a.store.ImportMappingBySource(ctx, b.ProjectID, b.SourceKey, "issue", externalID)
		// A purge can remove the link before the first import. Only the
		// publication revision belongs to that link.
		if errors.Is(err, db.ErrNotFound) || (err == nil && m.IssueID == nil) {
			delete(cp.Published, externalID)
			continue
		}
		if err != nil {
			return err
		}
		if m.SourceUpdatedAt != nil {
			continue
		}
		issue, err := a.store.IssueByID(ctx, *m.IssueID)
		if errors.Is(err, db.ErrNotFound) {
			// The issue was purged between the two lookups.
			delete(cp.Published, externalID)
			continue
		}
		if err != nil {
			return err
		}
		if issue.ContentRevision == revision {
			continue
		}
		hash, err := reminderContentHash(r)
		if err != nil {
			return err
		}
		saved := issue.UpdatedAt.UTC().Truncate(time.Millisecond).Add(-time.Millisecond)
		cp.Versions[r.ID] = ReminderVersion{Hash: hash, FirstSeen: saved, Version: saved}
	}
	return nil
}

// OpenStatus captures one native session for the independent status pass.
func (a *Adapter) OpenStatus(ctx context.Context, binding db.IssueSyncBinding, _ time.Time) (issuesync.StatusRun, error) {
	c, err := bindingConfig(binding)
	if err != nil {
		return nil, err
	}
	if a.fetcher == nil {
		return nil, fmt.Errorf("reminders adapter requires fetcher")
	}
	session, err := a.fetcher.ForRun(ctx, c)
	if err != nil {
		return nil, err
	}
	status, ok := session.(StatusSession)
	if !ok {
		return nil, blocked("Reminders source does not support status synchronization")
	}
	list, err := status.List(ctx, c.ListID)
	if err != nil {
		return nil, statusReadError(err)
	}
	if c.StatusSync == "two-way" && !list.CanWrite {
		return nil, blocked("Reminders two-way sync requires write permission for the selected list")
	}
	return &statusRun{session: status, config: c, now: a.now}, nil
}

type statusRun struct {
	session       StatusSession
	config        Config
	now           func() time.Time
	snapshotReady bool
	snapshotErr   error
	snapshotByID  map[string]Reminder
}

func (r *statusRun) ReadStatus(ctx context.Context, mapping db.IssueStatusMapping) (issuesync.StatusObservation, error) {
	id, err := mappingReminderID(mapping.Mapping.ExternalID)
	if err != nil {
		return issuesync.StatusObservation{}, statusReadError(err)
	}
	if err := r.ensureSnapshot(ctx); err != nil {
		return issuesync.StatusObservation{}, err
	}
	reminder, ok := r.snapshotByID[id]
	if !ok {
		return issuesync.StatusObservation{}, blocked("Reminders reminder is unavailable")
	}
	return statusObservation(reminder, r.now())
}

func (r *statusRun) WriteStatus(ctx context.Context, mapping db.IssueStatusMapping, desired string, admit func() error) (issuesync.StatusObservation, error) {
	id, err := mappingReminderID(mapping.Mapping.ExternalID)
	if err != nil {
		return issuesync.StatusObservation{}, statusReadError(err)
	}
	if desired != "open" && desired != "closed" {
		return issuesync.StatusObservation{}, blocked("Reminders status must be open or closed")
	}
	// A completed/reopened write may change the native item after the sweep
	// snapshot. Never let a later ordinary read observe that stale cache; the
	// native session performs its own fresh read and verified readback.
	r.invalidateSnapshot()
	reminder, err := r.session.SetCompleted(ctx, r.config.ListID, id, desired == "closed", admit)
	if errors.Is(err, errRecurring) {
		// The fresh read may already be the next occurrence. Never replay a
		// close or reopen against it. Reconcile only this exact pending event.
		obs, readErr := statusObservation(reminder, r.now())
		obs.SourceOnly = true
		return obs, readErr
	}
	if err != nil {
		return issuesync.StatusObservation{}, err
	}
	return statusObservation(reminder, r.now())
}

// ensureSnapshot obtains one complete, list-scoped snapshot for this status
// pass. A missing or malformed snapshot is a blocked status read, never an
// implicit open/completed value and never a per-item fallback.
func (r *statusRun) ensureSnapshot(ctx context.Context) error {
	if r.snapshotReady {
		return r.snapshotErr
	}
	snapshot, err := r.session.Snapshot(ctx, r.config.ListID)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		r.snapshotReady = true
		r.snapshotErr = statusReadError(err)
		return r.snapshotErr
	}
	if !snapshot.Complete || snapshot.List.ID != r.config.ListID {
		r.snapshotReady = true
		r.snapshotErr = blocked("Reminders status snapshot is incomplete or outside the selected list")
		return r.snapshotErr
	}
	byID := make(map[string]Reminder, len(snapshot.Reminders))
	for _, reminder := range snapshot.Reminders {
		if err := validateReminder(r.config, reminder); err != nil || reminder.ID == "" {
			r.snapshotReady = true
			r.snapshotErr = blocked("Reminders status snapshot is invalid")
			return r.snapshotErr
		}
		if _, exists := byID[reminder.ID]; exists {
			r.snapshotReady = true
			r.snapshotErr = blocked("Reminders status snapshot has duplicate identities")
			return r.snapshotErr
		}
		byID[reminder.ID] = reminder
	}
	r.snapshotByID = byID
	r.snapshotReady = true
	return nil
}

func (r *statusRun) invalidateSnapshot() {
	r.snapshotReady = false
	r.snapshotErr = nil
	r.snapshotByID = nil
}

func mappingReminderID(external string) (string, error) {
	id, ok := strings.CutPrefix(external, "reminder:")
	if !ok || ValidateID(id) != nil {
		return "", blocked("invalid Reminders mapping identity")
	}
	return id, nil
}

// RunnerConfig reuses daemon scheduling, event delivery, and drain authority.
type RunnerConfig struct {
	Store          db.Storage
	Fetcher        Fetcher
	Progress       *issuesync.ProgressTracker
	Clock          func() time.Time
	Logger         *slog.Logger
	Interval       time.Duration
	Wake           <-chan struct{}
	EventSink      func(context.Context, int64, []db.Event) error
	EventSinkFrom  func(context.Context, int64, []db.Event, activity.Admission) error
	DrainAdmission activity.WaitableAdmission
}

// NewRunner uses shared scheduling, guarded imports, and status intent
// delivery. Native EventKit calls stay inside the provider session.
func NewRunner(c RunnerConfig) *issuesync.Runner {
	adapter := NewAdapter(c.Store, c.Fetcher)
	if c.Clock != nil {
		adapter.now = c.Clock
	}
	return issuesync.NewRunner(issuesync.RunnerConfig{
		Store: c.Store, Adapter: adapter, Progress: c.Progress, Clock: c.Clock,
		Logger: c.Logger, Interval: c.Interval, Wake: c.Wake, EventSink: c.EventSink,
		EventSinkFrom: c.EventSinkFrom, DrainAdmission: c.DrainAdmission,
		RunTimeout: runTimeout, StaleLockTTL: 30 * time.Minute,
	})
}
