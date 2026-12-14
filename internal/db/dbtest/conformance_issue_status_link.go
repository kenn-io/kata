package dbtest

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func checkIssueStatusLink(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	f, err := createIssueFixture(ctx, store, "example-project", "Existing issue", "worker", nil)
	require.NoError(t, err)
	b, err := store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{
		ProjectID: f.Project.ID, Provider: "roam-research", SourceKey: "roam-research:notes", RemoteID: "notes",
		DisplayName: "Notes", Config: []byte(`{"status_sync":"outbound"}`), IntervalSeconds: 60,
	})
	require.NoError(t, err)
	links := store.(db.IssueStatusLinkStore)
	now := time.Now().UTC().Truncate(time.Millisecond)
	params := db.IssueStatusLinkParams{
		ProjectID: f.Project.ID, ProjectUID: f.Project.UID, IssueID: f.Issue.ID, IssueUID: f.Issue.UID,
		Actor: "operator", ExternalID: "ab_C-12", StaleBefore: now.Add(-30 * time.Minute),
	}
	m, events, err := links.LinkIssueStatus(ctx, params)
	require.NoError(t, err)
	require.Equal(t, b.SourceKey, m.Source)
	require.Equal(t, params.ExternalID, m.ExternalID)
	require.Len(t, events, 1)
	require.Equal(t, "issue.sync_linked", events[0].Type)
	require.Equal(t, "operator", events[0].Actor)
	require.Equal(t, &f.Issue.UID, events[0].IssueUID)
	require.Contains(t, events[0].Payload, params.ExternalID)
	repeated, events, err := links.LinkIssueStatus(ctx, params)
	require.NoError(t, err)
	require.Equal(t, m.ID, repeated.ID)
	require.Empty(t, events)

	conflict := params
	conflict.ExternalID = "other"
	_, _, err = links.LinkIssueStatus(ctx, conflict)
	require.ErrorIs(t, err, db.ErrImportValidation)
	other, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: f.Project.ID, Title: "Other", Author: "worker"})
	require.NoError(t, err)
	conflict = params
	conflict.IssueID, conflict.IssueUID = other.ID, other.UID
	_, _, err = links.LinkIssueStatus(ctx, conflict)
	require.ErrorIs(t, err, db.ErrImportValidation)
	_, _, err = store.CreateExternalRootBinding(ctx, db.CreateExternalRootBindingParams{
		ProjectID: f.Project.ID, IssueID: other.ID, ConnectorInstance: "notes", ExternalRootKey: "example-root",
		ExternalAccountKey: "example-account", Actor: "worker", ReceiveCommentsAfter: now,
	})
	require.NoError(t, err)
	conflict.ExternalID = "other"
	_, _, err = links.LinkIssueStatus(ctx, conflict)
	require.ErrorIs(t, err, db.ErrExternalRootIssueSyncConflict)

	_, claimed, err := store.ClaimIssueSyncBinding(ctx, b.ID, b.Provider, now, params.StaleBefore)
	require.NoError(t, err)
	require.True(t, claimed)
	guard := db.IssueSyncImportGuard{BindingID: b.ID, Provider: b.Provider, StartedAt: now}
	reader := store.(db.IssueStatusReader)
	read := func() db.IssueStatusMapping {
		v, err := reader.IssueStatusMappingByID(ctx, guard, m.ID)
		require.NoError(t, err)
		return v
	}
	require.Empty(t, read().State.PendingEventUID, "link never queues an initial write")
	_, closeEvent, _, err := store.CloseIssue(ctx, f.Issue.ID, "done", "worker", "Completed task", nil)
	require.NoError(t, err)
	require.Equal(t, closeEvent.UID, read().State.PendingEventUID)
	params.ExternalID = ""
	_, _, err = links.UnlinkIssueStatus(ctx, params)
	require.ErrorIs(t, err, db.ErrIssueSyncAlreadyRunning)
	require.Equal(t, closeEvent.UID, read().State.PendingEventUID)
	_, events, err = store.(db.IssueStatusWriter).ObserveIssueStatus(ctx, db.IssueStatusObservationParams{
		Guard: guard, MappingID: m.ID, ExternalID: m.ExternalID, IssueUID: f.Issue.UID, ServicedEventUID: closeEvent.UID,
		Status: "closed", Observation: db.IssueStatusObservation{Raw: new("DONE"), Version: now},
	})
	require.NoError(t, err)
	require.Empty(t, events)
	require.Empty(t, read().State.PendingEventUID)
	_, _, _, err = store.ReopenIssue(ctx, f.Issue.ID, "worker")
	require.NoError(t, err)
	require.NotEmpty(t, read().State.PendingEventUID)
	require.NoError(t, store.(db.IssuePublicationStore).ReleaseIssuePublication(ctx, db.IssuePublicationGuard{ProjectID: f.Project.ID, BindingID: b.ID, StartedAt: now}))
	unlinked, events, err := links.UnlinkIssueStatus(ctx, params)
	require.NoError(t, err)
	require.Equal(t, m.ID, unlinked.ID)
	require.Len(t, events, 1)
	require.Equal(t, "issue.sync_unlinked", events[0].Type)
	require.Contains(t, events[0].Payload, m.ExternalID)
	_, err = store.ImportMappingBySource(ctx, b.ProjectID, b.SourceKey, "issue", m.ExternalID)
	require.ErrorIs(t, err, db.ErrNotFound)
	_, _, err = links.UnlinkIssueStatus(ctx, params)
	require.ErrorIs(t, err, db.ErrNotFound)
	_, err = store.DisableIssueSyncBinding(ctx, b.ProjectID)
	require.NoError(t, err)
	params.ExternalID = m.ExternalID
	_, _, err = links.LinkIssueStatus(ctx, params)
	require.ErrorIs(t, err, db.ErrIssueSyncNotEnabled)
	spoke, err := createIssueFixture(ctx, store, "spoke-project", "On a spoke", "worker", nil)
	require.NoError(t, err)
	params.ProjectID, params.ProjectUID = spoke.Project.ID, spoke.Project.UID
	params.IssueID, params.IssueUID = spoke.Issue.ID, spoke.Issue.UID
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: spoke.Project.ID, Role: db.FederationRoleSpoke, HubProjectUID: "01ARZ3NDEKTSV4RRFFQ69G5FAW",
		HubProjectID: 42, HubURL: "https://daemon.example", Enabled: true,
	})
	require.NoError(t, err)
	_, _, err = links.LinkIssueStatus(ctx, params)
	require.ErrorIs(t, err, db.ErrIssueSyncFederationBinding)
	return nil
}

func checkIssueStatusLinkOwnership(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	now := time.Now().UTC()
	for _, stage := range []string{"before", "after", "legacy", "move"} {
		t.Run(stage, func(t *testing.T) {
			f, err := createIssueFixture(ctx, store, "project-"+stage, "Existing issue", "worker", nil)
			require.NoError(t, err)
			p := db.UpsertIssueSyncBindingParams{ProjectID: f.Project.ID, Provider: "roam-research", SourceKey: "roam-research:notes", RemoteID: "notes", DisplayName: "Notes", Config: []byte(`{"status_sync":"outbound"}`), IntervalSeconds: 60}
			if stage == "legacy" {
				// An import made before this source was reserved must not grant write access.
				sqlStore := store.(interface {
					ExecContext(context.Context, string, ...any) (sql.Result, error)
				})
				_, err = sqlStore.ExecContext(ctx, `INSERT INTO import_mappings(source,external_id,object_type,project_id,issue_id) VALUES($1,'block','issue',$2,$3)`, p.SourceKey, p.ProjectID, f.Issue.ID)
				require.NoError(t, err)
				_, err = store.UpsertIssueSyncBinding(ctx, p)
				require.ErrorIs(t, err, db.ErrImportValidation)
				return
			}
			if stage == "move" {
				b, err := store.UpsertIssueSyncBinding(ctx, p)
				require.NoError(t, err)
				_, err = createStatusMapping(ctx, store, f, b, "block")
				require.NoError(t, err)
				target, err := store.CreateProject(ctx, "target-project")
				require.NoError(t, err)
				_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: f.Issue.ID, FromProjectID: p.ProjectID, ToProjectID: target.ID, IfMatchRev: f.Issue.Revision, Actor: "worker"})
				require.ErrorIs(t, err, db.ErrImportValidation)
				return
			}
			if stage == "after" {
				_, err = store.UpsertIssueSyncBinding(ctx, p)
				require.NoError(t, err)
			}
			_, _, err = store.ImportBatch(ctx, db.ImportBatchParams{ProjectID: p.ProjectID, Source: p.SourceKey, Actor: "worker", Items: []db.ImportItem{{ExternalID: "block", Title: "Imported", Author: "worker", Status: "open", CreatedAt: now, UpdatedAt: now}}})
			assert.ErrorIs(t, err, db.ErrImportValidation)
			_, err = store.UpsertImportMapping(ctx, db.ImportMappingParams{ProjectID: p.ProjectID, Source: p.SourceKey, ExternalID: "other", ObjectType: "issue", IssueID: &f.Issue.ID})
			assert.ErrorIs(t, err, db.ErrImportValidation)
		})
	}
	return nil
}

// Roam mappings can only be created through an explicit link.
func createStatusMapping(ctx context.Context, store db.Storage, f issueFixture, b db.IssueSyncBinding, externalID string) (db.ImportMapping, error) {
	if b.Provider == "roam-research" {
		mapping, _, err := store.(db.IssueStatusLinkStore).LinkIssueStatus(ctx, db.IssueStatusLinkParams{ProjectID: f.Project.ID, ProjectUID: f.Project.UID, IssueID: f.Issue.ID, IssueUID: f.Issue.UID, Actor: "worker", ExternalID: externalID, StaleBefore: time.Now().Add(-time.Hour)})
		return mapping, err
	}
	return store.UpsertImportMapping(ctx, db.ImportMappingParams{ProjectID: f.Project.ID, Source: b.SourceKey, ExternalID: externalID, ObjectType: "issue", IssueID: &f.Issue.ID})
}
