package dbtest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func checkIssueStatusLink(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	p, c := publicationClaimFixture(t, store, `{"status_sync":"two-way","link_only":true}`)
	require.NoError(t, p.ReleaseIssuePublication(ctx, c.Guard))
	now := time.Now().UTC().Truncate(time.Millisecond)
	req := db.IssuePublicationClaimParams{ProjectID: c.Issue.ProjectID, IssueID: c.Issue.ID, Provider: "notion", Link: true, Now: now, StaleBefore: now.Add(-time.Hour)}
	claim, err := p.ClaimIssuePublication(ctx, req)
	require.NoError(t, err)
	remote := db.IssuePublicationRemote{ExternalID: "page:example", Status: "closed", Version: now, SourceUpdatedAt: &now, SourceSnapshot: &db.SourceSnapshot{Title: new("Remote")}, Locator: "example"}
	attach := db.IssuePublicationAttach{Guard: claim.Guard, Remote: remote, Link: true, Actor: "worker"}
	_, _, err = p.AttachIssuePublication(ctx, attach)
	require.ErrorContains(t, err, "open in Kata but closed in Notion")
	_, err = store.ImportMappingBySource(ctx, req.ProjectID, c.Binding.SourceKey, "issue", remote.ExternalID)
	require.ErrorIs(t, err, db.ErrNotFound)
	attach.Remote.Status = "open"
	m, events, err := p.AttachIssuePublication(ctx, attach)
	require.NoError(t, err)
	require.Len(t, events, 1)
	require.Equal(t, "issue.status_linked", events[0].Type)
	require.Nil(t, m.SourceUpdatedAt)
	require.Nil(t, m.SourceSnapshot)
	require.NoError(t, p.ReleaseIssuePublication(ctx, claim.Guard))
	repeat, err := p.ClaimIssuePublication(ctx, req)
	require.NoError(t, err)
	require.Equal(t, m.ID, repeat.Mapping.ID)
	var links int
	for event, err := range store.ExportEvents(ctx, db.ExportFilter{}) {
		require.NoError(t, err)
		if event.Type == "issue.status_linked" {
			links++
		}
	}
	require.Equal(t, 1, links)
	other, err := createFixtureIssue(ctx, store, req.ProjectID, "Other task", "worker", nil)
	require.NoError(t, err)
	conflict := req
	conflict.IssueID = other.ID
	claim, err = p.ClaimIssuePublication(ctx, conflict)
	require.NoError(t, err)
	attach.Guard = claim.Guard
	_, _, err = p.AttachIssuePublication(ctx, attach)
	require.ErrorContains(t, err, "already maps")
	require.NoError(t, p.ReleaseIssuePublication(ctx, claim.Guard))
	_, _, err = store.CreateExternalRootBinding(ctx, db.CreateExternalRootBindingParams{ProjectID: req.ProjectID, IssueID: other.ID, ConnectorInstance: "notes", ExternalRootKey: "example-root", ExternalAccountKey: "example-account", Actor: "worker", ReceiveCommentsAfter: now})
	require.NoError(t, err)
	_, err = p.ClaimIssuePublication(ctx, conflict)
	require.ErrorIs(t, err, db.ErrExternalRootIssueSyncConflict)
	conflict = req
	conflict.Provider = "github"
	_, err = p.ClaimIssuePublication(ctx, conflict)
	require.ErrorContains(t, err, "GitHub sync on this project imports tasks")
	issue, event, _, err := store.CloseIssue(ctx, c.Issue.ID, "done", "worker", "Complete", nil)
	require.NoError(t, err)
	require.Equal(t, c.Issue.Title, issue.Title)
	require.Equal(t, c.Issue.Body, issue.Body)
	pending := linkPending(t, store, m.Source)
	require.Equal(t, event.UID, pending)
	_, err = store.DisableIssueSyncBindingByID(ctx, c.Binding.ID)
	require.NoError(t, err)
	_, err = p.ClaimIssuePublication(ctx, req)
	require.ErrorIs(t, err, db.ErrIssueSyncNotEnabled)
	_, events, err = p.UnlinkIssueStatus(ctx, req, "worker")
	require.NoError(t, err)
	require.Equal(t, "issue.status_unlinked", events[0].Type)
	_, _, err = p.UnlinkIssueStatus(ctx, req, "worker")
	require.ErrorContains(t, err, "no status link")
	return nil
}

func linkPending(t *testing.T, store db.Storage, source string) string {
	t.Helper()
	for m, err := range store.ExportImportMappings(t.Context(), db.ExportFilter{}) {
		require.NoError(t, err)
		if m.Source == source {
			if m.PendingEventUID == nil {
				return ""
			}
			return *m.PendingEventUID
		}
	}
	t.Fatal("missing mapping", source)
	return ""
}

func checkIssueStatusLinkFanout(t *testing.T, store db.Storage) error {
	for _, viaImport := range []bool{false, true} {
		name := "observation"
		if viaImport {
			name = "import"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			project, err := store.CreateProject(ctx, name)
			require.NoError(t, err)
			bind := func(provider, config string) db.IssueSyncBinding {
				b, err := store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: project.ID, Provider: provider, SourceKey: provider + ":" + name, RemoteID: name, DisplayName: name, Config: []byte(config), IntervalSeconds: 60})
				require.NoError(t, err)
				return b
			}
			origin := bind("github", `{"status_sync":"two-way"}`)
			target := bind("todoist", `{"status_sync":"two-way","link_only":true}`)
			now := time.Now().UTC().Truncate(time.Millisecond)
			item := db.ImportItem{ExternalID: "issue:example", Title: "Task", Body: "Description", Author: "worker", Status: "open", CreatedAt: now.Add(-time.Hour), UpdatedAt: now.Add(-time.Minute)}
			batch := db.ImportBatchParams{ProjectID: project.ID, Source: origin.SourceKey, Actor: "github-sync", Items: []db.ImportItem{item}}
			_, _, err = store.ImportBatch(ctx, batch)
			require.NoError(t, err)
			m, err := store.ImportMappingBySource(ctx, project.ID, origin.SourceKey, "issue", item.ExternalID)
			require.NoError(t, err)
			p := store.(db.IssuePublicationStore)
			req := db.IssuePublicationClaimParams{ProjectID: project.ID, IssueID: *m.IssueID, Provider: target.Provider, Link: true, Now: now, StaleBefore: now.Add(-time.Hour)}
			c, err := p.ClaimIssuePublication(ctx, req)
			require.NoError(t, err)
			linked, _, err := p.AttachIssuePublication(ctx, db.IssuePublicationAttach{Guard: c.Guard, Link: true, Actor: "worker", Remote: db.IssuePublicationRemote{ExternalID: "task:123", Version: now, Status: "open"}})
			require.NoError(t, err)
			require.NoError(t, p.ReleaseIssuePublication(ctx, c.Guard))
			published, err := p.ClaimIssuePublication(ctx, db.IssuePublicationClaimParams{ProjectID: project.ID, IssueID: req.IssueID, Provider: origin.Provider})
			require.NoError(t, err)
			require.Equal(t, m.ID, published.Mapping.ID)
			if viaImport {
				batch.Items[0].Status = "closed"
				batch.Items[0].ClosedReason = new("done")
				batch.Items[0].ClosedAt = &now
				batch.Items[0].UpdatedAt = now.Add(time.Minute)
				_, _, err = store.ImportBatch(ctx, batch)
				require.NoError(t, err)
			} else {
				_, ok, err := store.ClaimIssueSyncBinding(ctx, origin.ID, origin.Provider, now, req.StaleBefore)
				require.NoError(t, err)
				require.True(t, ok)
				changed, _, err := store.(db.IssueStatusWriter).ObserveIssueStatus(ctx, db.IssueStatusObservationParams{Guard: db.IssueSyncImportGuard{BindingID: origin.ID, Provider: origin.Provider, StartedAt: now}, MappingID: m.ID, ExternalID: m.ExternalID, IssueUID: c.Issue.UID, Status: "closed", Observation: db.IssueStatusObservation{Raw: new("closed"), Version: now}})
				require.NoError(t, err)
				require.True(t, changed)
			}
			require.Empty(t, linkPending(t, store, origin.SourceKey))
			pending := linkPending(t, store, target.SourceKey)
			require.NotEmpty(t, pending)
			records, err := CollectImportRecords(ctx, store, db.ExportFilter{IncludeDeleted: true})
			require.NoError(t, err)
			require.NoError(t, store.ImportReplay(ctx, records, db.ImportOptions{PreserveIssueSyncBindingEnabled: true}))
			require.Equal(t, pending, linkPending(t, store, target.SourceKey))
			_, ok, err := store.ClaimIssueSyncBinding(ctx, target.ID, target.Provider, now, req.StaleBefore)
			require.NoError(t, err)
			require.True(t, ok)
			guard := db.IssueSyncImportGuard{BindingID: target.ID, Provider: target.Provider, StartedAt: now}
			current, err := store.(db.IssueStatusReader).IssueStatusMappingByID(ctx, guard, linked.ID)
			require.NoError(t, err)
			require.Equal(t, "closed", db.IssueStatusEventDesired(*current.PendingEvent))
			_, _, err = p.UnlinkIssueStatus(ctx, req, "worker")
			require.ErrorIs(t, err, db.ErrIssueSyncAlreadyRunning)
			req.StaleBefore = now.Add(time.Hour)
			_, _, err = p.UnlinkIssueStatus(ctx, req, "worker")
			require.NoError(t, err)
			require.Empty(t, linkPending(t, store, origin.SourceKey))
		})
	}
	return nil
}
