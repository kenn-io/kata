package federation

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func rejoinDirectSpoke(t *testing.T, hub *testenv.Env, hubProject db.Project, spoke *moveDeliverySpoke, spokeProject db.Project, actor string) {
	t.Helper()
	ctx := t.Context()
	hubBinding, err := hub.DB.FederationBindingByProject(ctx, hubProject.ID)
	require.NoError(t, err)
	grant, err := hub.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		SpokeInstanceUID: spoke.env.DB.InstanceUID(),
		ProjectID:        &hubProject.ID,
		Capabilities:     "pull,push",
		Actor:            actor,
	})
	require.NoError(t, err)
	_, err = spoke.env.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            spokeProject.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               hub.URL,
		HubProjectID:         hubProject.ID,
		HubProjectUID:        hubProject.UID,
		ReplayHorizonEventID: hubBinding.ReplayHorizonEventID,
		PullCursorEventID:    max(hubBinding.ReplayHorizonEventID-1, 0),
		PushEnabled:          true,
		Actor:                actor,
		Enabled:              true,
	})
	require.NoError(t, err)
	spoke.credentials[hubProject.UID] = config.FederationCredential{
		HubURL:       hub.URL,
		HubProjectID: hubProject.ID,
		Token:        grant.Token,
		Actor:        actor,
		Capabilities: "pull,push",
	}
}

func TestSyncFederationDetachedRoundTripMove(t *testing.T) {
	type scenario struct {
		name       string
		hubOrigin  bool
		twoWindows bool
		editAfter  bool
	}
	scenarios := []scenario{
		{name: "single window hub origin with edit", hubOrigin: true, twoWindows: false, editAfter: true},
		{name: "single window hub origin without edit", hubOrigin: true, twoWindows: false, editAfter: false},
		{name: "single window local task with edit", hubOrigin: false, twoWindows: false, editAfter: true},
		{name: "two windows hub origin with edit", hubOrigin: true, twoWindows: true, editAfter: true},
		{name: "two windows local task with edit", hubOrigin: false, twoWindows: true, editAfter: true},
	}

	for _, tc := range scenarios {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			hub, projects := newMoveDeliveryHub(t, "shared-project")
			hubProject := projects[0]
			spoke := newMoveDeliverySpoke(t, hub, projects, "worker")
			shared := spoke.projects[0]
			localOnly, err := spoke.env.DB.CreateProject(ctx, "local-project")
			require.NoError(t, err)

			var issueUID string
			if tc.hubOrigin {
				created, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{
					ProjectID: hubProject.ID,
					Title:     "hub task",
					Author:    "worker",
				})
				require.NoError(t, err)
				issueUID = created.UID
			}
			require.NoError(t, spoke.sync(t, 0))

			// Disconnect shared project from the hub.
			_, err = spoke.env.DB.LeaveFederationReplica(ctx, shared.ID)
			require.NoError(t, err)

			var task db.Issue
			if tc.hubOrigin {
				task, err = spoke.env.DB.IssueByUID(ctx, issueUID, db.IncludeDeletedNo)
				require.NoError(t, err)
			} else {
				task, _, err = spoke.env.DB.CreateIssue(ctx, db.CreateIssueParams{
					ProjectID: shared.ID,
					Title:     "detached local task",
					Author:    "worker",
				})
				require.NoError(t, err)
				issueUID = task.UID
			}

			// Move task out of the detached shared project into another local project.
			movedOut, err := spoke.env.DB.MoveIssueProject(ctx, db.MoveIssueProjectIn{
				IssueID:       task.ID,
				FromProjectID: shared.ID,
				ToProjectID:   localOnly.ID,
				IfMatchRev:    task.Revision,
				Actor:         "worker",
			})
			require.NoError(t, err)

			if tc.twoWindows {
				rejoinDirectSpoke(t, hub, hubProject, &spoke, shared, "worker")
				require.NoError(t, spoke.sync(t, 0))
				_, err = spoke.env.DB.LeaveFederationReplica(ctx, shared.ID)
				require.NoError(t, err)
			}

			// Move task back into the detached shared project before reconnecting.
			movedBack, err := spoke.env.DB.MoveIssueProject(ctx, db.MoveIssueProjectIn{
				IssueID:       movedOut.Issue.ID,
				FromProjectID: localOnly.ID,
				ToProjectID:   shared.ID,
				IfMatchRev:    movedOut.Issue.Revision,
				Actor:         "worker",
			})
			require.NoError(t, err)

			wantTitle := movedBack.Issue.Title
			if tc.editAfter {
				wantTitle = "updated after round-trip"
				_, _, _, err = spoke.env.DB.EditIssue(ctx, db.EditIssueParams{
					IssueID: movedBack.Issue.ID,
					Title:   new(wantTitle),
					Actor:   "worker",
				})
				require.NoError(t, err)
			}

			// Reconnect and sync; must not fail with ErrNotFound or stall sync.
			rejoinDirectSpoke(t, hub, hubProject, &spoke, shared, "worker")
			require.NoError(t, spoke.sync(t, 0))

			// Verify hub and spoke converged cleanly.
			hubIssue, err := hub.DB.IssueByUID(ctx, issueUID, db.IncludeDeletedNo)
			require.NoError(t, err)
			require.Equal(t, hubProject.ID, hubIssue.ProjectID)
			require.Equal(t, wantTitle, hubIssue.Title)

			spokeIssue, err := spoke.env.DB.IssueByUID(ctx, issueUID, db.IncludeDeletedNo)
			require.NoError(t, err)
			require.Equal(t, shared.ID, spokeIssue.ProjectID)
			require.Equal(t, wantTitle, spokeIssue.Title)

			binding, err := spoke.env.DB.FederationBindingByProject(ctx, shared.ID)
			require.NoError(t, err)
			pendingCount, _, err := spoke.env.DB.PendingFederationPushStats(ctx, shared.ID, spoke.env.DB.InstanceUID(), binding.PushCursorEventID)
			require.NoError(t, err)
			require.Zero(t, pendingCount, "no pending push events should remain after sync")

			// Subsequent edits and syncs keep working cleanly.
			followUpTitle := "follow-up after reconnect"
			_, _, _, err = spoke.env.DB.EditIssue(ctx, db.EditIssueParams{
				IssueID: spokeIssue.ID,
				Title:   new(followUpTitle),
				Actor:   "worker",
			})
			require.NoError(t, err)
			require.NoError(t, spoke.sync(t, 0))

			hubIssue, err = hub.DB.IssueByUID(ctx, issueUID, db.IncludeDeletedNo)
			require.NoError(t, err)
			require.Equal(t, followUpTitle, hubIssue.Title)
		})
	}
}
