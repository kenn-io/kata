package sqlitestore

import (
	"context"
	"database/sql"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/uid"
)

type capturedSummaryProbe struct {
	store   *Store
	queries []capturedSummaryQuery
}

type capturedSummaryQuery struct {
	query string
	args  []any
}

func (q *capturedSummaryProbe) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return q.store.QueryRowContext(ctx, query, args...)
}

func (q *capturedSummaryProbe) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	q.queries = append(q.queries, capturedSummaryQuery{query: query, args: append([]any(nil), args...)})
	return q.store.QueryContext(ctx, query, args...)
}

var sqliteIndexUse = regexp.MustCompile(`USING (?:COVERING )?INDEX (\S+)`)

// Hub ingest, polls and metadata reads classify retained run evidence under
// the project lock. The structured-evidence probe must read both sources in
// one statement, so they share one snapshot, and must reach rows only through
// partial summary indexes: retained v1 history may not be read at all.
func TestProjectSummaryFeatureProbeUsesBoundedIndexes(t *testing.T) {
	store, project, issue := incrementalTestStore(t)
	ctx := t.Context()
	job, _, err := store.PutCronJob(ctx, db.PutCronJob{ProjectID: project.ID, Actor: "tester", Name: "History", Definition: cron.JobDefinition{Version: 1, Kind: "job", Enabled: true, Trigger: cron.Trigger{Kind: "interval", IntervalSeconds: 3600}, Action: cron.Action{Kind: "execute", Prompt: "Review service"}, Issue: &cron.IssuePolicy{Kind: "existing", UID: issue.UID}, Overlap: "allow", Catchup: "latest"}})
	require.NoError(t, err)
	tx, err := store.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	writer := store.cronSQL()
	writer.Transact = func(_ context.Context, write func(*sql.Tx) error) error { return write(tx) }
	for range 20 {
		id, err := uid.New()
		require.NoError(t, err)
		_, err = writer.ObserveRun(ctx, db.ObserveCronRun{ProjectID: project.ID, UID: id, Actor: "tester", JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID, Status: "failed", Summary: cron.Summary{Version: 1, Message: "reason: timeout"}})
		require.NoError(t, err)
	}
	require.NoError(t, tx.Commit())
	_, err = store.ExecContext(ctx, "ANALYZE")
	require.NoError(t, err)

	capture := &capturedSummaryProbe{store: store}
	features, err := feddb.ProjectRequiredEventFeatures(ctx, capture, project.UID, false)
	require.NoError(t, err)
	require.Equal(t, db.CronEventFeature, features)

	var probes []capturedSummaryQuery
	for _, captured := range capture.queries {
		if strings.Contains(captured.query, "summary_json") || strings.Contains(captured.query, "cron.run.observed") {
			probes = append(probes, captured)
		}
	}
	require.Len(t, probes, 1, "retained events and current rows must be read in one statement")
	probe := probes[0]
	require.Contains(t, probe.query, "events")
	require.Contains(t, probe.query, "cron_runs")

	rows, err := store.QueryContext(ctx, "EXPLAIN QUERY PLAN "+probe.query, probe.args...)
	require.NoError(t, err)
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
		plan = append(plan, detail)
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	joined := strings.Join(plan, "\n")
	partial := map[string]bool{}
	for _, line := range plan {
		require.False(t, strings.HasPrefix(line, "SCAN "), "summary probe must not scan a table: %s", joined)
		match := sqliteIndexUse.FindStringSubmatch(line)
		if match == nil {
			continue
		}
		var table, definition sql.NullString
		err := store.QueryRowContext(ctx, `SELECT tbl_name, sql FROM sqlite_master WHERE type='index' AND name=$1`, match[1]).Scan(&table, &definition)
		if err == sql.ErrNoRows {
			continue // automatic unique-constraint index, e.g. on projects.uid
		}
		require.NoError(t, err)
		if table.String != "events" && table.String != "cron_runs" {
			continue
		}
		upper := strings.ToUpper(definition.String)
		require.True(t, strings.Contains(upper, " WHERE ") && strings.Contains(definition.String, "summary"),
			"%s must be read through a partial summary index, not %s: %s", table.String, match[1], joined)
		partial[table.String] = true
	}
	require.True(t, partial["events"], "retained events must use a partial summary index: %s", joined)
	require.True(t, partial["cron_runs"], "current runs must use a partial summary index: %s", joined)
}
