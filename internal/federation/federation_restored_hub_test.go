package federation

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
)

func TestRejoinRestoresAcceptedComment(t *testing.T) {
	ctx := t.Context()
	hub, projects := newMoveDeliveryHub(t, "hub-project")
	spoke := newMoveDeliverySpoke(t, hub, projects)
	issue, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: projects[0].ID, Title: "Shared", Author: "worker"})
	require.NoError(t, err)
	require.NoError(t, spoke.sync(t, 0))
	records, err := dbtest.CollectImportRecords(ctx, hub.DB, db.ExportFilter{IncludeDeleted: true})
	require.NoError(t, err)
	local, err := spoke.env.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	comment, _, err := spoke.env.DB.CreateComment(ctx, db.CreateCommentParams{IssueID: local.ID, Body: "Lost in restore", Author: "worker"})
	require.NoError(t, err)
	require.NoError(t, spoke.sync(t, 0))
	require.NoError(t, hub.DB.ImportReplay(ctx, records, db.ImportOptions{}))
	_, _, err = hub.DB.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Body: "After restore", Author: "worker"})
	require.NoError(t, err)
	_, err = spoke.env.DB.LeaveFederationReplica(ctx, spoke.projects[0].ID)
	require.NoError(t, err)
	grant, err := hub.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{SpokeInstanceUID: spoke.env.DB.InstanceUID(), ProjectID: &projects[0].ID, Capabilities: "pull,push", Actor: "worker"})
	require.NoError(t, err)
	binding, err := hub.DB.FederationBindingByProject(ctx, projects[0].ID)
	require.NoError(t, err)
	var replica api.CreateFederationReplicaResponseBody
	postJSON(t, spoke.env.URL, "/api/v1/federation/replicas", map[string]any{"hub_url": hub.URL, "hub_project_id": projects[0].ID, "hub_project_uid": projects[0].UID, "project_name": spoke.projects[0].Name, "replay_horizon_event_id": binding.ReplayHorizonEventID, "token": grant.Token, "capabilities": "pull,push", "actor": "worker", "push_enabled": true}, &replica)
	spoke.credentials[projects[0].UID] = config.FederationCredential{HubURL: hub.URL, HubProjectID: projects[0].ID, Token: grant.Token, Actor: "worker", Capabilities: "pull,push"}
	require.NoError(t, spoke.sync(t, 0))
	comments, err := hub.DB.CommentsByIssue(ctx, issue.ID)
	require.NoError(t, err)
	require.Len(t, comments, 2)
	require.True(t, slices.ContainsFunc(comments, func(c db.Comment) bool {
		return c.UID == comment.UID && c.Author == comment.Author && c.CreatedAt.Equal(comment.CreatedAt)
	}))
	require.True(t, slices.ContainsFunc(comments, func(c db.Comment) bool { return c.Body == "After restore" }))
}

func TestRejoinRestoresLostIssueAndComment(t *testing.T) {
	ctx := t.Context()
	hub, projects := newMoveDeliveryHub(t, "hub-project")
	spoke := newMoveDeliverySpoke(t, hub, projects, "new-actor")
	records, err := dbtest.CollectImportRecords(ctx, hub.DB, db.ExportFilter{IncludeDeleted: true})
	require.NoError(t, err)
	issue, _, err := spoke.env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: spoke.projects[0].ID, Title: "Lost task", Author: "new-actor"})
	require.NoError(t, err)
	comment, _, err := spoke.env.DB.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Body: "Lost comment", Author: "new-actor"})
	require.NoError(t, err)
	require.NoError(t, spoke.sync(t, 0))
	require.NoError(t, hub.DB.ImportReplay(ctx, records, db.ImportOptions{}))
	_, err = spoke.env.DB.LeaveFederationReplica(ctx, spoke.projects[0].ID)
	require.NoError(t, err)
	token := rejoinNewActor(t, hub, projects[0], spoke.env, spoke.projects[0])
	spoke.credentials[projects[0].UID] = config.FederationCredential{HubURL: hub.URL, HubProjectID: projects[0].ID, Token: token, Actor: "new-actor", Capabilities: "pull,push"}
	require.NoError(t, spoke.sync(t, 0))
	restored, err := hub.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	comments, err := hub.DB.CommentsByIssue(ctx, restored.ID)
	require.NoError(t, err)
	require.Len(t, comments, 1)
	require.Equal(t, comment.UID, comments[0].UID)
}

func TestRejoinDoesNotRestorePurgedIssue(t *testing.T) {
	ctx := t.Context()
	hub, projects := newMoveDeliveryHub(t, "hub-project")
	spoke := newMoveDeliverySpoke(t, hub, projects, "new-actor")
	issue, _, err := spoke.env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: spoke.projects[0].ID, Title: "Purged task", Author: "new-actor"})
	require.NoError(t, err)
	require.NoError(t, spoke.sync(t, 0))
	_, err = spoke.env.DB.LeaveFederationReplica(ctx, spoke.projects[0].ID)
	require.NoError(t, err)
	hubIssue, err := hub.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	_, err = hub.DB.PurgeIssue(ctx, hubIssue.ID, "new-actor", nil)
	require.NoError(t, err)
	token := rejoinNewActor(t, hub, projects[0], spoke.env, spoke.projects[0])
	spoke.credentials[projects[0].UID] = config.FederationCredential{HubURL: hub.URL, HubProjectID: projects[0].ID, Token: token, Actor: "new-actor", Capabilities: "pull,push"}
	require.NoError(t, spoke.sync(t, 0))
	_, err = hub.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedYes)
	require.ErrorIs(t, err, db.ErrNotFound)
}

func TestSyncFederationRestoredHub(t *testing.T) {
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
	require.NoError(t, store.ImportReplay(ctx, records, db.ImportOptions{}))
	_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Body: "After restore", Author: "worker"})
	require.NoError(t, err)
	err = spoke.sync(t, 0)
	require.ErrorContains(t, err, db.ErrFederationCursorAhead.Error())
	after := requireFederationSyncStatus(t, spoke.env.DB, localProject.ID)
	require.Equal(t, before.LastPullSuccessAt, after.LastPullSuccessAt)
	require.NotNil(t, after.LastError)
	require.Contains(t, *after.LastError, db.ErrFederationCursorAhead.Error())
	require.ErrorContains(t, spoke.sync(t, 0), db.ErrFederationCursorAhead.Error())
	require.Equal(t, before.LastPullSuccessAt, requireFederationSyncStatus(t, spoke.env.DB, localProject.ID).LastPullSuccessAt)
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
	later, _, err := spoke.env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: localProject.ID, Title: "Later", Author: "new-actor"})
	require.NoError(t, err)
	require.NoError(t, spoke.sync(t, 0))
	_, err = hub.DB.IssueByUID(ctx, later.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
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
