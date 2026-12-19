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
	wrapper := &remindersRecoveryImportStore{Storage: store, failOnSecond: true}
	runner := issuesync.NewRunner(issuesync.RunnerConfig{
		Store: wrapper, Adapter: NewAdapter(wrapper, remindersRecoveryFetcher{source: source}),
		Clock: func() time.Time { return at }, InitialBatchSize: 1,
	})

	_, err := runner.RunOnce(ctx, binding.ID)
	require.ErrorContains(t, err, "second chunk")
	first := remindersRecoveryIssue(t, store, binding, "r1")
	localTitle := "Local edit between chunks"
	_, _, _, err = store.EditIssue(ctx, db.EditIssueParams{IssueID: first.ID, Title: &localTitle, Actor: "worker"})
	require.NoError(t, err)

	wrapper.failOnSecond = false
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
	failOnSecond bool
	calls        int
}

func (s *remindersRecoveryImportStore) ImportBatch(ctx context.Context, p db.ImportBatchParams) (db.ImportBatchResult, []db.Event, error) {
	s.calls++
	if s.failOnSecond && s.calls == 2 {
		return db.ImportBatchResult{}, nil, errors.New("injected second chunk failure")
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
