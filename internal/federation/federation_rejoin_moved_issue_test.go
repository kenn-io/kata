package federation

import (
	"fmt"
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

// A private task can pass through a second disconnected project on its way to
// its final one. The second project then rejoins and syncs as if the task had
// never been there, whether or not the final project is shared in between.
func TestRejoinSyncsProjectThatPrivateIssuePassedThrough(t *testing.T) {
	for _, shareFinal := range []bool{false, true} {
		t.Run(fmt.Sprintf("final_shared=%t", shareFinal), func(t *testing.T) {
			ctx := t.Context()
			hub, projects := newMoveDeliveryHub(t, "home-project", "transit-project")
			spoke := newMoveDeliverySpoke(t, hub, projects)
			store, transit := spoke.env.DB, spoke.projects[1]
			known, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: projects[0].ID, Title: "Known to the first hub project", Author: "worker"})
			require.NoError(t, err)
			for i, project := range spoke.projects {
				require.NoError(t, spoke.sync(t, i))
				_, err = store.LeaveFederationReplica(ctx, project.ID)
				require.NoError(t, err)
			}
			final, err := store.CreateProject(ctx, "final-project")
			require.NoError(t, err)
			for _, move := range [][2]int64{{spoke.projects[0].ID, transit.ID}, {transit.ID, final.ID}} {
				issue, err := store.IssueByUID(ctx, known.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: move[0], ToProjectID: move[1], IfMatchRev: issue.Revision, Actor: "worker"})
				require.NoError(t, err)
			}
			if shareFinal {
				_, err = store.EnableProjectFederation(ctx, final.ID, "worker")
				require.NoError(t, err)
			}

			hubBinding, err := hub.DB.FederationBindingByProject(ctx, projects[1].ID)
			require.NoError(t, err)
			credential := spoke.credentials[transit.UID]
			var replica api.CreateFederationReplicaResponseBody
			postJSON(t, spoke.env.URL, "/api/v1/federation/replicas", map[string]any{
				"hub_url": hub.URL, "hub_project_id": projects[1].ID, "hub_project_uid": projects[1].UID, "project_name": transit.Name,
				"replay_horizon_event_id": hubBinding.ReplayHorizonEventID, "token": credential.Token, "capabilities": "pull,push", "actor": "worker", "push_enabled": true,
			}, &replica)
			require.Empty(t, replica.MovedIssues)
			later, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: transit.ID, Title: "Created after rejoining", Author: "worker"})
			require.NoError(t, err)
			require.NoError(t, spoke.sync(t, 1))

			_, err = hub.DB.IssueByUID(ctx, later.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			onHub, err := hub.DB.IssueByUID(ctx, known.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			require.Equal(t, projects[0].ID, onHub.ProjectID)
			held, err := store.IssueByUID(ctx, known.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			require.Equal(t, final.ID, held.ProjectID)
		})
	}
}

// A hub accepts a spoke-pushed move between two hub projects even when the
// issue originally entered the source project through a local move before
// federation was enabled.
func TestHubAcceptsSpokeMoveAfterEarlierLocalMove(t *testing.T) {
	ctx := t.Context()
	hub, _ := newMoveDeliveryHub(t)
	localSrc, err := hub.DB.CreateProject(ctx, "hub-local-origin")
	require.NoError(t, err)
	hubSrc, err := hub.DB.CreateProject(ctx, "hub-src")
	require.NoError(t, err)
	hubDst, err := hub.DB.CreateProject(ctx, "hub-dst")
	require.NoError(t, err)
	issue, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: localSrc.ID, Title: "moved before enable", Author: "worker"})
	require.NoError(t, err)
	moved, err := hub.DB.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID: issue.ID, FromProjectID: localSrc.ID, ToProjectID: hubSrc.ID, IfMatchRev: issue.Revision, Actor: "worker",
	})
	require.NoError(t, err)
	_, err = hub.DB.EnableProjectFederation(ctx, hubSrc.ID, "worker")
	require.NoError(t, err)
	_, err = hub.DB.EnableProjectFederation(ctx, hubDst.ID, "worker")
	require.NoError(t, err)

	spoke := newMoveDeliverySpoke(t, hub, []db.Project{hubSrc, hubDst})
	require.NoError(t, spoke.sync(t, 0))
	require.NoError(t, spoke.sync(t, 1))
	spokeIssue, err := spoke.env.DB.IssueByUID(ctx, moved.Issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	spoke.move(t, spokeIssue, 0, 1)
	require.NoError(t, spoke.sync(t, 1))

	onHub, err := hub.DB.IssueByUID(ctx, moved.Issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, hubDst.ID, onHub.ProjectID)
}

// Returning an issue locally from a private project and rejoining must sync
// cleanly without requesting nonexistent source credentials or stalling future
// pushes.
func TestRejoinReturnedIssueSyncsWithoutStalling(t *testing.T) {
	ctx := t.Context()
	hub, projects := newMoveDeliveryHub(t, "shared-return")
	spoke := newMoveDeliverySpoke(t, hub, projects, "new-actor")
	project := spoke.projects[0]
	known, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: projects[0].ID, Title: "known to the hub", Body: "hub text", Author: "worker"})
	require.NoError(t, err)
	require.NoError(t, spoke.sync(t, 0))

	private, err := spoke.env.DB.CreateProject(ctx, "private-return")
	require.NoError(t, err)
	_, err = spoke.env.DB.LeaveFederationReplica(ctx, project.ID)
	require.NoError(t, err)

	offline, _, err := spoke.env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "away then back", Author: "new-actor"})
	require.NoError(t, err)
	knownLocal, err := spoke.env.DB.IssueByUID(ctx, known.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	knownAway, err := spoke.env.DB.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID: knownLocal.ID, FromProjectID: project.ID, ToProjectID: private.ID, IfMatchRev: knownLocal.Revision, Actor: "new-actor",
	})
	require.NoError(t, err)
	privateBody := "edited while private"
	_, _, _, err = spoke.env.DB.EditIssue(ctx, db.EditIssueParams{IssueID: knownLocal.ID, Body: &privateBody, Actor: "new-actor"})
	require.NoError(t, err)
	_, _, err = spoke.env.DB.CreateComment(ctx, db.CreateCommentParams{IssueID: knownLocal.ID, Author: "new-actor", Body: "private note"})
	require.NoError(t, err)
	_, _, err = spoke.env.DB.CreateComment(ctx, db.CreateCommentParams{IssueID: offline.ID, Author: "new-actor", Body: "early note"})
	require.NoError(t, err)
	movedAway, err := spoke.env.DB.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID: offline.ID, FromProjectID: project.ID, ToProjectID: private.ID, IfMatchRev: offline.Revision, Actor: "new-actor",
	})
	require.NoError(t, err)

	rejoin := func() {
		t.Helper()
		_, err := spoke.env.DB.UpsertFederationBinding(ctx, db.FederationBinding{
			ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: hub.URL,
			HubProjectID: projects[0].ID, HubProjectUID: projects[0].UID,
			Actor: "new-actor", Enabled: true, PushEnabled: true,
		})
		require.NoError(t, err)
	}

	// The hub's new baseline carries a copy that is newer than the private edits.
	_, _, _, err = hub.DB.EditIssue(ctx, db.EditIssueParams{IssueID: known.ID, Title: new("renamed on the hub"), Actor: "worker"})
	require.NoError(t, err)
	_, _, err = hub.DB.RefreshProjectFederationBaseline(ctx, projects[0].ID, "worker")
	require.NoError(t, err)
	rejoin()
	unrelated, _, err := spoke.env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "stays shared", Author: "new-actor"})
	require.NoError(t, err)
	require.NoError(t, spoke.sync(t, 0))
	_, err = hub.DB.IssueByUID(ctx, unrelated.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	_, err = hub.DB.IssueByUID(ctx, offline.UID, db.IncludeDeletedYes)
	require.ErrorIs(t, err, db.ErrNotFound)

	_, err = spoke.env.DB.LeaveFederationReplica(ctx, project.ID)
	require.NoError(t, err)
	returned, err := spoke.env.DB.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID: movedAway.Issue.ID, FromProjectID: private.ID, ToProjectID: project.ID, IfMatchRev: movedAway.Issue.Revision, Actor: "new-actor",
	})
	require.NoError(t, err)
	knownCurrent, err := spoke.env.DB.IssueByUID(ctx, known.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, privateBody, knownCurrent.Body)
	require.Equal(t, knownAway.Issue.ProjectID, knownCurrent.ProjectID)
	_, err = spoke.env.DB.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID: knownCurrent.ID, FromProjectID: private.ID, ToProjectID: project.ID, IfMatchRev: knownCurrent.Revision, Actor: "new-actor",
	})
	require.NoError(t, err)
	body := "edited after returning"
	_, _, _, err = spoke.env.DB.EditIssue(ctx, db.EditIssueParams{IssueID: returned.Issue.ID, Body: &body, Actor: "new-actor"})
	require.NoError(t, err)

	rejoin()
	require.NoError(t, spoke.sync(t, 0))
	onHub, err := hub.DB.IssueByUID(ctx, offline.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, projects[0].ID, onHub.ProjectID)
	require.Equal(t, body, onHub.Body)
	comments, err := hub.DB.CommentsByIssue(ctx, onHub.ID)
	require.NoError(t, err)
	require.Len(t, comments, 1)
	require.Equal(t, "early note", comments[0].Body)

	for name, side := range map[string]db.Storage{"hub": hub.DB, "spoke": spoke.env.DB} {
		merged, err := side.IssueByUID(ctx, known.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		require.Equal(t, privateBody, merged.Body, name+": what the user wrote while the task was private is published")
		require.Equal(t, "renamed on the hub", merged.Title, name+": a field the user left alone keeps the hub's value")
		comments, err := side.CommentsByIssue(ctx, merged.ID)
		require.NoError(t, err)
		require.Len(t, comments, 1)
	}

	followup, _, err := spoke.env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "after return", Author: "new-actor"})
	require.NoError(t, err)
	require.NoError(t, spoke.sync(t, 0))
	_, err = hub.DB.IssueByUID(ctx, followup.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
}

// A task that its hub purged while it was private cannot return. The hub would
// refuse edits to a task it no longer knows and stop the project's uploads.
func TestRejoinRefusesReturnOfPurgedIssue(t *testing.T) {
	ctx := t.Context()
	hub, projects := newMoveDeliveryHub(t, "shared-purge")
	spoke := newMoveDeliverySpoke(t, hub, projects, "new-actor")
	project := spoke.projects[0]
	require.NoError(t, spoke.sync(t, 0))
	issue, _, err := spoke.env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "purged on the hub", Author: "new-actor"})
	require.NoError(t, err)
	require.NoError(t, spoke.sync(t, 0))
	require.NoError(t, spoke.sync(t, 0))
	private, err := spoke.env.DB.CreateProject(ctx, "private-purge")
	require.NoError(t, err)
	move := func(from, to db.Project) {
		t.Helper()
		current, err := spoke.env.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		_, err = spoke.env.DB.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: current.ID, FromProjectID: from.ID, ToProjectID: to.ID, IfMatchRev: current.Revision, Actor: "new-actor"})
		require.NoError(t, err)
	}
	reconnect := func() {
		t.Helper()
		_, err := spoke.env.DB.UpsertFederationBinding(ctx, db.FederationBinding{
			ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: hub.URL,
			HubProjectID: projects[0].ID, HubProjectUID: projects[0].UID,
			Actor: "new-actor", Enabled: true, PushEnabled: true,
		})
		require.NoError(t, err)
		require.NoError(t, spoke.sync(t, 0))
		require.NoError(t, spoke.sync(t, 0))
	}
	_, err = spoke.env.DB.LeaveFederationReplica(ctx, project.ID)
	require.NoError(t, err)
	move(project, private)
	body := "private text"
	_, _, _, err = spoke.env.DB.EditIssue(ctx, db.EditIssueParams{IssueID: issue.ID, Body: &body, Actor: "new-actor"})
	require.NoError(t, err)
	onHub, err := hub.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	_, err = hub.DB.PurgeIssue(ctx, onHub.ID, "worker", nil)
	require.NoError(t, err)

	reconnect()
	kept, err := spoke.env.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, private.ID, kept.ProjectID)
	_, err = spoke.env.DB.LeaveFederationReplica(ctx, project.ID)
	require.NoError(t, err)
	_, err = spoke.env.DB.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: kept.ID, FromProjectID: private.ID, ToProjectID: project.ID, IfMatchRev: kept.Revision, Actor: "new-actor"})
	require.ErrorIs(t, err, db.ErrPrivateIssueGoneFromHub)
	unchanged, err := spoke.env.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, kept, unchanged)
	followup, _, err := spoke.env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "still syncing", Author: "new-actor"})
	require.NoError(t, err)
	reconnect()
	_, err = hub.DB.IssueByUID(ctx, followup.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
}
