package storetest

import (
	"crypto/ed25519"
	"encoding/json/v2"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/federation/federationtest"
	"go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

func reconnectRelayNode(t *testing.T, upstream, local *federationtest.RelayMatrixNode, downstream bool) {
	t.Helper()
	ctx := t.Context()
	apiClient, err := client.NewWithBearer(ctx, upstream.HTTP.URL, upstream.UserToken)
	require.NoError(t, err)
	response, err := apiClient.CreateFederationEnrollmentWithResponse(ctx, &generated.CreateFederationEnrollmentRequestOptions{
		Body: &generated.CreateFederationEnrollmentBody{
			ProjectID:        upstream.Project.ID,
			SpokeInstanceUID: local.Store.InstanceUID(),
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

	_, err = local.Store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:     local.Project.ID,
		Role:          db.FederationRoleSpoke,
		HubURL:        upstream.HTTP.URL,
		HubProjectID:  upstream.Project.ID,
		HubProjectUID: upstream.Project.UID,
		Actor:         grant.Actor,
		Enabled:       true,
		PushEnabled:   true,
	})
	require.NoError(t, err)
	local.Credential.Token = grant.Token
	require.NoError(t, local.Credentials.StoreFederationCredential(ctx, local.Project.UID, local.Credential))
	require.NoError(t, federation.PinRelayRootAuthority(ctx, local.Store, *grant.Relay))
	_, err = local.Store.SetRelayBindingConfig(ctx, local.Project.ID, db.RelayBindingConfig{
		ProtocolVersion:     grant.Relay.ProtocolVersion,
		BindingUID:          grant.Relay.BindingUID,
		UpstreamInstanceUID: grant.Relay.UpstreamInstanceUID,
		AuthorityUID:        grant.Relay.Root.AuthorityUID,
		HubPath:             grant.Relay.HubPath,
		LocalActor:          local.Account,
		ServeDownstream:     downstream,
		ResetEpoch:          grant.Relay.ResetEpoch,
	})
	require.NoError(t, err)
}

func TestRelayDetachedRoundTripMove(t *testing.T) {
	type scenario struct {
		name         string
		hubOrigin    bool
		twoWindows   bool
		editAfter    bool
		triggerReset bool
	}
	scenarios := []scenario{
		{name: "single window hub origin with edit", hubOrigin: true, twoWindows: false, editAfter: true},
		{name: "single window hub origin with checkpoint reset and no edit", hubOrigin: true, twoWindows: false, editAfter: false, triggerReset: true},
		{name: "single window local task with edit", hubOrigin: false, twoWindows: false, editAfter: true},
		{name: "two windows hub origin with edit", hubOrigin: true, twoWindows: true, editAfter: true},
		{name: "two windows local task with checkpoint reset", hubOrigin: false, twoWindows: true, editAfter: true, triggerReset: true},
	}

	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			for _, tc := range scenarios {
				t.Run(tc.name, func(t *testing.T) {
					ctx := t.Context()
					root := federationtest.NewRelayMatrixNode(t, backend, "hub-member")
					spoke := federationtest.NewRelayMatrixNode(t, backend, "local-member")

					project, err := root.Store.CreateProject(ctx, "shared-project")
					require.NoError(t, err)
					root.Project = project
					_, err = root.Store.UpsertFederationBinding(ctx, db.FederationBinding{
						ProjectID:     project.ID,
						Role:          db.FederationRoleHub,
						HubProjectID:  project.ID,
						HubProjectUID: project.UID,
						Enabled:       true,
					})
					require.NoError(t, err)
					public := root.Signer.PrivateKey.Public().(ed25519.PublicKey)
					require.NoError(t, root.Store.PinRootAuthority(ctx, db.RootKeyPin{
						ProjectUID:   project.UID,
						AuthorityUID: root.Store.InstanceUID(),
						KeyID:        db.RootPublicKeyID(public),
						PublicKey:    public,
					}))

					federationtest.EnrollRelayMatrixReplica(t, root, spoke, "shared-project", false)
					localOnly, err := spoke.Store.CreateProject(ctx, "local-project")
					require.NoError(t, err)

					var issueUID string
					if tc.hubOrigin {
						created, _, err := root.Store.CreateIssue(ctx, db.CreateIssueParams{
							ProjectID: project.ID,
							Title:     "hub task",
							Author:    root.Account,
						})
						require.NoError(t, err)
						issueUID = created.UID
					}
					if tc.triggerReset {
						// A spoke-origin event already on the root causes reconnect to
						// bootstrap via a signed checkpoint reset.
						_, _, err := spoke.Store.CreateIssue(ctx, db.CreateIssueParams{
							ProjectID: spoke.Project.ID,
							Title:     "prior spoke task",
							Author:    spoke.Account,
						})
						require.NoError(t, err)
					}
					federationtest.SyncRelayMatrixNode(t, spoke)

					// Disconnect bridge.
					_, err = spoke.Store.LeaveFederationReplica(ctx, spoke.Project.ID)
					require.NoError(t, err)

					var task db.Issue
					if tc.hubOrigin {
						task, err = spoke.Store.IssueByUID(ctx, issueUID, db.IncludeDeletedNo)
						require.NoError(t, err)
					} else {
						task, _, err = spoke.Store.CreateIssue(ctx, db.CreateIssueParams{
							ProjectID: spoke.Project.ID,
							Title:     "detached local task",
							Author:    spoke.Account,
						})
						require.NoError(t, err)
						issueUID = task.UID
					}

					// Move out to local project.
					movedOut, err := spoke.Store.MoveIssueProject(ctx, db.MoveIssueProjectIn{
						IssueID:       task.ID,
						FromProjectID: spoke.Project.ID,
						ToProjectID:   localOnly.ID,
						IfMatchRev:    task.Revision,
						Actor:         spoke.Account,
					})
					require.NoError(t, err)

					if tc.twoWindows {
						reconnectRelayNode(t, root, spoke, false)
						federationtest.SyncRelayMatrixNode(t, spoke)
						_, err = spoke.Store.LeaveFederationReplica(ctx, spoke.Project.ID)
						require.NoError(t, err)
					}

					// Move back to shared project while detached.
					movedBack, err := spoke.Store.MoveIssueProject(ctx, db.MoveIssueProjectIn{
						IssueID:       movedOut.Issue.ID,
						FromProjectID: localOnly.ID,
						ToProjectID:   spoke.Project.ID,
						IfMatchRev:    movedOut.Issue.Revision,
						Actor:         spoke.Account,
					})
					require.NoError(t, err)

					wantTitle := movedBack.Issue.Title
					if tc.editAfter {
						wantTitle = "updated after relay round-trip"
						_, _, _, err = spoke.Store.EditIssue(ctx, db.EditIssueParams{
							IssueID: movedBack.Issue.ID,
							Title:   new(wantTitle),
							Actor:   spoke.Account,
						})
						require.NoError(t, err)
					}

					// Reconnect bridge and sync.
					reconnectRelayNode(t, root, spoke, false)
					federationtest.SyncRelayMatrixNode(t, spoke)

					quarantines, err := spoke.Store.ActiveFederationQuarantinesByProject(ctx, spoke.Project.ID)
					require.NoError(t, err)
					require.Empty(t, quarantines)

					hubIssue, err := root.Store.IssueByUID(ctx, issueUID, db.IncludeDeletedNo)
					require.NoError(t, err)
					require.Equal(t, project.ID, hubIssue.ProjectID)
					require.Equal(t, wantTitle, hubIssue.Title)

					spokeIssue, err := spoke.Store.IssueByUID(ctx, issueUID, db.IncludeDeletedNo)
					require.NoError(t, err)
					require.Equal(t, spoke.Project.ID, spokeIssue.ProjectID)
					require.Equal(t, wantTitle, spokeIssue.Title)
				})
			}
		})
	}
}
