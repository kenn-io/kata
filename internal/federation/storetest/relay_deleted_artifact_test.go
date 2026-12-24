package storetest

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/embedding"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/federation/federationtest"
)

func TestRelayDeletedArtifactPrefix(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			root := federationtest.NewRecoveryRoot(t, backend)
			personal := federationtest.NewRelayMatrixNode(t, backend, "personal-member")
			federationtest.EnrollRelayMatrixReplica(t, root, personal, "personal-alias", true)
			federationtest.SyncRelayMatrixNode(t, personal)
			a, _, err := root.Store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: root.Project.ID, Title: "Deleted vector", Author: root.Account})
			require.NoError(t, err)
			identity := embedding.ArtifactIdentity{ProjectUID: root.Project.UID, IssueUID: a.UID, ProducerInstanceUID: root.Store.InstanceUID(), Provider: "openai-compatible", Model: "example-model", Dimensions: 2, InputType: "none", Normalization: "none", Preprocessing: "kata.issue/v2", RecipeVersion: 2, SplitMaxRunes: 2000, SplitOverlap: 200, RecipeFingerprint: strings.Repeat("a", 64)}
			artifact, err := embedding.NewArtifact(identity, embedding.EmbedText(a.Title, a.Body), [][]float32{{1, 0}})
			require.NoError(t, err)
			durable, err := root.Store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(t.Context(), artifact)
			require.NoError(t, err)
			require.True(t, durable)
			_, _, _, err = root.Store.SoftDeleteIssue(t.Context(), a.ID, root.Account, "")
			require.NoError(t, err)
			b, _, err := root.Store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: root.Project.ID, Title: "Live vector", Author: root.Account})
			require.NoError(t, err)
			identity.IssueUID = b.UID
			second, err := embedding.NewArtifact(identity, embedding.EmbedText(b.Title, b.Body), [][]float32{{0, 1}})
			require.NoError(t, err)
			durable, err = root.Store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(t.Context(), second)
			require.NoError(t, err)
			require.True(t, durable)
			federationtest.SyncRelayMatrixNode(t, personal)
			federationtest.SyncRelayMatrixNode(t, personal)
			binding, err := personal.Store.FederationBindingByProject(t.Context(), personal.Project.ID)
			require.NoError(t, err)
			pending, err := root.Store.PendingRelayDeliveries(t.Context(), binding.RelayConfig.BindingUID, db.RelayStreamArtifact, 32)
			require.NoError(t, err)
			require.Empty(t, pending, "the deleted issue's artifact must not permanently block the accepted prefix or later valid artifacts")
			_, err = personal.Store.(db.EmbeddingArtifactStorage).StoredEmbeddingArtifact(t.Context(), root.Project.UID, artifact.Digest)
			require.ErrorIs(t, err, db.ErrNotFound, "deleted content must not receive new vector bytes")
			retained, err := personal.Store.(db.EmbeddingArtifactStorage).StoredEmbeddingArtifact(t.Context(), root.Project.UID, second.Digest)
			require.NoError(t, err)
			require.Equal(t, second, retained)
			deleted, err := personal.Store.IssueByUID(t.Context(), a.UID, db.IncludeDeletedYes)
			require.NoError(t, err)
			require.NotNil(t, deleted.DeletedAt, "retaining bytes does not restore the issue")
		})
	}
}

// R7: a prior manifest is not permission to download or retain deleted vectors.
func TestRelayDeletedArtifactInFlight(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		for _, direction := range []string{"downstream", "upstream"} {
			t.Run(backend+"/"+direction, func(t *testing.T) {
				root := federationtest.NewRecoveryRoot(t, backend)
				personal := federationtest.NewRelayMatrixNode(t, backend, "personal-member")
				federationtest.EnrollRelayMatrixReplica(t, root, personal, "personal-alias", true)
				federationtest.SyncRelayMatrixNode(t, personal)
				issue, _, err := root.Store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: root.Project.ID, Title: "In flight vectors", Author: root.Account})
				require.NoError(t, err)
				federationtest.SyncRelayMatrixNode(t, personal)
				sender, receiver := root, personal
				if direction == "upstream" {
					sender, receiver = personal, root
				}
				identity := embedding.ArtifactIdentity{ProjectUID: root.Project.UID, IssueUID: issue.UID, ProducerInstanceUID: sender.Store.InstanceUID(), Provider: "openai-compatible", Model: "example-model", Dimensions: 2, InputType: "none", Normalization: "none", Preprocessing: "kata.issue/v2", RecipeVersion: 2, SplitMaxRunes: 2000, SplitOverlap: 200, RecipeFingerprint: strings.Repeat("a", 64)}
				artifact, err := embedding.NewArtifact(identity, embedding.EmbedText(issue.Title, issue.Body), [][]float32{{1, 0}})
				require.NoError(t, err)
				durable, err := sender.Store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(t.Context(), artifact)
				require.NoError(t, err)
				require.True(t, durable)
				binding, err := personal.Store.FederationBindingByProject(t.Context(), personal.Project.ID)
				require.NoError(t, err)
				c := binding.RelayConfig
				offered, err := sender.Store.PendingRelayDeliveries(t.Context(), c.BindingUID, db.RelayStreamArtifact, 32)
				require.NoError(t, err)
				require.Len(t, offered, 1)
				batch := db.RelayBatch{Stream: db.RelayStreamArtifact, Envelopes: offered}
				acceptance, err := receiver.Store.AcceptRelayDeliveries(t.Context(), c.BindingUID, batch)
				require.NoError(t, err)
				require.Equal(t, []string{artifact.Digest}, acceptance.MissingDigests)
				require.Zero(t, acceptance.Through)
				payloads, err := sender.Store.(db.RelayArtifactStorage).RelayArtifactPayloads(t.Context(), c.BindingUID, c.ResetEpoch, acceptance.MissingDigests)
				require.NoError(t, err)
				require.Len(t, payloads, 1)
				senderIssue, err := sender.Store.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				_, _, _, err = sender.Store.SoftDeleteIssue(t.Context(), senderIssue.ID, sender.Account, "")
				require.NoError(t, err)
				payloadsAfterDelete, err := sender.Store.(db.RelayArtifactStorage).RelayArtifactPayloads(t.Context(), c.BindingUID, c.ResetEpoch, acceptance.MissingDigests)
				require.ErrorIs(t, err, db.ErrEmbeddingArtifactMiss, "retired downloads are retryable, not authority revocation")
				require.Empty(t, payloadsAfterDelete)
				if direction == "downstream" {
					remote, err := federation.NewClient(t.Context(), root.HTTP.URL, personal.Credential.Token, client.Opts{})
					require.NoError(t, err)
					remotePayload, err := remote.DownloadRelayArtifacts(t.Context(), root.Project.ID, c.ResetEpoch, acceptance.MissingDigests)
					var statusErr *federation.HubStatusError
					require.ErrorAs(t, err, &statusErr)
					require.Equal(t, http.StatusConflict, statusErr.StatusCode, "artifact retirement must remain a retryable transport miss")
					require.Contains(t, statusErr.Body, "artifact_miss")
					require.Empty(t, remotePayload.Artifacts)
				}
				receiverIssue, err := receiver.Store.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				_, _, _, err = receiver.Store.SoftDeleteIssue(t.Context(), receiverIssue.ID, receiver.Account, "")
				require.NoError(t, err)
				batch.Artifacts = payloads // Download won the race; commit must still discard it.
				acceptance, err = receiver.Store.AcceptRelayDeliveries(t.Context(), c.BindingUID, batch)
				require.NoError(t, err)
				require.Empty(t, acceptance.MissingDigests, "a tombstone retires the offer rather than requesting vectors forever")
				require.Equal(t, offered[0].Sequence, acceptance.Through)
				require.Equal(t, offered[0].Digest, acceptance.Digest)
				require.NoError(t, sender.Store.AckRelayDeliveries(t.Context(), c.BindingUID, c.ResetEpoch, db.RelayStreamArtifact, acceptance.Through, acceptance.Digest))
				_, err = receiver.Store.(db.EmbeddingArtifactStorage).StoredEmbeddingArtifact(t.Context(), root.Project.UID, artifact.Digest)
				require.ErrorIs(t, err, db.ErrNotFound)
				pending, err := sender.Store.PendingRelayDeliveries(t.Context(), c.BindingUID, db.RelayStreamArtifact, 32)
				require.NoError(t, err)
				require.Empty(t, pending)
				// Lost acceptance replies replay the original hop identity;
				// retirement remains terminal and never becomes a vector hit.
				replay, err := receiver.Store.AcceptRelayDeliveries(t.Context(), c.BindingUID, batch)
				require.NoError(t, err)
				require.Equal(t, acceptance, replay)
				durable, err = receiver.Store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(t.Context(), artifact)
				require.ErrorIs(t, err, db.ErrEmbeddingArtifactMiss)
				require.False(t, durable)
				original, err := sender.Store.(db.EmbeddingArtifactStorage).StoredEmbeddingArtifact(t.Context(), root.Project.UID, artifact.Digest)
				require.NoError(t, err)
				require.Equal(t, artifact, original, "retirement preserves the sender's portable backup bytes")
			})
		}
	}
}
