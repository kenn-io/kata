package todoistsync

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

// Adapter prepares a complete bounded Todoist batch for the shared import runner.
type Adapter struct {
	store   db.Storage
	fetcher Fetcher
}

// NewAdapter connects daemon-owned reads to guarded native imports.
func NewAdapter(store db.Storage, fetcher Fetcher) *Adapter {
	return &Adapter{store: store, fetcher: fetcher}
}

// Provider identifies this collection importer.
func (*Adapter) Provider() string { return "todoist" }

// InitialPhase describes project validation before collection reads.
func (*Adapter) InitialPhase() string { return "project" }

// Prepare completes and validates every read before exposing a batch to storage.
func (a *Adapter) Prepare(ctx context.Context, binding db.IssueSyncBinding, startedAt time.Time) (issuesync.Prepared, error) {
	prepared := issuesync.Prepared{Binding: binding}
	if a.store == nil || a.fetcher == nil || binding.Provider != "todoist" {
		return prepared, fmt.Errorf("todoist adapter requires store, fetcher and Todoist binding")
	}
	c, err := DecodeConfig(binding.Config)
	if err != nil {
		return prepared, err
	}
	if binding.SourceKey != c.SourceKey() || binding.RemoteID != c.RemoteID() {
		return prepared, fmt.Errorf("todoist binding source identity does not match config")
	}
	session, err := a.fetcher.ForRun(ctx, c)
	if err != nil {
		return prepared, err
	}
	project, err := session.Project(ctx, c)
	if err != nil {
		return prepared, err
	}
	// After a successful run, completions resume from the saved cursor.
	var since time.Time
	if binding.LastCursorAt != nil {
		since = binding.LastCursorAt.Add(-historyOverlap)
	}
	issuesync.ReportProgress(ctx, "tasks", 0, 0)
	tasks, err := session.Tasks(ctx, c, since, startedAt)
	if err != nil {
		return prepared, err
	}
	issuesync.ReportProgress(ctx, "tasks", len(tasks), len(tasks))
	batch, err := BuildImportBatch(c, tasks)
	if err != nil {
		return prepared, err
	}
	batch.ProjectID = binding.ProjectID
	if err := a.prepareTaskVersions(ctx, binding, startedAt, c, &batch, tasks); err != nil {
		return prepared, err
	}
	issuesync.ReportProgress(ctx, "content", len(tasks), len(tasks))
	name := project.Name
	if strings.TrimSpace(name) == "" {
		name = "Todoist project " + project.ID
	}
	if name != binding.DisplayName {
		binding, err = a.store.RefreshIssueSyncBinding(ctx, db.IssueSyncBindingUpdateParams{BindingID: binding.ID, DisplayName: name, Config: binding.Config, StartedAt: &startedAt, BindingUpdatedAt: new(binding.UpdatedAt)})
		if err != nil {
			return prepared, err
		}
		prepared.Binding = binding
	}
	prepared.Batch = batch
	return prepared, nil
}

// prepareTaskVersions preserves content versioning and tracks linked status independently.
func (a *Adapter) prepareTaskVersions(ctx context.Context, binding db.IssueSyncBinding, startedAt time.Time, c Config, batch *db.ImportBatchParams, tasks []Task) error {
	if err := a.versionUnknownUpdates(ctx, binding, batch, tasks); err != nil {
		return err
	}
	if c.StatusSync != "one-way" {
		return nil
	}
	return a.observeLinkedTasks(ctx, binding, startedAt, batch, tasks)
}

func (a *Adapter) observeLinkedTasks(ctx context.Context, binding db.IssueSyncBinding, startedAt time.Time, batch *db.ImportBatchParams, tasks []Task) error {
	guard := db.IssueSyncImportGuard{BindingID: binding.ID, Provider: binding.Provider, StartedAt: startedAt, BindingUpdatedAt: &binding.UpdatedAt}
	for i, task := range tasks {
		item := &batch.Items[i]
		mapping, err := a.store.ImportMappingBySource(ctx, binding.ProjectID, binding.SourceKey, "issue", item.ExternalID)
		if errors.Is(err, db.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if !mapping.StatusOnly {
			continue
		}
		if staleLinkedTask(task, mapping) {
			item.UpdatedAt = task.UpdatedAt.Truncate(time.Millisecond)
			continue
		}
		reader, ok := a.store.(db.IssueStatusReader)
		if !ok {
			return fmt.Errorf("todoist status observation requires status reader")
		}
		state, err := reader.IssueStatusMappingByID(ctx, guard, mapping.ID)
		if err != nil {
			return err
		}
		obs := observation(task)
		if task.UpdatedAtUnknown {
			obs = observationAfter(task, state.State.Observed)
			if mapping.SourceUpdatedAt != nil && item.UpdatedAt.Before(*mapping.SourceUpdatedAt) {
				item.UpdatedAt = *mapping.SourceUpdatedAt
			}
		}
		if batch.ImportStatusObservations == nil {
			batch.ImportStatusObservations = make(map[string]db.IssueStatusObservation)
		}
		batch.ImportStatusObservations[item.ExternalID] = db.IssueStatusObservation{Raw: obs.RawStatus, Version: obs.Version}
	}
	return nil
}

// Older versioned tasks and older clockless completions are history replays.
func staleLinkedTask(task Task, mapping db.ImportMapping) bool {
	return (!task.UpdatedAtUnknown || task.Checked) && mapping.SourceUpdatedAt != nil && task.UpdatedAt.Truncate(time.Millisecond).Before(*mapping.SourceUpdatedAt)
}

// versionUnknownUpdates keeps a task whose updated_at Todoist reports as null
// at its imported issue's source version instead of an older fallback. At that
// version, import still applies a status change or a title-prefix change while
// the issue has no newer local edit. It applies only once the issue has
// reached that version.
func (a *Adapter) versionUnknownUpdates(ctx context.Context, binding db.IssueSyncBinding, batch *db.ImportBatchParams, tasks []Task) error {
	unknown := map[string]bool{}
	for _, t := range tasks {
		if t.UpdatedAtUnknown {
			unknown["task:"+t.ID] = true
		}
	}
	for i := range batch.Items {
		item := &batch.Items[i]
		if !unknown[item.ExternalID] {
			continue
		}
		mapping, err := a.store.ImportMappingBySource(ctx, binding.ProjectID, binding.SourceKey, "issue", item.ExternalID)
		if errors.Is(err, db.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if mapping.SourceUpdatedAt == nil || mapping.IssueID == nil || !mapping.SourceUpdatedAt.After(item.UpdatedAt) {
			continue
		}
		// Publication dates a mapping ahead of its issue when the title or body
		// changed in Kata while the create was in flight. The issue never
		// reflected that version, so moving the task up to it would import the
		// unchanged task as newer content and replace the edit.
		issue, err := a.store.IssueByID(ctx, *mapping.IssueID)
		if err != nil {
			return err
		}
		if !issue.UpdatedAt.Before(*mapping.SourceUpdatedAt) {
			item.UpdatedAt = *mapping.SourceUpdatedAt
		}
	}
	return nil
}

// RunnerConfig supplies the existing durable worker, scheduling and event lifecycle.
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

// NewRunner connects Todoist observations and verified status delivery to the shared worker.
func NewRunner(c RunnerConfig) *issuesync.Runner {
	return issuesync.NewRunner(issuesync.RunnerConfig{Store: c.Store, Adapter: NewAdapter(c.Store, c.Fetcher), Progress: c.Progress, Clock: c.Clock, Logger: c.Logger, Interval: c.Interval, Wake: c.Wake, EventSink: c.EventSink, EventSinkFrom: c.EventSinkFrom, DrainAdmission: c.DrainAdmission, RunTimeout: 20 * time.Minute, StaleLockTTL: 30 * time.Minute})
}
