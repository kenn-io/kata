package dbtest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func checkStatusLinks(t *testing.T, s db.Storage) error {
	ctx := t.Context()
	f, err := createIssueFixture(ctx, s, "example-project", "Native title", "worker", nil)
	require.NoError(t, err)
	b, err := s.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: f.Project.ID, Provider: "github", SourceKey: "github:example", RemoteID: "example", DisplayName: "Example", Config: []byte(`{"status_sync":"two-way"}`), IntervalSeconds: 60})
	require.NoError(t, err)
	at := f.Issue.CreatedAt.Add(time.Minute)
	remote := db.IssuePublicationRemote{ExternalID: "remote", Status: "open", RawStatus: new("open"), Version: at, Locator: "42"}
	in := db.IssueStatusLink{Binding: b, Issue: f.Issue, Actor: "worker", Remote: &remote}
	m, events, err := s.ChangeIssueStatusLink(ctx, in)
	require.NoError(t, err)
	require.True(t, m.StatusOnly)
	require.Len(t, events, 1)
	require.Equal(t, "worker", events[0].Actor)
	same, events, err := s.ChangeIssueStatusLink(ctx, in)
	require.NoError(t, err)
	require.Equal(t, m.ID, same.ID)
	require.Empty(t, events)
	other, _, err := s.CreateIssue(ctx, db.CreateIssueParams{ProjectID: b.ProjectID, Title: "Other", Author: "worker"})
	require.NoError(t, err)
	conflict := in
	conflict.Issue = other
	_, _, err = s.ChangeIssueStatusLink(ctx, conflict)
	require.ErrorIs(t, err, db.ErrIssueStatusConflict)
	conflict = in
	conflict.Remote = &db.IssuePublicationRemote{ExternalID: "different", Status: "open"}
	_, _, err = s.ChangeIssueStatusLink(ctx, conflict)
	require.ErrorIs(t, err, db.ErrIssueStatusConflict)
	batch := db.ImportBatchParams{ProjectID: b.ProjectID, Source: b.SourceKey, Actor: "github-sync", Items: []db.ImportItem{{ExternalID: "remote", Title: "Upstream", Body: "Remote content", Status: "open", Author: "external", CreatedAt: at, UpdatedAt: at.Add(time.Minute), Labels: []string{"remote"}, Comments: []db.ImportComment{{ExternalID: "note", Body: "Note", Author: "external", CreatedAt: at}}}}}
	result, events, err := s.ImportBatch(ctx, batch)
	require.NoError(t, err)
	require.Equal(t, 1, result.Unchanged)
	require.Empty(t, events)
	current, err := s.IssueByID(ctx, f.Issue.ID)
	require.NoError(t, err)
	require.Equal(t, f.Issue.Title, current.Title)
	require.Equal(t, f.Issue.Body, current.Body)
	_, _, _, err = s.CloseIssue(ctx, f.Issue.ID, "done", "worker", "Finished the example task", nil)
	require.NoError(t, err)
	var found bool
	for record, err := range s.ExportImportMappings(ctx, db.ExportFilter{ProjectID: &b.ProjectID}) {
		require.NoError(t, err)
		if record.ID == m.ID {
			found = true
			require.True(t, record.StatusOnly)
			require.NotNil(t, record.PendingEventUID)
			require.Equal(t, "42", *record.RemoteLocator)
		}
	}
	require.True(t, found)
	in.Remote = nil
	_, events, err = s.ChangeIssueStatusLink(ctx, in)
	require.NoError(t, err)
	require.Len(t, events, 1)
	_, err = s.ImportMappingBySource(ctx, b.ProjectID, b.SourceKey, "issue", "remote")
	require.ErrorIs(t, err, db.ErrNotFound)
	return nil
}
