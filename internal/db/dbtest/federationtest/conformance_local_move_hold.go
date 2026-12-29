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
	t.Run("holder shared while hub moves issue to unjoined project", func(t *testing.T) {
		for _, mode := range []string{"holder as hub", "holder on another hub"} {
			t.Run(mode, func(t *testing.T) {
				ctx := t.Context()
				shared, err := store.CreateProject(ctx, "shared-unjoined-"+mode)
				require.NoError(t, err)
				holder, err := store.CreateProject(ctx, "holder-unjoined-"+mode)
				require.NoError(t, err)
				bindRejoinSpokes(t, store, shared)
				issue := createHubIssue(t, store, shared)
				ordinary := createHubIssue(t, store, shared)
				_, err = store.LeaveFederationReplica(ctx, shared.ID)
				require.NoError(t, err)

				issue = moveLocally(t, store, issue, shared, holder)
				body := "private text"
				_, _, _, err = store.EditIssue(ctx, db.EditIssueParams{IssueID: issue.ID, Body: &body, Actor: "new-actor"})
				require.NoError(t, err)
				peer, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: holder.ID, Title: "private peer", Author: "new-actor"})
				require.NoError(t, err)
				_, _, err = store.CreateLinkAndEvent(ctx,
					db.CreateLinkParams{FromIssueID: issue.ID, ToIssueID: peer.ID, Type: "related", Author: "new-actor"},
					db.LinkEventParams{EventType: "issue.linked", EventIssueID: issue.ID, FromShortID: issue.ShortID, FromUID: issue.UID, ToShortID: peer.ShortID, ToUID: peer.UID, Actor: "new-actor"},
				)
				require.NoError(t, err)
				if mode == "holder as hub" {
					_, err = store.EnableProjectFederation(ctx, holder.ID, "new-actor")
					require.NoError(t, err)
				} else {
					_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
						ProjectID: holder.ID, Role: db.FederationRoleSpoke, HubURL: "https://other-hub.example",
						HubProjectID: 9, HubProjectUID: holder.UID, Actor: "new-actor", Enabled: true, PushEnabled: true,
					})
					require.NoError(t, err)
				}
				before, err := store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
				require.NoError(t, err)

				bindRejoinSpokes(t, store, shared)
				unjoinedUID, err := uid.New()
				require.NoError(t, err)
				unjoined := db.Project{UID: unjoinedUID, Name: "unjoined-project"}
				origin, err := uid.New()
				require.NoError(t, err)
				clock := before.UpdatedAt.UnixMilli() + 60_000
				moveEvent := func(target db.Issue, ts int64) db.RemoteEvent {
					hubCopy := target
					hubCopy.Body = "hub text"
					doc := relocationSnapshotDocument(t, hubCopy)
					raw, err := json.Marshal(map[string]any{
						"issue_uid": target.UID, "from_project_uid": shared.UID, "from_short_id": target.ShortID,
						"to_project_uid": unjoinedUID, "to_short_id": target.ShortID, "snapshot": doc,
					})
					require.NoError(t, err)
					return dbtest.NewRemoteEvent(t, unjoined, &target.UID, "issue.moved", "worker", origin, ts, jsontext.Value(raw))
				}
				_, err = store.InsertRemoteEvents(ctx, shared.ID, []db.RemoteEvent{
					dbtest.NewRemoteEvent(t, shared, &issue.UID, "issue.updated", "worker", origin, clock-1, jsontext.Value(`{"body":"hub text"}`)),
					moveEvent(issue, clock),
					moveEvent(ordinary, clock+1),
				})
				require.NoError(t, err)
				require.NoError(t, store.MaterializeFederatedProject(ctx, shared.ID))
				if mode == "holder on another hub" {
					require.NoError(t, store.MaterializeFederatedProject(ctx, holder.ID))
				}

				after, err := store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				require.Equal(t, before, after)
				links, err := store.LinksByIssue(ctx, after.ID)
				require.NoError(t, err)
				require.Len(t, links, 1)

				parkedProj, err := store.ProjectByUID(ctx, unjoinedUID)
				require.NoError(t, err)
				parkedIssue, err := store.IssueByUID(ctx, ordinary.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				require.Equal(t, parkedProj.ID, parkedIssue.ProjectID)
			})
		}
	})
	t.Run("ordinary hub move to unjoined project after earlier local move into shared", func(t *testing.T) {
		ctx := t.Context()
		localSrc, err := store.CreateProject(ctx, "local-src-before-join")
		require.NoError(t, err)
		shared, err := store.CreateProject(ctx, "shared-after-local-move")
		require.NoError(t, err)
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: localSrc.ID, Title: "moved before join", Author: "new-actor"})
		require.NoError(t, err)
		issue = moveLocally(t, store, issue, localSrc, shared)
		bindRejoinSpokes(t, store, shared)

		unjoinedUID, err := uid.New()
		require.NoError(t, err)
		unjoined := db.Project{UID: unjoinedUID, Name: "unjoined-ordinary"}
		origin, err := uid.New()
		require.NoError(t, err)
		clock := issue.UpdatedAt.UnixMilli() + 60_000
		doc := relocationSnapshotDocument(t, issue)
		raw, err := json.Marshal(map[string]any{
			"issue_uid": issue.UID, "from_project_uid": shared.UID, "from_short_id": issue.ShortID,
			"to_project_uid": unjoinedUID, "to_short_id": issue.ShortID, "snapshot": doc,
		})
		require.NoError(t, err)
		_, err = store.InsertRemoteEvents(ctx, shared.ID, []db.RemoteEvent{
			dbtest.NewRemoteEvent(t, unjoined, &issue.UID, "issue.moved", "worker", origin, clock, jsontext.Value(raw)),
		})
		require.NoError(t, err)
		require.NoError(t, store.MaterializeFederatedProject(ctx, shared.ID))

		parkedProj, err := store.ProjectByUID(ctx, unjoinedUID)
		require.NoError(t, err)
		after, err := store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		require.Equal(t, parkedProj.ID, after.ProjectID)
	})
	t.Run("hub replays A to B to A after local move", func(t *testing.T) {
		ctx := t.Context()
		shared, err := store.CreateProject(ctx, "shared-aba")
		require.NoError(t, err)
		holder, err := store.CreateProject(ctx, "holder-aba")
		require.NoError(t, err)
		bindRejoinSpokes(t, store, shared, holder)
		issue := createHubIssue(t, store, shared)
		_, err = store.LeaveFederationReplica(ctx, shared.ID)
		require.NoError(t, err)
		_, err = store.LeaveFederationReplica(ctx, holder.ID)
		require.NoError(t, err)

		issue = moveLocally(t, store, issue, shared, holder)
		body := "private text"
		_, _, _, err = store.EditIssue(ctx, db.EditIssueParams{IssueID: issue.ID, Body: &body, Actor: "new-actor"})
		require.NoError(t, err)
		before, err := store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
		require.NoError(t, err)

		bindRejoinSpokes(t, store, shared)
		origin, err := uid.New()
		require.NoError(t, err)
		clock := before.UpdatedAt.UnixMilli() + 60_000
		hubCopy := issue
		hubCopy.Body = "hub text"
		doc := relocationSnapshotDocument(t, hubCopy)
		rawAB, err := json.Marshal(map[string]any{
			"issue_uid": issue.UID, "from_project_uid": shared.UID, "from_short_id": issue.ShortID,
			"to_project_uid": holder.UID, "to_short_id": issue.ShortID, "snapshot": doc,
		})
		require.NoError(t, err)
		rawBA, err := json.Marshal(map[string]any{
			"issue_uid": issue.UID, "from_project_uid": holder.UID, "from_short_id": issue.ShortID,
			"to_project_uid": shared.UID, "to_short_id": issue.ShortID, "snapshot": doc,
		})
		require.NoError(t, err)
		_, err = store.InsertRemoteEvents(ctx, shared.ID, []db.RemoteEvent{
			dbtest.NewRemoteEvent(t, holder, &issue.UID, "issue.moved", "worker", origin, clock, jsontext.Value(rawAB)),
			dbtest.NewRemoteEvent(t, shared, &issue.UID, "issue.moved", "worker", origin, clock+1, jsontext.Value(rawBA)),
		})
		require.NoError(t, err)
		require.NoError(t, store.MaterializeFederatedProject(ctx, shared.ID))

		after, err := store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		require.Equal(t, before, after)

		moved, err := store.LocallyMovedIssues(ctx, shared.ID)
		require.NoError(t, err)
		require.Len(t, moved, 1)
		require.Equal(t, issue.UID, moved[0].UID)
		require.Equal(t, holder.Name, moved[0].ProjectName)

		// Reconnecting again after hub move history is stored must still protect and report it.
		_, err = store.LeaveFederationReplica(ctx, shared.ID)
		require.NoError(t, err)
		bindRejoinSpokes(t, store, shared)
		moved, err = store.LocallyMovedIssues(ctx, shared.ID)
		require.NoError(t, err)
		require.Len(t, moved, 1)
		require.Equal(t, issue.UID, moved[0].UID)
		_, err = store.InsertRemoteEvents(ctx, shared.ID, []db.RemoteEvent{
			dbtest.NewRemoteEvent(t, shared, &issue.UID, "issue.snapshot", "worker", origin, clock+2, doc),
		})
		require.NoError(t, err)
		require.NoError(t, store.MaterializeFederatedProject(ctx, shared.ID))
		after, err = store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		require.Equal(t, before, after)

		// An actual local relocation back to shared relinquishes the earlier hold.
		_, err = store.LeaveFederationReplica(ctx, shared.ID)
		require.NoError(t, err)
		returned := moveLocally(t, store, after, holder, shared)
		bindRejoinSpokes(t, store, shared, holder)
		rawAB2, err := json.Marshal(map[string]any{
			"issue_uid": returned.UID, "from_project_uid": shared.UID, "from_short_id": returned.ShortID,
			"to_project_uid": holder.UID, "to_short_id": returned.ShortID, "snapshot": doc,
		})
		require.NoError(t, err)
		_, err = store.InsertRemoteEvents(ctx, holder.ID, []db.RemoteEvent{
			dbtest.NewRemoteEvent(t, holder, &returned.UID, "issue.moved", "worker", origin, clock+10, jsontext.Value(rawAB2)),
		})
		require.NoError(t, err)
		require.NoError(t, store.MaterializeFederatedProject(ctx, holder.ID))
		_, err = store.LeaveFederationReplica(ctx, holder.ID)
		require.NoError(t, err)
		moved, err = store.LocallyMovedIssues(ctx, shared.ID)
		require.NoError(t, err)
		require.Empty(t, moved)
	})
	t.Run("returned issue is published again", func(t *testing.T) {
		ctx := t.Context()
		shared, err := store.CreateProject(ctx, "shared-with-return")
		require.NoError(t, err)
		holder, err := store.CreateProject(ctx, "private-with-return")
		require.NoError(t, err)
		issue, creation, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: shared.ID, Title: "offline", Author: "new-actor"})
		require.NoError(t, err)
		_, earlyComment, err := store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "new-actor", Body: "early note"})
		require.NoError(t, err)
		stillAway, stillAwayCreation, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: shared.ID, Title: "stays private", Author: "new-actor"})
		require.NoError(t, err)
		bind := func() db.FederationBinding {
			binding, err := store.UpsertFederationBinding(ctx, db.FederationBinding{
				ProjectID: shared.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
				HubProjectID: 1, HubProjectUID: shared.UID, Actor: "new-actor", Enabled: true, PushEnabled: true,
			})
			require.NoError(t, err)
			return binding
		}
		issue = moveLocally(t, store, issue, shared, holder)
		stillAway = moveLocally(t, store, stillAway, shared, holder)

		binding := bind()
		events, err := store.PendingFederationPushEvents(ctx, shared.ID, store.InstanceUID(), binding.PushCursorEventID, 100)
		require.NoError(t, err)
		require.Empty(t, events)

		// Acknowledge unrelated work so push_cursor_event_id advances past the withheld events.
		_, unrelated, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: shared.ID, Title: "unrelated shared work", Author: "new-actor"})
		require.NoError(t, err)
		events, err = store.PendingFederationPushEvents(ctx, shared.ID, store.InstanceUID(), binding.PushCursorEventID, 100)
		require.NoError(t, err)
		require.Equal(t, []string{unrelated.UID}, eventUIDs(events))
		require.NoError(t, store.AcknowledgeFederationPush(ctx, shared.ID, unrelated.ID, nil))
		ackUnrelated, err := store.IsFederationEventAcknowledged(ctx, shared.ID, unrelated.UID)
		require.NoError(t, err)
		require.True(t, ackUnrelated)
		ackWithheld, err := store.IsFederationEventAcknowledged(ctx, shared.ID, creation.UID)
		require.NoError(t, err)
		require.False(t, ackWithheld)

		_, err = store.LeaveFederationReplica(ctx, shared.ID)
		require.NoError(t, err)
		returnMove, err := store.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: holder.ID, ToProjectID: shared.ID, IfMatchRev: issue.Revision, Actor: "new-actor"})
		require.NoError(t, err)
		binding = bind()
		events, err = store.PendingFederationPushEvents(ctx, shared.ID, store.InstanceUID(), binding.PushCursorEventID, 100)
		require.NoError(t, err)
		got := eventUIDs(events)
		require.Contains(t, got, creation.UID)
		require.Contains(t, got, earlyComment.UID)
		require.NotContains(t, got, returnMove.Event.UID, "snapshotless return move must be retired so sync does not ask for private source credentials")
		require.NotContains(t, got, unrelated.UID)
		require.NotContains(t, got, stillAwayCreation.UID)
		ackUnrelated, err = store.IsFederationEventAcknowledged(ctx, shared.ID, unrelated.UID)
		require.NoError(t, err)
		require.True(t, ackUnrelated)
		moved, err := store.LocallyMovedIssues(ctx, shared.ID)
		require.NoError(t, err)
		require.Len(t, moved, 1)
		require.Equal(t, stillAway.UID, moved[0].UID)

		// Returning the second issue on a later reconnect also replays its creation.
		require.NoError(t, store.AcknowledgeFederationPush(ctx, shared.ID, earlyComment.ID, nil))
		_, err = store.LeaveFederationReplica(ctx, shared.ID)
		require.NoError(t, err)
		moveLocally(t, store, stillAway, holder, shared)
		binding = bind()
		events, err = store.PendingFederationPushEvents(ctx, shared.ID, store.InstanceUID(), binding.PushCursorEventID, 100)
		require.NoError(t, err)
		require.Contains(t, eventUIDs(events), stillAwayCreation.UID)
		require.NotContains(t, eventUIDs(events), unrelated.UID)
		moved, err = store.LocallyMovedIssues(ctx, shared.ID)
		require.NoError(t, err)
		require.Empty(t, moved)
	})
	t.Run("hub accepts spoke move after earlier local move into source hub project", func(t *testing.T) {
		ctx := t.Context()
		localSrc, err := store.CreateProject(ctx, "hub-local-src")
		require.NoError(t, err)
		hubSrc, err := store.CreateProject(ctx, "hub-move-src")
		require.NoError(t, err)
		hubDst, err := store.CreateProject(ctx, "hub-move-dst")
		require.NoError(t, err)
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: localSrc.ID, Title: "moved before hub enable", Author: "new-actor"})
		require.NoError(t, err)
		issue = moveLocally(t, store, issue, localSrc, hubSrc)
		_, err = store.EnableProjectFederation(ctx, hubSrc.ID, "new-actor")
		require.NoError(t, err)
		_, err = store.EnableProjectFederation(ctx, hubDst.ID, "new-actor")
		require.NoError(t, err)

		origin, err := uid.New()
		require.NoError(t, err)
		grant, err := store.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
			SpokeInstanceUID: origin, Capabilities: "push,pull", Actor: "spoke-actor",
		})
		require.NoError(t, err)
		clock := issue.UpdatedAt.UnixMilli() + 60_000
		doc := relocationSnapshotDocument(t, issue)
		raw, err := json.Marshal(map[string]any{
			"issue_uid": issue.UID, "from_project_uid": hubSrc.UID, "from_short_id": issue.ShortID,
			"to_project_uid": hubDst.UID, "to_short_id": issue.ShortID, "snapshot": doc,
		})
		require.NoError(t, err)
		moveEv := dbtest.NewRemoteEvent(t, hubDst, &issue.UID, "issue.moved", "spoke-actor", origin, clock, jsontext.Value(raw))
		_, err = store.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID: hubDst.ID, SpokeInstanceUID: origin, BoundActor: "spoke-actor",
			FederationEnrollmentID: grant.Enrollment.ID, EventFeatures: db.SupportedEventFeatures,
			Events: []db.FederationIngestEvent{{SourceEventID: 1, Event: moveEv}},
		})
		require.NoError(t, err)

		after, err := store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		require.Equal(t, hubDst.ID, after.ProjectID)
	})
	t.Run("foreign hub parent edits and adopted holder keep local protection", func(t *testing.T) {
		for _, mode := range []string{"spoke on other hub", "adopted onto other hub"} {
			t.Run(mode, func(t *testing.T) {
				ctx := t.Context()
				shared, err := store.CreateProject(ctx, "shared-parent-"+mode)
				require.NoError(t, err)
				holder, err := store.CreateProject(ctx, "holder-parent-"+mode)
				require.NoError(t, err)
				bindRejoinSpokes(t, store, shared)
				issue := createHubIssue(t, store, shared)
				hubParent := createHubIssue(t, store, shared)
				_, err = store.LeaveFederationReplica(ctx, shared.ID)
				require.NoError(t, err)

				issue = moveLocally(t, store, issue, shared, holder)
				body := "private text"
				_, _, _, err = store.EditIssue(ctx, db.EditIssueParams{IssueID: issue.ID, Body: &body, Actor: "new-actor"})
				require.NoError(t, err)
				localParent, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: holder.ID, Title: "local parent", Author: "new-actor"})
				require.NoError(t, err)
				_, _, err = store.CreateLinkAndEvent(ctx,
					db.CreateLinkParams{FromIssueID: issue.ID, ToIssueID: localParent.ID, Type: "parent", Author: "new-actor"},
					db.LinkEventParams{EventType: "issue.linked", EventIssueID: issue.ID, FromShortID: issue.ShortID, FromUID: issue.UID, ToShortID: localParent.ShortID, ToUID: localParent.UID, Actor: "new-actor"},
				)
				require.NoError(t, err)

				if mode == "adopted onto other hub" {
					hub2UID, err := uid.New()
					require.NoError(t, err)
					adopted, err := store.AdoptProjectIntoFederation(ctx, db.AdoptProjectIntoFederationParams{
						ProjectID: holder.ID, HubURL: "https://other-hub.example", HubProjectID: 9,
						HubProjectUID: hub2UID, ReplayHorizonEventID: 1, Actor: "new-actor",
					})
					require.NoError(t, err)
					holder = adopted.Project
					require.NoError(t, store.MaterializeFederatedProject(ctx, holder.ID))
				} else {
					_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
						ProjectID: holder.ID, Role: db.FederationRoleSpoke, HubURL: "https://other-hub.example",
						HubProjectID: 9, HubProjectUID: holder.UID, Actor: "new-actor", Enabled: true, PushEnabled: true,
					})
					require.NoError(t, err)
				}
				before, err := store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
				require.NoError(t, err)

				bindRejoinSpokes(t, store, shared)
				moved, err := store.LocallyMovedIssues(ctx, shared.ID)
				require.NoError(t, err)
				require.Len(t, moved, 1)
				require.Equal(t, issue.UID, moved[0].UID)
				require.Equal(t, holder.Name, moved[0].ProjectName)

				origin, err := uid.New()
				require.NoError(t, err)
				clock := before.UpdatedAt.UnixMilli() + 60_000
				hubCopy := issue
				hubCopy.Body = "hub text"
				doc := relocationSnapshotDocument(t, hubCopy)
				parentLinkRaw, err := json.Marshal(map[string]any{
					"type": "parent", "from_uid": issue.UID, "to_uid": hubParent.UID,
					"from_short_id": issue.ShortID, "to_short_id": hubParent.ShortID,
				})
				require.NoError(t, err)
				linksChangedRaw, err := json.Marshal(map[string]any{
					"parent_set_uid": hubParent.UID,
				})
				require.NoError(t, err)
				unjoinedUID, err := uid.New()
				require.NoError(t, err)
				unjoined := db.Project{UID: unjoinedUID, Name: "hub1-unjoined"}
				hubMoveRaw, err := json.Marshal(map[string]any{
					"issue_uid": issue.UID, "from_project_uid": shared.UID, "from_short_id": issue.ShortID,
					"to_project_uid": unjoinedUID, "to_short_id": issue.ShortID, "snapshot": doc,
				})
				require.NoError(t, err)
				_, err = store.InsertRemoteEvents(ctx, shared.ID, []db.RemoteEvent{
					dbtest.NewRemoteEvent(t, shared, &issue.UID, "issue.snapshot", "worker", origin, clock, doc),
					dbtest.NewRemoteEvent(t, shared, &issue.UID, "issue.linked", "worker", origin, clock+1, jsontext.Value(parentLinkRaw)),
					dbtest.NewRemoteEvent(t, shared, &issue.UID, "issue.links_changed", "worker", origin, clock+2, jsontext.Value(linksChangedRaw)),
					dbtest.NewRemoteEvent(t, unjoined, &issue.UID, "issue.moved", "worker", origin, clock+3, jsontext.Value(hubMoveRaw)),
				})
				require.NoError(t, err)
				require.NoError(t, store.MaterializeFederatedProject(ctx, shared.ID))
				require.NoError(t, store.MaterializeFederatedProject(ctx, holder.ID))

				after, err := store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				require.Equal(t, before, after)
				links, err := store.LinksByIssue(ctx, after.ID)
				require.NoError(t, err)
				require.Len(t, links, 1)
				require.Equal(t, "parent", links[0].Type)
				require.Equal(t, localParent.ID, links[0].ToIssueID)

				// A later move between two spokes on the holder's own hub still applies.
				holderPeer, err := store.CreateProject(ctx, "holder-peer-"+mode)
				require.NoError(t, err)
				_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
					ProjectID: holderPeer.ID, Role: db.FederationRoleSpoke, HubURL: "https://other-hub.example",
					HubProjectID: 10, HubProjectUID: holderPeer.UID, Actor: "new-actor", Enabled: true, PushEnabled: true,
				})
				require.NoError(t, err)
				hub2Origin, err := uid.New()
				require.NoError(t, err)
				hub2Doc := relocationSnapshotDocument(t, after)
				hub2MoveRaw, err := json.Marshal(map[string]any{
					"issue_uid": after.UID, "from_project_uid": holder.UID, "from_short_id": after.ShortID,
					"to_project_uid": holderPeer.UID, "to_short_id": after.ShortID, "snapshot": hub2Doc,
				})
				require.NoError(t, err)
				_, err = store.InsertRemoteEvents(ctx, holderPeer.ID, []db.RemoteEvent{
					dbtest.NewRemoteEvent(t, holderPeer, &after.UID, "issue.moved", "new-actor", hub2Origin, clock+10, jsontext.Value(hub2MoveRaw)),
				})
				require.NoError(t, err)
				require.NoError(t, store.MaterializeFederatedProject(ctx, holderPeer.ID))
				relocated, err := store.IssueByUID(ctx, after.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				require.Equal(t, holderPeer.ID, relocated.ProjectID)
			})
		}
	})
	t.Run("adopted holder protects across no hub event, edit only, snapshot only, and holder leave", func(t *testing.T) {
		for _, scenario := range []string{"no hub event", "edit only", "snapshot only", "holder leaves second hub"} {
			t.Run(scenario, func(t *testing.T) {
				ctx := t.Context()
				shared, err := store.CreateProject(ctx, "shared-adopt-"+scenario)
				require.NoError(t, err)
				holder, err := store.CreateProject(ctx, "holder-adopt-"+scenario)
				require.NoError(t, err)
				bindRejoinSpokes(t, store, shared)
				issue := createHubIssue(t, store, shared)
				_, err = store.LeaveFederationReplica(ctx, shared.ID)
				require.NoError(t, err)

				issue = moveLocally(t, store, issue, shared, holder)
				body := "private adopted text"
				_, _, _, err = store.EditIssue(ctx, db.EditIssueParams{IssueID: issue.ID, Body: &body, Actor: "new-actor"})
				require.NoError(t, err)

				hub2UID, err := uid.New()
				require.NoError(t, err)
				adopted, err := store.AdoptProjectIntoFederation(ctx, db.AdoptProjectIntoFederationParams{
					ProjectID: holder.ID, HubURL: "https://other-hub.example", HubProjectID: 9,
					HubProjectUID: hub2UID, ReplayHorizonEventID: 1, Actor: "new-actor",
				})
				require.NoError(t, err)
				holder = adopted.Project
				require.NoError(t, store.MaterializeFederatedProject(ctx, holder.ID))
				if scenario == "holder leaves second hub" {
					_, err = store.LeaveFederationReplica(ctx, holder.ID)
					require.NoError(t, err)
				}
				before, err := store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
				require.NoError(t, err)

				bindRejoinSpokes(t, store, shared)
				moved, err := store.LocallyMovedIssues(ctx, shared.ID)
				require.NoError(t, err)
				require.Len(t, moved, 1)
				require.Equal(t, issue.UID, moved[0].UID)

				origin, err := uid.New()
				require.NoError(t, err)
				clock := before.UpdatedAt.UnixMilli() + 60_000
				switch scenario {
				case "edit only":
					_, err = store.InsertRemoteEvents(ctx, shared.ID, []db.RemoteEvent{
						dbtest.NewRemoteEvent(t, shared, &issue.UID, "issue.updated", "worker", origin, clock, jsontext.Value(`{"body":"hub edit"}`)),
					})
					require.NoError(t, err)
				case "snapshot only", "holder leaves second hub":
					hubCopy := issue
					hubCopy.Body = "hub snapshot text"
					doc := relocationSnapshotDocument(t, hubCopy)
					_, err = store.InsertRemoteEvents(ctx, shared.ID, []db.RemoteEvent{
						dbtest.NewRemoteEvent(t, shared, &issue.UID, "issue.snapshot", "worker", origin, clock, doc),
					})
					require.NoError(t, err)
				}
				require.NoError(t, store.MaterializeFederatedProject(ctx, shared.ID))
				if scenario != "holder leaves second hub" {
					require.NoError(t, store.MaterializeFederatedProject(ctx, holder.ID))
				}

				after, err := store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				require.Equal(t, before, after)

				if scenario == "holder leaves second hub" {
					// Purging the held issue cleans up its preserved hold without error.
					_, err = store.PurgeIssue(ctx, after.ID, "new-actor", nil)
					require.NoError(t, err)
					moved, err = store.LocallyMovedIssues(ctx, shared.ID)
					require.NoError(t, err)
					require.Empty(t, moved)
				}
			})
		}
	})
	t.Run("private-origin move and edited-in-private return are not silently retired", func(t *testing.T) {
		ctx := t.Context()
		shared, err := store.CreateProject(ctx, "shared-no-silent-retire")
		require.NoError(t, err)
		private, err := store.CreateProject(ctx, "private-no-silent-retire")
		require.NoError(t, err)
		bindRejoinSpokes(t, store, shared)
		originIssue := createHubIssue(t, store, shared)
		_, err = store.LeaveFederationReplica(ctx, shared.ID)
		require.NoError(t, err)

		// 1. Task created in private and moved into shared while disconnected.
		privateTask, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: private.ID, Title: "born private", Author: "new-actor"})
		require.NoError(t, err)
		privateMove, err := store.MoveIssueProject(ctx, db.MoveIssueProjectIn{
			IssueID: privateTask.ID, FromProjectID: private.ID, ToProjectID: shared.ID, IfMatchRev: privateTask.Revision, Actor: "new-actor",
		})
		require.NoError(t, err)

		// 2. Shared task moved to private, edited while in private, then moved back.
		away := moveLocally(t, store, originIssue, shared, private)
		privateBody := "edited while private"
		_, _, _, err = store.EditIssue(ctx, db.EditIssueParams{IssueID: away.ID, Body: &privateBody, Actor: "new-actor"})
		require.NoError(t, err)
		away, err = store.IssueByUID(ctx, away.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		editedReturnMove, err := store.MoveIssueProject(ctx, db.MoveIssueProjectIn{
			IssueID: away.ID, FromProjectID: private.ID, ToProjectID: shared.ID, IfMatchRev: away.Revision, Actor: "new-actor",
		})
		require.NoError(t, err)

		binding, err := store.UpsertFederationBinding(ctx, db.FederationBinding{
			ProjectID: shared.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
			HubProjectID: 1, HubProjectUID: shared.UID, Actor: "new-actor", Enabled: true, PushEnabled: true,
		})
		require.NoError(t, err)
		pending, err := store.PendingFederationPushEvents(ctx, shared.ID, store.InstanceUID(), binding.PushCursorEventID, 100)
		require.NoError(t, err)
		got := eventUIDs(pending)
		require.Contains(t, got, privateMove.Event.UID, "private-origin task move must stay visible instead of silently stranding the task")
		require.Contains(t, got, editedReturnMove.Event.UID, "return move after edits in private project must not be silently retired")
	})
	t.Run("moving on a second hub preserves local move hold against original hub", func(t *testing.T) {
		for _, mode := range []string{"local move on hub2", "remote move on hub2", "adopted then remote move on hub2"} {
			t.Run(mode, func(t *testing.T) {
				ctx := t.Context()
				shared, err := store.CreateProject(ctx, "shared-hub2-move-"+mode)
				require.NoError(t, err)
				holderB, err := store.CreateProject(ctx, "holder-b-"+mode)
				require.NoError(t, err)
				holderC, err := store.CreateProject(ctx, "holder-c-"+mode)
				require.NoError(t, err)
				bindRejoinSpokes(t, store, shared)
				issue := createHubIssue(t, store, shared)
				_, err = store.LeaveFederationReplica(ctx, shared.ID)
				require.NoError(t, err)

				issue = moveLocally(t, store, issue, shared, holderB)
				body := "private hub2 text"
				_, editEv, _, err := store.EditIssue(ctx, db.EditIssueParams{IssueID: issue.ID, Body: &body, Actor: "new-actor"})
				require.NoError(t, err)
				baseClock := editEv.HLCPhysicalMS

				if mode == "adopted then remote move on hub2" {
					hub2UID, err := uid.New()
					require.NoError(t, err)
					adopted, err := store.AdoptProjectIntoFederation(ctx, db.AdoptProjectIntoFederationParams{
						ProjectID: holderB.ID, HubURL: "https://other-hub.example", HubProjectID: 9,
						HubProjectUID: hub2UID, ReplayHorizonEventID: 1, Actor: "new-actor",
					})
					require.NoError(t, err)
					holderB = adopted.Project
					require.NoError(t, store.MaterializeFederatedProject(ctx, holderB.ID))
				} else {
					_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
						ProjectID: holderB.ID, Role: db.FederationRoleSpoke, HubURL: "https://other-hub.example",
						HubProjectID: 9, HubProjectUID: holderB.UID, Actor: "new-actor", Enabled: true, PushEnabled: true,
					})
					require.NoError(t, err)
				}
				_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
					ProjectID: holderC.ID, Role: db.FederationRoleSpoke, HubURL: "https://other-hub.example",
					HubProjectID: 10, HubProjectUID: holderC.UID, Actor: "new-actor", Enabled: true, PushEnabled: true,
				})
				require.NoError(t, err)

				issue, err = store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				hub1Clock := baseClock + 120_000
				if mode == "local move on hub2" {
					movedC, err := store.MoveIssueProject(ctx, db.MoveIssueProjectIn{
						IssueID: issue.ID, FromProjectID: holderB.ID, ToProjectID: holderC.ID, IfMatchRev: issue.Revision, Actor: "new-actor",
					})
					require.NoError(t, err)
					hub1Clock = max(hub1Clock, movedC.Event.HLCPhysicalMS+60_000)
				} else {
					hub2Origin, err := uid.New()
					require.NoError(t, err)
					hub2Clock := baseClock + 60_000
					doc := relocationSnapshotDocument(t, issue)
					raw, err := json.Marshal(map[string]any{
						"issue_uid": issue.UID, "from_project_uid": holderB.UID, "from_short_id": issue.ShortID,
						"to_project_uid": holderC.UID, "to_short_id": issue.ShortID, "snapshot": doc,
					})
					require.NoError(t, err)
					_, err = store.InsertRemoteEvents(ctx, holderC.ID, []db.RemoteEvent{
						dbtest.NewRemoteEvent(t, holderC, &issue.UID, "issue.moved", "new-actor", hub2Origin, hub2Clock, jsontext.Value(raw)),
					})
					require.NoError(t, err)
					require.NoError(t, store.MaterializeFederatedProject(ctx, holderC.ID))
					hub1Clock = hub2Clock + 60_000
				}
				before, err := store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				require.Equal(t, holderC.ID, before.ProjectID)
				require.Equal(t, body, before.Body)

				bindRejoinSpokes(t, store, shared)
				moved, err := store.LocallyMovedIssues(ctx, shared.ID)
				require.NoError(t, err)
				require.Len(t, moved, 1)
				require.Equal(t, issue.UID, moved[0].UID)
				require.Equal(t, holderC.Name, moved[0].ProjectName)

				// Hub 1 sends both an edit and a newer snapshot; C must keep the issue and its private text.
				hub1Origin, err := uid.New()
				require.NoError(t, err)
				hubCopy := before
				hubCopy.Body = "hub1 overwrite"
				hubDoc := relocationSnapshotDocument(t, hubCopy)
				_, err = store.InsertRemoteEvents(ctx, shared.ID, []db.RemoteEvent{
					dbtest.NewRemoteEvent(t, shared, &issue.UID, "issue.updated", "worker", hub1Origin, hub1Clock, jsontext.Value(`{"body":"hub1 edit"}`)),
					dbtest.NewRemoteEvent(t, shared, &issue.UID, "issue.snapshot", "worker", hub1Origin, hub1Clock+1, hubDoc),
				})
				require.NoError(t, err)
				require.NoError(t, store.MaterializeFederatedProject(ctx, shared.ID))
				require.NoError(t, store.MaterializeFederatedProject(ctx, holderC.ID))

				after, err := store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				require.Equal(t, holderC.ID, after.ProjectID)
				require.Equal(t, body, after.Body)
			})
		}
	})
	t.Run("merging an adopted holder preserves local move hold", func(t *testing.T) {
		ctx := t.Context()
		shared, err := store.CreateProject(ctx, "shared-merge-adopted")
		require.NoError(t, err)
		holderB, err := store.CreateProject(ctx, "holder-b-merge")
		require.NoError(t, err)
		holderC, err := store.CreateProject(ctx, "holder-c-merge")
		require.NoError(t, err)
		bindRejoinSpokes(t, store, shared)
		issue := createHubIssue(t, store, shared)
		_, err = store.LeaveFederationReplica(ctx, shared.ID)
		require.NoError(t, err)

		issue = moveLocally(t, store, issue, shared, holderB)
		body := "private merged text"
		_, _, _, err = store.EditIssue(ctx, db.EditIssueParams{IssueID: issue.ID, Body: &body, Actor: "new-actor"})
		require.NoError(t, err)

		hub2UID, err := uid.New()
		require.NoError(t, err)
		adopted, err := store.AdoptProjectIntoFederation(ctx, db.AdoptProjectIntoFederationParams{
			ProjectID: holderB.ID, HubURL: "https://other-hub.example", HubProjectID: 9,
			HubProjectUID: hub2UID, ReplayHorizonEventID: 1, Actor: "new-actor",
		})
		require.NoError(t, err)
		holderB = adopted.Project
		_, err = store.LeaveFederationReplica(ctx, holderB.ID)
		require.NoError(t, err)
		_, err = store.MergeProjects(ctx, db.MergeProjectsParams{
			SourceProjectID: holderB.ID, TargetProjectID: holderC.ID, Actor: "new-actor",
		})
		require.NoError(t, err)
		before, err := store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		require.Equal(t, holderC.ID, before.ProjectID)

		bindRejoinSpokes(t, store, shared)
		moved, err := store.LocallyMovedIssues(ctx, shared.ID)
		require.NoError(t, err)
		require.Len(t, moved, 1)
		require.Equal(t, issue.UID, moved[0].UID)
		require.Equal(t, holderC.Name, moved[0].ProjectName)

		// Reconnecting with no hub event and then with a hub snapshot must both succeed.
		require.NoError(t, store.MaterializeFederatedProject(ctx, shared.ID))
		hub1Origin, err := uid.New()
		require.NoError(t, err)
		hubCopy := before
		hubCopy.Body = "hub1 snapshot"
		doc := relocationSnapshotDocument(t, hubCopy)
		_, err = store.InsertRemoteEvents(ctx, shared.ID, []db.RemoteEvent{
			dbtest.NewRemoteEvent(t, shared, &issue.UID, "issue.snapshot", "worker", hub1Origin, before.UpdatedAt.UnixMilli()+60_000, doc),
		})
		require.NoError(t, err)
		require.NoError(t, store.MaterializeFederatedProject(ctx, shared.ID))

		after, err := store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		require.Equal(t, before, after)
	})
	return nil
}

func moveLocally(t *testing.T, store db.Storage, issue db.Issue, from, to db.Project) db.Issue {
	t.Helper()
	moved, err := store.MoveIssueProject(t.Context(), db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: from.ID, ToProjectID: to.ID, IfMatchRev: issue.Revision, Actor: "new-actor"})
	require.NoError(t, err)
	return moved.Issue
}
