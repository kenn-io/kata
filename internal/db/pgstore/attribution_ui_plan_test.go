package pgstore_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestUIEventCursorUsesMetadataKeyIndex(t *testing.T) {
	store, _ := openConformanceStore(t)
	t.Cleanup(func() { _ = store.Close() })
	tx, err := store.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(t.Context(), `INSERT INTO meta(key, value) VALUES ('attribution_ui_reset.project', '42'), ('attribution_ui_reset/', '999'), ('unrelated', 'not a number')`)
	require.NoError(t, err)
	var cursor int64
	require.NoError(t, tx.QueryRowContext(t.Context(), db.UIEventCursorSQL).Scan(&cursor))
	require.EqualValues(t, 42, cursor)
	_, err = tx.ExecContext(t.Context(), "SET LOCAL enable_seqscan = off")
	require.NoError(t, err)
	rows, err := tx.QueryContext(t.Context(), "EXPLAIN (COSTS OFF) "+db.UIEventCursorSQL)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	var plan []string
	for rows.Next() {
		var detail string
		require.NoError(t, rows.Scan(&detail))
		plan = append(plan, detail)
	}
	require.NoError(t, rows.Err())
	joined := strings.Join(plan, "\n")
	require.Contains(t, joined, "Index Cond: ((key", "plan: %s", joined)
	require.Contains(t, joined, "meta_pkey", "plan: %s", joined)
}
