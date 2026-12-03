package sqlitestore

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestUIEventCursorUsesMetadataKeyIndex(t *testing.T) {
	store := openUIStore(t)
	_, err := store.ExecContext(t.Context(), `INSERT INTO meta(key, value) VALUES ('attribution_ui_reset.project', '42'), ('attribution_ui_reset/', '999'), ('unrelated', 'not a number')`)
	require.NoError(t, err)
	var cursor int64
	require.NoError(t, store.QueryRowContext(t.Context(), db.UIEventCursorSQL).Scan(&cursor))
	require.EqualValues(t, 42, cursor)
	rows, err := store.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+db.UIEventCursorSQL)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
		plan = append(plan, detail)
	}
	require.NoError(t, rows.Err())
	require.Contains(t, strings.Join(plan, "\n"), "SEARCH meta USING INDEX", "%v", plan)
}
