package dbtest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest/adoption"
)

func olderAdoptionCopy(t *testing.T, hub db.Storage, target db.Project, snapshots []db.Event) (string, int64, []db.RemoteEvent) {
	h := repeatedImportHub{hub: hub, target: target, first: snapshots}
	return h.repeatedImportCopy(t, target, func(_ string, fields map[string]any) {
		repeatedImportShiftUpdatedAt(t, fields, -time.Hour)
	})
}

func checkAdoptionCloses(t *testing.T, source db.Storage, backend Backend) error {
	return adoption.Closes(t, source, backend.Open, backend.pushAdoption, olderAdoptionCopy)
}

func checkAdoptionMovedClose(t *testing.T, source db.Storage, backend Backend) error {
	ctx := t.Context()
	former, err := source.CreateProject(ctx, "former")
	require.NoError(t, err)
	project, err := source.CreateProject(ctx, "current")
	require.NoError(t, err)
	issue, _, err := source.CreateIssue(ctx, db.CreateIssueParams{ProjectID: former.ID, Title: "Moved", Author: "operator"})
	require.NoError(t, err)
	_, err = source.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: former.ID, ToProjectID: project.ID, IfMatchRev: issue.Revision, Actor: "operator"})
	require.NoError(t, err)
	_, _, _, err = source.CloseIssue(ctx, issue.ID, "done", "operator", "Fixed after move", []db.Evidence{{Type: "commit", SHA: "abc1234"}})
	require.NoError(t, err)
	backend.pushAdoption(t, source, project)
	messages, err := source.EffectiveCloseMessages(ctx, project.ID, []string{issue.UID})
	require.NoError(t, err)
	require.Equal(t, "Fixed after move", messages[issue.UID])
	return nil
}

func checkAdoptionSyncedClose(t *testing.T, source db.Storage, backend Backend) error {
	ctx := t.Context()
	project, err := source.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	issue, _, err := source.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Synced", Author: "operator"})
	require.NoError(t, err)
	hub, target, enrollment, _ := backend.pushAdoption(t, source, project)
	_, closeEvent, _, err := source.CloseIssue(ctx, issue.ID, "done", "operator", "Fixed", []db.Evidence{{Type: "commit", SHA: "abc1234"}})
	require.NoError(t, err)
	_, err = hub.IngestFederationEvents(ctx, db.FederationIngestParams{
		ProjectID: target.ID, FederationEnrollmentID: enrollment, SpokeInstanceUID: source.InstanceUID(), BoundActor: "operator",
		Events: []db.FederationIngestEvent{{SourceEventID: closeEvent.ID, Event: portableNativeEvent(*closeEvent)}},
	})
	require.NoError(t, err)
	_, err = source.LeaveFederationReplica(ctx, project.ID)
	require.NoError(t, err)
	_, err = source.AdoptProjectIntoFederation(ctx, db.AdoptProjectIntoFederationParams{
		ProjectID: project.ID, HubURL: "https://daemon.example", HubProjectID: target.ID,
		HubProjectUID: target.UID, HubEventFeatures: db.SupportedEventFeatures, Actor: "operator",
	})
	require.NoError(t, err)
	later, _, err := hub.CreateIssue(ctx, db.CreateIssueParams{ProjectID: target.ID, Title: "After rejoin", Author: "operator"})
	require.NoError(t, err)
	feed, err := hub.EventsAfter(ctx, db.EventsAfterParams{ProjectID: target.ID, Types: []string{"issue.snapshot", "issue.closed", "issue.created"}, Limit: 100})
	require.NoError(t, err)
	var batch []db.RemoteEvent
	for _, event := range feed {
		batch = append(batch, portableNativeEvent(event))
	}
	_, err = source.InsertRemoteEvents(ctx, project.ID, batch)
	require.NoError(t, err)
	require.NoError(t, source.MaterializeFederatedProject(ctx, project.ID))
	got, err := source.IssueByUID(ctx, later.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, later.Title, got.Title)
	return nil
}
