package sqlitestore

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestIssuesByUIDsSeeksUIDsWithinAuthorizedProject(t *testing.T) {
	store, err := Open(t.Context(), filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	ctx := db.WithAuthorizedProjects(t.Context(), []string{"project"})
	query, args := issuesByUIDsQuery(ctx, make([]string, 63), db.IncludeDeletedNo)
	plan := explainQueryPlan(t, store, query, args...)
	require.Regexp(t, `SEARCH i USING INDEX \S+ \(uid=\?\)`, plan)
}
