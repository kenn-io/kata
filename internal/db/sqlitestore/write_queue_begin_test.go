package sqlitestore

import (
	"context"
	"database/sql/driver"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// cancelAfterBeginConn forces the driver's cancellation race: BEGIN takes
// effect, but ExecContext reports cancellation before returning to the caller.
type cancelAfterBeginConn struct {
	sqliteConn
	cancel context.CancelFunc
}

func (c *cancelAfterBeginConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	result, err := c.sqliteConn.ExecContext(ctx, query, args)
	if err == nil && query == "BEGIN IMMEDIATE" && c.cancel != nil {
		c.cancel()
		c.cancel = nil
		return nil, ctx.Err()
	}
	return result, err
}

func TestCanceledBeginLeavesConnectionReadyForNextTransaction(t *testing.T) {
	t.Parallel()
	drv, err := registeredSQLiteDriver()
	require.NoError(t, err)
	physical, err := drv.Open(filepath.Join(t.TempDir(), "scratch.db"))
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	conn := &queuedConn{
		inner: &cancelAfterBeginConn{sqliteConn: physical.(sqliteConn), cancel: cancel},
		queue: newWriteQueue(),
	}
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	_, err = conn.ExecContext(ctx, "BEGIN IMMEDIATE", nil)
	require.ErrorIs(t, err, context.Canceled)

	// A retained transaction would reject this BEGIN, even though the queue
	// already admitted another writer after the canceled call.
	_, err = conn.ExecContext(t.Context(), "BEGIN IMMEDIATE", nil)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), "ROLLBACK", nil)
	require.NoError(t, err)
}

func TestNestedBeginFailurePreservesExistingTransaction(t *testing.T) {
	t.Parallel()
	pool, err := openQueuedSQLite(filepath.Join(t.TempDir(), "scratch.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pool.Close()) })
	conn, err := pool.Conn(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	_, err = conn.ExecContext(t.Context(), "CREATE TABLE markers (value INTEGER)")
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), "BEGIN IMMEDIATE")
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), "INSERT INTO markers VALUES (1)")
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), "BEGIN IMMEDIATE")
	require.ErrorContains(t, err, "cannot start a transaction within a transaction")
	_, err = conn.ExecContext(t.Context(), "COMMIT")
	require.NoError(t, err)
	var value int
	require.NoError(t, conn.QueryRowContext(t.Context(), "SELECT value FROM markers").Scan(&value))
	require.Equal(t, 1, value)
}

func TestNestedBeginFailurePreservesOptimisticTransaction(t *testing.T) {
	t.Parallel()
	pool, err := openQueuedSQLite(filepath.Join(t.TempDir(), "scratch.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pool.Close()) })
	_, err = pool.ExecContext(t.Context(), "CREATE TABLE markers (value INTEGER)")
	require.NoError(t, err)
	// This transaction has begun, but joins the writer queue only at its
	// first write. A failed nested BEGIN must not roll it back either.
	tx, err := pool.BeginTx(withOptimisticWrite(t.Context()), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback() })
	_, err = tx.ExecContext(t.Context(), "BEGIN IMMEDIATE")
	require.ErrorContains(t, err, "cannot start a transaction within a transaction")
	_, err = tx.ExecContext(t.Context(), "INSERT INTO markers VALUES (1)")
	require.NoError(t, err)
	require.NoError(t, tx.Rollback())
	var count int
	require.NoError(t, pool.QueryRowContext(t.Context(), "SELECT count(*) FROM markers").Scan(&count))
	require.Zero(t, count, "the insert must still belong to the original transaction")
}
