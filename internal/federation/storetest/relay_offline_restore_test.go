package storetest

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/embedding"
	"go.kenn.io/kata/internal/federation/federationtest"
)

// R4 permits offline ordinary delete/restore; R7 retained bytes must resume in either direction.
func TestRelayOfflineRestoreArtifactDelivery(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		for _, direction := range []string{"downstream", "upstream"} {
			t.Run(backend+"/"+direction, func(t *testing.T) {
				root := federationtest.NewRecoveryRoot(t, backend)
				personal := federationtest.NewRelayMatrixNode(t, backend, "personal-member")
				federationtest.EnrollRelayMatrixReplica(t, root, personal, "personal-alias", true)
				federationtest.SyncRelayMatrixNode(t, personal)
				sender, receiver := root, personal
				if direction == "upstream" {
					sender, receiver = personal, root
				}
				issue, _, err := sender.Store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: sender.Project.ID, Title: "Offline restored vector", Author: sender.Account})
				require.NoError(t, err)
				identity := embedding.ArtifactIdentity{ProjectUID: root.Project.UID, IssueUID: issue.UID, ProducerInstanceUID: sender.Store.InstanceUID(), Provider: "openai-compatible", Model: "example-model", Dimensions: 2, InputType: "none", Normalization: "none", Preprocessing: "kata.issue/v2", RecipeVersion: 2, SplitMaxRunes: 2000, SplitOverlap: 200, RecipeFingerprint: strings.Repeat("a", 64)}
				artifact, err := embedding.NewArtifact(identity, embedding.EmbedText(issue.Title, issue.Body), [][]float32{{1, 0}})
				require.NoError(t, err)
				durable, err := sender.Store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(t.Context(), artifact)
				require.NoError(t, err)
				require.True(t, durable)
				_, _, _, err = sender.Store.SoftDeleteIssue(t.Context(), issue.ID, sender.Account, "")
				require.NoError(t, err)
				_, _, changed, err := sender.Store.RestoreIssue(t.Context(), issue.ID, sender.Account)
				require.NoError(t, err)
				require.True(t, changed)
				binding, err := personal.Store.FederationBindingByProject(t.Context(), personal.Project.ID)
				require.NoError(t, err)
				offers, err := sender.Store.PendingRelayDeliveries(t.Context(), binding.RelayConfig.BindingUID, db.RelayStreamArtifact, 32)
				require.NoError(t, err)
				require.Len(t, offers, 2)
				require.NotEqual(t, offers[0].SourceUID, offers[1].SourceUID)
				require.Equal(t, artifact.Digest, offers[0].SourceHash)
				require.Equal(t, artifact.Digest, offers[1].SourceHash)
				retry, err := sender.Store.PendingRelayDeliveries(t.Context(), binding.RelayConfig.BindingUID, db.RelayStreamArtifact, 32)
				require.NoError(t, err)
				require.Equal(t, offers, retry, "offline retry preserves both emitted offer identities")
				federationtest.SyncRelayMatrixNode(t, personal)
				got, err := receiver.Store.(db.EmbeddingArtifactStorage).StoredEmbeddingArtifact(t.Context(), root.Project.UID, artifact.Digest)
				require.NoError(t, err)
				require.Equal(t, artifact, got)
				pending, err := sender.Store.PendingRelayDeliveries(t.Context(), binding.RelayConfig.BindingUID, db.RelayStreamArtifact, 32)
				require.NoError(t, err)
				require.Empty(t, pending, "one exact payload must settle both emitted offers")
				federationtest.SyncRelayMatrixNode(t, personal)
				received, err := receiver.Store.(db.EmbeddingArtifactStorage).StoredEmbeddingArtifact(t.Context(), root.Project.UID, artifact.Digest)
				require.NoError(t, err)
				require.Equal(t, artifact, received, "replay preserves the retained artifact")
			})
		}
	}
}
