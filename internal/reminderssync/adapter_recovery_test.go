package reminderssync

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/issuesync"
)

// Contract: a later content chunk failure must not make the next complete
// snapshot overwrite a local edit from an earlier successful chunk.
func TestAdapterRetriesPartialImportWithoutPromotingUnchangedSource(t *testing.T) {
	ctx := t.Context()
	store, binding := remindersRecoveryDB(t)
	at := time.Now().UTC().Truncate(time.Millisecond).Add(-time.Minute)
	source := &remindersRecoverySource{snapshot: Snapshot{
		List: List{ID: "list-1", Name: "Work"}, Complete: true,
		Reminders: []Reminder{
			{ID: "r1", ListID: "list-1", Title: "First"},
			{ID: "r2", ListID: "list-1", Title: "Second"},
		},
	}}
	wrapper := &remindersRecoveryImportStore{Storage: store, failAt: 2}
	runner := issuesync.NewRunner(issuesync.RunnerConfig{
		Store: wrapper, Adapter: NewAdapter(wrapper, remindersRecoveryFetcher{source: source}),
		Clock: func() time.Time { return at }, InitialBatchSize: 1,
	})

	_, err := runner.RunOnce(ctx, binding.ID)
	require.ErrorContains(t, err, "injected chunk failure")
	first := remindersRecoveryIssue(t, store, binding, "r1")
	localTitle := "Local edit between chunks"
	_, _, _, err = store.EditIssue(ctx, db.EditIssueParams{IssueID: first.ID, Title: &localTitle, Actor: "worker"})
	require.NoError(t, err)

	wrapper.failAt = 0
	at = time.Now().UTC().Truncate(time.Millisecond).Add(time.Minute)
	_, err = runner.RunOnce(ctx, binding.ID)
	require.NoError(t, err)
	require.Equal(t, localTitle, remindersRecoveryIssue(t, store, binding, "r1").Title)
	require.Equal(t, "Second", remindersRecoveryIssue(t, store, binding, "r2").Title)
}

type remindersRecoveryFetcher struct{ source *remindersRecoverySource }

func (f remindersRecoveryFetcher) ForRun(context.Context, Config) (Session, error) {
	return f.source, nil
}

type remindersRecoverySource struct {
	snapshot Snapshot
}

func (s *remindersRecoverySource) Lists(context.Context) ([]List, error) {
	return []List{s.snapshot.List}, nil
}
func (s *remindersRecoverySource) List(context.Context, string) (List, error) {
	return s.snapshot.List, nil
}
func (s *remindersRecoverySource) Snapshot(context.Context, string) (Snapshot, error) {
	return s.snapshot, nil
}
func (s *remindersRecoverySource) Reminder(_ context.Context, _, id string) (Reminder, error) {
	for _, reminder := range s.snapshot.Reminders {
		if reminder.ID == id {
			return reminder, nil
		}
	}
	return Reminder{}, blocked("missing synthetic reminder")
}

type remindersRecoveryImportStore struct {
	db.Storage
	failAt int
	calls  int
}

func (s *remindersRecoveryImportStore) ImportBatch(ctx context.Context, p db.ImportBatchParams) (db.ImportBatchResult, []db.Event, error) {
	s.calls++
	if s.calls == s.failAt {
		return db.ImportBatchResult{}, nil, errors.New("injected chunk failure")
	}
	return s.Storage.ImportBatch(ctx, p)
}

func remindersRecoveryDB(t *testing.T) (*sqlitestore.Store, db.IssueSyncBinding) {
	t.Helper()
	t.Setenv("KATA_HOME", t.TempDir())
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "reminders.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(t.Context(), "reminders-recovery")
	require.NoError(t, err)
	raw, err := EncodeConfig(Config{ListID: "list-1", StatusSync: "one-way", TitlePrefix: new(false)})
	require.NoError(t, err)
	binding, err := store.UpsertIssueSyncBinding(t.Context(), db.UpsertIssueSyncBindingParams{
		ProjectID: project.ID, Provider: "apple-reminders", SourceKey: "apple-reminders:list-1", RemoteID: "list-1",
		Config: raw, DisplayName: "Work", IntervalSeconds: 300,
	})
	require.NoError(t, err)
	return store, binding
}

func remindersRecoveryIssue(t *testing.T, store db.Storage, binding db.IssueSyncBinding, id string) db.Issue {
	t.Helper()
	mapping, err := store.ImportMappingBySource(t.Context(), binding.ProjectID, binding.SourceKey, "issue", "reminder:"+id)
	require.NoError(t, err)
	require.NotNil(t, mapping.IssueID)
	issue, err := store.IssueByID(t.Context(), *mapping.IssueID)
	require.NoError(t, err)
	return issue
}

func TestPublicationFirstImport(t *testing.T) {
	for _, tc := range []struct {
		name      string
		completed bool
	}{{"no modification time", false}, {"completed before recovery", true}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			store, b := remindersRecoveryDB(t)
			issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: b.ProjectID, Title: "Published", Author: "worker"})
			require.NoError(t, err)
			now := time.Now().UTC().Truncate(time.Millisecond)
			claim, err := store.ClaimIssuePublication(ctx, db.IssuePublicationClaimParams{ProjectID: b.ProjectID, IssueID: issue.ID, Provider: b.Provider, Now: now, StaleBefore: now.Add(-time.Hour)})
			require.NoError(t, err)
			attempt, err := store.BeginIssuePublication(ctx, claim.Guard, "01ARZ3NDEKTSV4RRFFQ69G5FAV")
			require.NoError(t, err)
			r := Reminder{ID: "r1", ListID: b.RemoteID, Title: issue.Title, Completed: tc.completed}
			if tc.completed {
				r.UpdatedAt = &now
			}
			_, _, err = store.AttachIssuePublication(ctx, db.IssuePublicationAttach{Guard: claim.Guard, AttemptUID: attempt.AttemptUID, Remote: reminderPublicationObservation(r), Actor: "worker"})
			require.NoError(t, err)
			require.NoError(t, store.ReleaseIssuePublication(ctx, claim.Guard))
			_, _, _, err = store.EditIssue(ctx, db.EditIssueParams{IssueID: issue.ID, Title: new("Local edit"), Body: new("Local notes"), Actor: "worker"})
			require.NoError(t, err)
			source := &remindersRecoverySource{snapshot: Snapshot{List: List{ID: b.RemoteID, Name: "Work"}, Complete: true, Reminders: []Reminder{r}}}
			at := now.Add(time.Minute)
			wrapped := &remindersRecoveryImportStore{Storage: store, failAt: 1}
			runner := NewRunner(RunnerConfig{Store: wrapped, Fetcher: remindersRecoveryFetcher{source}, Clock: func() time.Time { return at }})
			_, err = runner.RunOnce(ctx, b.ID)
			require.ErrorContains(t, err, "injected chunk failure")
			staged, err := store.IssueSyncBindingByID(ctx, b.ID)
			require.NoError(t, err)
			retained, err := db.HasIssueSyncPublishedRevision(staged.Config, "reminder:r1")
			require.NoError(t, err)
			require.True(t, retained)

			at = at.Add(time.Minute)
			_, err = runner.RunOnce(ctx, b.ID)
			require.NoError(t, err)
			got := remindersRecoveryIssue(t, store, b, r.ID)
			require.Equal(t, "Local edit", got.Title)
			require.Equal(t, "Local notes", got.Body)
			if tc.completed {
				require.Equal(t, "closed", got.Status)
				_, _, _, err = store.ReopenIssue(ctx, issue.ID, "worker")
				require.NoError(t, err)
			}
			saved, err := store.IssueSyncBindingByID(ctx, b.ID)
			require.NoError(t, err)
			pending, err := db.HasIssueSyncPublishedRevision(saved.Config, "reminder:r1")
			require.NoError(t, err)
			require.False(t, pending)
			at = at.Add(time.Minute)
			_, err = runner.RunOnce(ctx, b.ID)
			require.NoError(t, err)
			got = remindersRecoveryIssue(t, store, b, r.ID)
			require.Equal(t, "open", got.Status)
			require.Equal(t, "Local edit", got.Title)
			require.Equal(t, "Local notes", got.Body)
		})
	}
}

func TestPublishedReminderKeepsNativeAssignmentAndPriority(t *testing.T) {
	ctx := t.Context()
	store, b := remindersRecoveryDB(t)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: b.ProjectID, Title: "Published", Author: "worker", Owner: new("assignee"), Priority: new(int64(1))})
	require.NoError(t, err)
	now := time.Now().UTC().Truncate(time.Millisecond)
	claim, err := store.ClaimIssuePublication(ctx, db.IssuePublicationClaimParams{ProjectID: b.ProjectID, IssueID: issue.ID, Provider: b.Provider, Now: now, StaleBefore: now.Add(-time.Hour)})
	require.NoError(t, err)
	attempt, err := store.BeginIssuePublication(ctx, claim.Guard, "01ARZ3NDEKTSV4RRFFQ69G5FAV")
	require.NoError(t, err)
	r := Reminder{ID: "r1", ListID: b.RemoteID, Title: issue.Title, UpdatedAt: new(now.Add(time.Minute))}
	_, _, err = store.AttachIssuePublication(ctx, db.IssuePublicationAttach{Guard: claim.Guard, AttemptUID: attempt.AttemptUID, Remote: reminderPublicationObservation(r), Actor: "worker"})
	require.NoError(t, err)
	require.NoError(t, store.ReleaseIssuePublication(ctx, claim.Guard))
	source := &remindersRecoverySource{snapshot: Snapshot{List: List{ID: b.RemoteID, Name: "Work"}, Complete: true, Reminders: []Reminder{r}}}
	runner := NewRunner(RunnerConfig{Store: store, Fetcher: remindersRecoveryFetcher{source}})
	for _, priority := range []int{0, 9} {
		source.snapshot.Reminders[0].Priority = priority
		_, err = runner.RunOnce(ctx, b.ID)
		require.NoError(t, err)
		got := remindersRecoveryIssue(t, store, b, r.ID)
		require.Equal(t, issue.Owner, got.Owner)
		if priority == 0 {
			require.Equal(t, issue.Priority, got.Priority)
		} else {
			require.Equal(t, new(int64(3)), got.Priority)
		}
	}
}

func TestPurgedPublicationDoesNotBlockImport(t *testing.T) {
	ctx := t.Context()
	store, b := remindersRecoveryDB(t)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: b.ProjectID, Title: "Published", Author: "worker"})
	require.NoError(t, err)
	_, err = store.DisableIssueSyncBindingByID(ctx, b.ID)
	require.NoError(t, err)
	now := time.Now().UTC().Truncate(time.Millisecond)
	claim, err := store.ClaimIssuePublication(ctx, db.IssuePublicationClaimParams{ProjectID: b.ProjectID, IssueID: issue.ID, Provider: b.Provider, Recovery: true, Now: now, StaleBefore: now.Add(-time.Hour)})
	require.NoError(t, err)
	r := Reminder{ID: "r1", ListID: b.RemoteID, Title: issue.Title, Completed: true, UpdatedAt: &now}
	_, _, err = store.AttachIssuePublication(ctx, db.IssuePublicationAttach{Guard: claim.Guard, Remote: reminderPublicationObservation(r), Actor: "worker"})
	require.NoError(t, err)
	require.NoError(t, store.ReleaseIssuePublication(ctx, claim.Guard))

	_, _, _, err = store.SoftDeleteIssue(ctx, issue.ID, "worker", "removed")
	require.NoError(t, err)
	_, err = store.PurgeIssue(ctx, issue.ID, "worker", nil)
	require.NoError(t, err)
	b, err = store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{
		ProjectID: b.ProjectID, Provider: b.Provider, SourceKey: b.SourceKey, RemoteID: b.RemoteID,
		Config: b.Config, DisplayName: b.DisplayName, IntervalSeconds: 300,
	})
	require.NoError(t, err)
	pending, err := db.HasIssueSyncPublishedRevision(b.Config, "reminder:r1")
	require.NoError(t, err)
	require.True(t, pending)
	source := &remindersRecoverySource{snapshot: Snapshot{List: List{ID: b.RemoteID, Name: "Work"}, Complete: true, Reminders: []Reminder{r, {ID: "r2", ListID: b.RemoteID, Title: "Other"}}}}
	runner := NewRunner(RunnerConfig{Store: store, Fetcher: remindersRecoveryFetcher{source}, Clock: func() time.Time { return now.Add(time.Minute) }})
	_, err = runner.RunOnce(ctx, b.ID)
	require.NoError(t, err)
	require.Equal(t, "Other", remindersRecoveryIssue(t, store, b, "r2").Title)
	saved, err := store.IssueSyncBindingByID(ctx, b.ID)
	require.NoError(t, err)
	pending, err = db.HasIssueSyncPublishedRevision(saved.Config, "reminder:r1")
	require.NoError(t, err)
	require.False(t, pending)
}

type failingPublicationLookup struct {
	db.Storage
	err error
}

func (s failingPublicationLookup) ImportMappingBySource(context.Context, int64, string, string, string) (db.ImportMapping, error) {
	return db.ImportMapping{}, s.err
}

func TestPublicationLookupFailureKeepsRevision(t *testing.T) {
	failure := errors.New("lookup interrupted")
	adapter := NewAdapter(failingPublicationLookup{err: failure}, nil)
	cp := Checkpoint{Published: map[string]int64{"reminder:r1": 2}}
	err := adapter.seedPublished(t.Context(), db.IssueSyncBinding{}, Snapshot{Reminders: []Reminder{{ID: "r1"}}}, cp)
	require.ErrorIs(t, err, failure)
	require.Equal(t, int64(2), cp.Published["reminder:r1"])
}
