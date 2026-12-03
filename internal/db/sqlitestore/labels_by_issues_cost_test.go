package sqlitestore_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db/sqlitestore"
)

func TestLabelsByIssues_PageBudget(t *testing.T) {
	raw, projectID := openPageBudgetDB(t, 4_000)
	ctx := t.Context()
	_, err := raw.ExecContext(ctx, `INSERT INTO issue_labels(issue_id,label,author) SELECT id,'example-label','tester' FROM issues WHERE project_id=?`, projectID)
	require.NoError(t, err)
	store := &sqlitestore.Store{DB: raw}
	ids := make([]int64, 10)
	for i := range ids {
		ids[i] = int64(i + 1)
	}
	conn, err := raw.Conn(ctx)
	require.NoError(t, err)
	sqlitePageFetches(t, conn, true)
	require.NoError(t, conn.Close())
	_, err = store.LabelsByIssues(ctx, projectID, ids)
	require.NoError(t, err)
	conn, err = raw.Conn(ctx)
	require.NoError(t, err)
	count := sqlitePageFetches(t, conn, false)
	require.NoError(t, conn.Close())
	t.Logf("4k issues / 10 IDs: %d page fetches", count)
	require.LessOrEqual(t, count, 24, "label hydration must read requested IDs rather than the whole project")
}

func BenchmarkLabelsByIssues(b *testing.B) {
	raw, projectID := openPageBudgetDB(b, 50_000)
	ctx := b.Context()
	_, err := raw.ExecContext(ctx, `INSERT INTO issue_labels(issue_id,label,author) SELECT id,'example-label','tester' FROM issues WHERE project_id=?`, projectID)
	require.NoError(b, err)
	store := &sqlitestore.Store{DB: raw}
	ids := make([]int64, 50)
	for i := range ids {
		ids[i] = int64(i + 1)
	}
	b.ReportAllocs()
	for b.Loop() {
		got, err := store.LabelsByIssues(ctx, projectID, ids)
		require.NoError(b, err)
		require.Len(b, got, len(ids))
	}
}
