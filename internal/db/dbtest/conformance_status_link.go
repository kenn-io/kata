package dbtest

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func checkStatusLinkClosureTimestamps(t *testing.T, s db.Storage) error {
	for _, early := range []bool{true, false} {
		t.Run(fmt.Sprintf("early-%v", early), func(t *testing.T) {
			ctx := t.Context()
			f, err := createIssueFixture(ctx, s, fmt.Sprintf("closure-%v", early), "Native title", "worker", nil)
			require.NoError(t, err)
			body := "Native body"
			edited, err := s.EditIssueAtomic(ctx, db.EditIssueAtomicParams{IssueID: f.Issue.ID, Actor: "worker", Body: &body})
			require.NoError(t, err)
			_, _, _, err = s.CloseIssue(ctx, f.Issue.ID, "done", "worker", "Completed locally", nil)
			require.NoError(t, err)
			closedIssue, err := s.IssueByID(ctx, f.Issue.ID)
			require.NoError(t, err)
			b, err := s.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: f.Project.ID, Provider: "github", SourceKey: fmt.Sprintf("github:closure-%v", early), RemoteID: "example", DisplayName: "Example", Config: []byte(`{"status_sync":"one-way"}`), IntervalSeconds: 60})
			require.NoError(t, err)
			remoteAt := f.Issue.CreatedAt.Add(-time.Hour)
			remote := db.IssuePublicationRemote{ExternalID: "remote", Status: "closed", RawStatus: new("closed"), Version: remoteAt, SourceUpdatedAt: &remoteAt}
			_, _, err = s.ChangeIssueStatusLink(ctx, db.IssueStatusLink{Binding: b, Issue: closedIssue, Actor: "worker", Remote: &remote})
			require.NoError(t, err)
			_, _, _, err = s.ReopenIssue(ctx, f.Issue.ID, "worker")
			require.NoError(t, err)
			before, err := s.IssueByID(ctx, f.Issue.ID)
			require.NoError(t, err)
			closedAt := f.Issue.CreatedAt.Add(time.Minute)
			if early {
				closedAt = remoteAt.Add(time.Minute)
			}
			batch := db.ImportBatchParams{ProjectID: f.Project.ID, Source: b.SourceKey, Actor: "sync", Items: []db.ImportItem{{ExternalID: remote.ExternalID, Title: "Remote title", Body: "Remote body", Author: "remote", Status: "closed", ClosedReason: new("done"), CreatedAt: remoteAt, UpdatedAt: closedAt.Add(time.Minute), ClosedAt: &closedAt}}}
			_, _, err = s.ImportBatch(ctx, batch)
			require.NoError(t, err)
			current, err := s.IssueByID(ctx, f.Issue.ID)
			require.NoError(t, err)
			expected := closedAt
			if early {
				expected = before.CreatedAt
			}
			require.Equal(t, "closed", current.Status)
			require.NotNil(t, current.ClosedAt)
			require.True(t, expected.Equal(*current.ClosedAt), "closed_at = %s, want %s", current.ClosedAt, expected)
			require.Equal(t, edited.Issue.Title, current.Title)
			require.Equal(t, body, current.Body)
			require.True(t, before.CreatedAt.Equal(current.CreatedAt))
			require.True(t, before.UpdatedAt.Equal(current.UpdatedAt))
			result, events, err := s.ImportBatch(ctx, batch)
			require.NoError(t, err)
			require.Equal(t, 1, result.Unchanged)
			require.Empty(t, events)
			replayed, err := s.IssueByID(ctx, f.Issue.ID)
			require.NoError(t, err)
			require.Equal(t, current.Revision, replayed.Revision)
		})
	}
	return nil
}

func checkStatusLinks(t *testing.T, s db.Storage, backend Backend) error {
	statusLinkRegressions(t, s, backend)
	ctx := t.Context()
	f, err := createIssueFixture(ctx, s, "example-project", "Native title", "worker", nil)
	require.NoError(t, err)
	body := "Native body"
	edited, err := s.EditIssueAtomic(ctx, db.EditIssueAtomicParams{IssueID: f.Issue.ID, Actor: "worker", Body: &body})
	require.NoError(t, err)
	f.Issue = edited.Issue
	b, err := s.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: f.Project.ID, Provider: "github", SourceKey: "github:example", RemoteID: "example", DisplayName: "Example", Config: []byte(`{"status_sync":"two-way"}`), IntervalSeconds: 60})
	require.NoError(t, err)
	at := f.Issue.CreatedAt.Add(-5 * time.Minute)
	remote := db.IssuePublicationRemote{ExternalID: "remote", Status: "open", RawStatus: new("open"), Version: at, Locator: "42"}
	in := db.IssueStatusLink{Binding: b, Issue: f.Issue, Actor: "worker", Remote: &remote}
	m, events, err := s.ChangeIssueStatusLink(ctx, in)
	require.NoError(t, err)
	require.True(t, m.StatusOnly)
	require.Nil(t, m.SourceUpdatedAt, "observation time is not a provider content clock")
	require.Len(t, events, 1)
	require.Equal(t, "worker", events[0].Actor)
	same, events, err := s.ChangeIssueStatusLink(ctx, in)
	require.NoError(t, err)
	require.Equal(t, m.ID, same.ID)
	require.Empty(t, events)
	// A status-only link under another source does not own publication content.
	contentBinding, err := s.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: f.Project.ID, Provider: "notion", SourceKey: "notion:example", RemoteID: "example", DisplayName: "Example", Config: []byte(`{}`), IntervalSeconds: 60})
	require.NoError(t, err)
	_, err = s.UpsertImportMapping(ctx, db.ImportMappingParams{ProjectID: f.Project.ID, Source: contentBinding.SourceKey, ExternalID: "page:example", ObjectType: "issue", IssueID: &f.Issue.ID})
	require.NoError(t, err)
	now := time.Now().UTC()
	pub := s.(db.IssuePublicationStore)
	again, err := pub.ClaimIssuePublication(ctx, db.IssuePublicationClaimParams{ProjectID: f.Project.ID, IssueID: f.Issue.ID, Provider: "notion", Now: now, StaleBefore: now.Add(-time.Hour)})
	require.NoError(t, err)
	require.NotNil(t, again.Mapping)
	_, err = pub.ClaimIssuePublication(ctx, db.IssuePublicationClaimParams{ProjectID: f.Project.ID, IssueID: f.Issue.ID, Provider: "github", Now: now, StaleBefore: now.Add(-time.Hour)})
	require.ErrorIs(t, err, db.ErrImportValidation)
	contentOwned, _, err := s.CreateIssue(ctx, db.CreateIssueParams{ProjectID: f.Project.ID, Title: "Content owned", Author: "worker"})
	require.NoError(t, err)
	_, err = s.UpsertImportMapping(ctx, db.ImportMappingParams{ProjectID: f.Project.ID, Source: contentBinding.SourceKey, ExternalID: "page:other", ObjectType: "issue", IssueID: &contentOwned.ID})
	require.NoError(t, err)
	_, err = pub.ClaimIssuePublication(ctx, db.IssuePublicationClaimParams{ProjectID: f.Project.ID, IssueID: contentOwned.ID, Provider: "github", Now: now, StaleBefore: now.Add(-time.Hour)})
	require.ErrorIs(t, err, db.ErrImportValidation)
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
	// An unchanged remote version cannot undo a later local close.
	_, _, _, err = s.CloseIssue(ctx, f.Issue.ID, "done", "worker", "Completed locally", nil)
	require.NoError(t, err)
	_, _, err = s.ImportBatch(ctx, batch)
	require.NoError(t, err)
	current, err = s.IssueByID(ctx, f.Issue.ID)
	require.NoError(t, err)
	require.Equal(t, "closed", current.Status)
	_, _, _, err = s.ReopenIssue(ctx, f.Issue.ID, "worker")
	require.NoError(t, err)
	// A local comment after the remote update does not suppress the newer remote status.
	_, _, err = s.CreateComment(ctx, db.CreateCommentParams{IssueID: f.Issue.ID, Author: "worker", Body: "Local comment"})
	require.NoError(t, err)
	commented, err := s.IssueByID(ctx, f.Issue.ID)
	require.NoError(t, err)
	// A newer upstream close changes only status, and older replay must not undo it.
	closedAt := at.Add(2 * time.Minute)
	batch.Items[0].Status = "closed"
	batch.Items[0].ClosedReason = new("done")
	batch.Items[0].ClosedAt = &closedAt
	batch.Items[0].UpdatedAt = closedAt
	result, _, err = s.ImportBatch(ctx, batch)
	require.NoError(t, err)
	require.Equal(t, 1, result.Updated)
	current, err = s.IssueByID(ctx, f.Issue.ID)
	require.NoError(t, err)
	require.Equal(t, "closed", current.Status)
	require.Equal(t, f.Issue.Title, current.Title)
	require.Equal(t, f.Issue.Body, current.Body)
	require.True(t, commented.UpdatedAt.Equal(current.UpdatedAt))
	// An equal-state newer version also fences an older opposite-state replay.
	batch.Items[0].UpdatedAt = closedAt.Add(time.Minute)
	_, _, err = s.ImportBatch(ctx, batch)
	require.NoError(t, err)
	batch.Items[0].Status = "open"
	batch.Items[0].ClosedReason = nil
	batch.Items[0].ClosedAt = nil
	batch.Items[0].UpdatedAt = closedAt.Add(30 * time.Second)
	_, _, err = s.ImportBatch(ctx, batch)
	require.NoError(t, err)
	current, err = s.IssueByID(ctx, f.Issue.ID)
	require.NoError(t, err)
	require.Equal(t, "closed", current.Status)
	_, _, _, err = s.ReopenIssue(ctx, f.Issue.ID, "worker")
	require.NoError(t, err)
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

func statusLinkRegressions(t *testing.T, s db.Storage, backend Backend) {
	t.Run("verified_clock_survives_local_edit", func(t *testing.T) {
		ctx := t.Context()
		f, err := createIssueFixture(ctx, s, "clock-project", "Original", "worker", nil)
		require.NoError(t, err)
		b, err := s.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: f.Project.ID, Provider: "github", SourceKey: "github:clock", RemoteID: "clock", DisplayName: "Clock", Config: []byte(`{"status_sync":"one-way"}`), IntervalSeconds: 60})
		require.NoError(t, err)
		at := f.Issue.CreatedAt.Add(-time.Hour)
		remote := db.IssuePublicationRemote{ExternalID: "clock-item", Status: "open", Version: at, SourceUpdatedAt: &at}
		_, _, err = s.ChangeIssueStatusLink(ctx, db.IssueStatusLink{Binding: b, Issue: f.Issue, Actor: "worker", Remote: &remote})
		require.NoError(t, err)
		title := "Local edit"
		_, err = s.EditIssueAtomic(ctx, db.EditIssueAtomicParams{IssueID: f.Issue.ID, Actor: "worker", Title: &title})
		require.NoError(t, err)
		closed := at.Add(time.Minute)
		_, _, err = s.ImportBatch(ctx, db.ImportBatchParams{ProjectID: f.Project.ID, Source: b.SourceKey, Actor: "sync", Items: []db.ImportItem{{ExternalID: remote.ExternalID, Title: "Remote", Author: "remote", Status: "closed", ClosedReason: new("done"), CreatedAt: at, UpdatedAt: closed, ClosedAt: &closed}}})
		require.NoError(t, err)
		issue, err := s.IssueByID(ctx, f.Issue.ID)
		require.NoError(t, err)
		require.Equal(t, "closed", issue.Status)
		require.Equal(t, title, issue.Title)
	})
	t.Run("expired_claim_unlink_fences_writer", func(t *testing.T) {
		ctx := t.Context()
		f, err := createIssueFixture(ctx, s, "claim-project", "Original", "worker", nil)
		require.NoError(t, err)
		b, err := s.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: f.Project.ID, Provider: "github", SourceKey: "github:claim", RemoteID: "claim", DisplayName: "Claim", Config: []byte(`{}`), IntervalSeconds: 60})
		require.NoError(t, err)
		remote := db.IssuePublicationRemote{ExternalID: "claim-item", Status: "open"}
		in := db.IssueStatusLink{Binding: b, Issue: f.Issue, Actor: "worker", Remote: &remote}
		m, _, err := s.ChangeIssueStatusLink(ctx, in)
		require.NoError(t, err)
		at := time.Now().UTC().Truncate(time.Millisecond)
		_, ok, err := s.ClaimIssueSyncBinding(ctx, b.ID, b.Provider, at, at.Add(-time.Hour))
		require.NoError(t, err)
		require.True(t, ok)
		b, err = s.DisableIssueSyncBindingByID(ctx, b.ID)
		require.NoError(t, err)
		in.Binding = b
		in.Remote = nil
		in.StaleBefore = at.Add(-time.Hour)
		_, _, err = s.ChangeIssueStatusLink(ctx, in)
		require.ErrorIs(t, err, db.ErrIssueSyncAlreadyRunning)
		_, err = s.(interface {
			ExecContext(context.Context, string, ...any) (sql.Result, error)
		}).ExecContext(ctx, `UPDATE issue_sync_status SET sync_started_at=$1 WHERE binding_id=$2`, at.Add(-2*time.Hour).Format(time.RFC3339Nano), b.ID)
		require.NoError(t, err)
		old := at.Add(-2 * time.Hour)
		_, _, err = s.ChangeIssueStatusLink(ctx, in)
		require.NoError(t, err)
		status, err := s.IssueSyncStatusByBinding(ctx, b.ID)
		require.NoError(t, err)
		require.Nil(t, status.SyncStartedAt)
		_, err = s.(db.IssueStatusReader).IssueStatusMappingByID(ctx, db.IssueSyncImportGuard{BindingID: b.ID, Provider: b.Provider, StartedAt: old}, m.ID)
		require.Error(t, err)
	})
	for _, viaImport := range []bool{false, true} {
		t.Run(fmt.Sprintf("inbound_status_survives_publication_recovery_import_%t", viaImport), func(t *testing.T) {
			ctx := t.Context()
			f, err := createIssueFixture(ctx, s, fmt.Sprintf("publish-project-%t", viaImport), "Original", "worker", nil)
			require.NoError(t, err)
			b, err := s.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: f.Project.ID, Provider: "github", SourceKey: "github:linked", RemoteID: "linked", DisplayName: "Linked", Config: []byte(`{"status_sync":"two-way"}`), IntervalSeconds: 60})
			require.NoError(t, err)
			_, err = s.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: f.Project.ID, Provider: "notion", SourceKey: "notion:publish", RemoteID: "publish", DisplayName: "Publish", Config: []byte(`{"status_sync":"two-way"}`), IntervalSeconds: 60})
			require.NoError(t, err)
			at := time.Now().UTC().Truncate(time.Millisecond)
			remote := db.IssuePublicationRemote{ExternalID: "linked-item", Status: "open", Version: at}
			link, _, err := s.ChangeIssueStatusLink(ctx, db.IssueStatusLink{Binding: b, Issue: f.Issue, Actor: "worker", Remote: &remote})
			require.NoError(t, err)
			p := s.(db.IssuePublicationStore)
			c, err := p.ClaimIssuePublication(ctx, db.IssuePublicationClaimParams{ProjectID: f.Project.ID, IssueID: f.Issue.ID, Provider: "notion", Now: at, StaleBefore: at.Add(-time.Hour)})
			require.NoError(t, err)
			attempt, err := p.BeginIssuePublication(ctx, c.Guard, publicationAttempt)
			require.NoError(t, err)
			_, ok, err := s.ClaimIssueSyncBinding(ctx, b.ID, b.Provider, at, at.Add(-time.Hour))
			require.NoError(t, err)
			require.True(t, ok)
			guard := db.IssueSyncImportGuard{BindingID: b.ID, Provider: b.Provider, StartedAt: at}
			raw := "closed"
			var events []db.Event
			if viaImport {
				closed := at.Add(time.Minute)
				_, events, err = s.ImportBatch(ctx, db.ImportBatchParams{ProjectID: f.Project.ID, Source: b.SourceKey, Actor: "sync", Items: []db.ImportItem{{ExternalID: link.ExternalID, Title: "Remote", Author: "remote", Status: "closed", ClosedReason: new("done"), ClosedAt: &closed, CreatedAt: at, UpdatedAt: closed}}})
			} else {
				_, events, err = s.(db.IssueStatusWriter).ObserveIssueStatus(ctx, db.IssueStatusObservationParams{Guard: guard, MappingID: link.ID, ExternalID: link.ExternalID, IssueUID: f.Issue.UID, Observation: db.IssueStatusObservation{Raw: &raw, Version: at.Add(time.Minute)}, Status: "closed"})
			}
			require.NoError(t, err)
			require.Len(t, events, 1)
			saved, err := p.PendingIssuePublication(ctx, f.Project.ID)
			require.NoError(t, err)
			require.Equal(t, events[0].UID, saved.PendingEventUID)
			records, err := CollectImportRecords(ctx, s, db.ExportFilter{})
			require.NoError(t, err)
			require.NoError(t, db.ValidateImportRecords(records), "pending status-only delivery must survive replay validation")
			later := at.Add(2 * time.Hour)
			recovery, err := p.ClaimIssuePublication(ctx, db.IssuePublicationClaimParams{ProjectID: f.Project.ID, IssueID: f.Issue.ID, Provider: "notion", Now: later, StaleBefore: later.Add(-time.Hour), Recovery: true})
			require.NoError(t, err)
			mapped, _, err := p.AttachIssuePublication(ctx, db.IssuePublicationAttach{Guard: recovery.Guard, AttemptUID: attempt.AttemptUID, Remote: publicationRemote(), Actor: "worker"})
			require.NoError(t, err)
			state, err := s.(db.IssueStatusReader).IssueStatusMappingByID(ctx, db.IssueSyncImportGuard{BindingID: recovery.Binding.ID, Provider: "notion", StartedAt: later}, mapped.ID)
			require.NoError(t, err)
			require.Equal(t, events[0].UID, state.State.PendingEventUID)
			records, err = CollectImportRecords(ctx, s, db.ExportFilter{})
			require.NoError(t, err)
			require.NoError(t, db.ValidateImportRecords(records), "attached pending delivery must survive replay validation")
			restored := backend.Open(t)
			t.Cleanup(func() { require.NoError(t, restored.Close()) })
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{NewInstance: true, PreserveIssueSyncBindingEnabled: true}))
			var replayed bool
			for record, err := range restored.ExportImportMappings(ctx, db.ExportFilter{}) {
				require.NoError(t, err)
				if record.ProjectID == f.Project.ID && record.Source == recovery.Binding.SourceKey && record.ExternalID == mapped.ExternalID {
					replayed = true
					require.NotNil(t, record.PendingEventUID)
					require.Equal(t, events[0].UID, *record.PendingEventUID)
				}
			}
			require.True(t, replayed)
			source, err := s.(db.IssueStatusReader).IssueStatusMappingByID(ctx, guard, link.ID)
			require.NoError(t, err)
			require.Empty(t, source.State.PendingEventUID)
		})
	}
}
