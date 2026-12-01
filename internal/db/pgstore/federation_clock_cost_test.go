package pgstore_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
)

func TestRecoveredClockReadHistoryCost(t *testing.T) {
	store, _ := openConformanceStore(t)
	t.Cleanup(func() { _ = store.Close() })
	store.SetMaxOpenConns(1)
	store.SetMaxIdleConns(1)
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "history-project")
	require.NoError(t, err)
	_, err = store.ExecContext(ctx, `ALTER TABLE events SET (autovacuum_enabled=false)`)
	require.NoError(t, err)
	for start := 1; start <= 200000; start += 10000 {
		_, err = store.ExecContext(ctx, `INSERT INTO events(uid,origin_instance_uid,project_id,project_name,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash)
SELECT lpad(x::text,26,'0'),$1,$2,'history-project','project.metadata_updated','tester','{}',4102444800000+x,0,repeat('a',64)
FROM generate_series($3::int,$4::int) n(x)`, store.InstanceUID(), project.ID, start, start+9999)
		require.NoError(t, err)
	}
	var excluded string
	require.NoError(t, store.QueryRowContext(ctx, `SELECT json_agg(id ORDER BY id)::text FROM (SELECT id FROM events ORDER BY hlc_physical_ms DESC LIMIT 5000) skipped`).Scan(&excluded))
	_, err = store.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES($1, $2)`, db.FederationClockRecoveryKey, `{"event_ids":`+excluded+`}`)
	require.NoError(t, err)
	require.NoError(t, db.RestoreFederationClockRecovery(ctx, store))
	_, err = store.ExecContext(ctx, `VACUUM (ANALYZE) events`)
	require.NoError(t, err)
	measure := postgresBlockFetches(t, func() []*pgstore.Store { return []*pgstore.Store{store} })
	blocks := measure(func() {
		clock, err := db.LatestEventHLC(ctx, store)
		require.NoError(t, err)
		require.EqualValues(t, 4102444995000, clock.PhysicalMS)
	}, nil)
	require.Less(t, blocks, float64(1000), "clock reads must not scan unrelated history")
}
