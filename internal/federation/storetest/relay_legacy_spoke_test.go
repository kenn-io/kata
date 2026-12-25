package storetest

import (
	"crypto/ed25519"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/federation/federationtest"
)

// A direct spoke's creation must traverse a root and a serving relay before a
// later root notification, without turning legacy source labels into proof.
func TestRelayLegacySpokeDelivery(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRelayMatrixNode(t, backend, "root-member")
			project, err := root.Store.CreateProject(ctx, "shared-project")
			require.NoError(t, err)
			root.Project = project
			_, err = root.Store.UpsertFederationBinding(ctx, db.FederationBinding{
				ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID,
				HubProjectUID: project.UID, Enabled: true,
			})
			require.NoError(t, err)
			public := root.Signer.PrivateKey.Public().(ed25519.PublicKey)
			require.NoError(t, root.Store.PinRootAuthority(ctx, db.RootKeyPin{
				ProjectUID: project.UID, AuthorityUID: root.Store.InstanceUID(),
				KeyID: db.RootPublicKeyID(public), PublicKey: public,
			}))
			direct := federationtest.NewRelayMatrixNode(t, backend, "direct-member")
			enrollLegacyRelaySpoke(t, root, direct)
			federationtest.SyncRelayMatrixNode(t, direct)
			relay := federationtest.NewRelayMatrixNode(t, backend, "relay-member")
			leaf := federationtest.NewRelayMatrixNode(t, backend, "leaf-member")
			federationtest.EnrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			federationtest.SyncRelayMatrixNode(t, relay)
			federationtest.EnrollRelayMatrixReplica(t, relay, leaf, "leaf-project", false)
			federationtest.SyncRelayMatrixNode(t, leaf)

			issue, source, err := direct.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: direct.Project.ID, Title: "Direct spoke task", Author: "source-member",
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, direct)
			rootIssue, err := root.Store.IssueByUID(ctx, issue.UID, db.IncludeDeletedYes)
			require.NoError(t, err)
			_, err = root.Store.PatchIssueMetadata(feddb.WithRootAttribution(ctx, root.Signer, root.Account), db.PatchIssueMetadataIn{
				IssueID: rootIssue.ID, Actor: "system", Patch: map[string]jsontext.Value{"notify.member": jsontext.Value(`"Scheduled date reached"`)},
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)
			federationtest.SyncRelayMatrixNode(t, leaf)
			for _, node := range []*federationtest.RelayMatrixNode{relay, leaf} {
				mirrored, err := node.Store.IssueByUID(ctx, issue.UID, db.IncludeDeletedYes)
				require.NoError(t, err)
				require.Equal(t, issue.Title, mirrored.Title)
				require.Equal(t, issue.Author, mirrored.Author)
				require.JSONEq(t, `{"notify.member":"Scheduled date reached"}`, string(mirrored.Metadata))
				require.Equal(t, "legacy", mirrored.Verification)
				require.Empty(t, mirrored.AccountableActor)
				_, err = node.Store.EntityAttribution(ctx, project.UID, "issue", issue.UID)
				require.ErrorIs(t, err, db.ErrNotFound)
				events, err := node.Store.EventsByUIDs(ctx, node.Project.ID, []string{source.UID})
				require.NoError(t, err)
				require.Len(t, events, 1)
				require.Equal(t, source.ContentHash, events[0].ContentHash)
				require.Equal(t, direct.Store.InstanceUID(), events[0].OriginInstanceUID)
			}
		})
	}
}

func enrollLegacyRelaySpoke(t *testing.T, root, direct *federationtest.RelayMatrixNode) {
	t.Helper()
	status, raw := relayMatrixRequest(t, root, http.MethodPost, "/api/v1/federation/enrollments", "bootstrap-test-token", map[string]any{
		"project_id": root.Project.ID, "spoke_instance_uid": direct.Store.InstanceUID(), "capabilities": "claim,pull,push", "actor": root.Account,
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	var grant api.FederationEnrollmentOut
	require.NoError(t, json.Unmarshal(raw, &grant))
	require.Nil(t, grant.Relay)
	federationtest.AdoptRelayMatrixReplica(t, root, direct, "direct-project", grant)
}
