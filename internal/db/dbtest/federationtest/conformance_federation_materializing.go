package federationtest

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
)

// The issue-keyed lookup must pick the same latest create, move or snapshot a
// full pending scan would, across a round trip, and settle once acknowledged.
func checkFederationMaterializingEvent(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	var projects [2]db.Project
	for i, name := range []string{"materializing-a", "materializing-b"} {
		project, err := store.CreateProject(ctx, name)
		if err != nil {
			return err
		}
		projects[i] = project
		if _, err := store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example", HubProjectID: int64(i + 1), HubProjectUID: project.UID, Actor: "tester", Enabled: true, PushEnabled: true}); err != nil {
			return err
		}
	}
	issue, created, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: projects[0].ID, Title: "round trip", Author: "tester"})
	if err != nil {
		return err
	}
	if _, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: projects[0].ID, Title: "unrelated", Author: "tester"}); err != nil {
		return err
	}
	for _, leg := range [][2]int{{0, 1}, {1, 0}, {0, 1}} {
		moved, err := store.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: projects[leg[0]].ID, ToProjectID: projects[leg[1]].ID, IfMatchRev: issue.Revision, Actor: "tester"})
		if err != nil {
			return err
		}
		issue = moved.Issue
		if leg == [2]int{1, 0} {
			// The raw destination stream must retain the creation before the
			// return move, independently of what the issue-keyed lookup sees.
			pending, err := store.PendingFederationPushEvents(ctx, projects[0].ID, store.InstanceUID(), 0, 1000)
			if err != nil {
				return err
			}
			var ids []int64
			for _, event := range pending {
				if event.IssueUID != nil && *event.IssueUID == issue.UID && (event.Type == "issue.created" || event.Type == "issue.moved") {
					ids = append(ids, event.ID)
				}
			}
			require.Equal(t, []int64{created.ID, moved.EventID}, ids)
		}
	}
	for _, project := range projects {
		pending, err := store.PendingFederationPushEvents(ctx, project.ID, store.InstanceUID(), 0, 1000)
		if err != nil {
			return err
		}
		var want []db.Event
		for _, event := range pending {
			if event.IssueUID != nil && *event.IssueUID == issue.UID && slices.Contains([]string{"issue.created", "issue.snapshot", "issue.moved"}, event.Type) {
				want = append(want, event)
			}
		}
		require.NotEmpty(t, want)
		for len(want) > 0 {
			got, err := feddb.PendingFederationMaterializingEventID(ctx, store, project.ID, 0, issue.UID)
			if err != nil {
				return err
			}
			require.Equal(t, want[len(want)-1].ID, got)
			require.NoError(t, store.AcknowledgeFederationPushEvents(ctx, project.ID, []string{want[len(want)-1].UID}))
			want = want[:len(want)-1]
		}
		got, err := feddb.PendingFederationMaterializingEventID(ctx, store, project.ID, 0, issue.UID)
		if err != nil {
			return err
		}
		require.Zero(t, got, "an acknowledged issue is settled")
	}

	// Move-source lookup must still find a pending comment edit after creation
	// and comment creation are acknowledged, while ignoring later unrelated issues.
	editedIssue, editedCreated, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: projects[0].ID, Title: "commented", Author: "tester"})
	if err != nil {
		return err
	}
	comment, commentCreated, err := store.CreateComment(ctx, db.CreateCommentParams{IssueID: editedIssue.ID, Author: "tester", Body: "before"})
	if err != nil {
		return err
	}
	require.NoError(t, store.AcknowledgeFederationPushEvents(ctx, projects[0].ID, []string{editedCreated.UID, commentCreated.UID}))
	_, editEvent, changed, err := store.EditComment(ctx, db.EditCommentParams{IssueID: editedIssue.ID, CommentUID: comment.UID, Actor: "tester", Body: "after"})
	if err != nil {
		return err
	}
	require.True(t, changed)
	require.NotNil(t, editEvent)
	if _, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: projects[0].ID, Title: "later unrelated", Author: "tester"}); err != nil {
		return err
	}
	matID, err := feddb.PendingFederationMaterializingEventID(ctx, store, projects[0].ID, 0, editedIssue.UID)
	if err != nil {
		return err
	}
	require.Zero(t, matID, "comment edit does not materialize an already-acknowledged issue")
	srcID, err := feddb.PendingFederationMoveSourceEventID(ctx, store, projects[0].ID, 0, editedIssue.UID)
	if err != nil {
		return err
	}
	require.Equal(t, editEvent.ID, srcID)
	require.NoError(t, store.AcknowledgeFederationPushEvents(ctx, projects[0].ID, []string{editEvent.UID}))
	srcID, err = feddb.PendingFederationMoveSourceEventID(ctx, store, projects[0].ID, 0, editedIssue.UID)
	if err != nil {
		return err
	}
	require.Zero(t, srcID, "an acknowledged comment edit settles move-source lookup")

	// Internal pending-event lookups must not record linked or source issues in
	// the caller's exposed-issue registry.
	hiddenProject, err := store.CreateProject(ctx, "hidden-linked-project")
	if err != nil {
		return err
	}
	if _, err := store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: hiddenProject.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example", HubProjectID: 3, HubProjectUID: hiddenProject.UID, Actor: "tester", Enabled: true, PushEnabled: true}); err != nil {
		return err
	}
	hiddenIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: hiddenProject.ID, Title: "hidden", Author: "tester"})
	if err != nil {
		return err
	}
	_, linkEvent, err := store.CreateLinkAndEvent(ctx,
		db.CreateLinkParams{FromIssueID: editedIssue.ID, ToIssueID: hiddenIssue.ID, Type: "blocks", Author: "tester"},
		db.LinkEventParams{EventType: "issue.linked", EventIssueID: editedIssue.ID, FromShortID: editedIssue.ShortID, FromUID: editedIssue.UID, ToShortID: hiddenIssue.ShortID, ToUID: hiddenIssue.UID, Actor: "tester"},
	)
	if err != nil {
		return err
	}
	tracked := db.WithAuthorizedProjects(db.WithExposedIssues(ctx), []string{projects[1].UID})
	gotLink, err := feddb.PendingFederationMoveSourceEventID(tracked, store, projects[0].ID, 0, editedIssue.UID)
	if err != nil {
		return err
	}
	require.Equal(t, linkEvent.ID, gotLink)
	_, err = feddb.PendingFederationMaterializingEventID(tracked, store, projects[0].ID, 0, editedIssue.UID)
	if err != nil {
		return err
	}
	require.Empty(t, db.ExposedIssues(tracked), "internal push lookup must not pollute caller exposed-issue tracking")
	return nil
}
