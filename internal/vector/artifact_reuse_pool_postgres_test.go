package vector_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/embedding"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/testenv/pgenv"
	"go.kenn.io/kata/internal/vector"
)

func TestArtifactReuseCompletesWithOneRemainingPostgresConnection(t *testing.T) {
	if testing.Short() {
		t.Skip("requires postgres testcontainer")
	}
	ctx := t.Context()
	dsn, cleanup := pgenv.NewPostgresWithPgvectorContainer(t, ctx)
	t.Cleanup(cleanup)

	// MaxOpenConns=2 with the reconciler lease holding 1 connection leaves
	// exactly 1 connection for storage reads and writes, matching a serving
	// service at MaxOpenConns=4 (serving + federation runner + reconciler
	// leases plus 1 connection for ordinary queries).
	cfg := pgstore.DefaultConfig()
	cfg.MaxOpenConns = 2
	store, err := pgstore.OpenWithConfig(ctx, dsn, cfg)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })

	ix, err := vector.OpenPostgres(ctx, store.DB)
	require.NoError(t, err)
	releaseLease, err := ix.AcquireReconcilerLease(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, releaseLease()) })

	var encodeCalls atomic.Int32
	endpoint := testenv.NewEmbeddingServer(t, func(string) []float32 {
		return []float32{1, 0}
	}, func() { encodeCalls.Add(1) })
	client, err := embedding.New(embedding.Config{
		BaseURL:             endpoint.URL,
		Model:               "example-model",
		Dims:                2,
		TrustPrivateNetwork: true,
	})
	require.NoError(t, err)
	recipe, err := client.ArtifactIdentity("", "", store.InstanceUID())
	require.NoError(t, err)
	key := client.Generation().Fingerprint()
	require.NoError(t, ix.EnsureBuilding(ctx, key, client.Generation()))

	project, err := store.CreateProject(ctx, "single-conn-reuse")
	require.NoError(t, err)

	retainIssueArtifact := func(t *testing.T, title string) db.Issue {
		t.Helper()
		issue, _, createErr := store.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: project.ID,
			Title:     title,
			Author:    "user-a",
		})
		require.NoError(t, createErr)
		identity := recipe
		identity.ProjectUID, identity.IssueUID = project.UID, issue.UID
		artifact, artErr := embedding.NewArtifact(identity, embedding.EmbedText(title, ""), [][]float32{{1, 0}})
		require.NoError(t, artErr)
		durable, retainErr := store.RetainEmbeddingArtifact(ctx, artifact)
		require.NoError(t, retainErr)
		require.True(t, durable)
		return issue
	}

	t.Run("ReconcileArtifacts", func(t *testing.T) {
		retainIssueArtifact(t, "Reconcile reusable artifact")
		_, err := ix.RefreshMirror(ctx, store, nil)
		require.NoError(t, err)

		opCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		reused, err := ix.ReconcileArtifacts(opCtx, key, store, recipe, nil)
		require.NoError(t, err)
		assert.Equal(t, 1, reused)
	})

	t.Run("FillWithArtifacts reuseArtifacts", func(t *testing.T) {
		retainIssueArtifact(t, "Fill reusable artifact")
		_, err := ix.RefreshMirror(ctx, store, nil)
		require.NoError(t, err)

		before := encodeCalls.Load()
		opCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		_, err = ix.FillWithArtifacts(opCtx, key, store, recipe, client.EncodeFunc(), 8, nil, nil)
		require.NoError(t, err)
		assert.Equal(t, before, encodeCalls.Load(), "retained artifact must be reused without invoking encoder")

		backlog, err := ix.Backlog(ctx, key)
		require.NoError(t, err)
		assert.Zero(t, backlog)
	})
}
