package pgstore_test

import (
	"context"
	"encoding/json/v2"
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
	data, err := json.Marshal(map[int64]api.FederationSyncRetry{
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
	read := func(store *pgstore.Store) map[int64]api.FederationSyncRetry {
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
	holds := read(follower)
	assert.Equal(t, 2, holds[1].Failures)
	assert.Nil(t, read(leader), "the leader reports its own holds in memory")
	for meta, err := range leader.ExportMeta(ctx) {
		require.NoError(t, err)
		assert.NotContains(t, meta.Key, "federation_sync_retries.")
	}

	require.NoError(t, release())
	assert.Nil(t, read(follower), "no runner, no hint, though the row is stored")
	var oldKey string
	require.NoError(t, follower.QueryRowContext(ctx, `SELECT key FROM meta WHERE starts_with(key, 'federation_sync_retries.')`).Scan(&oldKey))

	// A successor that never writes hides the old leader's row.
	successor, _, err := follower.AcquireFederationRunnerLease(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = successor() })
	other := openPollWakeStore(t, ctx, dsn, pgstore.DefaultSchema)
	assert.Nil(t, read(other))
	require.NoError(t, follower.SaveFederationSyncRetries(ctx, syncRetriesData(t, 3)))
	holds = read(other)
	assert.Equal(t, 3, holds[1].Failures)
	// The old leader's save in flight at release lands under its own key.
	_, err = leader.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES($1,$2)`, oldKey, string(syncRetriesData(t, 9)))
	require.NoError(t, err)
	holds = read(other)
	assert.Equal(t, 3, holds[1].Failures)
	require.Error(t, leader.SaveFederationSyncRetries(ctx, syncRetriesData(t, 9)), "the old leader no longer holds the lock")

	// Older readers retain known fields when a newer leader adds a field.
	require.NoError(t, follower.SaveFederationSyncRetries(ctx, []byte(`{"1":{"reason":"refused","failures":4,"future_field":"value"}}`)))
	assert.Equal(t, 4, read(other)[1].Failures)

	// A row this reader cannot parse is ignored even under a live lock holder.
	_, err = follower.ExecContext(ctx, `UPDATE meta SET value='not json' WHERE starts_with(key, 'federation_sync_retries.')`)
	require.NoError(t, err)
	assert.Nil(t, read(other))
}

func TestFederationSyncRetriesWaitForCleanup(t *testing.T) {
	if testing.Short() {
		t.Skip("requires postgres testcontainer")
	}
	pgstore.ParallelTestSlot(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	dsn, cleanup := pgstoretest.NewDatabase(t, ctx)
	t.Cleanup(cleanup)
	store := openPollWakeStore(t, ctx, dsn, pgstore.DefaultSchema)
	reader := openPollWakeStore(t, ctx, dsn, pgstore.DefaultSchema)
	conn, err := store.Conn(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	var pid int64
	require.NoError(t, conn.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&pid))
	_, err = store.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES('federation_sync_retries.' || $1::bigint::text,$2)`, pid, string(syncRetriesData(t, 1)))
	require.NoError(t, err)
	tx, err := conn.BeginTx(ctx, nil)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, `SELECT pg_advisory_lock(hashtext(current_database()), hashtext($1))`, "kata:federation:runner:"+pgstore.DefaultSchema)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, `DELETE FROM meta WHERE starts_with(key, 'federation_sync_retries.')`)
	require.NoError(t, err)
	data, err := reader.FederationSyncRetries(ctx)
	require.NoError(t, err)
	assert.Nil(t, data)
	require.NoError(t, tx.Commit())
	_, err = conn.ExecContext(ctx, `SELECT pg_advisory_lock(hashtext(current_database()), hashtext($1))`, "kata:federation:runner-ready:"+pgstore.DefaultSchema)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = conn.ExecContext(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock_all()`) })
	_, err = store.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES('federation_sync_retries.' || $1::bigint::text,$2)`, pid, string(syncRetriesData(t, 2)))
	require.NoError(t, err)
	data, err = reader.FederationSyncRetries(ctx)
	require.NoError(t, err)
	assert.Equal(t, 2, data[1].Failures)
}

func TestFederationSyncRetriesCleanupOnEveryAcquire(t *testing.T) {
	if testing.Short() {
		t.Skip("requires postgres testcontainer")
	}
	pgstore.ParallelTestSlot(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	dsn, cleanup := pgstoretest.NewDatabase(t, ctx)
	t.Cleanup(cleanup)
	store := openPollWakeStore(t, ctx, dsn, pgstore.DefaultSchema)
	store.SetMaxOpenConns(1)
	for range 2 {
		_, err := store.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES ('federation_sync_retries.' || pg_backend_pid()::text, 'old'), ('federation_sync_retries.1', 'old') ON CONFLICT(key) DO UPDATE SET value=excluded.value`)
		require.NoError(t, err)
		release, _, err := store.AcquireFederationRunnerLease(ctx)
		require.NoError(t, err)
		require.NoError(t, release())
		var rows int
		require.NoError(t, store.QueryRowContext(ctx, `SELECT count(*) FROM meta WHERE starts_with(key, 'federation_sync_retries.')`).Scan(&rows))
		assert.Zero(t, rows)
	}
}
