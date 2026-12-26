package federation

import (
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
)

// A direct spoke that rejoins its hub leaves tasks alone that moved to a
// private project in between, and does not publish the edits it made to them
// while it was away.
func TestRejoinLeavesMovedIssuesInPlace(t *testing.T) {
	ctx := t.Context()
	hub, projects := newMoveDeliveryHub(t, "shared-project")
	spoke := newMoveDeliverySpoke(t, hub, projects, "new-actor")
	project := spoke.projects[0]
	known, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: projects[0].ID, Title: "Known to the hub", Body: "shared text", Author: "worker"})
	require.NoError(t, err)
	require.NoError(t, spoke.sync(t, 0))
	_, err = spoke.env.DB.LeaveFederationReplica(ctx, project.ID)
	require.NoError(t, err)

	private, err := spoke.env.DB.CreateProject(ctx, "private-project")
	require.NoError(t, err)
	offline, _, err := spoke.env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Created while away", Author: "new-actor"})
	require.NoError(t, err)
	staying, _, err := spoke.env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Stays shared", Author: "new-actor"})
	require.NoError(t, err)
	body := "private text"
	for _, uid := range []string{known.UID, offline.UID} {
		issue, err := spoke.env.DB.IssueByUID(ctx, uid, db.IncludeDeletedNo)
		require.NoError(t, err)
		_, _, err = spoke.env.DB.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "new-actor", Body: "written just before the move"})
		require.NoError(t, err)
		_, err = spoke.env.DB.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: project.ID, ToProjectID: private.ID, IfMatchRev: issue.Revision, Actor: "new-actor"})
		require.NoError(t, err)
		_, _, _, err = spoke.env.DB.EditIssue(ctx, db.EditIssueParams{IssueID: issue.ID, Body: &body, Actor: "new-actor"})
		require.NoError(t, err)
	}
	// The hub writes a new baseline, so its copy of the task is newer than the move.
	_, _, _, err = hub.DB.EditIssue(ctx, db.EditIssueParams{IssueID: known.ID, Title: new("Renamed on the hub"), Actor: "worker"})
	require.NoError(t, err)
	purged, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: projects[0].ID, Title: "Purged", Author: "worker"})
	require.NoError(t, err)
	_, err = hub.DB.PurgeIssue(ctx, purged.ID, "worker", nil)
	require.NoError(t, err)

	grant, err := hub.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{SpokeInstanceUID: spoke.env.DB.InstanceUID(), ProjectID: &projects[0].ID, Capabilities: "pull,push", Actor: "new-actor"})
	require.NoError(t, err)
	hubBinding, err := hub.DB.FederationBindingByProject(ctx, projects[0].ID)
	require.NoError(t, err)
	var replica api.CreateFederationReplicaResponseBody
	postJSON(t, spoke.env.URL, "/api/v1/federation/replicas", map[string]any{
		"hub_url": hub.URL, "hub_project_id": projects[0].ID, "hub_project_uid": projects[0].UID, "project_name": project.Name,
		"replay_horizon_event_id": hubBinding.ReplayHorizonEventID, "token": grant.Token, "capabilities": "pull,push", "actor": "new-actor", "push_enabled": true,
	}, &replica)
	require.Len(t, replica.MovedIssues, 2)
	require.Equal(t, known.UID, replica.MovedIssues[0].UID)
	require.Equal(t, private.Name, replica.MovedIssues[0].ProjectName)
	require.Equal(t, offline.UID, replica.MovedIssues[1].UID)
	credential := config.FederationCredential{HubURL: hub.URL, HubProjectID: projects[0].ID, Token: grant.Token, Actor: "new-actor", Capabilities: "pull,push"}
	for range 2 {
		binding, err := spoke.env.DB.FederationBindingByProject(ctx, project.ID)
		require.NoError(t, err)
		require.NoError(t, SyncFederationOnce(ctx, spoke.env.DB, binding, credential))
	}

	for _, uid := range []string{known.UID, offline.UID} {
		issue, err := spoke.env.DB.IssueByUID(ctx, uid, db.IncludeDeletedNo)
		require.NoError(t, err)
		require.Equal(t, private.ID, issue.ProjectID, issue.Title)
		require.Equal(t, body, issue.Body)
		comments, err := spoke.env.DB.CommentsByIssue(ctx, issue.ID)
		require.NoError(t, err)
		require.Len(t, comments, 1)
	}
	onHub, err := hub.DB.IssueByUID(ctx, known.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, "shared text", onHub.Body)
	comments, err := hub.DB.CommentsByIssue(ctx, onHub.ID)
	require.NoError(t, err)
	require.Empty(t, comments, "edits made before the move stay on the spoke")
	_, err = hub.DB.IssueByUID(ctx, offline.UID, db.IncludeDeletedYes)
	require.ErrorIs(t, err, db.ErrNotFound)
	_, err = hub.DB.IssueByUID(ctx, staying.UID, db.IncludeDeletedNo)
	require.NoError(t, err, "tasks that stayed are still published")
}
