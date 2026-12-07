package pgstore_test

import (
	"context"
	"testing"
	"time"

	"go.kenn.io/kata/internal/db/pgstore/pgstoretest"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db/pgstore"
)

func TestFederationProjectAdvisoryLockCoordinatesStores(t *testing.T) {
	pgstore.ParallelTestSlot(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	dsn, cleanup := pgstoretest.NewDatabase(t, ctx)
	t.Cleanup(cleanup)

	first, err := pgstore.Open(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, first.Close()) })
	second, err := pgstore.Open(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, second.Close()) })

	releaseShared, err := first.AcquireFederationProjectSharedLock(ctx, 42)
	require.NoError(t, err)
	exclusiveAcquired := make(chan func(), 1)
	go func() {
		release, lockErr := second.AcquireFederationProjectExclusiveLock(ctx, 42)
		if lockErr != nil {
			exclusiveAcquired <- nil
			return
		}
		exclusiveAcquired <- release
	}()

	select {
	case <-exclusiveAcquired:
		t.Fatal("exclusive project lock acquired while another store held a shared lock")
	case <-time.After(100 * time.Millisecond): //nolint:kennlint // deadlinetest: absence window; the shared lock holder keeps the exclusive lock from being granted
	}
	releaseShared()

	var releaseExclusive func()
	select {
	case releaseExclusive = <-exclusiveAcquired:
		require.NotNil(t, releaseExclusive)
	case <-ctx.Done():
		t.Fatal("exclusive project lock did not acquire after shared lock release")
	}

	sharedAcquired := make(chan func(), 1)
	go func() {
		release, lockErr := first.AcquireFederationProjectSharedLock(ctx, 42)
		if lockErr != nil {
			sharedAcquired <- nil
			return
		}
		sharedAcquired <- release
	}()
	select {
	case <-sharedAcquired:
		t.Fatal("shared project lock acquired while another store held an exclusive lock")
	case <-time.After(100 * time.Millisecond): //nolint:kennlint // deadlinetest: absence window; the exclusive lock holder keeps the shared lock from being granted
	}
	releaseExclusive()

	select {
	case release := <-sharedAcquired:
		require.NotNil(t, release)
		release()
	case <-ctx.Done():
		t.Fatal("shared project lock did not acquire after exclusive lock release")
	}
}

func TestFederationProjectTrySharedLock(t *testing.T) {
	pgstore.ParallelTestSlot(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	dsn, cleanup := pgstoretest.NewDatabase(t, ctx)
	t.Cleanup(cleanup)
	first, err := pgstore.Open(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, first.Close()) })
	second, err := pgstore.Open(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, second.Close()) })
	try, ok := any(second).(interface {
		TryAcquireFederationProjectSharedLock(context.Context, int64) (func(), bool, error)
	})
	require.True(t, ok, "interactive transport must support nonblocking backend coordination")
	release, err := first.AcquireFederationProjectExclusiveLock(ctx, 42)
	require.NoError(t, err)
	tryCtx, tryCancel := context.WithTimeout(ctx, time.Second)
	defer tryCancel()
	_, acquired, err := try.TryAcquireFederationProjectSharedLock(tryCtx, 42)
	require.NoError(t, err)
	require.False(t, acquired)
	require.NoError(t, tryCtx.Err(), "try-lock must return false without blocking on an exclusive lock")
	release()
	a, acquired, err := try.TryAcquireFederationProjectSharedLock(ctx, 42)
	require.NoError(t, err)
	require.True(t, acquired)
	defer a()
	b, acquired, err := try.TryAcquireFederationProjectSharedLock(ctx, 42)
	require.NoError(t, err)
	require.True(t, acquired)
	b()
	b()
}

func TestFederationProjectTrySharedLockReturnsBusyWhenPoolIsFull(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	dsn, cleanup := pgstoretest.NewDatabase(t, ctx)
	t.Cleanup(cleanup)
	store, err := pgstore.Open(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })

	// federationLockMaxOpenConns is 25. Hold every coordinator connection so
	// the try path cannot borrow one for pg_try_advisory_xact_lock_shared.
	const poolCapacity = 25
	releases := make([]func(), 0, poolCapacity)
	defer func() {
		for _, release := range releases {
			release()
		}
	}()
	for i := range poolCapacity {
		release, err := store.AcquireFederationProjectSharedLock(ctx, int64(1_000+i))
		require.NoError(t, err)
		releases = append(releases, release)
	}

	tryCtx, tryCancel := context.WithTimeout(ctx, time.Second)
	defer tryCancel()
	_, acquired, err := store.TryAcquireFederationProjectSharedLock(tryCtx, 2_000)
	require.NoError(t, err)
	require.False(t, acquired)
	require.NoError(t, tryCtx.Err(), "try-lock must return false immediately when pool is full")

	releases[0]()
	releases = releases[1:]
	release, acquired, err := store.TryAcquireFederationProjectSharedLock(ctx, 2_000)
	require.NoError(t, err)
	require.True(t, acquired)
	release()
}
