package federation

import (
	"encoding/json/jsontext"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/uid"
)

// Reproduces #2568: a synced task closed as wontfix is reopened offline on a
// spoke while an external import (such as Todoist) completes it on the hub.
// Reconnecting must converge without hitting the DB closed-field CHECK error
// and must deliver unrelated tasks created while offline.
func TestSyncFederationOfflineReopenWithImportedCompletionConverges(t *testing.T) {
	ctx := t.Context()
	hub := testenv.New(t)
	spoke := testenv.New(t)
	hubProject := createFederatedHubForPush(t, hub)
	hubBinding, err := hub.DB.FederationBindingByProject(ctx, hubProject.ID)
	require.NoError(t, err)
	grant, err := hub.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		SpokeInstanceUID: spoke.DB.InstanceUID(),
		ProjectID:        &hubProject.ID,
		Capabilities:     "pull,push",
		Actor:            "worker",
	})
	require.NoError(t, err)
	var replica api.CreateFederationReplicaResponseBody
	postJSON(t, spoke.URL, "/api/v1/federation/replicas", map[string]any{
		"hub_url": hub.URL, "hub_project_id": hubProject.ID, "hub_project_uid": hubProject.UID,
		"project_name": "spoke-project", "replay_horizon_event_id": hubBinding.ReplayHorizonEventID,
		"token": grant.Token, "capabilities": "pull,push", "actor": "worker", "push_enabled": true,
	}, &replica)
	spokeProjectID := replica.Project.ID
	cred := config.FederationCredential{
		HubURL: hub.URL, HubProjectID: hubProject.ID, Token: grant.Token, Capabilities: "pull,push",
	}

	syncBoth := func() {
		t.Helper()
		binding, err := spoke.DB.FederationBindingByProject(ctx, spokeProjectID)
		require.NoError(t, err)
		require.NoError(t, SyncFederationOnce(ctx, spoke.DB, binding, cred))
	}

	// 1. Hub imports a synced task and closes it as wontfix; spoke pulls it.
	createdAt := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Millisecond)
	_, _, err = hub.DB.ImportBatch(ctx, db.ImportBatchParams{
		ProjectID: hubProject.ID,
		Source:    "todoist:proj-1",
		Actor:     "todoist-sync",
		Items: []db.ImportItem{{
			ExternalID: "td-1",
			Title:      "Synced task",
			Author:     "worker",
			Status:     "open",
			CreatedAt:  createdAt,
			UpdatedAt:  createdAt,
		}},
	})
	require.NoError(t, err)
	hubIssues, err := hub.DB.ListIssues(ctx, db.ListIssuesParams{ProjectID: hubProject.ID})
	require.NoError(t, err)
	require.Len(t, hubIssues, 1)
	syncedHub := hubIssues[0]

	_, _, _, err = hub.DB.CloseIssue(ctx, syncedHub.ID, "wontfix", "worker", "Not doing this", nil)
	require.NoError(t, err)
	syncBoth()

	syncedSpoke, err := spoke.DB.IssueByUID(ctx, syncedHub.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, "closed", syncedSpoke.Status)
	require.NotNil(t, syncedSpoke.ClosedReason)
	require.Equal(t, "wontfix", *syncedSpoke.ClosedReason)

	// 2. Spoke goes offline, reopens the synced task, claims it with a timed
	// assignment, and creates a new task.
	_, reopenEvt, _, err := spoke.DB.ReopenIssue(ctx, syncedSpoke.ID, "worker")
	require.NoError(t, err)
	require.NotNil(t, reopenEvt)
	claimed, err := spoke.DB.ClaimOwner(ctx, db.ClaimOwnerParams{
		IssueID: syncedSpoke.ID,
		Actor:   "worker",
		TTL:     time.Hour,
	})
	require.NoError(t, err)
	require.NotNil(t, claimed.Event)
	assignEvt := claimed.Event
	offlineTask, _, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: spokeProjectID,
		Title:     "Created offline",
		Author:    "worker",
	})
	require.NoError(t, err)

	// Advance the hub's HLC clock via a separate local-only project so the
	// hub's import event deterministically orders after the spoke's reopen and
	// timed assignment without altering any event hashes in the shared project.
	anchorProject, err := hub.DB.CreateProject(ctx, "clock-anchor")
	require.NoError(t, err)
	_, anchorEvt, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: anchorProject.ID, Title: "anchor", Author: "worker"})
	require.NoError(t, err)
	_, err = hub.DB.ExecContext(ctx, `UPDATE events SET hlc_physical_ms = ? WHERE id = ?`,
		max(reopenEvt.HLCPhysicalMS, assignEvt.HLCPhysicalMS)+10, anchorEvt.ID)
	require.NoError(t, err)

	// 3. Meanwhile, someone completes the task in Todoist and the hub imports it.
	completedAt := time.Now().UTC().Add(time.Minute).Truncate(time.Millisecond)
	doneReason := "done"
	_, _, err = hub.DB.ImportBatch(ctx, db.ImportBatchParams{
		ProjectID: hubProject.ID,
		Source:    "todoist:proj-1",
		Actor:     "todoist-sync",
		Items: []db.ImportItem{{
			ExternalID:   "td-1",
			Title:        "Synced task",
			Author:       "worker",
			Status:       "closed",
			ClosedReason: &doneReason,
			ClosedAt:     &completedAt,
			CreatedAt:    createdAt,
			UpdatedAt:    completedAt,
		}},
	})
	require.NoError(t, err)
	hubTask, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: hubProject.ID,
		Title:     "Created on hub",
		Author:    "worker",
	})
	require.NoError(t, err)

	// 4. Spoke reconnects and syncs. Both sides must converge without error.
	syncBoth()

	gotHub, err := hub.DB.IssueByUID(ctx, syncedHub.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	gotSpoke, err := spoke.DB.IssueByUID(ctx, syncedHub.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, "closed", gotHub.Status)
	require.NotNil(t, gotHub.ClosedReason)
	require.Equal(t, "done", *gotHub.ClosedReason)
	require.NotNil(t, gotHub.ClosedAt)
	require.Nil(t, gotHub.AssignmentExpiresOn, "imported completion must clear the intervening temporary assignment expiry")
	require.Equal(t, gotHub.Status, gotSpoke.Status)
	require.Equal(t, gotHub.ClosedReason, gotSpoke.ClosedReason)
	require.Nil(t, gotSpoke.AssignmentExpiresOn)

	_, err = hub.DB.IssueByUID(ctx, offlineTask.UID, db.IncludeDeletedNo)
	require.NoError(t, err, "offline task created after reopen must reach the hub")
	_, err = spoke.DB.IssueByUID(ctx, hubTask.UID, db.IncludeDeletedNo)
	require.NoError(t, err, "hub task must reach the spoke")
}

// Existing histories written by older releases may already contain an import
// issue.updated event carrying closed_reason/closed_at without status. An
// offline reopen pushed before that event must still converge cleanly without
// failing the database CHECK constraint.
func TestSyncFederationOfflineReopenWithLegacyPartialImportHistoryConverges(t *testing.T) {
	ctx := t.Context()
	hub := testenv.New(t)
	spoke := testenv.New(t)
	hubProject := createFederatedHubForPush(t, hub)
	hubBinding, err := hub.DB.FederationBindingByProject(ctx, hubProject.ID)
	require.NoError(t, err)
	grant, err := hub.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		SpokeInstanceUID: spoke.DB.InstanceUID(),
		ProjectID:        &hubProject.ID,
		Capabilities:     "pull,push",
		Actor:            "worker",
	})
	require.NoError(t, err)
	var replica api.CreateFederationReplicaResponseBody
	postJSON(t, spoke.URL, "/api/v1/federation/replicas", map[string]any{
		"hub_url": hub.URL, "hub_project_id": hubProject.ID, "hub_project_uid": hubProject.UID,
		"project_name": "spoke-project", "replay_horizon_event_id": hubBinding.ReplayHorizonEventID,
		"token": grant.Token, "capabilities": "pull,push", "actor": "worker", "push_enabled": true,
	}, &replica)
	spokeProjectID := replica.Project.ID
	cred := config.FederationCredential{
		HubURL: hub.URL, HubProjectID: hubProject.ID, Token: grant.Token, Capabilities: "pull,push",
	}

	syncBoth := func() {
		t.Helper()
		binding, err := spoke.DB.FederationBindingByProject(ctx, spokeProjectID)
		require.NoError(t, err)
		require.NoError(t, SyncFederationOnce(ctx, spoke.DB, binding, cred))
	}

	issue, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: hubProject.ID, Title: "Legacy synced task", Author: "worker"})
	require.NoError(t, err)
	_, _, _, err = hub.DB.CloseIssue(ctx, issue.ID, "wontfix", "worker", "Not doing this", nil)
	require.NoError(t, err)
	syncBoth()

	// Spoke goes offline and reopens the task.
	spokeIssue, err := spoke.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	_, reopenEvt, _, err := spoke.DB.ReopenIssue(ctx, spokeIssue.ID, "worker")
	require.NoError(t, err)
	require.NotNil(t, reopenEvt)

	// Hub already holds a legacy partial import update (closed_reason + closed_at
	// without status) ordered after the spoke's offline reopen.
	legacyPeer, err := uid.New()
	require.NoError(t, err)
	legacyUpdate := dbtest.NewRemoteEvent(t, hubProject, &issue.UID, "issue.updated", "worker", legacyPeer,
		reopenEvt.HLCPhysicalMS+10, jsontext.Value(`{"source":"todoist:proj-1","external_id":"td-legacy","closed_reason":"done","closed_at":"2026-05-23T12:05:00.000Z","updated_at":"2026-05-23T12:05:00.000Z"}`))
	_, err = hub.DB.IngestFederationEvents(ctx, db.FederationIngestParams{
		ProjectID:        hubProject.ID,
		SpokeInstanceUID: legacyPeer,
		BoundActor:       "worker",
		Events:           []db.FederationIngestEvent{{SourceEventID: 1, Event: legacyUpdate}},
	})
	require.NoError(t, err)

	// Reconnecting must succeed without hitting the closed-fields CHECK error.
	syncBoth()

	gotHub, err := hub.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	gotSpoke, err := spoke.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, "open", gotHub.Status)
	require.Nil(t, gotHub.ClosedReason)
	require.Nil(t, gotHub.ClosedAt)
	require.Equal(t, gotHub.Status, gotSpoke.Status)
	require.Nil(t, gotSpoke.ClosedReason)
	require.Nil(t, gotSpoke.ClosedAt)
}
