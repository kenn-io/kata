package pgstore_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
)

func TestHistoryLookupDoesNotReadOtherProjects(t *testing.T) {
	pgstore.ParallelTestSlot(t)
	ctx := t.Context()
	store, _ := openConformanceStore(t)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	busy, err := store.CreateProject(ctx, "busy")
	require.NoError(t, err)
	spoke, err := store.CreateProject(ctx, "spoke-without-baseline")
	require.NoError(t, err)
	// Moves out of the spoke belong to the busy project. A baseline lookup
	// should never need to visit those rows to rule them out.
	_, err = store.ExecContext(ctx, `
		INSERT INTO events(uid, origin_instance_uid, project_id, project_name, type, actor, payload, hlc_physical_ms, hlc_counter, content_hash)
		SELECT '01M9'||lpad(x::text, 22, '0'), $1, $2, $3, 'issue.moved', 'tester', jsonb_build_object('from_project_uid', $4::text)::text, 1, 0, repeat('b', 64)
		FROM generate_series(1, 4096) AS n(x)`, store.InstanceUID(), busy.ID, busy.Name, spoke.UID)
	require.NoError(t, err)
	var own int64
	require.NoError(t, store.QueryRowContext(ctx, "SELECT count(*) FROM events WHERE project_id = $1", spoke.ID).Scan(&own))
	_, err = store.ExecContext(ctx, "ANALYZE events")
	require.NoError(t, err)

	// Keep EventsAfter and the transaction-local counters on the same connection.
	store.SetMaxOpenConns(1)
	_, err = store.ExecContext(ctx, "BEGIN")
	require.NoError(t, err)
	defer func() { _, _ = store.ExecContext(ctx, "ROLLBACK") }()

	events, err := store.EventsAfter(ctx, db.EventsAfterParams{
		ProjectID: spoke.ID, Types: []string{"project.federation_enabled"}, Limit: 1,
	})
	require.NoError(t, err)
	require.Empty(t, events)

	var reads int64
	require.NoError(t, store.QueryRowContext(ctx, `
		SELECT seq_tup_read + idx_tup_fetch FROM pg_stat_xact_user_tables
		WHERE relid = 'events'::regclass`).Scan(&reads))
	// PostgreSQL 17 counts one extra fetch even for the project index lookup.
	require.LessOrEqual(t, reads, own+1, "history lookup read events outside the spoke")
}
