package pgstore_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/db/pgstore/pgstoretest"
)

type retryFenceDB struct {
	ctx context.Context
	dsn string
}

func newRetryFenceDB(t *testing.T) retryFenceDB {
	t.Helper()
	if testing.Short() {
		t.Skip("requires postgres testcontainer")
	}
	pgstore.ParallelTestSlot(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	t.Cleanup(cancel)
	dsn, cleanup := pgstoretest.NewDatabase(t, ctx)
	t.Cleanup(cleanup)
	return retryFenceDB{ctx: ctx, dsn: dsn}
}

func (d retryFenceDB) open(t *testing.T) *pgstore.Store {
	t.Helper()
	return openPollWakeStore(t, d.ctx, d.dsn, pgstore.DefaultSchema)
}

// savedFailures returns the failure count of project 1's saved hold, or 0 when
// the row is absent.
//
//nolint:revive // t is the canonical first arg for testing helpers
func savedFailures(t *testing.T, ctx context.Context, store *pgstore.Store) int {
	t.Helper()
	var value string
	err := store.QueryRowContext(ctx, `SELECT value FROM meta WHERE key='federation_sync_retries'`).Scan(&value)
	if err == sql.ErrNoRows {
		return 0
	}
	require.NoError(t, err)
	holds, err := api.DecodeSyncRetries([]byte(value))
	require.NoError(t, err)
	return holds[1].Failures
}

// waitForBlockedQuery waits until a backend is waiting on a lock in a statement
// that contains fragment.
//
//nolint:revive // t is the canonical first arg for testing helpers
func waitForBlockedQuery(t *testing.T, ctx context.Context, store *pgstore.Store, fragment string) {
	t.Helper()
	//nolint:kennlint // sleeptest: wait for PostgreSQL to report the backend waiting on a row lock.
	require.Eventually(t, func() bool {
		var blocked bool
		err := store.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE wait_event_type = 'Lock' AND query LIKE '%' || $1 || '%' AND query NOT LIKE '%pg_stat_activity%')`, fragment).Scan(&blocked)
		return err == nil && blocked
	}, 10*time.Second, 10*time.Millisecond)
}

//nolint:revive // t is the canonical first arg for testing helpers
func runnerLockHolders(t *testing.T, ctx context.Context, store *pgstore.Store) int {
	t.Helper()
	var holders int
	require.NoError(t, store.QueryRowContext(ctx, `SELECT count(*) FROM pg_catalog.pg_locks
		WHERE locktype = 'advisory' AND granted
		  AND database = (SELECT oid FROM pg_catalog.pg_database WHERE datname = pg_catalog.current_database())`).Scan(&holders))
	return holders
}

func TestFederationSyncRetriesLateSaveAfterHandoverWritesNothing(t *testing.T) {
	db := newRetryFenceDB(t)
	former, successor, reader := db.open(t), db.open(t), db.open(t)
	release, _, err := former.AcquireFederationRunnerLease(db.ctx)
	require.NoError(t, err)
	token, pid := pgstore.FederationLeaseForTest(former)
	require.NoError(t, release())
	releaseSuccessor, _, err := successor.AcquireFederationRunnerLease(db.ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = releaseSuccessor() })
	require.NoError(t, successor.SaveFederationSyncRetries(db.ctx, syncRetriesData(t, 1)))

	require.NoError(t, pgstore.SaveFederationSyncRetriesAsForTest(db.ctx, former, token, pid, syncRetriesData(t, 9)))
	require.NoError(t, pgstore.SaveFederationSyncRetriesAsForTest(db.ctx, former, token, pid, nil))
	assert.Equal(t, 1, savedFailures(t, db.ctx, reader), "the former leader's late saves leave the successor's row")
}

// A save whose statement saw its own token waits behind the successor's token
// update, then checks the row again once that update commits.
func TestFederationSyncRetriesSaveRechecksTokenAfterWaiting(t *testing.T) {
	for _, tc := range []struct {
		name   string
		commit bool
		want   int
	}{
		{"token replaced", true, 0},
		{"token unchanged", false, 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := newRetryFenceDB(t)
			leader, other := db.open(t), db.open(t)
			release, _, err := leader.AcquireFederationRunnerLease(db.ctx)
			require.NoError(t, err)
			t.Cleanup(func() { _ = release() })
			token, pid := pgstore.FederationLeaseForTest(leader)

			tx, err := other.BeginTx(db.ctx, nil)
			require.NoError(t, err)
			t.Cleanup(func() { _ = tx.Rollback() })
			_, err = tx.ExecContext(db.ctx, `UPDATE meta SET value='successor' WHERE key='federation_runner_lease'`)
			require.NoError(t, err)

			saved := make(chan error, 1)
			go func() {
				saved <- pgstore.SaveFederationSyncRetriesAsForTest(db.ctx, leader, token, pid, syncRetriesData(t, 7))
			}()
			waitForBlockedQuery(t, db.ctx, other, "FOR SHARE")
			if tc.commit {
				require.NoError(t, tx.Commit())
			} else {
				require.NoError(t, tx.Rollback())
			}
			require.NoError(t, <-saved)
			assert.Equal(t, tc.want, savedFailures(t, db.ctx, other))
		})
	}
}

// A save in flight when the leader hands over finishes before the successor's
// token write, so the successor's save is the last write.
func TestFederationSyncRetriesSaveInFlightAcrossHandover(t *testing.T) {
	db := newRetryFenceDB(t)
	former, successor, other := db.open(t), db.open(t), db.open(t)
	release, _, err := former.AcquireFederationRunnerLease(db.ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = release() })
	require.NoError(t, former.SaveFederationSyncRetries(db.ctx, syncRetriesData(t, 1)))
	token, pid := pgstore.FederationLeaseForTest(former)

	tx, err := other.BeginTx(db.ctx, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback() })
	_, err = tx.ExecContext(db.ctx, `SELECT 1 FROM meta WHERE key='federation_sync_retries' FOR UPDATE`)
	require.NoError(t, err)
	saved := make(chan error, 1)
	go func() {
		saved <- pgstore.SaveFederationSyncRetriesAsForTest(db.ctx, former, token, pid, syncRetriesData(t, 2))
	}()
	waitForBlockedQuery(t, db.ctx, other, "ON CONFLICT(key) DO UPDATE SET value=excluded.value")
	require.NoError(t, release())

	acquired := make(chan error, 1)
	var releaseSuccessor func() error
	go func() {
		var acquireErr error
		releaseSuccessor, _, acquireErr = successor.AcquireFederationRunnerLease(db.ctx)
		acquired <- acquireErr
	}()
	waitForBlockedQuery(t, db.ctx, other, "RETURNING pg_catalog.pg_backend_pid()")
	select {
	case <-acquired:
		t.Fatal("the successor finished acquiring while the former leader's save was in flight")
	default:
	}

	require.NoError(t, tx.Rollback())
	require.NoError(t, <-saved)
	require.NoError(t, <-acquired)
	t.Cleanup(func() { _ = releaseSuccessor() })
	require.NoError(t, successor.SaveFederationSyncRetries(db.ctx, syncRetriesData(t, 3)))
	assert.Equal(t, 3, savedFailures(t, db.ctx, other))
}

// A token write that fails after the lock is won must not return the session,
// and the lock with it, to the pool. A trigger fails the write on a healthy
// connection, as a statement timeout behind an old save does.
func TestFederationRunnerLeaseFailedTokenWriteFreesLock(t *testing.T) {
	db := newRetryFenceDB(t)
	failing, second, other := db.open(t), db.open(t), db.open(t)
	_, err := other.ExecContext(db.ctx, `
		CREATE FUNCTION refuse_lease_token() RETURNS trigger LANGUAGE plpgsql
		AS $$ BEGIN RAISE EXCEPTION 'token write refused'; END $$;
		CREATE TRIGGER refuse_lease_token BEFORE INSERT OR UPDATE ON meta
		FOR EACH ROW WHEN (NEW.key = 'federation_runner_lease') EXECUTE FUNCTION refuse_lease_token()`)
	require.NoError(t, err)

	_, _, err = failing.AcquireFederationRunnerLease(db.ctx)
	require.ErrorContains(t, err, "write postgres federation runner lease token")
	//nolint:kennlint // sleeptest: PostgreSQL releases session locks after processing the disconnect.
	require.Eventually(t, func() bool { return runnerLockHolders(t, db.ctx, other) == 0 },
		10*time.Second, 10*time.Millisecond, "a failed token write left the runner lock held")
	_, err = other.ExecContext(db.ctx, `DROP TRIGGER refuse_lease_token ON meta`)
	require.NoError(t, err)
	release, _, err := second.AcquireFederationRunnerLease(db.ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = release() })
}

// A lease that cannot be published must free the lock it just won.
func TestFederationRunnerLeaseFailedPublishFreesLock(t *testing.T) {
	db := newRetryFenceDB(t)
	store, other := db.open(t), db.open(t)
	release, _, err := store.AcquireFederationRunnerLease(db.ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = release() })
	_, pid := pgstore.FederationLeaseForTest(store)
	var terminated bool
	require.NoError(t, other.QueryRowContext(db.ctx, `SELECT pg_catalog.pg_terminate_backend($1, 5000)`, pid).Scan(&terminated))
	require.True(t, terminated)

	_, _, err = store.AcquireFederationRunnerLease(db.ctx)
	require.ErrorContains(t, err, "already held by this store")
	//nolint:kennlint // sleeptest: PostgreSQL releases session locks after processing the disconnect.
	require.Eventually(t, func() bool { return runnerLockHolders(t, db.ctx, other) == 0 },
		10*time.Second, 10*time.Millisecond, "a failed publish left the runner lock held")
}
