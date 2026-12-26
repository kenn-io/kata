package federationtest

import (
	"encoding/json/jsontext"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/uid"
)

// A hub purge resets every spoke. The reset must rebuild work that never
// reached the hub, and must not bring back a task the hub had.
func checkFederationResetKeepsLocalWork(t *testing.T, store db.Storage) error {
	for _, skipped := range []bool{true, false} {
		t.Run(map[bool]string{true: "after a quarantine skip", false: "after a read-only rejoin"}[skipped], func(t *testing.T) {
			ctx := t.Context()
			project, err := store.CreateProject(ctx, map[bool]string{true: "reset-after-skip", false: "reset-read-only"}[skipped])
			require.NoError(t, err)
			bindRejoinSpokes(t, store, project)
			purged, shared := createHubIssue(t, store, project), createHubIssue(t, store, project)
			accepted, sent := createLocalWork(t, store, project)
			require.NoError(t, store.AdvanceFederationPushCursor(ctx, project.ID, sent.ID))
			unconfirmed, sent := createLocalWork(t, store, project)
			require.NoError(t, store.SetFederationSentCursor(ctx, project.ID, sent.ID))
			if !skipped {
				_, err = store.LeaveFederationReplica(ctx, project.ID)
				require.NoError(t, err)
			}
			local, _ := createLocalWork(t, store, project)
			createLocalComment(t, store, purged)
			last := createLocalComment(t, store, shared)
			if skipped {
				_, edit, _, err := store.EditIssue(ctx, db.EditIssueParams{IssueID: shared.ID, Title: new("skipped title"), Actor: "new-actor"})
				require.NoError(t, err)
				last = *edit
				skipFederationPush(t, store, project, last)
				require.NoError(t, store.ResetFederatedProjectIfNoPendingPush(ctx, project.ID, 1, 0, store.InstanceUID(), last.ID))
			} else {
				_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example", HubProjectID: 1, HubProjectUID: project.UID, Actor: "new-actor", Enabled: true})
				require.NoError(t, err)
				require.NoError(t, store.ResetFederatedProject(ctx, project.ID, 1, 0))
			}
			requireLocalWork(t, store, local)
			pullHubSnapshot(t, store, project, shared)
			requireLocalWork(t, store, local)
			requireLocalWork(t, store, shared)
			for _, gone := range []db.Issue{purged, accepted, unconfirmed} {
				_, err = store.IssueByUID(ctx, gone.UID, db.IncludeDeletedYes)
				require.ErrorIs(t, err, db.ErrNotFound)
			}

			// Skipped work stays local. Held work still goes out once push is on.
			binding, err := store.EnableFederationPush(ctx, project.ID, 0)
			require.NoError(t, err)
			pending, err := store.PendingFederationPushEvents(ctx, project.ID, store.InstanceUID(), binding.PushCursorEventID, 100)
			require.NoError(t, err)
			require.Equal(t, skipped, len(pending) == 0)
			require.Equal(t, !skipped, slices.ContainsFunc(pending, func(event db.Event) bool {
				return event.Type == "issue.created" && *event.IssueUID == local.UID
			}))
		})
	}
	t.Run("a move cannot send a skipped comment", func(t *testing.T) {
		ctx := t.Context()
		projects := make([]db.Project, 3)
		for i, name := range []string{"skipped-comment-a", "skipped-comment-b", "skipped-comment-c"} {
			var err error
			projects[i], err = store.CreateProject(ctx, name)
			require.NoError(t, err)
		}
		bindRejoinSpokes(t, store, projects...)
		issue := createHubIssue(t, store, projects[0])
		skipFederationPush(t, store, projects[0], createLocalComment(t, store, issue))
		origin, err := uid.New()
		require.NoError(t, err)
		document := string(dbtest.IssueDocument(t, issue.UID, jsontext.Value(`{"uid":"`+issue.UID+`","short_id":"`+issue.ShortID+`","title":"shared"}`)))
		inserted, err := store.InsertRemoteEvent(ctx, projects[1].ID, dbtest.NewRemoteEvent(t, projects[1], &issue.UID, "issue.moved", "hub-actor", origin, time.Now().UnixMilli()+1, jsontext.Value(
			`{"issue_uid":"`+issue.UID+`","from_project_uid":"`+projects[0].UID+`","to_project_uid":"`+projects[1].UID+`","from_short_id":"`+issue.ShortID+`","to_short_id":"`+issue.ShortID+`","snapshot":`+document+`}`)))
		require.NoError(t, err)
		require.True(t, inserted)
		require.NoError(t, store.MaterializeFederatedProject(ctx, projects[1].ID))
		moved, err := store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		require.Equal(t, projects[1].ID, moved.ProjectID)
		requireLocalWork(t, store, moved)
		for _, to := range []db.Project{projects[0], projects[2]} {
			requireRejoinMove(t, store, moved, projects[1], to, db.ErrFederatedMoveUnsharedHistory)
		}
	})
	return nil
}

func createLocalWork(t *testing.T, store db.Storage, project db.Project) (db.Issue, db.Event) {
	t.Helper()
	issue, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "local task", Author: "new-actor"})
	require.NoError(t, err)
	return issue, createLocalComment(t, store, issue)
}

func createLocalComment(t *testing.T, store db.Storage, issue db.Issue) db.Event {
	t.Helper()
	_, event, err := store.CreateComment(t.Context(), db.CreateCommentParams{IssueID: issue.ID, Author: "new-actor", Body: "local note"})
	require.NoError(t, err)
	return event
}

func skipFederationPush(t *testing.T, store db.Storage, project db.Project, last db.Event) {
	t.Helper()
	binding, err := store.FederationBindingByProject(t.Context(), project.ID)
	require.NoError(t, err)
	quarantine, err := store.RecordFederationQuarantine(t.Context(), db.RecordFederationQuarantineParams{
		ProjectID: project.ID, Direction: db.FederationQuarantineDirectionPush, FirstEventID: binding.PushCursorEventID + 1,
		LastEventID: last.ID, Error: "references unknown issue", CreatedAt: time.Now().UTC(),
	})
	require.NoError(t, err)
	_, err = store.SkipFederationQuarantine(t.Context(), db.SkipFederationQuarantineParams{ID: quarantine.ID, ProjectID: project.ID, Actor: "operator"})
	require.NoError(t, err)
}

// requireLocalWork checks that the task still has its title and local comment.
func requireLocalWork(t *testing.T, store db.Storage, want db.Issue) {
	t.Helper()
	got, err := store.IssueByUID(t.Context(), want.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, want.ProjectID, got.ProjectID)
	require.Equal(t, want.Title, got.Title)
	comments, err := store.CommentsByIssue(t.Context(), got.ID)
	require.NoError(t, err)
	require.Len(t, comments, 1)
	require.Equal(t, "local note", comments[0].Body)
}

// pullHubSnapshot applies the baseline page a spoke pulls right after a reset.
// It is older than the local edits, so any edit the reset kept would win.
func pullHubSnapshot(t *testing.T, store db.Storage, project db.Project, issue db.Issue) {
	t.Helper()
	origin, err := uid.New()
	require.NoError(t, err)
	page := []db.RemoteEvent{
		dbtest.NewRemoteEvent(t, project, nil, "project.federation_enabled", "hub-actor", origin, 400, jsontext.Value(`{"project_uid":"`+project.UID+`","project_name":"`+project.Name+`","metadata":{}}`)),
		dbtest.NewRemoteEvent(t, project, &issue.UID, "issue.snapshot", "hub-actor", origin, 401, dbtest.IssueDocument(t, issue.UID, jsontext.Value(`{"uid":"`+issue.UID+`","title":"shared","author":"hub-actor","status":"open","metadata":{}}`))),
	}
	inserted, err := store.InsertRemoteEvents(t.Context(), project.ID, page)
	require.NoError(t, err)
	require.Equal(t, []bool{true, true}, inserted)
	require.NoError(t, db.MaterializeFederatedEvents(t.Context(), store, project.ID, []string{page[0].EventUID, page[1].EventUID}))
}
