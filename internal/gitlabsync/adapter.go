package gitlabsync

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/kata/internal/activity"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/issuesync"
)

// RunnerConfig configures GitLab sync on the shared issue sync runner.
type RunnerConfig struct {
	Store         db.Storage
	Fetcher       Fetcher
	Progress      *issuesync.ProgressTracker
	Clock         func() time.Time
	EventSink     func(context.Context, int64, []db.Event) error
	EventSinkFrom func(context.Context, int64, []db.Event, activity.Admission) error
	Logger        *slog.Logger
	Interval      time.Duration
	Wake          <-chan struct{}
	// RunTimeout bounds one claimed run; zero uses the shared default.
	RunTimeout     time.Duration
	DrainAdmission activity.WaitableAdmission
}

// NewRunner returns the shared runner with the GitLab adapter.
func NewRunner(c RunnerConfig) *issuesync.Runner {
	logger := c.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return issuesync.NewRunner(issuesync.RunnerConfig{
		Store: c.Store, Adapter: &Adapter{store: c.Store, fetcher: c.Fetcher, logger: logger},
		Progress: c.Progress, Clock: c.Clock, EventSink: c.EventSink, EventSinkFrom: c.EventSinkFrom,
		Logger: logger, Interval: c.Interval, Wake: c.Wake, RunTimeout: c.RunTimeout, DrainAdmission: c.DrainAdmission,
	})
}

// Adapter prepares GitLab content after the runner claims a binding.
type Adapter struct {
	store   db.Storage
	fetcher Fetcher
	logger  *slog.Logger
}

var (
	_ issuesync.Adapter       = (*Adapter)(nil)
	_ issuesync.StatusAdapter = (*Adapter)(nil)
)

// Provider returns the issue sync provider key.
func (*Adapter) Provider() string { return Provider }

// InitialPhase is the first progress phase.
func (*Adapter) InitialPhase() string { return "project" }

// bindingConfig decodes the stored config and refuses a binding whose source
// identity no longer matches it.
func bindingConfig(b db.IssueSyncBinding) (Config, error) {
	if b.Provider != Provider {
		return Config{}, fmt.Errorf("gitlab sync runner cannot run provider %q", b.Provider)
	}
	c, err := DecodeConfig(b.Config)
	if err != nil {
		return Config{}, err
	}
	if b.SourceKey != c.SourceKey() || b.RemoteID != c.RemoteID() {
		return Config{}, fmt.Errorf("GitLab binding source identity does not match its config")
	}
	return c, nil
}

// Prepare fetches changed issues since the cursor overlap (or cutoff), their
// notes and hierarchy parents, and builds one import batch.
func (a *Adapter) Prepare(ctx context.Context, binding db.IssueSyncBinding, startedAt time.Time) (issuesync.Prepared, error) {
	prepared := issuesync.Prepared{Binding: binding}
	if a.store == nil || a.fetcher == nil {
		return prepared, fmt.Errorf("gitlab sync adapter requires store and fetcher")
	}
	cfg, err := bindingConfig(binding)
	if err != nil {
		return prepared, err
	}
	session, err := a.fetcher.ForBinding(ctx, cfg.Binding())
	if err != nil {
		return prepared, err
	}
	issuesync.ReportProgress(ctx, "project", 0, 0)
	project, err := session.Project(ctx)
	if err != nil {
		return prepared, err
	}
	if project.ID != cfg.ProjectID {
		return prepared, fmt.Errorf("gitlab sync project mismatch: binding has %d, fetch returned %d", cfg.ProjectID, project.ID)
	}
	if project.PathWithNamespace != cfg.ProjectPath {
		binding, cfg, err = a.refreshPath(ctx, binding, cfg, project.PathWithNamespace, startedAt)
		prepared.Binding = binding
		if err != nil {
			return prepared, err
		}
		// The GraphQL guard is scoped to the path, so reopen on the new one.
		if session, err = a.fetcher.ForBinding(ctx, cfg.Binding()); err != nil {
			return prepared, err
		}
	}
	cutoff, err := cfg.SinceTime()
	if err != nil {
		return prepared, err
	}
	checkpoint, err := decodeCheckpoint(binding.Config)
	if err != nil {
		return prepared, err
	}
	// GitLab does not advance a child's updated_at when its parent changes,
	// so an incremental window misses relationship-only edits. A periodic
	// rescan lists every eligible issue to reconcile parents and covers
	// imported issues a narrower cutoff now excludes.
	var changedSince *time.Time
	if binding.LastCursorAt != nil {
		changedSince = new(binding.LastCursorAt.Add(-2 * time.Minute))
	}
	rescan := changedSince == nil || checkpoint.ParentsReconciledAt == nil || !startedAt.Before(checkpoint.ParentsReconciledAt.Add(ParentRescanInterval))
	since := changedSince
	if rescan {
		since = nil
	}
	if cutoff != nil && (since == nil || cutoff.After(*since)) {
		since = cutoff
	}
	issuesync.ReportProgress(ctx, "issues", 0, 0)
	issues, err := session.Issues(ctx, since)
	if err != nil {
		return prepared, err
	}
	issues = eligibleIssues(issues, cutoff)
	issues, moved := splitMovedIssues(issues)
	var mapped map[string]*time.Time
	var excluded []Issue
	if rescan {
		if mapped, err = a.mappedIssues(ctx, binding); err != nil {
			return prepared, err
		}
		if excluded, err = excludedImports(ctx, session, issues, mapped, cutoff); err != nil {
			return prepared, err
		}
	}
	iids := make([]int, 0, len(issues)+len(excluded))
	for _, issue := range slices.Concat(issues, excluded) {
		iids = append(iids, issue.IID)
	}
	parents := ParentData{}
	if len(iids) > 0 {
		issuesync.ReportProgress(ctx, "parents", 0, len(iids))
		if parents, err = session.Parents(ctx, cfg.ProjectPath, iids); err != nil {
			return prepared, err
		}
		if parents.Scan == ParentScanUnsupported {
			a.logger.Warn("gitlab sync host lacks the work item hierarchy; preserving parent links", "host", cfg.Host)
		}
	}
	notes, err := fetchNotes(ctx, session, issues, changedSince, mapped)
	if err != nil {
		return prepared, err
	}
	batch := BuildImportBatch(binding.SourceKey, cfg, issues, notes, parents, startedAt)
	batch.ProjectID = binding.ProjectID
	batch.PreserveLocalParentConflicts = true
	if parents.Scan == ParentScanComplete {
		batch.ReconcileLinkTypesForUnchanged = map[string]bool{"parent": true}
		if batch.Items, err = a.appendParentReconcileItems(ctx, batch, excluded, parents); err != nil {
			return prepared, err
		}
	}
	movedLocators, err := a.appendMovedIssueItems(ctx, &batch, moved, startedAt)
	if err != nil {
		return prepared, err
	}
	if batch.Items, err = a.dropUnresolvedParents(ctx, batch, cutoff != nil); err != nil {
		return prepared, err
	}
	batch.Items = issuesync.OrderItemsForLinkTargets(batch.Items)
	prepared.Batch = batch
	for _, issue := range slices.Concat(issues, excluded) {
		prepared.Locators = append(prepared.Locators, db.IssueStatusLocator{ExternalID: IssueExternalID(issue.ID), Locator: strconv.Itoa(issue.IID)})
	}
	prepared.Locators = append(prepared.Locators, movedLocators...)
	if rescan {
		prepared.Finalize = a.recordParentRescan(prepared.Binding, startedAt)
	}
	return prepared, nil
}

// recordParentRescan stages the rescan time in the provider checkpoint after a
// successful import. The checkpoint never changes the content cursor.
func (a *Adapter) recordParentRescan(binding db.IssueSyncBinding, startedAt time.Time) func(context.Context, db.ImportBatchResult) (db.IssueSyncBinding, error) {
	return func(ctx context.Context, _ db.ImportBatchResult) (db.IssueSyncBinding, error) {
		raw, err := withCheckpoint(binding.Config, Checkpoint{ParentsReconciledAt: new(startedAt.UTC())})
		if err != nil {
			return binding, err
		}
		return a.store.RefreshIssueSyncBinding(ctx, db.IssueSyncBindingUpdateParams{
			BindingID: binding.ID, DisplayName: binding.DisplayName, Config: raw, StartedAt: &startedAt,
			BindingUpdatedAt: new(binding.UpdatedAt), ReplaceProviderCheckpoint: true,
		})
	}
}

func splitMovedIssues(issues []Issue) (active, moved []Issue) {
	active = make([]Issue, 0, len(issues))
	for _, issue := range issues {
		if issue.Moved() {
			moved = append(moved, issue)
			continue
		}
		active = append(active, issue)
	}
	return active, moved
}

// appendMovedIssueItems records a one-time explanation comment on already
// imported issues that GitLab moved to another project, without importing
// GitLab's close as done. Issues moved before their first sync are skipped.
func (a *Adapter) appendMovedIssueItems(ctx context.Context, batch *db.ImportBatchParams, moved []Issue, startedAt time.Time) ([]db.IssueStatusLocator, error) {
	var locators []db.IssueStatusLocator
	for _, issue := range moved {
		if issue.MovedToID == nil || *issue.MovedToID <= 0 {
			continue
		}
		issuesync.ReportActivity(ctx)
		externalID := IssueExternalID(issue.ID)
		mapping, err := a.store.ImportMappingBySource(ctx, batch.ProjectID, batch.Source, "issue", externalID)
		if errors.Is(err, db.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("lookup moved gitlab issue %q: %w", externalID, err)
		}
		if mapping.IssueID == nil {
			continue
		}
		existing, err := a.store.IssueByID(ctx, *mapping.IssueID)
		if errors.Is(err, db.ErrNotFound) || (err == nil && existing.DeletedAt != nil) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("lookup moved gitlab local issue %q: %w", externalID, err)
		}
		createdAt := timeValue(issue.UpdatedAt)
		if createdAt.IsZero() {
			createdAt = timeValue(issue.ClosedAt)
		}
		if createdAt.IsZero() {
			createdAt = startedAt
		}
		item := issuesync.LocalReconcileItem(existing, externalID)
		item.LinkTypesAuthoritative = map[string]bool{"parent": false}
		item.Comments = []db.ImportComment{{
			ExternalID: MovedCommentExternalID(issue.ID, *issue.MovedToID),
			Author:     actorGitLab,
			Body:       fmt.Sprintf("GitLab issue #%d was moved to another project (new GitLab issue ID %d). Kata left this task as-is so blocked work does not become ready automatically and status is no longer synced to GitLab.", issue.IID, *issue.MovedToID),
			CreatedAt:  createdAt,
		}}
		batch.Items = append(batch.Items, item)
		locators = append(locators, db.IssueStatusLocator{ExternalID: externalID, Locator: strconv.Itoa(issue.IID)})
	}
	return locators, nil
}

func eligibleIssues(issues []Issue, cutoff *time.Time) []Issue {
	if cutoff == nil {
		return issues
	}
	eligible := issues[:0]
	for _, issue := range issues {
		if issue.UpdatedAt != nil && issue.UpdatedAt.After(*cutoff) {
			eligible = append(eligible, issue)
		}
	}
	return eligible
}

// mappedIssues returns the issues this binding has imported, keyed by external
// ID, with the GitLab updated_at each was last imported at (nil if unknown).
func (a *Adapter) mappedIssues(ctx context.Context, binding db.IssueSyncBinding) (map[string]*time.Time, error) {
	mappings, err := a.store.ImportMappingsByProjectSource(ctx, binding.ProjectID, binding.SourceKey)
	if err != nil {
		return nil, fmt.Errorf("lookup gitlab imports: %w", err)
	}
	out := make(map[string]*time.Time, len(mappings))
	for _, m := range mappings {
		if m.ObjectType == "issue" && m.IssueID != nil {
			out[m.ExternalID] = m.SourceUpdatedAt
		}
	}
	return out, nil
}

// excludedImports lists imported issues that the cutoff now excludes, so a
// rescan still reconciles their parents. It lists the full project only when
// some imported issue is missing from the eligible selection.
func excludedImports(ctx context.Context, session Session, eligible []Issue, mapped map[string]*time.Time, cutoff *time.Time) ([]Issue, error) {
	if cutoff == nil {
		return nil, nil
	}
	selected := make(map[string]bool, len(eligible))
	for _, issue := range eligible {
		selected[IssueExternalID(issue.ID)] = true
	}
	uncovered := false
	for id := range mapped {
		if !selected[id] {
			uncovered = true
			break
		}
	}
	if !uncovered {
		return nil, nil
	}
	all, err := session.Issues(ctx, nil)
	if err != nil {
		return nil, err
	}
	var out []Issue
	for _, issue := range all {
		if issue.Moved() {
			continue
		}
		id := IssueExternalID(issue.ID)
		if _, ok := mapped[id]; ok && !selected[id] {
			out = append(out, issue)
		}
	}
	return out, nil
}

// appendParentReconcileItems adds parent-only items for excluded imported
// issues. Their content comes from the local issue, so the cutoff still
// keeps GitLab content out while relationships stay current.
func (a *Adapter) appendParentReconcileItems(ctx context.Context, batch db.ImportBatchParams, excluded []Issue, parents ParentData) ([]db.ImportItem, error) {
	items := batch.Items
	for _, child := range excluded {
		issuesync.ReportActivity(ctx)
		externalID := IssueExternalID(child.ID)
		mapping, err := a.store.ImportMappingBySource(ctx, batch.ProjectID, batch.Source, "issue", externalID)
		if err != nil {
			return nil, fmt.Errorf("lookup gitlab excluded child %q: %w", externalID, err)
		}
		if mapping.IssueID == nil {
			continue
		}
		issue, err := a.store.IssueByID(ctx, *mapping.IssueID)
		if errors.Is(err, db.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("lookup gitlab excluded child issue %q: %w", externalID, err)
		}
		item := issuesync.LocalReconcileItem(issue, externalID)
		item.LinkTypesAuthoritative = map[string]bool{"parent": parents.Authoritative(child.IID)}
		if id, ok := parents.ParentOf[child.IID]; ok && parents.Authoritative(child.IID) {
			item.Links = append(item.Links, db.ImportLink{Type: "parent", TargetExternalID: IssueExternalID(id)})
		}
		items = append(items, item)
	}
	return items, nil
}

// fetchNotes reads notes for commented issues updated after changedSince, for
// every commented issue when changedSince is nil, and, when a rescan supplies
// mapped, for any issue newer than its imported version. A page shift can hide
// an update from the incremental window; the rescan then catches it, whether
// the issue was never imported or gained comments since its last import.
func fetchNotes(ctx context.Context, session Session, issues []Issue, changedSince *time.Time, mapped map[string]*time.Time) (map[int][]Note, error) {
	var commented []Issue
	for _, issue := range issues {
		changed := changedSince == nil || (issue.UpdatedAt != nil && issue.UpdatedAt.After(*changedSince))
		if !changed && !newerThanImport(issue, mapped) {
			continue
		}
		if issue.UserNotesCount > 0 {
			commented = append(commented, issue)
		}
	}
	out := make(map[int][]Note, len(commented))
	issuesync.ReportProgress(ctx, "comments", 0, len(commented))
	for i, issue := range commented {
		notes, err := session.Notes(ctx, issue.IID)
		if err != nil {
			return nil, err
		}
		out[issue.IID] = notes
		issuesync.ReportProgress(ctx, "comments", i+1, len(commented))
	}
	return out, nil
}

// newerThanImport reports whether a rescan sees issue at a version it has not
// imported, at the millisecond precision Kata stores. An unknown version on
// either side counts as newer.
func newerThanImport(issue Issue, mapped map[string]*time.Time) bool {
	if mapped == nil {
		return false
	}
	imported, ok := mapped[IssueExternalID(issue.ID)]
	return !ok || imported == nil || issue.UpdatedAt == nil || issue.UpdatedAt.Truncate(time.Millisecond).After(*imported)
}

// refreshPath records a renamed or transferred project's current path while
// keeping the numeric source identity.
func (a *Adapter) refreshPath(ctx context.Context, binding db.IssueSyncBinding, cfg Config, path string, startedAt time.Time) (db.IssueSyncBinding, Config, error) {
	next := cfg
	next.ProjectPath = path
	raw, err := EncodeConfig(next)
	if err != nil {
		return binding, cfg, err
	}
	refreshed, err := a.store.RefreshIssueSyncBinding(ctx, db.IssueSyncBindingUpdateParams{
		BindingID: binding.ID, DisplayName: next.DisplayName(), Config: raw, StartedAt: &startedAt, BindingUpdatedAt: new(binding.UpdatedAt),
	})
	if err != nil {
		return binding, cfg, err
	}
	return refreshed, next, nil
}

// dropUnresolvedParents removes parent links whose target is neither in the
// batch nor already imported, and marks that child's parent non-authoritative
// so an existing link is kept rather than deleted.
func (a *Adapter) dropUnresolvedParents(ctx context.Context, batch db.ImportBatchParams, hasCutoff bool) ([]db.ImportItem, error) {
	inBatch := make(map[string]bool, len(batch.Items))
	for _, item := range batch.Items {
		inBatch[item.ExternalID] = true
	}
	items := append([]db.ImportItem(nil), batch.Items...)
	for i := range items {
		issuesync.ReportActivity(ctx)
		links := items[i].Links[:0]
		for _, link := range items[i].Links {
			if link.Type != "parent" || inBatch[link.TargetExternalID] {
				links = append(links, link)
				continue
			}
			_, err := a.store.ImportMappingBySource(ctx, batch.ProjectID, batch.Source, "issue", link.TargetExternalID)
			if errors.Is(err, db.ErrNotFound) {
				if !hasCutoff {
					a.logger.Warn("gitlab sync skipped unresolved parent link", "child_external_id", items[i].ExternalID, "target_external_id", link.TargetExternalID)
				}
				items[i].LinkTypesAuthoritative = map[string]bool{"parent": false}
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("lookup gitlab parent target %q: %w", link.TargetExternalID, err)
			}
			links = append(links, link)
		}
		items[i].Links = links
	}
	return items, nil
}

// OpenStatus opens a project-scoped session for status reads and writes.
func (a *Adapter) OpenStatus(ctx context.Context, b db.IssueSyncBinding, _ time.Time) (issuesync.StatusRun, error) {
	if a.fetcher == nil {
		return nil, &issuesync.StatusError{Message: "gitlab sync adapter requires fetcher", Blocked: true}
	}
	cfg, err := bindingConfig(b)
	if err != nil {
		return nil, &issuesync.StatusError{Message: err.Error(), Blocked: true, Cause: err}
	}
	session, err := a.fetcher.ForBinding(ctx, cfg.Binding())
	if err != nil {
		return nil, err
	}
	status, ok := session.(StatusSession)
	if !ok {
		return nil, &issuesync.StatusError{Message: "GitLab session does not support two-way status", Blocked: true}
	}
	return &statusRun{session: status, config: cfg}, nil
}

type statusRun struct {
	session    StatusSession
	config     Config
	prefetched map[int64]StatusResult
}

var (
	_ issuesync.StatusPrefetchRun = (*statusRun)(nil)
	_ issuesync.StatusLocatorRun  = (*statusRun)(nil)
)

func mappingTarget(m db.IssueStatusMapping) (StatusTarget, error) {
	id, err := strconv.ParseInt(strings.TrimPrefix(m.Mapping.ExternalID, "issue-id:"), 10, 64)
	if err != nil || id <= 0 || IssueExternalID(id) != m.Mapping.ExternalID {
		return StatusTarget{}, &issuesync.StatusError{Message: "invalid GitLab mapping identity", Blocked: true}
	}
	iid, err := strconv.Atoi(m.State.RemoteLocator)
	if err != nil || iid <= 0 || strconv.Itoa(iid) != m.State.RemoteLocator {
		return StatusTarget{}, &issuesync.StatusError{Message: "GitLab issue locator is not yet available", Blocked: true}
	}
	return StatusTarget{IssueID: id, IID: iid}, nil
}

func (r *statusRun) PrefetchStatuses(ctx context.Context, mappings []db.IssueStatusMapping) {
	targets := make([]StatusTarget, 0, len(mappings))
	for _, m := range mappings {
		if t, err := mappingTarget(m); err == nil {
			targets = append(targets, t)
		}
	}
	r.prefetched = r.session.ReadStatuses(ctx, r.config, targets)
}

func (r *statusRun) ReadStatus(ctx context.Context, m db.IssueStatusMapping) (issuesync.StatusObservation, error) {
	t, err := mappingTarget(m)
	if err != nil {
		return issuesync.StatusObservation{}, err
	}
	if result, ok := r.prefetched[t.IssueID]; ok {
		return result.Observation, result.Err
	}
	return r.session.ReadStatus(ctx, r.config, t.IssueID, t.IID)
}

func (r *statusRun) WriteStatus(ctx context.Context, m db.IssueStatusMapping, desired string, admit func() error) (issuesync.StatusObservation, error) {
	t, err := mappingTarget(m)
	if err != nil {
		return issuesync.StatusObservation{}, err
	}
	// A write invalidates this item's prefetched observation.
	delete(r.prefetched, t.IssueID)
	return r.session.WriteStatus(ctx, r.config, t.IssueID, t.IID, desired, admit)
}

func (r *statusRun) Locators(ctx context.Context, page issuesync.LocatorCursor) ([]db.IssueStatusLocator, issuesync.LocatorCursor, error) {
	rows, next, err := r.session.Locators(ctx, r.config, page.Page)
	if err != nil {
		return nil, issuesync.LocatorCursor{}, err
	}
	out := make([]db.IssueStatusLocator, 0, len(rows))
	for _, row := range rows {
		out = append(out, db.IssueStatusLocator{ExternalID: IssueExternalID(row.IssueID), Locator: strconv.Itoa(row.IID)})
	}
	return out, issuesync.LocatorCursor{Page: next}, nil
}
