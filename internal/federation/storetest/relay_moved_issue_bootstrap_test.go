package storetest

import (
	"crypto/ed25519"
	"encoding/json/v2"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/federation/federationtest"
	"go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

// A relay that has never authored hub-accepted work (so it has no installed
// root reset checkpoint) and holds a locally moved hub task must still serve
// the shared project to downstream leaves without a 500 reset error, without
// leaking local pre-move edits, local-only moved tasks, or private-project
// visibility.
func TestRelayBootstrapServesMovedHubIssueWithoutInstalledCheckpoint(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			checkRelayBootstrapMovedHubIssueWithoutCheckpoint(t, backend)
		})
	}
}

func checkRelayBootstrapMovedHubIssueWithoutCheckpoint(t *testing.T, backend string) {
	t.Helper()
	ctx := t.Context()
	root := federationtest.NewRecoveryRoot(t, backend)
	rootCtx := db.WithRootAttribution(ctx, root.Signer, root.Account)

	shared, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
		ProjectID: root.Project.ID,
		Title:     "Shared task",
		Body:      "shared text",
		Author:    root.Account,
	})
	require.NoError(t, err)
	staying, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
		ProjectID: root.Project.ID,
		Title:     "Staying task",
		Author:    root.Account,
	})
	require.NoError(t, err)
	_, _, _, err = root.Store.CloseIssueWithEvents(
		rootCtx,
		staying.ID,
		"done",
		root.Account,
		"duplicate of shared task",
		[]db.Evidence{{Type: "duplicate-of", IssueRef: shared.UID}},
	)
	require.NoError(t, err)
	stayingShortRef, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
		ProjectID: root.Project.ID,
		Title:     "Staying task with bare short-ID evidence",
		Author:    root.Account,
	})
	require.NoError(t, err)
	_, _, _, err = root.Store.CloseIssueWithEvents(
		rootCtx,
		stayingShortRef.ID,
		"done",
		root.Account,
		"superseded by shared task",
		[]db.Evidence{{Type: "superseded-by", IssueRef: shared.ShortID}},
	)
	require.NoError(t, err)

	relay := federationtest.NewRelayMatrixNode(t, backend, "relay-member")
	federationtest.EnrollRelayMatrixReplica(t, root, relay, "relay-project", true)
	federationtest.SyncRelayMatrixNode(t, relay)

	// Disconnect without ever authoring spoke-origin work on the hub.
	_, err = relay.Store.LeaveFederationReplica(ctx, relay.Project.ID)
	require.NoError(t, err)

	localMoved, err := relay.Store.IssueByUID(ctx, shared.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	_, _, err = relay.Store.CreateComment(ctx, db.CreateCommentParams{
		IssueID: localMoved.ID,
		Author:  relay.Account,
		Body:    "written before the move",
	})
	require.NoError(t, err)
	offlineOnly, _, err := relay.Store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: relay.Project.ID,
		Title:     "Created while disconnected",
		Author:    relay.Account,
	})
	require.NoError(t, err)

	private, err := relay.Store.CreateProject(ctx, "private-project")
	require.NoError(t, err)
	_, err = relay.Store.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID:       localMoved.ID,
		FromProjectID: relay.Project.ID,
		ToProjectID:   private.ID,
		IfMatchRev:    localMoved.Revision,
		Actor:         relay.Account,
	})
	require.NoError(t, err)
	_, err = relay.Store.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID:       offlineOnly.ID,
		FromProjectID: relay.Project.ID,
		ToProjectID:   private.ID,
		IfMatchRev:    offlineOnly.Revision,
		Actor:         relay.Account,
	})
	require.NoError(t, err)
	privateBody := "private text"
	_, _, _, err = relay.Store.EditIssue(ctx, db.EditIssueParams{
		IssueID: localMoved.ID,
		Body:    &privateBody,
		Actor:   relay.Account,
	})
	require.NoError(t, err)
	_, _, err = relay.Store.SetProjectAccessPolicy(ctx, db.ProjectAccessPolicy{
		ProjectUID: private.UID,
		Visibility: "teams",
		Revision:   1,
	}, "admin")
	require.NoError(t, err)

	reconnectRelayReplica(t, root, relay)
	_, _, err = root.Store.CreateComment(rootCtx, db.CreateCommentParams{
		IssueID: shared.ID,
		Author:  root.Account,
		Body:    "written on the hub",
	})
	require.NoError(t, err)
	federationtest.SyncRelayMatrixNode(t, relay)

	leaf := federationtest.NewRelayMatrixNode(t, backend, "leaf-member")
	// The leaf's account exists on the relay, but is not a member of the private project's team.
	//nolint:gosec // Deterministic fixture credential, never an operational secret.
	_, _, err = relay.Store.CreateAPIToken(ctx, db.CreateAPITokenParams{
		Actor:          "leaf-member",
		AdminActor:     "admin",
		PlaintextToken: "leaf-on-relay-bootstrap-test-token",
	})
	require.NoError(t, err)
	relay.UserToken = "leaf-on-relay-bootstrap-test-token"
	federationtest.EnrollRelayMatrixReplica(t, relay, leaf, "leaf-project", false)

	leafBinding, err := leaf.Store.FederationBindingByProject(ctx, leaf.Project.ID)
	require.NoError(t, err)
	required, err := relay.Store.(db.RelayResetBootstrapStore).RelayEnrollmentNeedsReset(ctx, leafBinding.RelayConfig.BindingUID)
	require.NoError(t, err)
	assert.False(t, required, "a relay without an installed root checkpoint must not demand a reset for a locally moved hub task")

	federationtest.SyncRelayMatrixNode(t, leaf)

	copied, err := leaf.Store.IssueByUID(ctx, shared.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, "shared text", copied.Body)
	require.Equal(t, "verified", copied.Verification)
	comments, err := leaf.Store.CommentsByIssue(ctx, copied.ID)
	require.NoError(t, err)
	require.Len(t, comments, 1)
	require.Equal(t, "written on the hub", comments[0].Body)

	copiedStaying, err := leaf.Store.IssueByUID(ctx, staying.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, "closed", copiedStaying.Status)
	copiedShortRef, err := leaf.Store.IssueByUID(ctx, stayingShortRef.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, "closed", copiedShortRef.Status)

	_, err = leaf.Store.IssueByUID(ctx, offlineOnly.UID, db.IncludeDeletedYes)
	require.ErrorIs(t, err, db.ErrNotFound, "a local-only task moved to a private project must not leak to downstream leaves")

	_, err = root.Store.IssueByUID(ctx, offlineOnly.UID, db.IncludeDeletedYes)
	require.ErrorIs(t, err, db.ErrNotFound, "a local-only task moved to a private project must not leak to the root hub")
	rootComments, err := root.Store.CommentsByIssue(ctx, shared.ID)
	require.NoError(t, err)
	require.Len(t, rootComments, 1)
	require.Equal(t, "written on the hub", rootComments[0].Body)

	held, err := relay.Store.IssueByUID(ctx, shared.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, private.ID, held.ProjectID)
	require.Equal(t, privateBody, held.Body)

	// Subsequent hub activity on the moved task continues syncing cleanly to the leaf.
	_, _, err = root.Store.CreateComment(rootCtx, db.CreateCommentParams{
		IssueID: shared.ID,
		Author:  root.Account,
		Body:    "second hub comment",
	})
	require.NoError(t, err)
	federationtest.SyncRelayMatrixNode(t, relay)
	federationtest.SyncRelayMatrixNode(t, leaf)

	comments, err = leaf.Store.CommentsByIssue(ctx, copied.ID)
	require.NoError(t, err)
	require.Len(t, comments, 2)
	require.Equal(t, "second hub comment", comments[1].Body)

	held, err = relay.Store.IssueByUID(ctx, shared.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, private.ID, held.ProjectID)
	require.Equal(t, privateBody, held.Body)
}

// Negative control: moving a task out of the root hub's own shared project
// into a private project must still force a signed reset and omit the moved
// task from downstream replicas.
func TestRootHubStillResetsAndOmitsMovedIssue(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRelayMatrixNode(t, backend, "root-member")
			project, err := root.Store.CreateProject(ctx, "shared-project")
			require.NoError(t, err)
			root.Project = project
			private, err := root.Store.CreateProject(ctx, "private-project")
			require.NoError(t, err)

			moved, _, err := root.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: project.ID,
				Title:     "Moved out of root",
				Body:      "private root body",
				Author:    root.Account,
			})
			require.NoError(t, err)
			kept, _, err := root.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: project.ID,
				Title:     "Stays on root",
				Author:    root.Account,
			})
			require.NoError(t, err)
			_, err = root.Store.MoveIssueProject(ctx, db.MoveIssueProjectIn{
				IssueID:       moved.ID,
				FromProjectID: project.ID,
				ToProjectID:   private.ID,
				IfMatchRev:    moved.Revision,
				Actor:         root.Account,
			})
			require.NoError(t, err)

			_, err = root.Store.EnableProjectFederation(ctx, project.ID, root.Account)
			require.NoError(t, err)
			require.NoError(t, root.Store.PinRootAuthority(ctx, db.RootKeyPin{
				ProjectUID:   project.UID,
				AuthorityUID: root.Store.InstanceUID(),
				KeyID:        db.RootSignerKeyID(root.Signer),
				PublicKey:    root.Signer.PrivateKey.Public().(ed25519.PublicKey),
			}))

			leaf := federationtest.NewRelayMatrixNode(t, backend, "leaf-member")
			federationtest.EnrollRelayMatrixReplica(t, root, leaf, "leaf-project", false)
			leafBinding, err := leaf.Store.FederationBindingByProject(ctx, leaf.Project.ID)
			require.NoError(t, err)
			required, err := root.Store.(db.RelayResetBootstrapStore).RelayEnrollmentNeedsReset(ctx, leafBinding.RelayConfig.BindingUID)
			require.NoError(t, err)
			require.True(t, required, "a root hub must still require a signed reset when an issue moved out of its shared project")

			federationtest.SyncRelayMatrixNode(t, leaf)
			_, err = leaf.Store.IssueByUID(ctx, kept.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			_, err = leaf.Store.IssueByUID(ctx, moved.UID, db.IncludeDeletedYes)
			require.ErrorIs(t, err, db.ErrNotFound, "a task moved out of the root hub must never reach downstream replicas")
		})
	}
}

// reconnectRelayReplica re-enrolls an existing relay project against upstream.
func reconnectRelayReplica(t *testing.T, upstream, relay *federationtest.RelayMatrixNode) {
	t.Helper()
	ctx := t.Context()
	apiClient, err := client.NewWithBearer(ctx, upstream.HTTP.URL, upstream.UserToken)
	require.NoError(t, err)
	downstream := true
	response, err := apiClient.CreateFederationEnrollmentWithResponse(ctx, &generated.CreateFederationEnrollmentRequestOptions{
		Body: &generated.CreateFederationEnrollmentBody{
			ProjectID:        upstream.Project.ID,
			SpokeInstanceUID: relay.Store.InstanceUID(),
			Capabilities:     "claim,pull,push",
			Relay: &generated.RelayEnrollmentOptions{
				ProtocolVersion: 1,
				ServeDownstream: &downstream,
			},
		},
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, response.StatusCode, string(response.Body))
	var grant api.FederationEnrollmentOut
	require.NoError(t, json.Unmarshal(response.Body, &grant))
	require.NotNil(t, grant.Relay)
	_, err = relay.Store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:     relay.Project.ID,
		Role:          db.FederationRoleSpoke,
		HubURL:        upstream.HTTP.URL,
		HubProjectID:  upstream.Project.ID,
		HubProjectUID: upstream.Project.UID,
		Actor:         grant.Actor,
		Enabled:       true,
		PushEnabled:   true,
	})
	require.NoError(t, err)
	relay.Credential.Token = grant.Token
	require.NoError(t, relay.Credentials.StoreFederationCredential(ctx, relay.Project.UID, relay.Credential))
	require.NoError(t, federation.PinRelayRootAuthority(ctx, relay.Store, *grant.Relay))
	_, err = relay.Store.SetRelayBindingConfig(ctx, relay.Project.ID, db.RelayBindingConfig{
		ProtocolVersion:     grant.Relay.ProtocolVersion,
		BindingUID:          grant.Relay.BindingUID,
		UpstreamInstanceUID: grant.Relay.UpstreamInstanceUID,
		AuthorityUID:        grant.Relay.Root.AuthorityUID,
		HubPath:             grant.Relay.HubPath,
		LocalActor:          relay.Account,
		ServeDownstream:     true,
		ResetEpoch:          grant.Relay.ResetEpoch,
	})
	require.NoError(t, err)
}
