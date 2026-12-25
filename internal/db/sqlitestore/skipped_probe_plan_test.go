package sqlitestore_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/db/sqlitestore"
)

// recordingProbe keeps the SQL of the probe's combined query.
type recordingProbe struct {
	*sqlitestore.Store
	queries []string
}

func (p *recordingProbe) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	p.queries = append(p.queries, query)
	return p.Store.QueryRowContext(ctx, query, args...)
}

// Contract: the federation project probe finds a skipped run through the
// partial index, not by reading the project's whole run history.
func TestProjectProbeSkippedRunUsesPartialIndex(t *testing.T) {
	ctx := t.Context()
	store, err := sqlitestore.Open(ctx, filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	project, err := store.CreateProject(ctx, "probe-plan")
	require.NoError(t, err)
	probe := &recordingProbe{Store: store}
	_, err = feddb.ProjectRequiredEventFeatures(ctx, probe, project.UID, false)
	require.NoError(t, err)
	var query string
	for _, q := range probe.queries {
		if strings.Contains(q, "'skipped'") {
			query = q
		}
	}
	require.NotEmpty(t, query)
	rows, err := store.QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, project.UID, db.SystemProjectName)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
		plan = append(plan, detail)
	}
	require.NoError(t, rows.Err())
	joined := strings.Join(plan, "\n")
	require.Contains(t, joined, "SEARCH r USING COVERING INDEX idx_cron_runs_project_skipped")
}
