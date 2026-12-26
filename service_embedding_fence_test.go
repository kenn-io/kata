package kata

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/testenv/pgenv"
	"go.kenn.io/kata/internal/vector"
	"go.kenn.io/kit/embedlocal"
)

func TestServiceRestoresLocalModelOnStandby(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	dsn, cleanup := pgenv.NewPostgresWithPgvectorContainer(t, t.Context())
	t.Cleanup(cleanup)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	installed := make(chan string, 1)
	service, err := newService(ctx, Config{
		DSN: dsn, Postgres: PostgresConfig{Schema: "kata", SchemaMode: PostgresSchemaBootstrap},
		Auth:       AuthConfig{TrustCallerAuthentication: true},
		Embeddings: EmbeddingsConfig{Local: true, Dims: 384},
	}, serviceDeps{
		localEmbeddingsInstall: func(ctx context.Context, opts embedlocal.InstallOptions) (embedlocal.Installation, error) {
			if yes, err := opts.Confirm(ctx, 200); err != nil || !yes {
				return embedlocal.Installation{}, errors.New("not approved")
			}
			installed <- opts.Model
			return embedlocal.Installation{}, nil
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, service.Close()) })
	leader, err := vector.OpenPostgres(ctx, service.store.(*pgstore.Store).DB)
	require.NoError(t, err)
	release, err := leader.AcquireReconcilerLease(ctx)
	require.NoError(t, err)
	defer func() { require.NoError(t, release()) }()
	done := make(chan error, 1)
	go func() { done <- service.RunSemanticIndex(ctx) }()
	select {
	case model := <-installed:
		require.Equal(t, embedlocal.Granite30MModel, model)
	case err := <-done:
		t.Fatalf("standby stopped: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("standby did not restore its local model")
	}
	cancel()
	require.NoError(t, <-done)
}

func TestServiceEmbeddingHonorsRevokedWorkerFence(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	dsn, cleanup := pgenv.NewPostgresWithPgvectorContainer(t, ctx)
	t.Cleanup(cleanup)
	revoked := atomic.Bool{}
	requests := make(chan string, 4)
	endpoint := testenv.NewEmbeddingServer(t, func(input string) []float32 {
		requests <- input
		return []float32{1, 0}
	})
	denied := errors.New("worker authority revoked")
	service, err := New(ctx, Config{
		DSN:      dsn,
		Postgres: PostgresConfig{Schema: "kata", SchemaMode: PostgresSchemaBootstrap},
		Access:   allowWorkerFenceAccess{},
		WorkerTransactionFence: func(context.Context, Transaction) error {
			if revoked.Load() {
				return denied
			}
			return nil
		},
		Embeddings: EmbeddingsConfig{BaseURL: endpoint.URL, Model: "test", Dims: 2, BatchSize: 1, TrustPrivateNetwork: true},
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, service.Close()) })
	project, err := service.store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	_, _, err = service.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "first issue", Author: "user-a"})
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- service.RunSemanticIndex(ctx) }()
	//nolint:kennlint // sleeptest: Postgres and the worker require real I/O.
	require.Eventually(t, func() bool { return service.embeddingReconciler.Health().LastSuccessAt != nil }, 5*time.Second, 10*time.Millisecond)
	require.Contains(t, <-requests, "first issue")
	revoked.Store(true)
	_, _, err = service.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "revoked issue", Author: "user-a"})
	require.NoError(t, err)
	service.embeddingReconciler.Wake()
	require.ErrorIs(t, <-done, denied)
	require.Empty(t, requests, "no issue text reaches the provider after revocation")
}
