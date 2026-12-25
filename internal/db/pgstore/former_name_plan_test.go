package pgstore_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
)

// Looking up a released or unknown project name must use the rename and merge
// index instead of reading the unrelated event history.
func TestProjectByFormerNameUsesIndex(t *testing.T) {
	pgstore.ParallelTestSlot(t)
	store, dsn := openConformanceStore(t)
	project, err := store.CreateProject(t.Context(), "source-project")
	require.NoError(t, err)
	seedIndexedMoveHistoryPlan(t, store, project)
	recorder := pgstore.AttachQueryRecorderForTest(t, store, dsn, conformanceConfig())

	_, _, err = store.ProjectByFormerName(recorder.Context(t.Context()), "never-used")
	require.ErrorIs(t, err, db.ErrNotFound)
	queries := recorder.Queries()
	require.Len(t, queries, 1)

	rows, err := store.QueryContext(t.Context(), "EXPLAIN (COSTS OFF) "+queries[0].SQL, queries[0].Args...)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var plan []string
	for rows.Next() {
		var detail string
		require.NoError(t, rows.Scan(&detail))
		plan = append(plan, detail)
	}
	require.NoError(t, rows.Err())
	require.Contains(t, strings.Join(plan, "\n"), "idx_events_project_names")
}
