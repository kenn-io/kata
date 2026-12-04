package federation

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	clientpkg "go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
)

func TestSyncFederationRestoredHubAfterOtherSpokeRepush(t *testing.T) {
	ctx := t.Context()
	hub, projects := newMoveDeliveryHub(t, "hub-project")
	project := projects[0]
	receiver := newMoveDeliverySpoke(t, hub, projects)
	sender := newMoveDeliverySpoke(t, hub, projects)
	issue, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Shared", Author: "worker"})
	require.NoError(t, err)
	require.NoError(t, receiver.sync(t, 0))
	require.NoError(t, sender.sync(t, 0))
	records, err := dbtest.CollectImportRecords(ctx, hub.DB, db.ExportFilter{IncludeDeleted: true})
	require.NoError(t, err)
	_, _, err = hub.DB.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Body: "Old hub comment", Author: "worker"})
	require.NoError(t, err)
	senderIssue, err := sender.env.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	_, event, err := sender.env.DB.CreateComment(ctx, db.CreateCommentParams{IssueID: senderIssue.ID, Body: "Sender comment", Author: "worker"})
	require.NoError(t, err)
	require.NoError(t, sender.sync(t, 0))
	require.NoError(t, receiver.sync(t, 0))
	before, err := receiver.env.DB.FederationBindingByProject(ctx, receiver.projects[0].ID)
	require.NoError(t, err)
	require.Equal(t, event.UID, before.PullCursorEventUID)
	require.NoError(t, hub.DB.ImportReplay(ctx, records, db.ImportOptions{}))
	_, skipped, err := hub.DB.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Body: "Skipped hub comment", Author: "worker"})
	require.NoError(t, err)
	require.Less(t, skipped.ID, before.PullCursorEventID)
	client, err := NewClient(ctx, hub.URL, sender.credentials[project.UID].Token, clientpkg.Opts{})
	require.NoError(t, err)
	_, err = client.IngestProjectEvents(ctx, project.ID, []api.FederationIngestEventEnvelope{federationIngestEnvelope(event)})
	require.NoError(t, err)
	repushed, err := hub.DB.EventsByUIDs(ctx, project.ID, []string{event.UID})
	require.NoError(t, err)
	require.Len(t, repushed, 1)
	require.Equal(t, before.PullCursorEventID, repushed[0].ID)
	_, later, err := hub.DB.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Body: "Later hub comment", Author: "worker"})
	require.NoError(t, err)
	require.Greater(t, later.ID, before.PullCursorEventID)
	syncErr := receiver.sync(t, 0)
	receiverIssue, err := receiver.env.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	comments, err := receiver.env.DB.CommentsByIssue(ctx, receiverIssue.ID)
	require.NoError(t, err)
	require.False(t, slices.ContainsFunc(comments, func(c db.Comment) bool { return c.Body == "Skipped hub comment" }))
	if syncErr == nil {
		require.True(t, slices.ContainsFunc(comments, func(c db.Comment) bool { return c.Body == "Later hub comment" }))
	}
	require.ErrorContains(t, syncErr, "hub history this spoke already read has been replaced")
}

func TestSyncFederationRestoredHub(t *testing.T) {
	testSyncFederationRestoredHub(t, false, false)
}

func TestSyncFederationRestoredHubAfterNewWrites(t *testing.T) {
	testSyncFederationRestoredHub(t, true, false)
}

func TestSyncFederationRestoredHubAfterNewWritesWithGap(t *testing.T) {
	testSyncFederationRestoredHub(t, true, true)
}

func testSyncFederationRestoredHub(t *testing.T, pastCursor, gap bool) {
	ctx := t.Context()
	hub, projects := newMoveDeliveryHub(t, "hub-project")
	store := hub.DB
	project := projects[0]
	spoke := newMoveDeliverySpoke(t, hub, projects)
	localProject := spoke.projects[0]
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Shared", Author: "worker"})
	require.NoError(t, err)
	require.NoError(t, spoke.sync(t, 0))
	records, err := dbtest.CollectImportRecords(ctx, store, db.ExportFilter{IncludeDeleted: true})
	require.NoError(t, err)
	lost, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Lost after restore", Author: "worker"})
	require.NoError(t, err)
	for range 2 {
		_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Body: "Before restore", Author: "worker"})
		require.NoError(t, err)
	}
	require.NoError(t, spoke.sync(t, 0))
	before := requireFederationSyncStatus(t, spoke.env.DB, localProject.ID)
	beforeBinding, err := spoke.env.DB.FederationBindingByProject(ctx, localProject.ID)
	require.NoError(t, err)
	require.NoError(t, store.ImportReplay(ctx, records, db.ImportOptions{}))
	_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Body: "After restore", Author: "worker"})
	require.NoError(t, err)
	expectedError := db.ErrFederationCursorAhead.Error()
	if pastCursor {
		for range 4 {
			_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Body: "New write", Author: "worker"})
			require.NoError(t, err)
		}
		if gap {
			_, err = store.ExecContext(ctx, `DELETE FROM events WHERE id=$1`, beforeBinding.PullCursorEventID)
			require.NoError(t, err)
		}
		expectedError = "hub history this spoke already read has been replaced"
	}
	err = spoke.sync(t, 0)
	require.ErrorContains(t, err, expectedError)
	after := requireFederationSyncStatus(t, spoke.env.DB, localProject.ID)
	afterBinding, err := spoke.env.DB.FederationBindingByProject(ctx, localProject.ID)
	require.NoError(t, err)
	require.Equal(t, beforeBinding.PullCursorEventID, afterBinding.PullCursorEventID)
	require.Equal(t, before.LastPullSuccessAt, after.LastPullSuccessAt)
	require.NotNil(t, after.LastError)
	require.Contains(t, *after.LastError, expectedError)
	require.ErrorContains(t, spoke.sync(t, 0), expectedError)
	require.Equal(t, before.LastPullSuccessAt, requireFederationSyncStatus(t, spoke.env.DB, localProject.ID).LastPullSuccessAt)
	afterBinding, err = spoke.env.DB.FederationBindingByProject(ctx, localProject.ID)
	require.NoError(t, err)
	require.Equal(t, beforeBinding.PullCursorEventID, afterBinding.PullCursorEventID)
	lostOnSpoke, err := spoke.env.DB.IssueByUID(ctx, lost.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	_, _, err = spoke.env.DB.CreateComment(ctx, db.CreateCommentParams{IssueID: lostOnSpoke.ID, Body: "Pending comment", Author: "worker"})
	require.NoError(t, err)
	_, err = spoke.env.DB.LeaveFederationReplica(ctx, localProject.ID)
	require.NoError(t, err)
	grant, err := store.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{SpokeInstanceUID: spoke.env.DB.InstanceUID(), ProjectID: &project.ID, Capabilities: "pull,push", Actor: "new-actor"})
	require.NoError(t, err)
	binding, err := store.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	var replica api.CreateFederationReplicaResponseBody
	postJSON(t, spoke.env.URL, "/api/v1/federation/replicas", map[string]any{"hub_url": hub.URL, "hub_project_id": project.ID, "hub_project_uid": project.UID, "project_name": localProject.Name, "replay_horizon_event_id": binding.ReplayHorizonEventID, "token": grant.Token, "capabilities": "pull,push", "actor": "new-actor", "push_enabled": true}, &replica)
	spoke.credentials[project.UID] = config.FederationCredential{HubURL: hub.URL, HubProjectID: project.ID, Token: grant.Token, Actor: "new-actor", Capabilities: "pull,push"}
	require.ErrorContains(t, spoke.sync(t, 0), "references unknown issue")
	spokeIssue, err := spoke.env.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	comments, err := spoke.env.DB.CommentsByIssue(ctx, spokeIssue.ID)
	require.NoError(t, err)
	require.True(t, slices.ContainsFunc(comments, func(c db.Comment) bool { return c.Body == "After restore" }))
	lostOnSpoke, err = spoke.env.DB.IssueByUID(ctx, lost.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	comments, err = spoke.env.DB.CommentsByIssue(ctx, lostOnSpoke.ID)
	require.NoError(t, err)
	require.True(t, slices.ContainsFunc(comments, func(c db.Comment) bool { return c.Body == "Pending comment" }))
}
