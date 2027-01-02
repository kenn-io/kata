package storetest

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/search"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/testenv/pgenv"
	"go.kenn.io/kata/internal/vector"
)

func TestPostgresReconcilerReacquiresLeaseAfterSessionLoss(t *testing.T) {
	if testing.Short() {
		t.Skip("requires pgvector testcontainer")
	}
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	dsn, cleanup := pgenv.NewPostgresWithPgvectorContainer(t, ctx)
	t.Cleanup(cleanup)
	store, err := pgstore.Open(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	project, err := store.CreateProject(ctx, "lease-recovery")
	require.NoError(t, err)
	_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "first",
		Body:      "first body",
		Author:    "tester",
	})
	require.NoError(t, err)

	index, err := vector.OpenPostgres(ctx, store.DB)
	require.NoError(t, err)
	embedder := daemontest.LeaseRecoveryEmbedder{}
	reconciler := search.NewReconciler(store, index, embedder, search.ReconcilerConfig{
		BatchSize:  64,
		SweepEvery: time.Hour,
		MinBackoff: 50 * time.Millisecond,
		MaxBackoff: 2 * time.Second,
	})
	done := make(chan error, 1)
	go func() { done <- reconciler.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case runErr := <-done:
			assert.ErrorIs(t, runErr, context.Canceled)
		case <-time.After(5 * time.Second):
			t.Error("reconciler did not stop after cancellation")
		}
	})

	var currentPID int
	//nolint:kennlint // sleeptest: the lease and the mirror are visible only in PostgreSQL, over real I/O.
	require.Eventually(t, func() bool {
		return store.QueryRowContext(ctx, `
			SELECT pid FROM pg_catalog.pg_locks
			WHERE `+vector.ReconcilerLockPredicateSQL+`
			LIMIT 1`).Scan(&currentPID) == nil
	}, 5*time.Second, 10*time.Millisecond, "reconciler did not acquire its initial lease")
	//nolint:kennlint // sleeptest: the lease and the mirror are visible only in PostgreSQL, over real I/O.
	require.Eventually(t, func() bool {
		var mirrored int
		return store.QueryRowContext(ctx, `SELECT count(*) FROM issue_vector_mirror`).Scan(&mirrored) == nil && mirrored == 1
	}, 5*time.Second, 10*time.Millisecond, "initial vector reconciliation did not complete")

	for cycle := 1; cycle <= 5; cycle++ {
		previousPID := currentPID
		var terminated bool
		require.NoError(t, store.QueryRowContext(ctx,
			`SELECT pg_terminate_backend($1)`, previousPID).Scan(&terminated))
		require.True(t, terminated)
		_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: project.ID,
			Title:     fmt.Sprintf("cycle %d", cycle),
			Body:      "recovery body",
			Author:    "tester",
		})
		require.NoError(t, err)
		reconciler.Wake()

		//nolint:kennlint // sleeptest: the lease and the mirror are visible only in PostgreSQL, over real I/O.
		require.Eventually(t, func() bool {
			err := store.QueryRowContext(ctx, `
				SELECT pid FROM pg_catalog.pg_locks
				WHERE `+vector.ReconcilerLockPredicateSQL+`
				LIMIT 1`).Scan(&currentPID)
			return err == nil && currentPID != previousPID
		}, 5*time.Second, 10*time.Millisecond, "cycle %d did not reacquire leadership", cycle)
		//nolint:kennlint // sleeptest: the lease and the mirror are visible only in PostgreSQL, over real I/O.
		require.Eventually(t, func() bool {
			var mirrored int
			return store.QueryRowContext(ctx, `SELECT count(*) FROM issue_vector_mirror`).Scan(&mirrored) == nil && mirrored == cycle+1
		}, 5*time.Second, 10*time.Millisecond, "cycle %d did not reconcile after reacquiring leadership", cycle)
	}
}
