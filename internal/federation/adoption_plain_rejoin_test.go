package federation

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/testenv"
)

func TestSyncPlainRejoinKeepsAnotherAuthorsClose(t *testing.T) {
	ctx := t.Context()
	hub, spoke := testenv.New(t), testenv.New(t)
	target := createFederatedHubForPush(t, hub)
	project, err := spoke.DB.CreateProject(ctx, "local")
	require.NoError(t, err)
	issue, _, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Shared", Author: "tester"})
	require.NoError(t, err)
	_, _, _, err = spoke.DB.CloseIssue(ctx, issue.ID, "done", "alice", "Old", []db.Evidence{{Type: "commit", SHA: "abc1234"}})
	require.NoError(t, err)
	enroll := func() config.FederationCredential {
		e, err := hub.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{SpokeInstanceUID: spoke.DB.InstanceUID(), ProjectID: &target.ID, Capabilities: "pull,push", Actor: "tester", AllowAdoptionSnapshotAuthors: true})
		require.NoError(t, err)
		return config.FederationCredential{HubURL: hub.URL, HubProjectID: target.ID, Token: e.Token}
	}
	sync := func(cred config.FederationCredential) {
		for range 4 {
			b, err := spoke.DB.FederationBindingByProject(ctx, project.ID)
			require.NoError(t, err)
			require.NoError(t, SyncFederationOnce(ctx, spoke.DB, b, cred))
		}
	}
	cred := enroll()
	_, err = spoke.DB.AdoptProjectIntoFederation(ctx, db.AdoptProjectIntoFederationParams{ProjectID: project.ID, HubURL: hub.URL, HubProjectID: target.ID, HubProjectUID: target.UID, HubEventFeatures: feddb.SupportedEventFeatures, ReplayHorizonEventID: 1, Actor: "tester"})
	require.NoError(t, err)
	sync(cred)
	_, err = spoke.DB.LeaveFederationReplica(ctx, project.ID)
	require.NoError(t, err)
	cred = enroll()
	_, err = spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: hub.URL, HubProjectID: target.ID, HubProjectUID: target.UID, ReplayHorizonEventID: 1, PushEnabled: true, Actor: "tester", Enabled: true})
	require.NoError(t, err)
	sync(cred)
	title := "After"
	_, _, _, err = spoke.DB.EditIssue(ctx, db.EditIssueParams{IssueID: issue.ID, Title: &title, Actor: "tester"})
	require.NoError(t, err)
	sync(cred)
	for _, env := range []*testenv.Env{hub, spoke} {
		got, err := env.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		require.Equal(t, title, got.Title)
		require.Equal(t, "closed", got.Status)
		m, err := env.DB.EffectiveCloseMessages(ctx, got.ProjectID, []string{issue.UID})
		require.NoError(t, err)
		require.Equal(t, "Old", m[issue.UID])
	}
}
