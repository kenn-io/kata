package vector_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kitvec "go.kenn.io/kit/vector"

	"go.kenn.io/kata/internal/daemon/search"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/embedding"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/testenv/pgenv"
	"go.kenn.io/kata/internal/vector"
)

func TestPostgresPgvectorIndexesAndRanksSemanticIssue(t *testing.T) {
	if testing.Short() {
		t.Skip("requires pgvector testcontainer")
	}
	ctx := t.Context()
	dsn, cleanup := pgenv.NewPostgresWithPgvectorContainer(t, ctx)
	t.Cleanup(cleanup)
	store, err := pgstore.Open(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	target, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "coordinate mutations", Body: "serialize concurrent writers", Author: "operator",
	})
	require.NoError(t, err)
	_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "refresh dashboard", Body: "update colors and typography", Author: "operator",
	})
	require.NoError(t, err)

	idx, err := vector.OpenPostgres(ctx, store.DB)
	require.NoError(t, err)
	embedder := mappedEmbedder(t, func(input string) []float32 {
		if input == "database contention" || strings.Contains(input, "serialize concurrent writers") {
			return []float32{1, 0}
		}
		return []float32{0, 1}
	})
	reconcileCtx, cancel := context.WithCancel(ctx)
	reconciler := search.NewReconciler(store, idx, embedder, search.ReconcilerConfig{
		BatchSize: 64, SweepEvery: time.Hour,
	})
	done := make(chan error, 1)
	go func() { done <- reconciler.Run(reconcileCtx) }()
	//nolint:kennlint // sleeptest: the worker reports progress only through its health and the database, over real I/O.
	require.Eventually(t, func() bool {
		health := reconciler.Health()
		return health.LastSuccessAt != nil && health.Backlog == 0 && health.Embedded == 2
	}, 5*time.Second, 10*time.Millisecond, "PostgreSQL reconciler did not finish pgvector backfill")
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		require.FailNow(t, "PostgreSQL reconciler did not stop")
	}
	key := embedder.Generation().Fingerprint()

	queryVectors, err := embedder.EncodeFunc()(ctx, []string{"database contention"})
	require.NoError(t, err)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	for _, limit := range []int{0, -1} {
		emptyHits, err := idx.Query(canceled, key, queryVectors[0], limit)
		require.NoError(t, err)
		require.Empty(t, emptyHits)
	}
	hits, err := idx.Query(ctx, key, queryVectors[0], 2)
	require.NoError(t, err)
	rolledUp, err := kitvec.RollupByDocument(hits)
	require.NoError(t, err)
	require.NotEmpty(t, rolledUp)
	assert.Equal(t, target.UID, rolledUp[0].Doc)
	assert.Greater(t, rolledUp[0].Score, float32(0.99))
}

func TestPostgresSemanticSearchReportsUnavailableWithoutPgvector(t *testing.T) {
	if testing.Short() {
		t.Skip("requires postgres testcontainer")
	}
	ctx := t.Context()
	dsn, cleanup := pgenv.NewPlainPostgresContainer(t, ctx)
	t.Cleanup(cleanup)
	store, err := pgstore.Open(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	idx, err := vector.OpenPostgres(ctx, store.DB)
	assert.Nil(t, idx)
	require.ErrorContains(t, err, "pgvector is not installed; semantic search is unavailable")
}

func TestPostgresPgvectorHalfvecDimensions(t *testing.T) {
	if testing.Short() {
		t.Skip("requires pgvector testcontainer")
	}
	ctx := t.Context()
	_, idx := openVectorBackend(t, "postgres")
	for _, dims := range []int{4096, 16_000} {
		gen := kitvec.Generation{Model: "example", Dimensions: dims}
		assert.True(t, idx.ArtifactDimensionsSupported(dims), "dimensions %d", dims)
		assert.NoError(t, idx.EnsureBuilding(ctx, gen.Fingerprint(), gen))
	}
	assert.False(t, idx.ArtifactDimensionsSupported(16_001))
	err := idx.EnsureBuilding(ctx, "oversized", kitvec.Generation{Model: "example", Dimensions: 16_001})
	require.ErrorContains(t, err, "16000")
}

func TestPostgresReconcilersElectOneLeaderPerSchema(t *testing.T) {
	if testing.Short() {
		t.Skip("requires pgvector testcontainer")
	}
	ctx := t.Context()
	dsn, cleanup := pgenv.NewPostgresWithPgvectorContainer(t, ctx)
	t.Cleanup(cleanup)
	store, err := pgstore.Open(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	project, err := store.CreateProject(ctx, "reconciler-leadership")
	require.NoError(t, err)
	_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "serialize embedding work", Author: "operator",
	})
	require.NoError(t, err)

	firstIndex, err := vector.OpenPostgres(ctx, store.DB)
	require.NoError(t, err)
	secondIndex, err := vector.OpenPostgres(ctx, store.DB)
	require.NoError(t, err)
	var firstCalls, secondCalls atomic.Int64
	firstEmbedder := countedEmbedder(t, "leader-model", &firstCalls)
	secondEmbedder := countedEmbedder(t, "standby-model", &secondCalls)
	first := search.NewReconciler(store, firstIndex, firstEmbedder, search.ReconcilerConfig{
		BatchSize: 64, SweepEvery: time.Hour,
	})
	second := search.NewReconciler(store, secondIndex, secondEmbedder, search.ReconcilerConfig{
		BatchSize: 64, SweepEvery: time.Hour,
	})

	firstCtx, cancelFirst := context.WithCancel(ctx)
	firstDone := make(chan error, 1)
	go func() { firstDone <- first.Run(firstCtx) }()
	//nolint:kennlint // sleeptest: the worker reports progress only through its health and the database, over real I/O.
	require.Eventually(t, func() bool {
		return first.Health().LastSuccessAt != nil && firstCalls.Load() > 0
	}, 5*time.Second, 10*time.Millisecond)

	secondCtx, cancelSecond := context.WithCancel(ctx)
	secondDone := make(chan error, 1)
	go func() { secondDone <- second.Run(secondCtx) }()
	//nolint:kennlint // sleeptest: absence window; the standby must not embed, so nothing can signal.
	assert.Never(t, func() bool { return secondCalls.Load() != 0 },
		300*time.Millisecond, 10*time.Millisecond, "standby reconciler submitted embedding work")

	cancelFirst()
	select {
	case err := <-firstDone:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		require.FailNow(t, "leader reconciler did not stop")
	}
	//nolint:kennlint // sleeptest: the worker reports progress only through its health and the database, over real I/O.
	require.Eventually(t, func() bool {
		return second.Health().LastSuccessAt != nil && secondCalls.Load() > 0
	}, 5*time.Second, 10*time.Millisecond, "standby did not take over after leader stopped")
	cancelSecond()
	select {
	case err := <-secondDone:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		require.FailNow(t, "successor reconciler did not stop")
	}
}

func countedEmbedder(t *testing.T, model string, calls *atomic.Int64) *embedding.Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var request struct {
			Input []string `json:"input"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&request))
		data := make([]map[string]any, len(request.Input))
		for i := range request.Input {
			data[i] = map[string]any{"embedding": []float32{1, 0}}
		}
		require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"data": data}))
	}))
	t.Cleanup(server.Close)
	client, err := embedding.New(embedding.Config{BaseURL: server.URL, Model: model, Dims: 2})
	require.NoError(t, err)
	return client
}

func mappedEmbedder(t *testing.T, vectorFor func(string) []float32) *embedding.Client {
	t.Helper()
	server := testenv.NewEmbeddingServer(t, vectorFor)
	client, err := embedding.New(embedding.Config{BaseURL: server.URL, Model: "pgvector-e2e", Dims: 2})
	require.NoError(t, err)
	return client
}
