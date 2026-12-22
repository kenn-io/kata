package sqlitestore

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestIssuesByUIDsSeeksUIDsWithinAuthorizedProject(t *testing.T) {
	store := openUIStore(t)
	ctx := db.WithAuthorizedProjects(t.Context(), []string{"project"})
	query, args := issuesByUIDsQuery(ctx, make([]string, 63), db.IncludeDeletedNo)
	plan := explainQueryPlan(t, store, query, args...)
	require.Regexp(t, `SEARCH i USING INDEX \S+ \(uid=\?\)`, plan)
}
