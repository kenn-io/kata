package sqlitestore

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// openStatementCacheTx returns a transaction, which keeps every statement on
// one connection and so on one cache.
func openStatementCacheTx(t *testing.T) *sql.Tx {
	t.Helper()
	store, err := Open(t.Context(), filepath.Join(t.TempDir(), "cache.db"))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, store.Close()) })
	tx, err := store.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback() })
	_, err = tx.ExecContext(t.Context(), `CREATE TABLE numbers (n INTEGER PRIMARY KEY)`)
	require.NoError(t, err)
	for n := range 3 {
		_, err = tx.ExecContext(t.Context(), `INSERT INTO numbers (n) VALUES (?)`, n)
		require.NoError(t, err)
	}
	return tx
}

func TestStatementCacheKeepsNestedReadsOfOneQueryApart(t *testing.T) {
	t.Parallel()
	tx := openStatementCacheTx(t)
	const query = `SELECT n FROM numbers WHERE n >= ? ORDER BY n`
	read := func(from int, each func(int)) {
		rows, err := tx.QueryContext(t.Context(), query, from)
		require.NoError(t, err)
		defer func() { require.NoError(t, rows.Close()) }()
		for rows.Next() {
			var n int
			require.NoError(t, rows.Scan(&n))
			each(n)
		}
		require.NoError(t, rows.Err())
	}
	for range 2 { // The second pass starts with an idle compiled statement.
		var got []string
		read(0, func(outer int) {
			read(outer, func(inner int) { got = append(got, fmt.Sprint(outer, inner)) })
		})
		assert.Equal(t, []string{"0 0", "0 1", "0 2", "1 1", "1 2", "2 2"}, got)
	}
}

func TestStatementCacheStartsOverAfterAnUnfinishedRead(t *testing.T) {
	t.Parallel()
	tx := openStatementCacheTx(t)
	for range 3 {
		rows, err := tx.QueryContext(t.Context(), `SELECT n FROM numbers ORDER BY n`)
		require.NoError(t, err)
		require.True(t, rows.Next())
		var n int
		require.NoError(t, rows.Scan(&n))
		assert.Zero(t, n)
		require.NoError(t, rows.Close())
	}
}

func TestStatementCacheSurvivesFailuresAndSchemaChanges(t *testing.T) {
	t.Parallel()
	tx := openStatementCacheTx(t)
	insert := func(n int) error {
		_, err := tx.ExecContext(t.Context(), `INSERT INTO numbers (n) VALUES (?)`, n)
		return err
	}
	require.ErrorContains(t, insert(0), "UNIQUE constraint failed")
	require.NoError(t, insert(3))

	columns := func() int {
		rows, err := tx.QueryContext(t.Context(), `SELECT * FROM numbers`)
		require.NoError(t, err)
		defer func() { require.NoError(t, rows.Close()) }()
		names, err := rows.Columns()
		require.NoError(t, err)
		require.True(t, rows.Next())
		dest := make([]any, len(names))
		for i := range dest {
			dest[i] = new(any)
		}
		require.NoError(t, rows.Scan(dest...))
		return len(names)
	}
	require.Equal(t, 1, columns())
	_, err := tx.ExecContext(t.Context(), `ALTER TABLE numbers ADD COLUMN label TEXT`)
	require.NoError(t, err)
	assert.Equal(t, 2, columns(), "a cached SELECT * must see the new column")
}

func TestStatementCacheIsBounded(t *testing.T) {
	t.Parallel()
	inner, err := registeredSQLiteDriver()
	require.NoError(t, err)
	opened, err := queuedConnector{dsn: "file::memory:", driver: inner, queue: newWriteQueue()}.Connect(t.Context())
	require.NoError(t, err)
	conn := opened.(*queuedConn)
	t.Cleanup(func() { assert.NoError(t, conn.Close()) })
	for n := range statementCacheSize + 20 {
		_, err := conn.ExecContext(t.Context(), fmt.Sprintf(`SELECT %d`, n), nil)
		require.NoError(t, err)
	}
	assert.Len(t, conn.stmts.idle, statementCacheSize)
	assert.Len(t, conn.stmts.order, statementCacheSize)
	assert.NotContains(t, conn.stmts.idle, `SELECT 0`)
}

// prepareCounter counts how often SQL is compiled on a real connection.
type prepareCounter struct {
	sqliteConn
	prepared int
}

func (c *prepareCounter) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	c.prepared++
	return c.sqliteConn.PrepareContext(ctx, query)
}

func TestStatementCacheCompilesRepeatedSQLOnce(t *testing.T) {
	t.Parallel()
	inner, err := registeredSQLiteDriver()
	require.NoError(t, err)
	opened, err := inner.Open("file::memory:")
	require.NoError(t, err)
	counter := &prepareCounter{sqliteConn: opened.(sqliteConn)}
	conn := &queuedConn{inner: counter, queue: newWriteQueue()}
	t.Cleanup(func() { assert.NoError(t, conn.Close()) })
	_, err = conn.ExecContext(t.Context(), `CREATE TABLE numbers (n INTEGER PRIMARY KEY)`, nil)
	require.NoError(t, err)

	value := func(n int64) []driver.NamedValue { return []driver.NamedValue{{Ordinal: 1, Value: n}} }
	for n := range int64(3) {
		_, err := conn.ExecContext(t.Context(), `INSERT INTO numbers (n) VALUES (?)`, value(n))
		require.NoError(t, err)
	}
	assert.Equal(t, 1, counter.prepared, "three inserts share one statement")

	open := func(n int64) driver.Rows {
		rows, err := conn.QueryContext(t.Context(), `SELECT n FROM numbers WHERE n = ?`, value(n))
		require.NoError(t, err)
		row := make([]driver.Value, 1)
		require.NoError(t, rows.Next(row))
		require.Equal(t, n, row[0])
		return rows
	}
	counter.prepared = 0
	require.NoError(t, open(0).Close())
	first := open(1)
	assert.Equal(t, 1, counter.prepared, "a finished read leaves its statement for the next one")
	second := open(2)
	assert.Equal(t, 2, counter.prepared, "a read in progress keeps its statement")
	require.NoError(t, second.Close())
	require.NoError(t, first.Close())
}
