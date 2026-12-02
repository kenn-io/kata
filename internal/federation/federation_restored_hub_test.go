package federation

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/db/pgstore/pgstoretest"
	"go.kenn.io/kata/internal/testenv"
)

func TestSyncFederationRestoredHub(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			var store db.Storage
			var hub *testenv.Env
			if backend == "postgres" {
				dsn, cleanup := pgstoretest.NewDatabase(t, ctx)
				t.Cleanup(cleanup)
				var err error
				store, err = pgstore.Open(ctx, dsn)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, store.Close()) })
				hub = testenv.New(t, func(cfg *daemon.ServerConfig) { cfg.DB = store })
			} else {
				hub = testenv.New(t)
				store = hub.DB
			}
			project, err := store.CreateProject(ctx, "hub-project")
			require.NoError(t, err)
			_, err = store.EnableProjectFederation(ctx, project.ID, "worker")
			require.NoError(t, err)
			spoke := moveDeliverySpoke{env: testenv.New(t), credentials: newMoveCredentialStore()}
			localProject, err := spoke.env.DB.CreateProjectWithUID(ctx, project.Name, project.UID)
			require.NoError(t, err)
			spoke.projects = []db.Project{localProject}
			_, err = spoke.env.DB.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: localProject.ID, Role: db.FederationRoleSpoke, HubURL: hub.URL, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true, PushEnabled: true, Actor: "worker"})
			require.NoError(t, err)
			grant, err := store.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{SpokeInstanceUID: spoke.env.DB.InstanceUID(), ProjectID: &project.ID, Capabilities: "push,pull", Actor: "worker"})
			require.NoError(t, err)
			spoke.credentials[project.UID] = config.FederationCredential{HubURL: hub.URL, HubProjectID: project.ID, Token: grant.Token, Actor: "worker"}
			issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Shared", Author: "worker"})
			require.NoError(t, err)
			require.NoError(t, spoke.sync(t, 0))
			records, err := dbtest.CollectImportRecords(ctx, store, db.ExportFilter{IncludeDeleted: true})
			require.NoError(t, err)
			lost, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Lost after restore", Author: "worker"})
			require.NoError(t, err)
			for range 50 {
				_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Body: "Before restore", Author: "worker"})
				require.NoError(t, err)
			}
			require.NoError(t, spoke.sync(t, 0))
			before := requireFederationSyncStatus(t, spoke.env.DB, localProject.ID)
			require.NoError(t, store.ImportReplay(ctx, records, db.ImportOptions{}))
			_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Body: "After restore", Author: "worker"})
			require.NoError(t, err)
			local, _, err := spoke.env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: localProject.ID, Title: "Pending", Author: "worker"})
			require.NoError(t, err)
			err = spoke.sync(t, 0)
			require.ErrorContains(t, err, "this spoke is ahead of its hub")
			after := requireFederationSyncStatus(t, spoke.env.DB, localProject.ID)
			require.Equal(t, before.LastPullSuccessAt, after.LastPullSuccessAt)
			require.NotNil(t, after.LastError)
			require.Contains(t, *after.LastError, "this spoke is ahead of its hub")
			require.ErrorContains(t, spoke.sync(t, 0), "this spoke is ahead of its hub")
			require.Equal(t, before.LastPullSuccessAt, requireFederationSyncStatus(t, spoke.env.DB, localProject.ID).LastPullSuccessAt)
			_, err = store.IssueByUID(ctx, local.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			lostOnSpoke, err := spoke.env.DB.IssueByUID(ctx, lost.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			_, _, err = spoke.env.DB.CreateComment(ctx, db.CreateCommentParams{IssueID: lostOnSpoke.ID, Body: "Pending comment", Author: "worker"})
			require.NoError(t, err)

			_, err = spoke.env.DB.LeaveFederationReplica(ctx, localProject.ID)
			require.NoError(t, err)
			grant, err = store.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{SpokeInstanceUID: spoke.env.DB.InstanceUID(), ProjectID: &project.ID, Capabilities: "pull,push", Actor: "new-actor"})
			require.NoError(t, err)
			binding, err := store.FederationBindingByProject(ctx, project.ID)
			require.NoError(t, err)
			var replica api.CreateFederationReplicaResponseBody
			postJSON(t, spoke.env.URL, "/api/v1/federation/replicas", map[string]any{"hub_url": hub.URL, "hub_project_id": project.ID, "hub_project_uid": project.UID, "project_name": localProject.Name, "replay_horizon_event_id": binding.ReplayHorizonEventID, "token": grant.Token, "capabilities": "pull,push", "actor": "new-actor", "push_enabled": true}, &replica)
			spoke.credentials[project.UID] = config.FederationCredential{HubURL: hub.URL, HubProjectID: project.ID, Token: grant.Token, Actor: "new-actor", Capabilities: "pull,push"}
			require.ErrorContains(t, spoke.sync(t, 0), "references unknown issue")
			quarantine, err := spoke.env.DB.ActiveFederationQuarantine(ctx, localProject.ID, db.FederationQuarantineDirectionPush)
			require.NoError(t, err)
			spokeIssue, err := spoke.env.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			comments, err := spoke.env.DB.CommentsByIssue(ctx, spokeIssue.ID)
			require.NoError(t, err)
			require.True(t, slices.ContainsFunc(comments, func(c db.Comment) bool { return c.Body == "After restore" }))
			_, err = spoke.env.DB.SkipFederationQuarantine(ctx, db.SkipFederationQuarantineParams{ID: quarantine.ID, ProjectID: localProject.ID, Actor: "worker", Reason: "discard batch"})
			require.NoError(t, err)
			later, _, err := spoke.env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: localProject.ID, Title: "Later", Author: "worker"})
			require.NoError(t, err)
			require.NoError(t, spoke.sync(t, 0))
			_, err = store.IssueByUID(ctx, later.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
		})
	}
}
