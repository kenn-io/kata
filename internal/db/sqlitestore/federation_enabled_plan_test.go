package sqlitestore

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestFederationEnabledIndexPlan(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	query, args := eventsAfterQuery(ctx, db.EventsAfterParams{ProjectID: 1, Types: []string{"project.federation_enabled"}, Limit: 1})
	plan := explainQueryPlan(t, store, query, args...)
	require.Contains(t, plan, "SEARCH e USING INDEX idx_events_federation_enabled", plan)
	require.NotContains(t, plan, "idx_events_project", plan)
}
