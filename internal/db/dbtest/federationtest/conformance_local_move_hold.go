package federationtest

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/uid"
)

// A local move made while a project was detached outlives everything its hub
// says later about the issue.
func checkLocalMoveOutlivesHubStream(t *testing.T, store db.Storage) error {
	for _, kind := range []string{"newer hub snapshot", "holder joined to another hub", "moved twice", "hub moves the issue on"} {
		t.Run(kind, func(t *testing.T) {
			ctx := t.Context()
			create := func(name string) db.Project {
				project, err := store.CreateProject(ctx, name+" "+kind)
				require.NoError(t, err)
				return project
			}
			shared, holder, joined := create("shared"), create("private"), create("joined")
			bindRejoinSpokes(t, store, shared, joined)
			issue := createHubIssue(t, store, shared)
			_, err := store.LeaveFederationReplica(ctx, shared.ID)
			require.NoError(t, err)
			_, early, err := store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "new-actor", Body: "written before the move"})
			require.NoError(t, err)
			_, other, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: shared.ID, Title: "stays shared", Author: "new-actor"})
			require.NoError(t, err)
			from := shared
			if kind == "moved twice" {
				first := create("first")
				issue = moveLocally(t, store, issue, shared, first)
				from = first
			}
			moveLocally(t, store, issue, from, holder)
			body := "private text"
			_, _, _, err = store.EditIssue(ctx, db.EditIssueParams{IssueID: issue.ID, Body: &body, Actor: "new-actor"})
			require.NoError(t, err)
			if kind == "holder joined to another hub" {
				_, err := store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: holder.ID, Role: db.FederationRoleSpoke, HubURL: "https://other-hub.example", HubProjectID: 9, HubProjectUID: holder.UID, Actor: "new-actor", Enabled: true, PushEnabled: true})
				require.NoError(t, err)
			}
			before, err := store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)

			bindRejoinSpokes(t, store, shared)
			moved, err := store.LocallyMovedIssues(ctx, shared.ID)
			require.NoError(t, err)
			require.Len(t, moved, 1)
			require.Equal(t, issue.UID, moved[0].UID)
			require.Equal(t, before.ShortID, moved[0].ShortID)
			require.Equal(t, holder.Name, moved[0].ProjectName)
			hidden, err := store.LocallyMovedIssues(db.WithAuthorizedProjects(ctx, []string{shared.UID}), shared.ID)
			require.NoError(t, err)
			require.Empty(t, hidden, "a caller without access to the other project is not told about it")
			pending, err := store.PendingFederationPushEvents(ctx, shared.ID, store.InstanceUID(), 0, 100)
			require.NoError(t, err)
			var published []string
			for _, event := range pending {
				published = append(published, event.UID)
			}
			require.Contains(t, published, other.UID)
			require.NotContains(t, published, early.UID)

			origin, err := uid.New()
			require.NoError(t, err)
			clock := before.UpdatedAt.UnixMilli() + 60_000
			document := relocationSnapshotDocument(t, issue)
			route := shared
			hubEvent := dbtest.NewRemoteEvent(t, shared, &issue.UID, "issue.snapshot", "worker", origin, clock, document)
			if kind == "hub moves the issue on" {
				raw, err := json.Marshal(map[string]any{"issue_uid": issue.UID, "from_project_uid": shared.UID, "from_short_id": issue.ShortID,
					"to_project_uid": joined.UID, "to_short_id": issue.ShortID, "snapshot": document})
				require.NoError(t, err)
				route = joined
				hubEvent = dbtest.NewRemoteEvent(t, joined, &issue.UID, "issue.moved", "worker", origin, clock, jsontext.Value(raw))
			}
			_, err = store.InsertRemoteEvents(ctx, route.ID, []db.RemoteEvent{hubEvent})
			require.NoError(t, err)
			require.NoError(t, store.MaterializeFederatedProject(ctx, route.ID))
			require.NoError(t, store.MaterializeFederatedProject(ctx, shared.ID))
			after, err := store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			require.Equal(t, before, after)
		})
	}
	t.Run("returned issue is published again", func(t *testing.T) {
		ctx := t.Context()
		shared, err := store.CreateProject(ctx, "shared-with-return")
		require.NoError(t, err)
		holder, err := store.CreateProject(ctx, "private-with-return")
		require.NoError(t, err)
		issue, creation, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: shared.ID, Title: "offline", Author: "new-actor"})
		require.NoError(t, err)
		pending := func() []db.Event {
			bindRejoinSpokes(t, store, shared)
			events, err := store.PendingFederationPushEvents(ctx, shared.ID, store.InstanceUID(), 0, 100)
			require.NoError(t, err)
			return events
		}
		issue = moveLocally(t, store, issue, shared, holder)
		require.Empty(t, pending())
		_, err = store.LeaveFederationReplica(ctx, shared.ID)
		require.NoError(t, err)
		moveLocally(t, store, issue, holder, shared)
		events := pending()
		require.NotEmpty(t, events)
		require.Equal(t, creation.UID, events[0].UID)
		moved, err := store.LocallyMovedIssues(ctx, shared.ID)
		require.NoError(t, err)
		require.Empty(t, moved)
	})
	return nil
}

func moveLocally(t *testing.T, store db.Storage, issue db.Issue, from, to db.Project) db.Issue {
	t.Helper()
	moved, err := store.MoveIssueProject(t.Context(), db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: from.ID, ToProjectID: to.ID, IfMatchRev: issue.Revision, Actor: "new-actor"})
	require.NoError(t, err)
	return moved.Issue
}
