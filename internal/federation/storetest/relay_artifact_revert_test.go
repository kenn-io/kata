package storetest

import (
	"crypto/ed25519"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/embedding"
	"go.kenn.io/kata/internal/federation/federationtest"
)

// A replica prunes an issue's artifact once it retains the artifact for newer
// content. When the issue reverts to that earlier content, the root's artifact
// has the same digest as the acknowledged offer, and the replica must still
// receive it again.
func TestRelayArtifactRevertIsOfferedAgain(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRelayMatrixNode(t, backend, "root-member", true)
			relay := federationtest.NewRelayMatrixNode(t, backend, "relay-member", true)
			project, err := root.Store.CreateProject(ctx, "reverted-artifact-project")
			require.NoError(t, err)
			root.Project = project
			_, err = root.Store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
			require.NoError(t, err)
			public := root.Signer.PrivateKey.Public().(ed25519.PublicKey)
			require.NoError(t, root.Store.PinRootAuthority(ctx, db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: root.Store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}))
			federationtest.EnrollRelayMatrixReplica(t, root, relay, "reverted-relay", false)
			signed := feddb.WithRootAttribution(ctx, root.Signer, root.Account)
			issue, _, err := root.Store.CreateIssue(signed, db.CreateIssueParams{ProjectID: project.ID, Title: "Content A", Author: "assistant"})
			require.NoError(t, err)
			client, err := embedding.New(embedding.Config{BaseURL: "http://127.0.0.1:1", Model: "example-model", Dims: 2})
			require.NoError(t, err)
			identity, err := client.ArtifactIdentity(project.UID, issue.UID, root.Store.InstanceUID())
			require.NoError(t, err)
			retain := func(title string) embedding.EmbeddingArtifact {
				t.Helper()
				artifact, err := embedding.NewArtifact(identity, embedding.EmbedText(title, ""), [][]float32{{1, 0}})
				require.NoError(t, err)
				durable, err := root.Store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, artifact)
				require.NoError(t, err)
				require.True(t, durable)
				return artifact
			}
			edit := func(title string) {
				t.Helper()
				_, _, _, err := root.Store.EditIssue(signed, db.EditIssueParams{IssueID: issue.ID, Actor: "assistant", Title: &title})
				require.NoError(t, err)
			}
			relayArtifacts := relay.Store.(db.EmbeddingArtifactStorage)

			first := retain("Content A")
			federationtest.SyncRelayMatrixNode(t, relay)
			_, err = relayArtifacts.StoredEmbeddingArtifact(ctx, relay.Project.UID, first.Digest)
			require.NoError(t, err)
			edit("Content B")
			second := retain("Content B")
			federationtest.SyncRelayMatrixNode(t, relay)
			_, err = relayArtifacts.StoredEmbeddingArtifact(ctx, relay.Project.UID, second.Digest)
			require.NoError(t, err)
			_, err = relayArtifacts.StoredEmbeddingArtifact(ctx, relay.Project.UID, first.Digest)
			require.ErrorIs(t, err, db.ErrNotFound, "the replica pruned the artifact for older content")

			edit("Content A")
			reverted := retain("Content A")
			require.Equal(t, first.Digest, reverted.Digest)
			federationtest.SyncRelayMatrixNode(t, relay)
			_, err = relayArtifacts.StoredEmbeddingArtifact(ctx, relay.Project.UID, first.Digest)
			require.NoError(t, err, "the replica receives the reverted content's artifact again")
		})
	}
}
