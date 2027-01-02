package federation

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/jsonl"
	"go.kenn.io/kata/internal/testenv"
)

// Round 9 Case 1 end-to-end: a scoped C-only backup containing a private
// comment written after an offline A->C move refuses reconnect even if the hub
// independently moves the task back to C, for both durable-marker exports and
// legacy pre-marker exports that carry a historical hub snapshot.
func TestScopedRestoreOfflineMoveNeverReachesHub(t *testing.T) {
	for _, tc := range []struct {
		name        string
		stripMarker bool
	}{
		{name: "durable_marker", stripMarker: false},
		{name: "legacy_unmarked_backup", stripMarker: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			hub, hubProjects := newMoveDeliveryHub(t, "proj-a", "proj-c")
			spoke := newMoveDeliverySpoke(t, hub, hubProjects, "user-a", "user-a")
			projA := spoke.projects[0]
			projC := spoke.projects[1]

			// Create task in C, sync, move C -> A online, sync.
			taskC, _, err := spoke.env.DB.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: projC.ID, Title: "Originally in C", Author: "user-a",
			})
			require.NoError(t, err)
			require.NoError(t, spoke.sync(t, 1))

			movedOnline, err := spoke.env.DB.MoveIssueProject(ctx, db.MoveIssueProjectIn{
				IssueID: taskC.ID, FromProjectID: projC.ID, ToProjectID: projA.ID,
				IfMatchRev: taskC.Revision, Actor: "user-a",
			})
			require.NoError(t, err)
			require.NoError(t, spoke.sync(t, 0))
			require.NoError(t, spoke.sync(t, 1))

			// Disconnect both A and C, move A -> C offline, and add a private comment.
			_, err = spoke.env.DB.LeaveFederationReplica(ctx, projA.ID)
			require.NoError(t, err)
			_, err = spoke.env.DB.LeaveFederationReplica(ctx, projC.ID)
			require.NoError(t, err)

			movedOffline, err := spoke.env.DB.MoveIssueProject(ctx, db.MoveIssueProjectIn{
				IssueID: movedOnline.Issue.ID, FromProjectID: projA.ID, ToProjectID: projC.ID,
				IfMatchRev: movedOnline.Issue.Revision, Actor: "user-a",
			})
			require.NoError(t, err)
			require.Len(t, movedOffline.Warnings, 1)

			_, _, err = spoke.env.DB.CreateComment(ctx, db.CreateCommentParams{
				IssueID: movedOffline.Issue.ID, Author: "user-a", Body: "private offline comment",
			})
			require.NoError(t, err)

			if tc.stripMarker {
				_, err = spoke.env.DB.ExecContext(ctx, `DELETE FROM meta WHERE key = ?`,
					db.OfflineMoveMetaKey(projC.UID, taskC.UID))
				require.NoError(t, err)
			}

			// Export C alone and restore into a fresh database.
			var exportBuf bytes.Buffer
			require.NoError(t, jsonl.Export(ctx, spoke.env.DB, &exportBuf, jsonl.ExportOptions{ProjectID: projC.ID}))

			restoredEnv := testenv.New(t)
			require.NoError(t, jsonl.Import(ctx, bytes.NewReader(exportBuf.Bytes()), restoredEnv.DB))
			restoredC, err := restoredEnv.DB.ProjectByUID(ctx, projC.UID)
			require.NoError(t, err)

			// Independently move the task back to C on the hub so any leaked push
			// would be accepted by the hub.
			hubTask, err := hub.DB.IssueByUID(ctx, taskC.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			_, err = hub.DB.MoveIssueProject(ctx, db.MoveIssueProjectIn{
				IssueID: hubTask.ID, FromProjectID: hubProjects[0].ID, ToProjectID: hubProjects[1].ID,
				IfMatchRev: hubTask.Revision, Actor: "hub-actor",
			})
			require.NoError(t, err)

			// Both preflight and HTTP replica bind must refuse with 409.
			_, err = restoredEnv.DB.LocallyMovedIssues(ctx, restoredC.ID)
			refusal, ok := errors.AsType[*db.PrivateIssuesError](err)
			require.True(t, ok, "preflight must refuse, got %v", err)
			require.True(t, refusal.OfflineMove)

			grant, err := hub.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
				SpokeInstanceUID: restoredEnv.DB.InstanceUID(), ProjectID: &hubProjects[1].ID,
				Capabilities: "pull,push", Actor: "user-a",
			})
			require.NoError(t, err)
			hubBinding, err := hub.DB.FederationBindingByProject(ctx, hubProjects[1].ID)
			require.NoError(t, err)

			bodyBytes, err := json.Marshal(map[string]any{
				"hub_url": hub.URL, "hub_project_id": hubProjects[1].ID, "hub_project_uid": hubProjects[1].UID,
				"project_name": restoredC.Name, "replay_horizon_event_id": hubBinding.ReplayHorizonEventID,
				"token": grant.Token, "capabilities": "pull,push", "actor": "user-a", "push_enabled": true,
			})
			require.NoError(t, err)
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, restoredEnv.URL+"/api/v1/federation/replicas", bytes.NewReader(bodyBytes))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")
			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			defer func() { _ = resp.Body.Close() }()
			require.Equal(t, http.StatusConflict, resp.StatusCode)

			// Verify the private comment never reached the hub.
			hubTaskAfter, err := hub.DB.IssueByUID(ctx, taskC.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			hubComments, err := hub.DB.CommentsByIssue(ctx, hubTaskAfter.ID)
			require.NoError(t, err)
			require.Empty(t, hubComments, "private offline comment must never reach hub")
		})
	}
}

// Round 9 Case 2 end-to-end: an older unmarked return restored with
// --new-instance adopts both pre-return comments and post-return comment edits
// so the hub receives the corrected text and an unrelated hub purge reset
// preserves the corrected text on both sides.
func TestNewInstanceUnmarkedReturnCommentEditSurvivesHubPurgeReset(t *testing.T) {
	ctx := t.Context()
	hub, projects := newMoveDeliveryHub(t, "shared-new-instance")
	spoke := newMoveDeliverySpoke(t, hub, projects, "new-actor")
	project := spoke.projects[0]
	known, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: projects[0].ID, Title: "Shared task", Body: "shared body", Author: "worker",
	})
	require.NoError(t, err)
	require.NoError(t, spoke.sync(t, 0))

	_, err = spoke.env.DB.LeaveFederationReplica(ctx, project.ID)
	require.NoError(t, err)

	private, err := spoke.env.DB.CreateProject(ctx, "private-new-instance")
	require.NoError(t, err)
	knownLocal, err := spoke.env.DB.IssueByUID(ctx, known.UID, db.IncludeDeletedNo)
	require.NoError(t, err)

	// Move out, strip private_issue mark to reproduce a pre-mark database,
	// comment in private, move back without held-cursor protection, and edit
	// the comment after returning before exporting.
	outRes, err := spoke.env.DB.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID: knownLocal.ID, FromProjectID: project.ID, ToProjectID: private.ID,
		IfMatchRev: knownLocal.Revision, Actor: "new-actor",
	})
	require.NoError(t, err)
	_, err = spoke.env.DB.ExecContext(ctx, `DELETE FROM meta WHERE key = ?`, db.PrivateIssuePrefix+known.UID)
	require.NoError(t, err)

	comment, _, err := spoke.env.DB.CreateComment(ctx, db.CreateCommentParams{
		IssueID: outRes.Issue.ID, Author: "new-actor", Body: "original draft",
	})
	require.NoError(t, err)

	var savedHeld string
	require.NoError(t, spoke.env.DB.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`,
		db.FederationHeldCursorPrefix+project.UID).Scan(&savedHeld))
	_, err = spoke.env.DB.ExecContext(ctx, `DELETE FROM meta WHERE key = ?`,
		db.FederationHeldCursorPrefix+project.UID)
	require.NoError(t, err)

	_, err = spoke.env.DB.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID: outRes.Issue.ID, FromProjectID: private.ID, ToProjectID: project.ID,
		IfMatchRev: outRes.Issue.Revision, Actor: "new-actor",
	})
	require.NoError(t, err)
	_, err = spoke.env.DB.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES(?,?)`,
		db.FederationHeldCursorPrefix+project.UID, savedHeld)
	require.NoError(t, err)

	// Edit the comment AFTER returning, while still offline and before export.
	_, _, _, err = spoke.env.DB.EditComment(ctx, db.EditCommentParams{
		IssueID: outRes.Issue.ID, CommentUID: comment.UID, Body: "corrected after return", Actor: "new-actor",
	})
	require.NoError(t, err)

	var exportBuf bytes.Buffer
	require.NoError(t, jsonl.Export(ctx, spoke.env.DB, &exportBuf, jsonl.ExportOptions{}))

	restoredEnv := testenv.New(t)
	require.NoError(t, jsonl.ImportWithOptions(ctx, bytes.NewReader(exportBuf.Bytes()), restoredEnv.DB, jsonl.ImportOptions{NewInstance: true}))
	restoredProj, err := restoredEnv.DB.ProjectByUID(ctx, project.UID)
	require.NoError(t, err)

	hubBinding, err := hub.DB.FederationBindingByProject(ctx, projects[0].ID)
	require.NoError(t, err)
	_, err = restoredEnv.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: restoredProj.ID, Role: db.FederationRoleSpoke, HubURL: hub.URL,
		HubProjectID: projects[0].ID, HubProjectUID: projects[0].UID,
		ReplayHorizonEventID: hubBinding.ReplayHorizonEventID,
		Actor:                "new-actor", Enabled: true, PushEnabled: true,
	})
	require.NoError(t, err)
	grant, err := hub.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		SpokeInstanceUID: restoredEnv.DB.InstanceUID(), ProjectID: &projects[0].ID,
		Capabilities: "push,pull", Actor: "new-actor",
	})
	require.NoError(t, err)
	restoredSpoke := moveDeliverySpoke{
		env:      restoredEnv,
		projects: []db.Project{restoredProj},
		credentials: moveCredentialStore{
			projects[0].UID: {HubURL: hub.URL, HubProjectID: projects[0].ID, Token: grant.Token, Actor: "new-actor"},
		},
	}

	require.NoError(t, restoredSpoke.sync(t, 0))

	// Trigger a full baseline reset via an unrelated hub purge, then sync again.
	purged, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: projects[0].ID, Title: "Unrelated hub purge", Author: "worker",
	})
	require.NoError(t, err)
	_, err = hub.DB.PurgeIssue(ctx, purged.ID, "worker", nil)
	require.NoError(t, err)
	for range 2 {
		require.NoError(t, restoredSpoke.sync(t, 0))
	}

	for name, side := range map[string]db.Storage{"hub": hub.DB, "spoke": restoredEnv.DB} {
		issue, err := side.IssueByUID(ctx, known.UID, db.IncludeDeletedNo)
		require.NoError(t, err, name)
		comments, err := side.CommentsByIssue(ctx, issue.ID)
		require.NoError(t, err, name)
		require.Len(t, comments, 1, name)
		require.Equal(t, "corrected after return", comments[0].Body, name)
	}
}

// An upgraded pull-only spoke with an offline-moved task refuses before pulling
// or resetting, so a hub purge cannot delete the local task.
func TestPullOnlyStuckOfflineMoveRefusesBeforeResetAndPreservesTask(t *testing.T) {
	ctx := t.Context()
	hub, projects := newMoveDeliveryHub(t, "shared-pull-only")
	spoke := newMoveDeliverySpoke(t, hub, projects, "new-actor")
	project := spoke.projects[0]
	require.NoError(t, spoke.sync(t, 0))

	bindingBefore, err := spoke.env.DB.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	_, err = spoke.env.DB.LeaveFederationReplica(ctx, project.ID)
	require.NoError(t, err)

	private, err := spoke.env.DB.CreateProject(ctx, "private-pull-only")
	require.NoError(t, err)
	privTask, _, err := spoke.env.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: private.ID, Title: "Must not be deleted by pull-only reset", Author: "new-actor",
	})
	require.NoError(t, err)
	movedIn, err := spoke.env.DB.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID: privTask.ID, FromProjectID: private.ID, ToProjectID: project.ID,
		IfMatchRev: privTask.Revision, Actor: "new-actor",
	})
	require.NoError(t, err)
	require.Len(t, movedIn.Warnings, 1)

	// Simulate an older pull-only reconnect before offline-move refusal existed.
	_, err = spoke.env.DB.ExecContext(ctx, `INSERT INTO federation_bindings(
		project_id,role,hub_url,hub_project_id,hub_project_uid,replay_horizon_event_id,
		pull_cursor_event_id,push_enabled,push_cursor_event_id,bound_actor,allow_insecure,enabled)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`,
		project.ID, string(db.FederationRoleSpoke), hub.URL, projects[0].ID, projects[0].UID,
		bindingBefore.ReplayHorizonEventID, bindingBefore.PullCursorEventID, 0,
		bindingBefore.PushCursorEventID, "new-actor", 0, 1)
	require.NoError(t, err)

	// Purge an unrelated hub task so the next pull would require a full reset.
	purged, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: projects[0].ID, Title: "Unrelated hub purge", Author: "worker",
	})
	require.NoError(t, err)
	_, err = hub.DB.PurgeIssue(ctx, purged.ID, "worker", nil)
	require.NoError(t, err)

	err = spoke.sync(t, 0)
	refusal, ok := errors.AsType[*db.PrivateIssuesError](err)
	require.True(t, ok, "pull-only sync must refuse before reset, got %v", err)
	require.True(t, refusal.OfflineMove)
	require.True(t, refusal.Connected)

	preserved, err := spoke.env.DB.IssueByUID(ctx, privTask.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, project.ID, preserved.ProjectID)
	require.Equal(t, "Must not be deleted by pull-only reset", preserved.Title)
}
