package sqlitestore_test

import (
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestRecoveredClockReadSkippedHistoryCost(t *testing.T) {
	d, ctx, project := setupTestProject(t)
	_, err := d.ExecContext(ctx, `WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM seq WHERE n<5000)
INSERT INTO events(uid,origin_instance_uid,project_id,project_name,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash)
SELECT printf('%026d', n), $1, $2, 'p', 'project.metadata_updated', 'tester', '{}', 4102444800000+n, 0, printf('%064d', 1) FROM seq`, d.InstanceUID(), project.ID)
	require.NoError(t, err)
	tx, err := d.BeginTx(ctx, nil)
	require.NoError(t, err)
	require.NoError(t, db.RecordFederationClockRecovery(ctx, tx, time.Now()))
	require.NoError(t, tx.Commit())
	raw, err := sql.Open("sqlite", d.Path()+"?_pragma=foreign_keys(1)")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	raw.SetMaxOpenConns(1)
	conn, err := raw.Conn(ctx)
	require.NoError(t, err)
	defer func() { require.NoError(t, conn.Close()) }()
	sqlitePageFetches(t, conn, true)
	clock, err := db.LatestEventHLC(ctx, conn)
	require.NoError(t, err)
	require.Less(t, clock.PhysicalMS, int64(4102444800000))
	fetches := sqlitePageFetches(t, conn, false)
	require.Less(t, fetches, 100, "clock reads must not scan skipped history")
}
