package sqlitestore

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

// openStatementCacheTx returns a transaction, which keeps every statement on
// one connection and so on one cache.
func openStatementCacheTx(t *testing.T, store *Store) *sql.Tx {
	t.Helper()
	tx, err := store.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback() })
	_, err = tx.ExecContext(t.Context(), `CREATE TABLE numbers (n INTEGER PRIMARY KEY)`)
	require.NoError(t, err)
	for n := range 2 {
		_, err = tx.ExecContext(t.Context(), `INSERT INTO numbers (n) VALUES (?)`, n)
		require.NoError(t, err)
	}
	return tx
}

func TestStatementCacheKeepsNestedReadsOfOneQueryApart(t *testing.T) {
	t.Parallel()
	tx := openStatementCacheTx(t, openUIStore(t))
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
		assert.Equal(t, []string{"0 0", "0 1", "1 1"}, got)
	}
}

func TestStatementCacheSurvivesFailures(t *testing.T) {
	t.Parallel()
	store, c := countedStore(t)
	tx := openStatementCacheTx(t, store)
	c.prepared = 0
	insert := func(n int) error {
		_, err := tx.ExecContext(t.Context(), `INSERT INTO numbers (n) VALUES (?)`, n)
		return err
	}
	require.ErrorContains(t, insert(0), "UNIQUE constraint failed")
	assert.Zero(t, c.prepared, "reuse the insert prepared during setup")
	require.NoError(t, insert(2))
	assert.Equal(t, 1, c.prepared, "prepare a fresh insert after failure")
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

func (c *prepareCounter) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	c.prepared++
	return c.sqliteConn.ExecContext(ctx, q, args)
}

func (c *prepareCounter) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	c.prepared++
	return c.sqliteConn.QueryContext(ctx, q, args)
}

func countedStore(t *testing.T) (*Store, *prepareCounter) {
	t.Helper()
	d := openUIStore(t)
	d.SetMaxOpenConns(1)
	conn, err := d.Conn(t.Context())
	require.NoError(t, err)
	defer func() { require.NoError(t, conn.Close()) }()
	counter := new(prepareCounter)
	require.NoError(t, conn.Raw(func(raw any) error {
		c := raw.(*queuedConn)
		counter.sqliteConn = c.inner
		c.inner = counter
		return nil
	}))
	return d, counter
}

func TestStatementCacheImportBatch(t *testing.T) {
	t.Parallel()
	count := func(n int) (int, int) {
		d, c := countedStore(t)
		p := createUIProject(t, d, "p")
		now := time.Now().UTC()
		items := make([]db.ImportItem, n)
		for i := range items {
			items[i] = db.ImportItem{ExternalID: fmt.Sprint(i), Title: "issue", Author: "alice", Status: "open", CreatedAt: now, UpdatedAt: now}
		}
		c.prepared = 0
		params := db.ImportBatchParams{ProjectID: p.ID, Source: "github:R_example", Actor: "github-sync", Items: items}
		res, _, err := d.ImportBatch(t.Context(), params)
		require.NoError(t, err)
		require.Equal(t, n, res.Created)
		created := c.prepared
		c.prepared = 0
		res, _, err = d.ImportBatch(t.Context(), params)
		require.NoError(t, err)
		require.Equal(t, n, res.Unchanged)
		return created, c.prepared
	}
	createdOne, unchangedOne := count(1)
	createdTwo, unchangedTwo := count(2)
	assert.Equal(t, createdOne, createdTwo, "first import")
	assert.Equal(t, unchangedOne, unchangedTwo, "unchanged import")
}

func TestStatementCacheEndsAtRollback(t *testing.T) {
	t.Parallel()
	d, c := countedStore(t)
	for range 2 {
		tx, err := d.BeginTx(t.Context(), nil)
		require.NoError(t, err)
		var n int
		require.NoError(t, tx.QueryRowContext(t.Context(), "SELECT 1").Scan(&n))
		require.NoError(t, tx.Rollback())
	}
	assert.Equal(t, 2, c.prepared)
}
