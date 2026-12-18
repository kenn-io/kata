package todoistsync

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestRunnerClocklessStatusLink(t *testing.T) {
	ctx := t.Context()
	store, binding, f := newRunnerFixture(t, "one-way")
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: binding.ProjectID, Title: "Local title", Body: "Local body", Author: "worker"})
	require.NoError(t, err)
	raw := "open"
	remote := db.IssuePublicationRemote{ExternalID: "task:" + f.row.ID, Status: "open", RawStatus: &raw, Version: f.row.AddedAt}
	_, _, err = store.ChangeIssueStatusLink(ctx, db.IssueStatusLink{Binding: binding, Issue: issue, Actor: "worker", Remote: &remote})
	require.NoError(t, err)
	_, err = store.EditIssueAtomic(ctx, db.EditIssueAtomicParams{IssueID: issue.ID, Actor: "worker", Title: new("Edited locally")})
	require.NoError(t, err)
	f.completeInTodoist()
	f.mu.Lock()
	f.nullFields = []string{"updated_at"}
	f.mu.Unlock()
	_, err = f.runner(store).RunOnce(ctx, binding.ID)
	require.NoError(t, err)
	current, err := store.IssueByID(ctx, issue.ID)
	require.NoError(t, err)
	require.Equal(t, "closed", current.Status)
	require.Equal(t, "Edited locally", current.Title)
	require.Equal(t, "Local body", current.Body)
	_, _, _, err = store.ReopenIssue(ctx, issue.ID, "worker")
	require.NoError(t, err)
	_, err = f.runner(store).RunOnce(ctx, binding.ID)
	require.NoError(t, err)
	current, err = store.IssueByID(ctx, issue.ID)
	require.NoError(t, err)
	require.Equal(t, "open", current.Status, "unchanged upstream status must preserve a later local change")
}

func TestRunnerStatusLinkPreservesLocalCloseAcrossRemoteContentEdit(t *testing.T) {
	ctx := t.Context()
	store, binding, f := newRunnerFixture(t, "one-way")
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: binding.ProjectID, Title: "Local title", Author: "worker"})
	require.NoError(t, err)
	raw := "open"
	at := f.row.UpdatedAt
	remote := db.IssuePublicationRemote{ExternalID: "task:" + f.row.ID, Status: "open", RawStatus: &raw, Version: at, SourceUpdatedAt: &at}
	_, _, err = store.ChangeIssueStatusLink(ctx, db.IssueStatusLink{Binding: binding, Issue: issue, Actor: "worker", Remote: &remote})
	require.NoError(t, err)
	_, _, _, err = store.CloseIssue(ctx, issue.ID, "done", "worker", "Completed locally", nil)
	require.NoError(t, err)
	f.mu.Lock()
	f.row.UpdatedAt = f.row.UpdatedAt.Add(time.Minute)
	f.row.Content = "Remote title"
	f.mu.Unlock()
	_, err = f.runner(store).RunOnce(ctx, binding.ID)
	require.NoError(t, err)
	current, err := store.IssueByID(ctx, issue.ID)
	require.NoError(t, err)
	require.Equal(t, "closed", current.Status)
	require.Equal(t, "Local title", current.Title)
}

func TestRunnerStatusLinkIgnoresOlderClocklessCompletion(t *testing.T) {
	ctx := t.Context()
	store, binding, f := newRunnerFixture(t, "one-way")
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: binding.ProjectID, Title: "Local", Author: "worker"})
	require.NoError(t, err)
	raw := "open"
	verified := f.now.Add(time.Hour)
	remote := db.IssuePublicationRemote{ExternalID: "task:" + f.row.ID, Status: "open", RawStatus: &raw, Version: verified, SourceUpdatedAt: &verified}
	_, _, err = store.ChangeIssueStatusLink(ctx, db.IssueStatusLink{Binding: binding, Issue: issue, Actor: "worker", Remote: &remote})
	require.NoError(t, err)
	f.completeInTodoist()
	f.mu.Lock()
	f.nullFields = []string{"updated_at"}
	f.mu.Unlock()
	_, err = f.runner(store).RunOnce(ctx, binding.ID)
	require.NoError(t, err)
	current, err := store.IssueByID(ctx, issue.ID)
	require.NoError(t, err)
	require.Equal(t, "open", current.Status)
	mapping, err := store.ImportMappingBySource(ctx, binding.ProjectID, binding.SourceKey, "issue", remote.ExternalID)
	require.NoError(t, err)
	require.True(t, mapping.SourceUpdatedAt.Equal(verified))
}

// mappingOnlyStore deliberately exposes Storage without the optional status reader.
type mappingOnlyStore struct {
	db.Storage
	mapping db.ImportMapping
	err     error
}

func (s mappingOnlyStore) ImportMappingBySource(context.Context, int64, string, string, string) (db.ImportMapping, error) {
	return s.mapping, s.err
}

func TestObserveLinkedTasksRequiresReaderOnlyForLiveLinks(t *testing.T) {
	for _, tc := range []struct {
		name      string
		mapping   db.ImportMapping
		err       error
		wantError bool
	}{
		{name: "unmapped", err: db.ErrNotFound},
		{name: "content mapping"},
		{name: "live link", mapping: db.ImportMapping{StatusOnly: true}, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &Adapter{store: mappingOnlyStore{mapping: tc.mapping, err: tc.err}}
			batch := &db.ImportBatchParams{Items: []db.ImportItem{{ExternalID: "task:example"}}}
			err := a.observeLinkedTasks(t.Context(), db.IssueSyncBinding{}, time.Now(), batch, []Task{{}})
			if tc.wantError {
				require.ErrorContains(t, err, "requires status reader")
			} else {
				require.NoError(t, err)
			}
		})
	}
}
