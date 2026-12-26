package federationtest

import (
	"encoding/json/jsontext"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
)

// checkFederatedBaselineClock proves that a baseline a hub writes after an
// unrelated purge keeps the order of edits: a spoke edit made after the hub's
// last change to the issue wins although it arrives later, and one made before
// it loses. An edit at the same clock follows the usual origin order. The hub
// and its replicas agree in every arrival order.
func checkFederatedBaselineClock(t *testing.T, hub db.Storage, backend dbtest.Backend) error {
	ctx := t.Context()
	replicas := [2]db.Storage{backend.Open(t), backend.Open(t)}
	for _, replica := range replicas {
		t.Cleanup(func() { require.NoError(t, replica.Close()) })
	}
	const lowestOrigin, highestOrigin = "00000000000000000000000001", "7ZZZZZZZZZZZZZZZZZZZZZZZZZ"
	for _, tc := range []struct {
		name    string
		origin  string
		counter int64 // the spoke edit's distance from the hub's last change
		title   string
	}{
		// A spoke whose own clock is behind dates its next edit one step later.
		{name: "next-step-low-origin", origin: lowestOrigin, counter: 1, title: "spoke title"},
		{name: "next-step-high-origin", origin: highestOrigin, counter: 1, title: "spoke title"},
		{name: "older-spoke-edit", origin: highestOrigin, counter: -1, title: "hub title"},
		{name: "same-clock-low-origin", origin: lowestOrigin, title: "hub title"},
		{name: "same-clock-high-origin", origin: highestOrigin, title: "spoke title"},
	} {
		project, err := hub.CreateProject(ctx, tc.name)
		require.NoError(t, err)
		issue, _, err := hub.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "first title", Author: "worker"})
		require.NoError(t, err)
		purged, _, err := hub.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "purged issue", Author: "worker"})
		require.NoError(t, err)
		_, err = hub.EnableProjectFederation(ctx, project.ID, "worker")
		require.NoError(t, err)

		hubTitle := "hub title"
		_, edit, _, err := hub.EditIssue(ctx, db.EditIssueParams{IssueID: issue.ID, Title: &hubTitle, Actor: "worker"})
		require.NoError(t, err)
		require.NotNil(t, edit)
		// The purge also deletes the issue's newest change, its link to the
		// purged issue. A comment changes no value a spoke can edit.
		_, _, err = hub.CreateLinkAndEvent(ctx,
			db.CreateLinkParams{FromIssueID: issue.ID, ToIssueID: purged.ID, Type: "related", Author: "worker"},
			db.LinkEventParams{EventType: "issue.linked", EventIssueID: issue.ID, FromShortID: issue.ShortID, FromUID: issue.UID, ToShortID: purged.ShortID, ToUID: purged.UID, Actor: "worker"})
		require.NoError(t, err)
		_, _, err = hub.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "worker", Body: "hub comment"})
		require.NoError(t, err)
		_, err = hub.PurgeIssue(ctx, purged.ID, "worker", nil)
		require.NoError(t, err)
		binding, refreshed, err := hub.RefreshProjectFederationBaseline(ctx, project.ID, "worker")
		require.NoError(t, err)
		require.True(t, refreshed)
		stored, err := hub.EventsAfter(ctx, db.EventsAfterParams{ProjectID: project.ID, AfterID: binding.ReplayHorizonEventID - 1, Limit: 100})
		require.NoError(t, err)
		var baseline []db.RemoteEvent
		for _, event := range stored {
			baseline = append(baseline, dbtest.RemoteEventFromStored(event))
		}

		spokeEdit := dbtest.NewRemoteEvent(t, project, &issue.UID, "issue.updated", "worker", tc.origin, edit.HLCPhysicalMS, jsontext.Value(`{"title":"spoke title"}`))
		spokeEdit.HLCCounter = edit.HLCCounter + tc.counter
		if spokeEdit.HLCCounter < 0 {
			spokeEdit.HLCPhysicalMS, spokeEdit.HLCCounter = edit.HLCPhysicalMS-1, 0
		}
		spokeEdit.ContentHash = dbtest.RemoteEventHash(t, spokeEdit)

		_, err = hub.InsertRemoteEvents(ctx, project.ID, []db.RemoteEvent{spokeEdit})
		require.NoError(t, err)
		require.NoError(t, hub.MaterializeFederatedProject(ctx, project.ID))
		got, err := hub.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		require.Equal(t, tc.title, got.Title, "%s: hub", tc.name)

		for i, events := range [][]db.RemoteEvent{
			append([]db.RemoteEvent{spokeEdit}, baseline...),
			append(append([]db.RemoteEvent{}, baseline...), spokeEdit),
		} {
			replica := replicas[i]
			local, err := replica.CreateProjectWithUID(ctx, project.Name, project.UID)
			require.NoError(t, err)
			_, err = replica.UpsertFederationBinding(ctx, db.FederationBinding{
				ProjectID: local.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
				HubProjectID: project.ID, HubProjectUID: project.UID, Actor: "worker", Enabled: true,
			})
			require.NoError(t, err)
			_, err = replica.InsertRemoteEvents(ctx, local.ID, events)
			require.NoError(t, err)
			require.NoError(t, replica.MaterializeFederatedProject(ctx, local.ID))
			got, err := replica.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			require.Equal(t, tc.title, got.Title, "%s: replica %d", tc.name, i)
		}
	}
	return nil
}
