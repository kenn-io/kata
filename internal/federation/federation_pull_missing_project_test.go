package federation

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/replica"
	"go.kenn.io/kata/internal/db"
)

// When a hub archives an old project, creates a replacement, and moves a
// spoke's issues into the replacement after the spoke adopted into it, retrying
// the quarantine must pull the backfilled move history cleanly without
// re-delivering the spoke's own earlier events to hooks or SSE.
func TestPullBackfilledLocalOriginHistoryAfterHubProjectReplacement(t *testing.T) {
	ctx := t.Context()
	hub, hubProjects := newMoveDeliveryHub(t, "old-proj")
	spoke := newMoveDeliverySpoke(t, hub, hubProjects, "spoke-actor")
	oldHub := hubProjects[0]
	oldSpoke := spoke.projects[0]

	openTask, _, err := spoke.env.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: oldSpoke.ID, Title: "open task", Author: "spoke-actor",
	})
	require.NoError(t, err)
	closedTask, _, err := spoke.env.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: oldSpoke.ID, Title: "closed task", Author: "spoke-actor",
	})
	require.NoError(t, err)
	_, _, err = spoke.env.DB.CreateComment(ctx, db.CreateCommentParams{
		IssueID: openTask.ID, Author: "spoke-actor", Body: "initial note",
	})
	require.NoError(t, err)
	_, err = spoke.env.DB.AddLabel(ctx, openTask.ID, "backend", "spoke-actor")
	require.NoError(t, err)
	_, err = spoke.env.DB.CreateLink(ctx, db.CreateLinkParams{
		FromIssueID: openTask.ID, ToIssueID: closedTask.ID, Type: "blocks", Author: "spoke-actor",
	})
	require.NoError(t, err)
	_, _, _, err = spoke.env.DB.CloseIssueWithEvents(ctx, closedTask.ID, "done", "spoke-actor", "completed in old project", nil)
	require.NoError(t, err)
	require.NoError(t, spoke.sync(t, 0))

	// Hub archives old-proj and creates federated replacement new-proj.
	_, _, err = hub.DB.RemoveProject(ctx, db.RemoveProjectParams{
		ProjectID: oldHub.ID, Actor: "hub-actor", Force: true,
	})
	require.NoError(t, err)
	newHub, err := hub.DB.CreateProject(ctx, "new-proj")
	require.NoError(t, err)
	newHubBinding, err := hub.DB.EnableProjectFederation(ctx, newHub.ID, "hub-actor")
	require.NoError(t, err)

	// Spoke leaves old-proj and joins new-proj with adopt_existing (replacing
	// the local project's UID from oldHub.UID to newHub.UID).
	_, err = spoke.env.DB.LeaveFederationReplica(ctx, oldSpoke.ID)
	require.NoError(t, err)
	delete(spoke.credentials, oldHub.UID)
	grant, err := hub.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		SpokeInstanceUID:             spoke.env.DB.InstanceUID(),
		ProjectID:                    &newHub.ID,
		Capabilities:                 "pull,push",
		Actor:                        "spoke-actor",
		AllowAdoptionSnapshotAuthors: true,
	})
	require.NoError(t, err)
	cred := config.FederationCredential{
		HubURL: hub.URL, HubProjectID: newHub.ID, Token: grant.Token,
		Actor: "spoke-actor", Capabilities: "pull,push",
	}
	_, err = replica.EnsureFederationReplica(ctx, spoke.env.DB, spoke.credentials, nil, replica.EnsureFederationReplicaParams{
		HubClientFactory:     CredentialHTTPClient,
		HubURL:               hub.URL,
		HubProjectID:         newHub.ID,
		HubProjectUID:        newHub.UID,
		ProjectName:          oldSpoke.Name,
		ReplayHorizonEventID: newHubBinding.ReplayHorizonEventID,
		Credential:           cred,
		PushEnabled:          true,
		AdoptExisting:        true,
	})
	require.NoError(t, err)

	// First sync quarantines because archived old-proj still holds the UIDs.
	binding, err := spoke.env.DB.FederationBindingByProject(ctx, oldSpoke.ID)
	require.NoError(t, err)
	err = SyncFederationOnce(ctx, spoke.env.DB, binding, cred)
	require.ErrorIs(t, err, ErrFederationPushQuarantined)

	// Hub restores old-proj, moves both issues to new-proj, and archives old-proj again.
	_, _, _, err = hub.DB.RestoreProject(ctx, oldHub.ID, "hub-actor")
	require.NoError(t, err)
	for _, uid := range []string{openTask.UID, closedTask.UID} {
		hubTask, err := hub.DB.IssueByUID(ctx, uid, db.IncludeDeletedNo)
		require.NoError(t, err)
		_, err = hub.DB.MoveIssueProject(ctx, db.MoveIssueProjectIn{
			IssueID: hubTask.ID, FromProjectID: oldHub.ID, ToProjectID: newHub.ID,
			IfMatchRev: hubTask.Revision, Actor: "hub-actor",
		})
		require.NoError(t, err)
	}
	_, _, err = hub.DB.RemoveProject(ctx, db.RemoveProjectParams{
		ProjectID: oldHub.ID, Actor: "hub-actor", Force: true,
	})
	require.NoError(t, err)

	// Spoke retries quarantine and syncs cleanly without re-delivering its own
	// historical events from the replaced project.
	q, err := spoke.env.DB.ActiveFederationQuarantine(ctx, oldSpoke.ID, db.FederationQuarantineDirectionPush)
	require.NoError(t, err)
	_, err = spoke.env.DB.RetryFederationQuarantine(ctx, db.RetryFederationQuarantineParams{
		ID: q.ID, ProjectID: oldSpoke.ID, Actor: "spoke-actor", Now: time.Now().UTC(),
	})
	require.NoError(t, err)

	var delivered []db.Event
	binding, err = spoke.env.DB.FederationBindingByProject(ctx, oldSpoke.ID)
	require.NoError(t, err)
	require.NoError(t, SyncFederationOnceWithPulledEvents(ctx, spoke.env.DB, binding, cred, client.Opts{}, func(_ int64, events []db.Event) {
		delivered = append(delivered, events...)
	}))
	var movedDelivered int
	for _, ev := range delivered {
		assert.NotEqual(t, spoke.env.DB.InstanceUID(), ev.OriginInstanceUID,
			"historical local-origin event %s (%s) must not re-fire hooks/SSE", ev.UID, ev.Type)
		if ev.Type == "issue.moved" {
			movedDelivered++
		}
	}
	assert.Equal(t, 2, movedDelivered, "hub move events must still be delivered")

	gotClosed, err := spoke.env.DB.IssueByUID(ctx, closedTask.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	assert.Equal(t, "closed", gotClosed.Status)
	require.NotNil(t, gotClosed.ClosedReason)
	assert.Equal(t, "done", *gotClosed.ClosedReason)
	closeMsgs, err := spoke.env.DB.EffectiveCloseMessages(ctx, oldSpoke.ID, []string{closedTask.UID})
	require.NoError(t, err)
	assert.Equal(t, "completed in old project", closeMsgs[closedTask.UID])

	// Bidirectional sync keeps working after recovery.
	spokeNew, _, err := spoke.env.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: oldSpoke.ID, Title: "from spoke after recovery", Author: "spoke-actor",
	})
	require.NoError(t, err)
	hubNew, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: newHub.ID, Title: "from hub after recovery", Author: "hub-actor",
	})
	require.NoError(t, err)

	binding, err = spoke.env.DB.FederationBindingByProject(ctx, oldSpoke.ID)
	require.NoError(t, err)
	require.NoError(t, SyncFederationOnce(ctx, spoke.env.DB, binding, cred))

	gotOnHub, err := hub.DB.IssueByUID(ctx, spokeNew.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	assert.Equal(t, newHub.ID, gotOnHub.ProjectID)
	gotOnSpoke, err := spoke.env.DB.IssueByUID(ctx, hubNew.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	assert.Equal(t, oldSpoke.ID, gotOnSpoke.ProjectID)
}

// Purging a local left project and joining the destination project that now
// holds its moved tasks must pull the spoke's own earlier events without
// failing on the purged source project UID or re-firing hooks on normal or
// interrupted pulls.
func TestPullBackfilledLocalOriginHistoryAfterLocalSourcePurge(t *testing.T) {
	for _, interrupt := range []bool{false, true} {
		name := "normal"
		if interrupt {
			name = "interrupted_pull"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			hub, hubProjects := newMoveDeliveryHub(t, "source-proj", "dest-proj")
			spoke := newMoveDeliverySpoke(t, hub, hubProjects[:1], "spoke-actor")
			hubSrc, hubDst := hubProjects[0], hubProjects[1]
			spokeSrc := spoke.projects[0]

			task, _, err := spoke.env.DB.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: spokeSrc.ID, Title: "authored before purge", Author: "spoke-actor",
			})
			require.NoError(t, err)
			secondTask, _, err := spoke.env.DB.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: spokeSrc.ID, Title: "moved on second pull", Author: "spoke-actor",
			})
			require.NoError(t, err)
			_, _, err = spoke.env.DB.CreateComment(ctx, db.CreateCommentParams{
				IssueID: secondTask.ID, Author: "spoke-actor", Body: "comment before purge",
			})
			require.NoError(t, err)
			require.NoError(t, spoke.sync(t, 0))

			// Move first task on hub, leave and purge local source project, then join dest-proj.
			hubTask, err := hub.DB.IssueByUID(ctx, task.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			_, err = hub.DB.MoveIssueProject(ctx, db.MoveIssueProjectIn{
				IssueID: hubTask.ID, FromProjectID: hubSrc.ID, ToProjectID: hubDst.ID,
				IfMatchRev: hubTask.Revision, Actor: "hub-actor",
			})
			require.NoError(t, err)

			_, err = spoke.env.DB.LeaveFederationReplica(ctx, spokeSrc.ID)
			require.NoError(t, err)
			_, _, err = spoke.env.DB.RemoveProject(ctx, db.RemoveProjectParams{
				ProjectID: spokeSrc.ID, Actor: "spoke-actor", Force: true,
			})
			require.NoError(t, err)
			_, err = spoke.env.DB.PurgeProject(ctx, db.PurgeProjectParams{
				ProjectID: spokeSrc.ID, Actor: "spoke-actor",
			})
			require.NoError(t, err)

			dstBinding, err := hub.DB.FederationBindingByProject(ctx, hubDst.ID)
			require.NoError(t, err)
			grant, err := hub.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
				SpokeInstanceUID: spoke.env.DB.InstanceUID(), ProjectID: &hubDst.ID,
				Capabilities: "pull,push", Actor: "spoke-actor",
			})
			require.NoError(t, err)
			var rep api.CreateFederationReplicaResponseBody
			postJSON(t, spoke.env.URL, "/api/v1/federation/replicas", map[string]any{
				"hub_url": hub.URL, "hub_project_id": hubDst.ID, "hub_project_uid": hubDst.UID,
				"project_name": hubDst.Name, "replay_horizon_event_id": dstBinding.ReplayHorizonEventID,
				"token": grant.Token, "capabilities": "pull,push", "actor": "spoke-actor", "push_enabled": true,
			}, &rep)
			cred := config.FederationCredential{
				HubURL: hub.URL, HubProjectID: hubDst.ID, Token: grant.Token,
				Actor: "spoke-actor", Capabilities: "pull,push",
			}

			var delivered []db.Event
			collect := func(_ int64, events []db.Event) {
				delivered = append(delivered, events...)
			}
			b, err := spoke.env.DB.FederationBindingByProject(ctx, rep.Project.ID)
			require.NoError(t, err)
			if interrupt {
				t.Setenv("KATA_TEST_FEDERATION_FAILPOINTS", "during_spoke_pull_apply_before_materialize=unexpected")
				err = SyncFederationOnceWithPulledEvents(ctx, spoke.env.DB, b, cred, client.Opts{}, collect)
				require.Error(t, err)
				t.Setenv("KATA_TEST_FEDERATION_FAILPOINTS", "")
				b, err = spoke.env.DB.FederationBindingByProject(ctx, rep.Project.ID)
				require.NoError(t, err)
			}
			require.NoError(t, SyncFederationOnceWithPulledEvents(ctx, spoke.env.DB, b, cred, client.Opts{}, collect))

			var movedDelivered int
			for _, ev := range delivered {
				assert.NotEqual(t, spoke.env.DB.InstanceUID(), ev.OriginInstanceUID,
					"historical local-origin event %s (%s) must not re-fire hooks/SSE", ev.UID, ev.Type)
				if ev.Type == "issue.moved" {
					movedDelivered++
				}
			}
			assert.Equal(t, 1, movedDelivered)

			got, err := spoke.env.DB.IssueByUID(ctx, task.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			assert.Equal(t, rep.Project.ID, got.ProjectID)
			assert.Equal(t, "authored before purge", got.Title)

			// A later move from the same purged source project must also suppress
			// historical local-origin notifications now that the retained
			// placeholder already exists.
			hubSecond, err := hub.DB.IssueByUID(ctx, secondTask.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			_, err = hub.DB.MoveIssueProject(ctx, db.MoveIssueProjectIn{
				IssueID: hubSecond.ID, FromProjectID: hubSrc.ID, ToProjectID: hubDst.ID,
				IfMatchRev: hubSecond.Revision, Actor: "hub-actor",
			})
			require.NoError(t, err)
			delivered = nil
			b, err = spoke.env.DB.FederationBindingByProject(ctx, rep.Project.ID)
			require.NoError(t, err)
			require.NoError(t, SyncFederationOnceWithPulledEvents(ctx, spoke.env.DB, b, cred, client.Opts{}, collect))

			movedDelivered = 0
			for _, ev := range delivered {
				assert.NotEqual(t, spoke.env.DB.InstanceUID(), ev.OriginInstanceUID,
					"second-pull historical local-origin event %s (%s) must not re-fire hooks/SSE", ev.UID, ev.Type)
				if ev.Type == "issue.moved" {
					movedDelivered++
				}
			}
			assert.Equal(t, 1, movedDelivered)
			gotSecond, err := spoke.env.DB.IssueByUID(ctx, secondTask.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			assert.Equal(t, rep.Project.ID, gotSecond.ProjectID)
			assert.Equal(t, "moved on second pull", gotSecond.Title)
		})
	}
}
