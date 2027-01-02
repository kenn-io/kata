package federation_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/replica"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/testenv"
)

// After leaving a project configured via [[federation.project]], restarting and
// reconciling again must rejoin the matching-UID local project without
// re-adopting it, so tasks created while away and future changes sync cleanly.
func TestReconcileMappingRejoinsAfterLeaveWithoutReadopting(t *testing.T) {
	ctx := t.Context()
	hubEnv := testenv.New(t, testenv.WithAuthToken("hub-admin-token"))
	spokeEnv := testenv.New(t)
	const envVar = "KATA_TEST_RECONCILE_HUB_ENV"
	t.Setenv(envVar, "hub-admin-token")

	credStore := newFakeCredentialStore()
	catalog := config.CatalogDaemonConfig{
		Name:     "primary",
		URL:      hubEnv.URL,
		TokenEnv: envVar,
	}
	mapping := config.FederationProjectConfig{
		Hub:          "primary",
		HubProject:   "hub-project",
		SpokeProject: "spoke-project",
		Actor:        "user-a",
	}
	hubClient, err := federation.NewHubClient(ctx, catalog)
	require.NoError(t, err)

	// Seed a local project with an initial task before the first config join.
	localProj, err := spokeEnv.DB.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	initial, _, err := spokeEnv.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: localProj.ID, Title: "before first join", Author: "user-a",
	})
	require.NoError(t, err)

	// First reconciliation adopts localProj into hub-project and syncs.
	require.NoError(t, federation.ReconcileMapping(ctx, spokeEnv.DB, credStore, hubClient, catalog, mapping, nil))
	localProj, err = spokeEnv.DB.ProjectByName(ctx, "spoke-project")
	require.NoError(t, err)
	hubProj, err := hubEnv.DB.ProjectByName(ctx, "hub-project")
	require.NoError(t, err)
	require.Equal(t, hubProj.UID, localProj.UID)

	syncOnce := func() {
		t.Helper()
		binding, err := spokeEnv.DB.FederationBindingByProject(ctx, localProj.ID)
		require.NoError(t, err)
		cred, found, err := credStore.FederationCredential(ctx, localProj.UID)
		require.NoError(t, err)
		require.True(t, found)
		require.NoError(t, federation.SyncFederationOnce(ctx, spokeEnv.DB, binding, cred, credStore))
	}
	syncOnce()
	_, err = hubEnv.DB.IssueByUID(ctx, initial.UID, db.IncludeDeletedNo)
	require.NoError(t, err)

	// Leave the hub while keeping the [[federation.project]] entry, including
	// revoking the active hub enrollment just as `kata federation leave` does.
	_, err = replica.PrepareFederationReplicaLeave(ctx, spokeEnv.DB, credStore, localProj.ID, "")
	require.NoError(t, err)
	enrollments, err := hubEnv.DB.ListFederationEnrollments(ctx)
	require.NoError(t, err)
	require.Len(t, enrollments, 1)
	require.NoError(t, hubClient.RevokeEnrollment(ctx, enrollments[0].ID))
	_, err = replica.LeaveFederationReplica(ctx, spokeEnv.DB, credStore, nil, localProj.ID)
	require.NoError(t, err)

	// Work offline on the spoke and concurrently on the hub.
	awayTask, _, err := spokeEnv.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: localProj.ID, Title: "created while away", Author: "user-a",
	})
	require.NoError(t, err)
	editedBody := "updated while away"
	_, _, _, err = spokeEnv.DB.EditIssue(ctx, db.EditIssueParams{
		IssueID: initial.ID, Body: &editedBody, Actor: "user-a",
	})
	require.NoError(t, err)
	hubTask, _, err := hubEnv.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: hubProj.ID, Title: "created on hub", Author: "user-b",
	})
	require.NoError(t, err)

	// Simulate daemon restart: clear in-memory leave suppression and reconcile.
	replica.FederationReplicaTransitions.ClearLeave(
		replica.FederationReplicaTransitionKey(spokeEnv.DB, mapping.SpokeProject),
	)
	require.NoError(t, federation.ReconcileMapping(ctx, spokeEnv.DB, credStore, hubClient, catalog, mapping, nil))

	// Sync must succeed with no quarantine, delivering both offline spoke work
	// and new hub work.
	syncOnce()
	_, err = spokeEnv.DB.ActiveFederationQuarantine(ctx, localProj.ID, db.FederationQuarantineDirectionPush)
	require.ErrorIs(t, err, db.ErrNotFound)

	gotAway, err := hubEnv.DB.IssueByUID(ctx, awayTask.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	assert.Equal(t, "created while away", gotAway.Title)
	gotInitial, err := hubEnv.DB.IssueByUID(ctx, initial.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	assert.Equal(t, editedBody, gotInitial.Body)
	gotHubTask, err := spokeEnv.DB.IssueByUID(ctx, hubTask.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	assert.Equal(t, "created on hub", gotHubTask.Title)

	// Subsequent writes continue syncing cleanly.
	afterRejoin, _, err := spokeEnv.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: localProj.ID, Title: "after rejoin", Author: "user-a",
	})
	require.NoError(t, err)
	syncOnce()
	_, err = hubEnv.DB.IssueByUID(ctx, afterRejoin.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
}

// Leaving and rejoining via config.toml before the initial adoption baseline
// ever synced must still deliver those original adoption snapshots cleanly
// (including historical authors) without quarantining them.
func TestReconcileMappingRejoinBeforeFirstSyncDeliversAdoptionBaseline(t *testing.T) {
	ctx := t.Context()
	hubEnv := testenv.New(t, testenv.WithAuthToken("hub-admin-token"))
	spokeEnv := testenv.New(t)
	const envVar = "KATA_TEST_RECONCILE_HUB_ENV_EARLY"
	t.Setenv(envVar, "hub-admin-token")

	credStore := newFakeCredentialStore()
	catalog := config.CatalogDaemonConfig{
		Name:     "primary",
		URL:      hubEnv.URL,
		TokenEnv: envVar,
	}
	mapping := config.FederationProjectConfig{
		Hub:          "primary",
		HubProject:   "hub-project",
		SpokeProject: "spoke-project",
		Actor:        "user-a",
	}
	hubClient, err := federation.NewHubClient(ctx, catalog)
	require.NoError(t, err)

	localProj, err := spokeEnv.DB.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	initial, _, err := spokeEnv.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: localProj.ID, Title: "historical author task", Author: "historical-author",
	})
	require.NoError(t, err)

	// Reconcile once (adopts locally) but leave BEFORE the first sync runs.
	require.NoError(t, federation.ReconcileMapping(ctx, spokeEnv.DB, credStore, hubClient, catalog, mapping, nil))
	localProj, err = spokeEnv.DB.ProjectByName(ctx, "spoke-project")
	require.NoError(t, err)

	_, err = replica.PrepareFederationReplicaLeave(ctx, spokeEnv.DB, credStore, localProj.ID, "")
	require.NoError(t, err)
	enrollments, err := hubEnv.DB.ListFederationEnrollments(ctx)
	require.NoError(t, err)
	require.Len(t, enrollments, 1)
	require.NoError(t, hubClient.RevokeEnrollment(ctx, enrollments[0].ID))
	_, err = replica.LeaveFederationReplica(ctx, spokeEnv.DB, credStore, nil, localProj.ID)
	require.NoError(t, err)

	// Restart and rejoin before the initial adoption snapshots ever reached the hub.
	replica.FederationReplicaTransitions.ClearLeave(
		replica.FederationReplicaTransitionKey(spokeEnv.DB, mapping.SpokeProject),
	)
	require.NoError(t, federation.ReconcileMapping(ctx, spokeEnv.DB, credStore, hubClient, catalog, mapping, nil))

	binding, err := spokeEnv.DB.FederationBindingByProject(ctx, localProj.ID)
	require.NoError(t, err)
	cred, found, err := credStore.FederationCredential(ctx, localProj.UID)
	require.NoError(t, err)
	require.True(t, found)
	require.NoError(t, federation.SyncFederationOnce(ctx, spokeEnv.DB, binding, cred, credStore))

	got, err := hubEnv.DB.IssueByUID(ctx, initial.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	assert.Equal(t, "historical-author", got.Author)
}

// Leaving a configured [[federation.project]] mapping, moving a private task
// into the disconnected project, and restarting reconciliation must refuse
// before reserving any credential or creating a new hub enrollment.
func TestReconcileMappingOfflineMoveRefusesBeforeCredentialOrEnrollment(t *testing.T) {
	ctx := t.Context()
	hubEnv := testenv.New(t, testenv.WithAuthToken("hub-admin-token"))
	spokeEnv := testenv.New(t)
	const envVar = "KATA_TEST_RECONCILE_OFFLINE_MOVE_ENV"
	t.Setenv(envVar, "hub-admin-token")

	credStore := newFakeCredentialStore()
	catalog := config.CatalogDaemonConfig{
		Name:     "primary",
		URL:      hubEnv.URL,
		TokenEnv: envVar,
	}
	mapping := config.FederationProjectConfig{
		Hub:          "primary",
		HubProject:   "hub-project",
		SpokeProject: "spoke-project",
		Actor:        "user-a",
	}
	hubClient, err := federation.NewHubClient(ctx, catalog)
	require.NoError(t, err)

	_, err = spokeEnv.DB.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	require.NoError(t, federation.ReconcileMapping(ctx, spokeEnv.DB, credStore, hubClient, catalog, mapping, nil))
	localProj, err := spokeEnv.DB.ProjectByName(ctx, "spoke-project")
	require.NoError(t, err)

	binding, err := spokeEnv.DB.FederationBindingByProject(ctx, localProj.ID)
	require.NoError(t, err)
	cred, found, err := credStore.FederationCredential(ctx, localProj.UID)
	require.NoError(t, err)
	require.True(t, found)
	require.NoError(t, federation.SyncFederationOnce(ctx, spokeEnv.DB, binding, cred, credStore))

	// Leave the configured mapping and revoke its enrollment.
	_, err = replica.PrepareFederationReplicaLeave(ctx, spokeEnv.DB, credStore, localProj.ID, "")
	require.NoError(t, err)
	enrollments, err := hubEnv.DB.ListFederationEnrollments(ctx)
	require.NoError(t, err)
	require.Len(t, enrollments, 1)
	require.NoError(t, hubClient.RevokeEnrollment(ctx, enrollments[0].ID))
	_, err = replica.LeaveFederationReplica(ctx, spokeEnv.DB, credStore, nil, localProj.ID)
	require.NoError(t, err)

	// Move a private task into the disconnected project.
	privateProj, err := spokeEnv.DB.CreateProject(ctx, "private-local")
	require.NoError(t, err)
	privTask, _, err := spokeEnv.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: privateProj.ID, Title: "Private offline task", Author: "user-a",
	})
	require.NoError(t, err)
	movedIn, err := spokeEnv.DB.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID: privTask.ID, FromProjectID: privateProj.ID, ToProjectID: localProj.ID,
		IfMatchRev: privTask.Revision, Actor: "user-a",
	})
	require.NoError(t, err)
	require.Len(t, movedIn.Warnings, 1)

	// Simulate restart reconciliation: must refuse before credential or hub enrollment,
	// including when pointed at a missing replacement hub project or an existing
	// replacement hub project with a different UID.
	existingReplacement, err := hubEnv.DB.CreateProject(ctx, "replacement-existing")
	require.NoError(t, err)
	for _, targetHubProject := range []string{mapping.HubProject, "replacement-missing", existingReplacement.Name} {
		replica.FederationReplicaTransitions.ClearLeave(
			replica.FederationReplicaTransitionKey(spokeEnv.DB, mapping.SpokeProject),
		)
		attempt := mapping
		attempt.HubProject = targetHubProject
		err = federation.ReconcileMapping(ctx, spokeEnv.DB, credStore, hubClient, catalog, attempt, nil)
		require.ErrorIs(t, err, federation.ErrBindingConflict, "target=%s", targetHubProject)
		require.Contains(t, err.Error(), localProj.Name+"#"+movedIn.Issue.ShortID)
		require.Contains(t, err.Error(), "move it back to "+privateProj.Name)

		_, hasCred, err := credStore.FederationCredential(ctx, localProj.UID)
		require.NoError(t, err)
		require.False(t, hasCred, "refused configured reconnect must not reserve a credential (target=%s)", targetHubProject)
		_, hasReplCred, err := credStore.FederationCredential(ctx, existingReplacement.UID)
		require.NoError(t, err)
		require.False(t, hasReplCred, "refused replacement reconnect must not reserve a credential (target=%s)", targetHubProject)
		enrollmentsAfter, err := hubEnv.DB.ListFederationEnrollments(ctx)
		require.NoError(t, err)
		require.Len(t, enrollmentsAfter, 1, "refused configured reconnect must not create a new hub enrollment (target=%s)", targetHubProject)
		_, err = spokeEnv.DB.FederationBindingByProject(ctx, localProj.ID)
		require.ErrorIs(t, err, db.ErrNotFound)
	}
	_, err = hubEnv.DB.ProjectByName(ctx, "replacement-missing")
	require.ErrorIs(t, err, db.ErrNotFound, "refused reconnect must not create a missing hub project")

	// Moving the task back unblocks configured reconciliation cleanly.
	_, err = spokeEnv.DB.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID: movedIn.Issue.ID, FromProjectID: localProj.ID, ToProjectID: privateProj.ID,
		IfMatchRev: movedIn.Issue.Revision, Actor: "user-a",
	})
	require.NoError(t, err)
	require.NoError(t, federation.ReconcileMapping(ctx, spokeEnv.DB, credStore, hubClient, catalog, mapping, nil))
}
