package pgstore_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/db/pgstore/pgstoretest"
)

func syncRetriesData(t *testing.T, failures int) []byte {
	t.Helper()
	data, err := api.EncodeSyncRetries(map[int64]api.FederationSyncRetry{
		1: {Reason: "refused", HTTPStatus: 403, Failures: failures, NextAttemptAt: time.Date(2026, 1, 1, 0, 15, 0, 0, time.UTC)},
	})
	require.NoError(t, err)
	return data
}

func TestFederationSyncRetriesFollowTheRunnerLock(t *testing.T) {
	if testing.Short() {
		t.Skip("requires postgres testcontainer")
	}
	pgstore.ParallelTestSlot(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	dsn, cleanup := pgstoretest.NewDatabase(t, ctx)
	t.Cleanup(cleanup)
	leader := openPollWakeStore(t, ctx, dsn, pgstore.DefaultSchema)
	follower := openPollWakeStore(t, ctx, dsn, pgstore.DefaultSchema)
	read := func(store *pgstore.Store) []byte {
		data, err := store.FederationSyncRetries(ctx)
		require.NoError(t, err)
		return data
	}
	require.Error(t, leader.SaveFederationSyncRetries(ctx, syncRetriesData(t, 1)), "only the lock holder saves")

	release, _, err := leader.AcquireFederationRunnerLease(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = release() })
	require.NoError(t, leader.SaveFederationSyncRetries(ctx, syncRetriesData(t, 1)))
	require.NoError(t, leader.SaveFederationSyncRetries(ctx, syncRetriesData(t, 2)))
	data := read(follower)
	holds, err := api.DecodeSyncRetries(data)
	require.NoError(t, err)
	assert.Equal(t, 2, holds[1].Failures)
	assert.Nil(t, read(leader), "the leader reports its own holds in memory")
	for meta, err := range leader.ExportMeta(ctx) {
		require.NoError(t, err)
		assert.NotEqual(t, "federation_sync_retries", meta.Key)
		assert.NotEqual(t, "federation_runner_lease", meta.Key)
	}

	require.NoError(t, release())
	assert.Nil(t, read(follower), "no runner, no hint, though the row is stored")
	var rows int
	require.NoError(t, follower.QueryRowContext(ctx, `SELECT count(*) FROM meta WHERE key='federation_sync_retries'`).Scan(&rows))
	assert.Equal(t, 1, rows)

	// A successor that never writes hides the old leader's row.
	successor, _, err := follower.AcquireFederationRunnerLease(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = successor() })
	other := openPollWakeStore(t, ctx, dsn, pgstore.DefaultSchema)
	assert.Nil(t, read(other))
	require.NoError(t, follower.SaveFederationSyncRetries(ctx, syncRetriesData(t, 3)))
	holds, err = api.DecodeSyncRetries(read(other))
	require.NoError(t, err)
	assert.Equal(t, 3, holds[1].Failures)
	require.Error(t, leader.SaveFederationSyncRetries(ctx, syncRetriesData(t, 9)), "the old leader no longer holds the lock")

	// A row this reader cannot parse is ignored even under a live lock holder.
	_, err = follower.ExecContext(ctx, `UPDATE meta SET value='not json' WHERE key='federation_sync_retries'`)
	require.NoError(t, err)
	assert.Nil(t, read(other))
}
