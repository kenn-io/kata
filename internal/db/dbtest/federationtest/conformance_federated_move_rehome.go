package federationtest

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/embedding"
)

func acknowledgeFederatedRehomeSourceEvents(t *testing.T, store db.Storage, source db.Project) {
	t.Helper()
	cursor, err := store.MaxEventID(t.Context())
	require.NoError(t, err)
	require.NoError(t, store.AdvanceFederationPushCursor(t.Context(), source.ID, cursor))
}

func checkFederatedMoveReplayAccessRevision(t *testing.T, store db.Storage) error {
	for _, mode := range []string{"push", "pull"} {
		t.Run(mode, func(t *testing.T) {
			source, target, issue, event := dbtest.FederatedRehomeFixture(t, store, "revision-"+mode)
			dbtest.PrepareRehomePull(t, store, source, target, mode)
			access := store.(db.ProjectAccessStorage)
			before, err := access.ProjectAccessRevision(t.Context())
			require.NoError(t, err)
			dbtest.ReplayFederatedRehome(t, store, target, event, mode)
			moved, err := store.IssueByID(t.Context(), issue.ID)
			require.NoError(t, err)
			require.Equal(t, target.ID, moved.ProjectID)
			after, err := access.ProjectAccessRevision(t.Context())
			require.NoError(t, err)
			require.Greater(t, after, before, "replay ownership changes must invalidate admitted restricted reads")
			dbtest.ReplayFederatedRehome(t, store, target, event, mode)
			unchanged, err := access.ProjectAccessRevision(t.Context())
			require.NoError(t, err)
			require.Equal(t, after, unchanged, "a replay which does not rehome again retains the access revision")
		})
	}
	return nil
}

func checkFederatedMoveReplayEmbeddingArtifacts(t *testing.T, store db.Storage) error {
	for _, mode := range []string{"push", "pull"} {
		t.Run(mode, func(t *testing.T) {
			source, target, issue, event := dbtest.FederatedRehomeFixture(t, store, "artifact-"+mode)
			dbtest.PrepareRehomePull(t, store, source, target, mode)
			artifacts := store.(db.EmbeddingArtifactStorage)
			original, err := embedding.NewArtifact(embedding.ArtifactIdentity{ProjectUID: source.UID, IssueUID: issue.UID, ProducerInstanceUID: store.InstanceUID(), Provider: "openai-compatible", Model: "example-model", Dimensions: 2, InputType: "none", Normalization: "none", Preprocessing: "kata.issue/v2", RecipeVersion: 2, SplitMaxRunes: 2000, SplitOverlap: 200, RecipeFingerprint: strings.Repeat("d", 64)}, embedding.EmbedText(issue.Title, issue.Body), [][]float32{{.25, .75}})
			require.NoError(t, err)
			durable, err := artifacts.RetainEmbeddingArtifact(t.Context(), original)
			require.NoError(t, err)
			require.True(t, durable)
			dbtest.ReplayFederatedRehome(t, store, target, event, mode)
			rebound, err := embedding.RebindArtifactProject(original, target.UID)
			require.NoError(t, err)
			got, err := artifacts.StoredEmbeddingArtifact(t.Context(), target.UID, rebound.Digest)
			require.NoError(t, err, "replay must retain portable artifacts in the current project")
			require.Equal(t, rebound, got)
			require.Equal(t, original.Chunks[0].VectorBytes, got.Chunks[0].VectorBytes)
			_, err = artifacts.StoredEmbeddingArtifact(t.Context(), source.UID, original.Digest)
			require.ErrorIs(t, err, db.ErrNotFound)
			manifests, err := artifacts.EmbeddingArtifactManifests(t.Context(), target.UID, 10)
			require.NoError(t, err)
			require.Len(t, manifests, 1)
			exports := 0
			for record, exportErr := range store.(db.EmbeddingArtifactExporter).ExportEmbeddingArtifacts(t.Context(), db.ExportFilter{ProjectID: &target.ID}) {
				require.NoError(t, exportErr)
				exported, ok := record.(*db.EmbeddingArtifactExport)
				require.True(t, ok)
				require.Equal(t, rebound, exported.EmbeddingArtifact)
				exports++
			}
			require.Equal(t, 1, exports)
		})
	}
	return nil
}
