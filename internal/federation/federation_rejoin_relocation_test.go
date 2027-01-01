package federation

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
)

// Leaving and rejoining two projects twice while the hub swaps tasks between
// them and refreshes its baseline must relocate the newly moved task cleanly
// without hitting UNIQUE constraint failed: issues.uid during optimistic rebuild.
func TestFederationSecondRejoinSnapshotRelocationWithDestinationPass(t *testing.T) {
	for _, syncOrder := range [][]int{{0, 1}, {1, 0}} {
		name := "pa_then_pb"
		if syncOrder[0] == 1 {
			name = "pb_then_pa"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			hub, hubProjects := newMoveDeliveryHub(t, "pa", "pb")
			spoke := newMoveDeliverySpoke(t, hub, hubProjects, "spoke-actor", "spoke-actor")
			pa, pb := spoke.projects[0], spoke.projects[1]
			hubPA, hubPB := hubProjects[0], hubProjects[1]

			t1, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: hubPA.ID, Title: "t1", Author: "hub-actor"})
			require.NoError(t, err)
			t3, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: hubPA.ID, Title: "t3", Author: "hub-actor"})
			require.NoError(t, err)
			t2, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: hubPB.ID, Title: "t2", Author: "hub-actor"})
			require.NoError(t, err)
			require.NoError(t, spoke.sync(t, 0))
			require.NoError(t, spoke.sync(t, 1))

			rejoin := func(idx int) {
				t.Helper()
				hp := hubProjects[idx]
				sp := spoke.projects[idx]
				grant, err := hub.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
					SpokeInstanceUID: spoke.env.DB.InstanceUID(), ProjectID: &hp.ID, Capabilities: "pull,push", Actor: "spoke-actor",
				})
				require.NoError(t, err)
				hb, err := hub.DB.FederationBindingByProject(ctx, hp.ID)
				require.NoError(t, err)
				var rep api.CreateFederationReplicaResponseBody
				postJSON(t, spoke.env.URL, "/api/v1/federation/replicas", map[string]any{
					"hub_url": hub.URL, "hub_project_id": hp.ID, "hub_project_uid": hp.UID, "project_name": sp.Name,
					"replay_horizon_event_id": hb.ReplayHorizonEventID, "token": grant.Token, "capabilities": "pull,push", "actor": "spoke-actor", "push_enabled": true,
				}, &rep)
				spoke.credentials[hp.UID] = config.FederationCredential{
					HubURL: hub.URL, HubProjectID: hp.ID, Token: grant.Token, Actor: "spoke-actor", Capabilities: "pull,push",
				}
			}

			// Round 1: leave both, edit priority locally, move both on hub, rejoin.
			_, err = spoke.env.DB.LeaveFederationReplica(ctx, pa.ID)
			require.NoError(t, err)
			_, err = spoke.env.DB.LeaveFederationReplica(ctx, pb.ID)
			require.NoError(t, err)
			spT1, err := spoke.env.DB.IssueByUID(ctx, t1.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			spT2, err := spoke.env.DB.IssueByUID(ctx, t2.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			p1 := int64(1)
			_, _, _, err = spoke.env.DB.UpdatePriority(ctx, spT1.ID, &p1, "spoke-actor")
			require.NoError(t, err)
			_, _, _, err = spoke.env.DB.UpdatePriority(ctx, spT2.ID, &p1, "spoke-actor")
			require.NoError(t, err)

			_, err = hub.DB.MoveIssueProject(ctx, db.MoveIssueProjectIn{
				IssueID: t1.ID, FromProjectID: hubPA.ID, ToProjectID: hubPB.ID, IfMatchRev: t1.Revision, Actor: "hub-actor",
			})
			require.NoError(t, err)
			_, err = hub.DB.MoveIssueProject(ctx, db.MoveIssueProjectIn{
				IssueID: t2.ID, FromProjectID: hubPB.ID, ToProjectID: hubPA.ID, IfMatchRev: t2.Revision, Actor: "hub-actor",
			})
			require.NoError(t, err)

			rejoin(0)
			rejoin(1)
			for range 3 {
				require.NoError(t, spoke.sync(t, 0))
				require.NoError(t, spoke.sync(t, 1))
			}

			// Round 2: leave again, hub moves t3 pa->pb, creates t4 in pb, and
			// refreshes baselines so t3 arrives in pb as a snapshot relocation.
			_, err = spoke.env.DB.LeaveFederationReplica(ctx, pa.ID)
			require.NoError(t, err)
			_, err = spoke.env.DB.LeaveFederationReplica(ctx, pb.ID)
			require.NoError(t, err)
			_, err = hub.DB.MoveIssueProject(ctx, db.MoveIssueProjectIn{
				IssueID: t3.ID, FromProjectID: hubPA.ID, ToProjectID: hubPB.ID, IfMatchRev: t3.Revision, Actor: "hub-actor",
			})
			require.NoError(t, err)
			t4, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: hubPB.ID, Title: "t4", Author: "hub-actor"})
			require.NoError(t, err)
			_, _, err = hub.DB.RefreshProjectFederationBaseline(ctx, hubPA.ID, "hub-actor")
			require.NoError(t, err)
			_, _, err = hub.DB.RefreshProjectFederationBaseline(ctx, hubPB.ID, "hub-actor")
			require.NoError(t, err)

			rejoin(0)
			rejoin(1)
			for range 2 {
				for _, idx := range syncOrder {
					require.NoError(t, spoke.sync(t, idx))
				}
			}

			// Verify full convergence on the spoke.
			gotT1, err := spoke.env.DB.IssueByUID(ctx, t1.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			assert.Equal(t, pb.ID, gotT1.ProjectID)
			gotT2, err := spoke.env.DB.IssueByUID(ctx, t2.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			assert.Equal(t, pa.ID, gotT2.ProjectID)
			gotT3, err := spoke.env.DB.IssueByUID(ctx, t3.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			assert.Equal(t, pb.ID, gotT3.ProjectID)
			gotT4, err := spoke.env.DB.IssueByUID(ctx, t4.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			assert.Equal(t, pb.ID, gotT4.ProjectID)
		})
	}
}

// If a spoke pulls events whose materialization fails (for example, joining pb
// before pa so snapshot relocation refuses) and then leaves and rejoins both
// projects, the already-stored remote events must still be materialized on the
// next pull rather than silently skipped after leave cleared sync status.
func TestFederationRejoinAfterFailedMaterializationStillAppliesStoredRemoteEvents(t *testing.T) {
	for _, syncOrder := range [][]int{{0, 1}, {1, 0}} {
		name := "pa_then_pb"
		if syncOrder[0] == 1 {
			name = "pb_then_pa"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			hub, hubProjects := newMoveDeliveryHub(t, "pa", "pb")
			spoke := newMoveDeliverySpoke(t, hub, hubProjects, "spoke-actor", "spoke-actor")
			pa, pb := spoke.projects[0], spoke.projects[1]
			hubPA, hubPB := hubProjects[0], hubProjects[1]

			moved, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: hubPA.ID, Title: "moved task", Author: "hub-actor"})
			require.NoError(t, err)
			require.NoError(t, spoke.sync(t, 0))
			require.NoError(t, spoke.sync(t, 1))

			rejoin := func(idx int) {
				t.Helper()
				hp := hubProjects[idx]
				sp := spoke.projects[idx]
				grant, err := hub.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
					SpokeInstanceUID: spoke.env.DB.InstanceUID(), ProjectID: &hp.ID, Capabilities: "pull,push", Actor: "spoke-actor",
				})
				require.NoError(t, err)
				hb, err := hub.DB.FederationBindingByProject(ctx, hp.ID)
				require.NoError(t, err)
				var rep api.CreateFederationReplicaResponseBody
				postJSON(t, spoke.env.URL, "/api/v1/federation/replicas", map[string]any{
					"hub_url": hub.URL, "hub_project_id": hp.ID, "hub_project_uid": hp.UID, "project_name": sp.Name,
					"replay_horizon_event_id": hb.ReplayHorizonEventID, "token": grant.Token, "capabilities": "pull,push", "actor": "spoke-actor", "push_enabled": true,
				}, &rep)
				spoke.credentials[hp.UID] = config.FederationCredential{
					HubURL: hub.URL, HubProjectID: hp.ID, Token: grant.Token, Actor: "spoke-actor", Capabilities: "pull,push",
				}
			}

			// Leave both; hub moves the task pa->pb, creates a new task in pb,
			// and refreshes pb's baseline.
			_, err = spoke.env.DB.LeaveFederationReplica(ctx, pa.ID)
			require.NoError(t, err)
			_, err = spoke.env.DB.LeaveFederationReplica(ctx, pb.ID)
			require.NoError(t, err)
			_, err = hub.DB.MoveIssueProject(ctx, db.MoveIssueProjectIn{
				IssueID: moved.ID, FromProjectID: hubPA.ID, ToProjectID: hubPB.ID, IfMatchRev: moved.Revision, Actor: "hub-actor",
			})
			require.NoError(t, err)
			fresh, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: hubPB.ID, Title: "fresh in pb", Author: "hub-actor"})
			require.NoError(t, err)
			_, _, err = hub.DB.RefreshProjectFederationBaseline(ctx, hubPB.ID, "hub-actor")
			require.NoError(t, err)

			// Rejoin pb alone first: InsertRemoteEvents commits the downloaded
			// page, then materialization refuses because pa is not joined yet.
			rejoin(1)
			err = spoke.sync(t, 1)
			require.ErrorIs(t, err, db.ErrFederatedMoveUnsupported)

			// Leave pb (clearing federation_sync_status), then rejoin both pa and pb.
			_, err = spoke.env.DB.LeaveFederationReplica(ctx, pb.ID)
			require.NoError(t, err)
			rejoin(0)
			rejoin(1)
			for range 2 {
				for _, idx := range syncOrder {
					require.NoError(t, spoke.sync(t, idx))
				}
			}

			gotMoved, err := spoke.env.DB.IssueByUID(ctx, moved.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			assert.Equal(t, pb.ID, gotMoved.ProjectID, "relocated task must move to pb")
			gotFresh, err := spoke.env.DB.IssueByUID(ctx, fresh.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			assert.Equal(t, pb.ID, gotFresh.ProjectID, "new task in pb must not be silently dropped")
		})
	}
}
