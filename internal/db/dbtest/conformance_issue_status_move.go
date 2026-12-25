package dbtest

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
)

// A moved issue leaves its close/reopen events in the source project, so the
// mapping must not keep a pending event or observation from the old binding.
func checkIssueStatusMove(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	sqlStore := store.(interface {
		QueryRowContext(context.Context, string, ...any) *sql.Row
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	})
	t.Run("hub refuses pushed move", func(t *testing.T) {
		source, target, issue, event := FederatedRehomeFixture(t, store, "synced")
		binding, err := store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: source.ID, Provider: "notion", SourceKey: "notion:hub", RemoteID: "hub", DisplayName: "Hub tasks", Config: jsontext.Value(`{"status_sync":"two-way"}`), IntervalSeconds: 60})
		require.NoError(t, err)
		mapping, err := store.UpsertImportMapping(ctx, db.ImportMappingParams{ProjectID: source.ID, Source: binding.SourceKey, ExternalID: "page-1", ObjectType: "issue", IssueID: &issue.ID})
		require.NoError(t, err)
		closed, _, _, err := store.CloseIssueWithEvents(ctx, issue.ID, "done", "worker", "Completed task", nil)
		require.NoError(t, err)
		readPending := func() string {
			var pending string
			require.NoError(t, sqlStore.QueryRowContext(ctx, `SELECT pending_event_uid FROM import_mappings WHERE id=$1 AND project_id=$2 AND issue_id=$3`, mapping.ID, source.ID, issue.ID).Scan(&pending))
			return pending
		}
		pending := readPending()
		require.NotEmpty(t, pending)
		_, err = store.IngestFederationEvents(ctx, db.FederationIngestParams{ProjectID: target.ID, SpokeInstanceUID: event.OriginInstanceUID, BoundActor: "worker", EventFeatures: feddb.SupportedEventFeatures, Events: []db.FederationIngestEvent{{SourceEventID: 1, Event: event}}})
		require.ErrorIs(t, err, db.ErrFederationIngestValidation)
		require.ErrorAs(t, err, new(*db.IssueMoveSyncError))
		retained, err := store.IssueByID(ctx, issue.ID)
		require.NoError(t, err)
		require.Equal(t, closed, retained)
		require.Equal(t, pending, readPending())
	})
	t.Run("spoke with disabled sync accepts hub move", func(t *testing.T) {
		source, target, issue, event := FederatedRehomeFixture(t, store, "disabled-sync")
		binding, err := store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: source.ID, Provider: "notion", SourceKey: "notion:old", RemoteID: "old", DisplayName: "Old tasks", Config: jsontext.Value(`{}`), IntervalSeconds: 60})
		require.NoError(t, err)
		_, err = store.UpsertImportMapping(ctx, db.ImportMappingParams{ProjectID: source.ID, Source: binding.SourceKey, ExternalID: "old-page", ObjectType: "issue", IssueID: &issue.ID})
		require.NoError(t, err)
		_, err = store.DisableIssueSyncBindingByID(ctx, binding.ID)
		require.NoError(t, err)
		PrepareRehomePull(t, store, source, target, "pull")
		ReplayFederatedRehome(t, store, target, event, "pull")
		moved, err := store.IssueByID(ctx, issue.ID)
		require.NoError(t, err)
		require.Equal(t, target.ID, moved.ProjectID)
	})

	fixture, err := CreateIssueFixture(ctx, store, "example-source-project", "Mapped task", "worker", nil)
	require.NoError(t, err)
	target, err := store.CreateProject(ctx, "example-target-project")
	require.NoError(t, err)
	// A binding that does not track the issue neither hides the one that does
	// nor blocks the move once that one is gone.
	_, err = store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: fixture.Project.ID, Provider: "github", SourceKey: "github:example-source", RemoteID: "example-source", DisplayName: "Example repository", Config: jsontext.Value(`{}`), IntervalSeconds: 60})
	require.NoError(t, err)
	binding, err := store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: fixture.Project.ID, Provider: "notion", SourceKey: "notion:example-source", RemoteID: "example-source", DisplayName: "Example tasks", Config: jsontext.Value(`{"status_sync":"two-way"}`), IntervalSeconds: 60})
	require.NoError(t, err)
	mapping, err := store.UpsertImportMapping(ctx, db.ImportMappingParams{ProjectID: fixture.Project.ID, Source: binding.SourceKey, ExternalID: "page-1", ObjectType: "issue", IssueID: &fixture.Issue.ID})
	require.NoError(t, err)
	_, err = sqlStore.ExecContext(ctx, `UPDATE import_mappings SET observed_status=$1, observed_status_at=$2, remote_locator=$3 WHERE id=$4`, "status-option", "2026-09-29T12:00:00Z", "remote-17", mapping.ID)
	require.NoError(t, err)
	closed, _, changed, err := store.CloseIssueWithEvents(ctx, fixture.Issue.ID, "done", "worker", "Completed task", nil)
	require.NoError(t, err)
	require.True(t, changed)

	move := db.MoveIssueProjectIn{IssueID: fixture.Issue.ID, FromProjectID: fixture.Project.ID, ToProjectID: target.ID, IfMatchRev: closed.Revision, Actor: "mover"}
	_, err = store.MoveIssueProject(ctx, move)
	require.EqualError(t, err, "cannot move issue: it is synced with Example tasks (notion:example-source) through its current project; after a move, that sync would lose track of it and could import a second copy")

	// Without a binding, the mapping can move but its sync state must stay behind.
	_, err = sqlStore.ExecContext(ctx, `DELETE FROM issue_sync_bindings WHERE id=$1`, binding.ID)
	require.NoError(t, err)
	_, err = store.MoveIssueProject(ctx, move)
	require.NoError(t, err)

	var raw, observedAt, pending, locator *string
	require.NoError(t, sqlStore.QueryRowContext(ctx, `SELECT observed_status, CAST(observed_status_at AS TEXT), pending_event_uid, remote_locator FROM import_mappings WHERE id=$1`, mapping.ID).Scan(&raw, &observedAt, &pending, &locator))
	require.Nil(t, raw, "a moved mapping drops the old binding's observation")
	require.Nil(t, observedAt)
	require.Nil(t, pending, "a moved mapping drops intent whose event stays in the source project")
	require.Nil(t, locator)

	var records []db.ImportRecord
	for record, err := range store.ExportProjects(ctx, db.ExportFilter{}) {
		require.NoError(t, err)
		records = append(records, &record)
	}
	for record, err := range store.ExportIssues(ctx, db.ExportFilter{}) {
		require.NoError(t, err)
		records = append(records, &record)
	}
	for record, err := range store.ExportEvents(ctx, db.ExportFilter{}) {
		require.NoError(t, err)
		records = append(records, &record)
	}
	for record, err := range store.ExportImportMappings(ctx, db.ExportFilter{}) {
		require.NoError(t, err)
		records = append(records, &record)
	}
	require.NoError(t, db.ValidateImportRecords(records), "export after a move must remain restorable")
	return nil
}
