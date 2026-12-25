package storetest

import (
	"crypto/ed25519"
	"encoding/json/v2"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest/adoption"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/federation/federationtest"
	"go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

// A relay that joined with existing history keeps its closing records to
// itself, so its downstream can still join and synchronize.
func TestRelayAdoptionKeepsRetainedHistoryFromDownstream(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			root := federationtest.NewRelayMatrixNode(t, backend, "root-member")
			relay := federationtest.NewRelayMatrixNode(t, backend, "relay-member")
			leaf := federationtest.NewRelayMatrixNode(t, backend, "leaf-member")
			project, err := root.Store.CreateProject(t.Context(), "shared-project")
			require.NoError(t, err)
			root.Project = project
			_, err = root.Store.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
			require.NoError(t, err)
			public := root.Signer.PrivateKey.Public().(ed25519.PublicKey)
			require.NoError(t, root.Store.PinRootAuthority(t.Context(), db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: root.Store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}))

			elsewhere, err := relay.Store.CreateProject(t.Context(), "elsewhere")
			require.NoError(t, err)
			// The joining project also holds a restatement of a task that moved out.
			oldHub := federationtest.NewRelayMatrixNode(t, backend, "old-member")
			other := federationtest.NewRelayMatrixNode(t, backend, "other-member")
			local, _ := adoption.RestatedMove(t, relay.Store, oldHub.Store, other.Store, elsewhere)
			evidence := []db.Evidence{{Type: "commit", SHA: "abc1234"}}
			var issues []db.Issue
			for _, title := range []string{"Closed before joining", "Moved out"} {
				issue, _, err := relay.Store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: local.ID, Title: title, Author: "operator"})
				require.NoError(t, err)
				issue, _, _, err = relay.Store.CloseIssue(t.Context(), issue.ID, "done", "operator", "Fixed", evidence)
				require.NoError(t, err)
				issues = append(issues, issue)
			}
			reopened, _, _, err := relay.Store.ReopenIssue(t.Context(), issues[1].ID, "operator")
			require.NoError(t, err)
			_, err = relay.Store.MoveIssueProject(t.Context(), db.MoveIssueProjectIn{IssueID: reopened.ID, FromProjectID: local.ID, ToProjectID: elsewhere.ID, IfMatchRev: reopened.Revision, Actor: "operator"})
			require.NoError(t, err)

			enrollAdoptedRelay(t, root, relay, local.ID)
			federationtest.SyncRelayMatrixNode(t, relay)
			federationtest.EnrollRelayMatrixReplica(t, relay, leaf, "leaf-alias", false)
			federationtest.SyncRelayMatrixNode(t, leaf)
			federationtest.SyncRelayMatrixNode(t, leaf)

			got, err := leaf.Store.IssueByUID(t.Context(), issues[0].UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			require.Equal(t, "closed", got.Status)
			closes, err := leaf.Store.EventsAfter(t.Context(), db.EventsAfterParams{ProjectID: leaf.Project.ID, Types: []string{"issue.closed", "issue.reopened", db.RepeatedImportEventType}, Limit: 100})
			require.NoError(t, err)
			require.Empty(t, closes)
		})
	}
}

// enrollAdoptedRelay joins an existing relay project, keeping its closing
// records local as a relay join does.
func enrollAdoptedRelay(t *testing.T, root, relay *federationtest.RelayMatrixNode, projectID int64) {
	t.Helper()
	apiClient, err := client.NewWithBearer(t.Context(), root.HTTP.URL, root.UserToken)
	require.NoError(t, err)
	downstream := true
	response, err := apiClient.CreateFederationEnrollmentWithResponse(t.Context(), &generated.CreateFederationEnrollmentRequestOptions{Body: &generated.CreateFederationEnrollmentBody{
		ProjectID: root.Project.ID, SpokeInstanceUID: relay.Store.InstanceUID(), Capabilities: "claim,pull,push",
		Relay: &generated.RelayEnrollmentOptions{ProtocolVersion: 1, ServeDownstream: &downstream},
	}})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, response.StatusCode, string(response.Body))
	var grant api.FederationEnrollmentOut
	require.NoError(t, json.Unmarshal(response.Body, &grant))
	require.NotNil(t, grant.Relay)
	adopted, err := relay.Store.AdoptProjectIntoFederation(t.Context(), db.AdoptProjectIntoFederationParams{ProjectID: projectID, HubURL: root.HTTP.URL, HubProjectID: root.Project.ID, HubProjectUID: root.Project.UID, Actor: grant.Actor, LocalCloses: true})
	require.NoError(t, err)
	relay.Project = adopted.Project
	relay.Credential = config.FederationCredential{HubURL: root.HTTP.URL, HubProjectID: root.Project.ID, Token: grant.Token, Actor: grant.Actor, Capabilities: grant.Capabilities}
	require.NoError(t, relay.Credentials.StoreFederationCredential(t.Context(), relay.Project.UID, relay.Credential))
	require.NoError(t, federation.PinRelayRootAuthority(t.Context(), relay.Store, *grant.Relay))
	_, err = relay.Store.SetRelayBindingConfig(t.Context(), relay.Project.ID, db.RelayBindingConfig{ProtocolVersion: grant.Relay.ProtocolVersion, BindingUID: grant.Relay.BindingUID, UpstreamInstanceUID: grant.Relay.UpstreamInstanceUID, AuthorityUID: grant.Relay.Root.AuthorityUID, HubPath: grant.Relay.HubPath, LocalActor: relay.Account, ServeDownstream: true, ResetEpoch: grant.Relay.ResetEpoch})
	require.NoError(t, err)
}
