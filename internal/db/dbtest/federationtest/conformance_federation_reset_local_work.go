package federationtest

import (
	"encoding/json/jsontext"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/uid"
)

// A hub purge resets every spoke. Work that never reached the hub exists only
// on the spoke, so the reset must rebuild it instead of deleting it.
func checkFederationResetKeepsLocalWork(t *testing.T, store db.Storage) error {
	t.Run("after a quarantine skip", func(t *testing.T) {
		ctx := t.Context()
		project, err := store.CreateProject(ctx, "reset-after-skip")
		require.NoError(t, err)
		bindRejoinSpokes(t, store, project)
		purged := createHubIssue(t, store, project)
		shared := createHubIssue(t, store, project)
		_, first, err := store.CreateComment(ctx, db.CreateCommentParams{IssueID: purged.ID, Author: "new-actor", Body: "edit of the purged task"})
		require.NoError(t, err)
		local, _ := createLocalWork(t, store, project)
		_, last, err := store.CreateComment(ctx, db.CreateCommentParams{IssueID: shared.ID, Author: "new-actor", Body: "local note"})
		require.NoError(t, err)
		quarantine, err := store.RecordFederationQuarantine(ctx, db.RecordFederationQuarantineParams{
			ProjectID: project.ID, Direction: db.FederationQuarantineDirectionPush,
			FirstEventID: first.ID, LastEventID: last.ID, EventUIDs: []string{first.UID, last.UID},
			Error: "references unknown issue", CreatedAt: time.Now().UTC(),
		})
		require.NoError(t, err)
		_, err = store.SkipFederationQuarantine(ctx, db.SkipFederationQuarantineParams{ID: quarantine.ID, ProjectID: project.ID, Actor: "operator"})
		require.NoError(t, err)

		binding, err := store.FederationBindingByProject(ctx, project.ID)
		require.NoError(t, err)
		require.NoError(t, store.ResetFederatedProjectIfNoPendingPush(ctx, project.ID, 1, 0, store.InstanceUID(), binding.PushCursorEventID))
		requireLocalWork(t, store, project, local)
		pullHubSnapshot(t, store, project, shared)
		requireLocalWork(t, store, project, local)
		requireLocalComment(t, store, shared.UID)
		_, err = store.IssueByUID(ctx, purged.UID, db.IncludeDeletedYes)
		require.ErrorIs(t, err, db.ErrNotFound)
		pending, _, err := store.PendingFederationPushStats(ctx, project.ID, store.InstanceUID(), 0)
		require.NoError(t, err)
		require.Zero(t, pending, "skipped work must not be offered to the hub again")
	})
	t.Run("after a read-only rejoin", func(t *testing.T) {
		ctx := t.Context()
		project, err := store.CreateProject(ctx, "reset-read-only")
		require.NoError(t, err)
		standalone, err := store.CreateProject(ctx, "reset-read-only-other")
		require.NoError(t, err)
		bindRejoinSpokes(t, store, project)
		purged := createHubIssue(t, store, project)
		shared := createHubIssue(t, store, project)
		_, sent, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "accepted, then purged", Author: "new-actor"})
		require.NoError(t, err)
		require.NoError(t, store.AdvanceFederationPushCursor(ctx, project.ID, sent.ID))
		_, err = store.LeaveFederationReplica(ctx, project.ID)
		require.NoError(t, err)
		for _, issue := range []db.Issue{purged, shared} {
			_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "new-actor", Body: "local note"})
			require.NoError(t, err)
		}
		local, _ := createLocalWork(t, store, project)
		moved, _ := createLocalWork(t, store, standalone)
		requireRejoinMove(t, store, moved, standalone, project, nil)

		binding := db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example", HubProjectID: 1, HubProjectUID: project.UID, Actor: "new-actor", Enabled: true}
		_, err = store.UpsertFederationBinding(ctx, binding)
		require.NoError(t, err)
		require.NoError(t, store.ResetFederatedProject(ctx, project.ID, 1, 0))
		pullHubSnapshot(t, store, project, shared)
		requireLocalWork(t, store, project, local)
		requireLocalWork(t, store, project, moved)
		requireLocalComment(t, store, shared.UID)
		for _, uid := range []string{purged.UID, *sent.IssueUID} {
			_, err = store.IssueByUID(ctx, uid, db.IncludeDeletedYes)
			require.ErrorIs(t, err, db.ErrNotFound)
		}

		// Turning push on later still offers the held work to the hub.
		binding, err = store.EnableFederationPush(ctx, project.ID, 0)
		require.NoError(t, err)
		pending, err := store.PendingFederationPushEvents(ctx, project.ID, store.InstanceUID(), binding.PushCursorEventID, 100)
		require.NoError(t, err)
		offered := map[string]string{}
		for _, event := range pending {
			if event.Type == "issue.created" || event.Type == "issue.moved" {
				offered[*event.IssueUID] = event.Type
			}
		}
		require.Equal(t, map[string]string{local.UID: "issue.created", moved.UID: "issue.moved"}, offered)
	})
	t.Run("moves", func(t *testing.T) { checkFederationResetMoves(t, store) })
	return nil
}

// A move carries the whole task. After a reset it may survive only for a task
// the hub never had, or it would bring back a task the hub purged.
func checkFederationResetMoves(t *testing.T, store db.Storage) {
	for _, path := range []string{"skipped", "held"} {
		t.Run(path, func(t *testing.T) {
			ctx := t.Context()
			source, err := store.CreateProject(ctx, "reset-move-source-"+path)
			require.NoError(t, err)
			target, err := store.CreateProject(ctx, "reset-move-target-"+path)
			require.NoError(t, err)
			bindRejoinSpokes(t, store, source, target)
			fromHub := createHubIssue(t, store, source)
			edited := createHubIssue(t, store, target)
			accepted, sent, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: source.ID, Title: "accepted by the hub", Author: "new-actor"})
			require.NoError(t, err)
			require.NoError(t, store.AdvanceFederationPushCursor(ctx, source.ID, sent.ID))
			for _, project := range []db.Project{source, target} {
				_, err = store.LeaveFederationReplica(ctx, project.ID)
				require.NoError(t, err)
			}
			// Moving out of a detached project records no copy of the task, so
			// only the source's history can rebuild it.
			local, creation := createLocalWork(t, store, source)
			for _, issue := range []db.Issue{fromHub, accepted, local} {
				requireRejoinMove(t, store, issue, source, target, nil)
			}
			_, last, err := store.CreateComment(ctx, db.CreateCommentParams{IssueID: edited.ID, Author: "new-actor", Body: "edit of the purged task"})
			require.NoError(t, err)

			push := path == "skipped"
			for i, project := range []db.Project{source, target} {
				binding, err := store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example", HubProjectID: int64(i + 1), HubProjectUID: project.UID, Actor: "new-actor", Enabled: true, PushEnabled: push})
				require.NoError(t, err)
				if !push {
					continue
				}
				through := map[int64]int64{source.ID: creation.ID, target.ID: last.ID}[project.ID]
				quarantine, err := store.RecordFederationQuarantine(ctx, db.RecordFederationQuarantineParams{
					ProjectID: project.ID, Direction: db.FederationQuarantineDirectionPush,
					FirstEventID: binding.PushCursorEventID + 1, LastEventID: through, Error: "move missing snapshot", CreatedAt: time.Now().UTC(),
				})
				require.NoError(t, err)
				_, err = store.SkipFederationQuarantine(ctx, db.SkipFederationQuarantineParams{ID: quarantine.ID, ProjectID: project.ID, Actor: "operator"})
				require.NoError(t, err)
			}
			for _, project := range []db.Project{source, target} {
				if push {
					binding, err := store.FederationBindingByProject(ctx, project.ID)
					require.NoError(t, err)
					require.NoError(t, store.ResetFederatedProjectIfNoPendingPush(ctx, project.ID, 1, 0, store.InstanceUID(), binding.PushCursorEventID))
				} else {
					require.NoError(t, store.ResetFederatedProject(ctx, project.ID, 1, 0))
				}
			}
			require.NoError(t, store.MaterializeFederatedProject(ctx, target.ID))
			requireLocalTask(t, store, target, local)
			for _, purged := range []db.Issue{fromHub, accepted, edited} {
				_, err = store.IssueByUID(ctx, purged.UID, db.IncludeDeletedYes)
				require.ErrorIs(t, err, db.ErrNotFound)
			}
			if !push {
				return
			}
			// A move could send the kept task's comments to the hub.
			shared := createHubIssue(t, store, target)
			requireRejoinMove(t, store, shared, target, source, db.ErrFederatedMoveUnsharedHistory)
		})
	}
	t.Run("only edits of a purged task are left", func(t *testing.T) {
		ctx := t.Context()
		source, err := store.CreateProject(ctx, "reset-move-free-source")
		require.NoError(t, err)
		target, err := store.CreateProject(ctx, "reset-move-free-target")
		require.NoError(t, err)
		bindRejoinSpokes(t, store, source, target)
		purged := createHubIssue(t, store, source)
		_, edit, err := store.CreateComment(ctx, db.CreateCommentParams{IssueID: purged.ID, Author: "new-actor", Body: "edit of the purged task"})
		require.NoError(t, err)
		quarantine, err := store.RecordFederationQuarantine(ctx, db.RecordFederationQuarantineParams{
			ProjectID: source.ID, Direction: db.FederationQuarantineDirectionPush,
			FirstEventID: edit.ID, LastEventID: edit.ID, Error: "references unknown issue", CreatedAt: time.Now().UTC(),
		})
		require.NoError(t, err)
		_, err = store.SkipFederationQuarantine(ctx, db.SkipFederationQuarantineParams{ID: quarantine.ID, ProjectID: source.ID, Actor: "operator"})
		require.NoError(t, err)
		require.NoError(t, store.ResetFederatedProjectIfNoPendingPush(ctx, source.ID, 1, 0, store.InstanceUID(), edit.ID))
		requireRejoinMove(t, store, createHubIssue(t, store, source), source, target, nil)
	})
}

func createLocalWork(t *testing.T, store db.Storage, project db.Project) (db.Issue, db.Event) {
	t.Helper()
	issue, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "local task", Author: "new-actor"})
	require.NoError(t, err)
	_, comment, err := store.CreateComment(t.Context(), db.CreateCommentParams{IssueID: issue.ID, Author: "new-actor", Body: "local note"})
	require.NoError(t, err)
	return issue, comment
}

func requireLocalWork(t *testing.T, store db.Storage, project db.Project, want db.Issue) {
	t.Helper()
	requireLocalTask(t, store, project, want)
	got, err := store.IssueByUID(t.Context(), want.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, want.ShortID, got.ShortID)
}

func requireLocalTask(t *testing.T, store db.Storage, project db.Project, want db.Issue) {
	t.Helper()
	got, err := store.IssueByUID(t.Context(), want.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, project.ID, got.ProjectID)
	require.Equal(t, "local task", got.Title)
	requireLocalComment(t, store, want.UID)
}

func requireLocalComment(t *testing.T, store db.Storage, issueUID string) {
	t.Helper()
	issue, err := store.IssueByUID(t.Context(), issueUID, db.IncludeDeletedNo)
	require.NoError(t, err)
	comments, err := store.CommentsByIssue(t.Context(), issue.ID)
	require.NoError(t, err)
	require.Len(t, comments, 1)
	require.Equal(t, "local note", comments[0].Body)
}

// pullHubSnapshot applies the baseline page a spoke pulls right after a reset.
// The page starts with a project event, so the spoke rebuilds every issue.
func pullHubSnapshot(t *testing.T, store db.Storage, project db.Project, issue db.Issue) {
	t.Helper()
	origin, err := uid.New()
	require.NoError(t, err)
	// A purge writes the baseline, so it is newer than the edits held here.
	now := time.Now().UnixMilli() + 1
	page := []db.RemoteEvent{
		dbtest.NewRemoteEvent(t, project, nil, "project.federation_enabled", "hub-actor", origin, now, jsontext.Value(`{"project_uid":"`+project.UID+`","project_name":"`+project.Name+`","metadata":{}}`)),
		dbtest.NewRemoteEvent(t, project, &issue.UID, "issue.snapshot", "hub-actor", origin, now+1, dbtest.IssueDocument(t, issue.UID, jsontext.Value(`{"uid":"`+issue.UID+`","title":"shared","author":"hub-actor","status":"open","metadata":{}}`))),
	}
	inserted, err := store.InsertRemoteEvents(t.Context(), project.ID, page)
	require.NoError(t, err)
	require.Equal(t, []bool{true, true}, inserted)
	require.NoError(t, db.MaterializeFederatedEvents(t.Context(), store, project.ID, []string{page[0].EventUID, page[1].EventUID}))
}
