package dbtest

import (
	"context"
	"database/sql"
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
	claimAt := time.Now().UTC().Truncate(time.Millisecond)
	_, claimed, err := s.ClaimIssueSyncBinding(ctx, b.ID, b.Provider, claimAt, claimAt.Add(-time.Hour))
	require.NoError(t, err)
	require.True(t, claimed)
	_, events, err = s.ChangeIssueStatusLink(ctx, in)
	require.NoError(t, err)
	require.Empty(t, events)
	unlink := in
	unlink.Remote = nil
	_, _, err = s.ChangeIssueStatusLink(ctx, unlink)
	require.ErrorIs(t, err, db.ErrIssueSyncAlreadyRunning)
	_, err = s.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	}).ExecContext(ctx, `UPDATE issue_sync_status SET sync_started_at=NULL WHERE binding_id=$1`, b.ID)
	require.NoError(t, err)
	other, _, err := s.CreateIssue(ctx, db.CreateIssueParams{ProjectID: b.ProjectID, Title: "Other", Author: "worker"})
	require.NoError(t, err)
	publication := s.(db.IssuePublicationStore)
	claim, err := publication.ClaimIssuePublication(ctx, db.IssuePublicationClaimParams{ProjectID: b.ProjectID, IssueID: other.ID, Provider: b.Provider, Now: claimAt, StaleBefore: claimAt.Add(-time.Hour)})
	require.NoError(t, err)
	pending, err := publication.BeginIssuePublication(ctx, claim.Guard, publicationAttempt)
	require.NoError(t, err)
	created := db.IssuePublicationRemote{ExternalID: "pending-remote", Status: "open"}
	require.NoError(t, publication.RecordIssuePublicationCreated(ctx, claim.Guard, pending.AttemptUID, created))
	third, _, err := s.CreateIssue(ctx, db.CreateIssueParams{ProjectID: b.ProjectID, Title: "Third", Author: "worker"})
	require.NoError(t, err)
	candidate := in
	candidate.Issue = third
	candidate.Remote = &db.IssuePublicationRemote{ExternalID: "unrelated", Status: "open"}
	_, _, err = s.ChangeIssueStatusLink(ctx, candidate)
	require.NoError(t, err, "an unrelated pending publication must not block linking")
	candidate.Issue = other
	_, _, err = s.ChangeIssueStatusLink(ctx, candidate)
	require.Error(t, err, "the pending publication's issue conflicts")
	candidate.Issue = third
	candidate.Remote = &created
	// Use a fresh issue so its existing mapping does not mask the recovery guard.
	fourth, _, err := s.CreateIssue(ctx, db.CreateIssueParams{ProjectID: b.ProjectID, Title: "Fourth", Author: "worker"})
	require.NoError(t, err)
	candidate.Issue = fourth
	_, _, err = s.ChangeIssueStatusLink(ctx, candidate)
	require.Error(t, err, "the pending publication's remote conflicts")
	require.NoError(t, publication.ReleaseIssuePublication(ctx, claim.Guard))
	_, err = s.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	}).ExecContext(ctx, `DELETE FROM meta WHERE key=$1`, db.IssuePublicationMetaPrefix+f.Issue.ProjectUID)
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
	_, _, err = s.ChangeIssueStatusLink(ctx, in)
	require.ErrorIs(t, err, db.ErrNotFound)
	return nil
}
