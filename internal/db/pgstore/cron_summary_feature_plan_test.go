package pgstore_test

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/uid"
)

type capturedSummaryProbe struct {
	store   *pgstore.Store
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

var (
	pgIndexUse     = regexp.MustCompile(`(?:Index Scan|Index Only Scan)(?: Backward)? using (\S+) on (\S+)|Bitmap Index Scan on (\S+)`)
	pgRowsFiltered = regexp.MustCompile(`Rows Removed by (?:Filter|Index Recheck): [1-9]`)
)

// Hub ingest, polls and metadata reads classify retained run evidence under
// the project lock. The structured-evidence probe must read both sources in
// one statement, so they share one snapshot, and its executed plan must reach
// rows only through partial summary indexes without reading v1 history.
func TestProjectSummaryFeatureProbeUsesBoundedIndexes(t *testing.T) {
	store, _ := openConformanceStore(t)
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "summary-plan-project")
	require.NoError(t, err)
	workflow, _, err := store.PutCronWorkflow(ctx, db.PutCronWorkflow{ProjectID: project.ID, Name: "Review workflow", Actor: "worker", Definition: cron.WorkflowDefinition{Version: 1, Steps: []cron.WorkflowStep{{Key: "inspect", Kind: "command", Command: "git status"}}}})
	require.NoError(t, err)
	job, _, err := store.PutCronJob(ctx, db.PutCronJob{ProjectID: project.ID, Name: "Review job", Actor: "worker", Definition: cron.JobDefinition{Version: 1, Kind: "job", Trigger: cron.Trigger{Kind: "manual"}, Action: cron.Action{Kind: "execute", WorkflowUID: workflow.UID}, Issue: &cron.IssuePolicy{Kind: "per-run", Title: "Review"}, Overlap: "forbid", Catchup: "skip"}})
	require.NoError(t, err)
	for range 200 {
		id, err := uid.New()
		require.NoError(t, err)
		_, err = store.ObserveCronRun(ctx, db.ObserveCronRun{ProjectID: project.ID, UID: id, Actor: "worker", JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID, Status: "failed", Summary: cron.Summary{Version: 1, Message: "reason: timeout"}})
		require.NoError(t, err)
	}
	seedRetainedV1RunEvents(t, store, project, 3000)
	_, err = store.ExecContext(ctx, "ANALYZE events")
	require.NoError(t, err)
	_, err = store.ExecContext(ctx, "ANALYZE cron_runs")
	require.NoError(t, err)

	capture := &capturedSummaryProbe{store: store}
	features, err := db.ProjectRequiredEventFeatures(ctx, capture, project.UID, true)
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

	rows, err := store.QueryContext(ctx, "EXPLAIN (ANALYZE, COSTS OFF, TIMING OFF, SUMMARY OFF) "+probe.query, probe.args...)
	require.NoError(t, err)
	var plan []string
	for rows.Next() {
		var line string
		require.NoError(t, rows.Scan(&line))
		plan = append(plan, line)
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	joined := strings.Join(plan, "\n")
	require.NotRegexp(t, `Seq Scan on (?:events|cron_runs)\b`, joined, "summary probe must not scan run history")
	require.NotRegexp(t, pgRowsFiltered, joined, "summary probe must not read and discard v1 rows")
	partial := map[string]bool{}
	for _, match := range pgIndexUse.FindAllStringSubmatch(joined, -1) {
		name := match[1]
		if name == "" {
			name = match[3]
		}
		var table, definition string
		err := store.QueryRowContext(ctx, `SELECT tablename, indexdef FROM pg_indexes WHERE schemaname=current_schema() AND indexname=$1`, name).Scan(&table, &definition)
		require.NoError(t, err, "index %s", name)
		if table != "events" && table != "cron_runs" {
			continue
		}
		require.True(t, strings.Contains(definition, " WHERE ") && strings.Contains(definition, "summary"),
			"%s must be read through a partial summary index, not %s: %s", table, name, joined)
		partial[table] = true
	}
	require.True(t, partial["events"], "retained events must use a partial summary index: %s", joined)
	require.True(t, partial["cron_runs"], "current runs must use a partial summary index: %s", joined)
}

// seedRetainedV1RunEvents adds retained v1 observations, as a long-lived hub
// accumulates, without projection rows.
func seedRetainedV1RunEvents(t *testing.T, store *pgstore.Store, project db.Project, count int) {
	t.Helper()
	args := make([]any, 0, count*10)
	values := make([]string, 0, count)
	contentHash := strings.Repeat("a", 64)
	for i := range count {
		eventUID, err := uid.New()
		require.NoError(t, err)
		args = append(args, eventUID, store.InstanceUID(), project.ID, project.Name,
			"cron.run.observed", "worker", `{"summary":{"version":1,"message":"reason: timeout"}}`, int64(i+1), int64(0), contentHash)
		first := len(args) - 9
		values = append(values, fmt.Sprintf("($%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d)",
			first, first+1, first+2, first+3, first+4, first+5, first+6, first+7, first+8, first+9))
	}
	_, err := store.ExecContext(t.Context(), `INSERT INTO events(
uid,origin_instance_uid,project_id,project_name,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash
) VALUES `+strings.Join(values, ","), args...)
	require.NoError(t, err)
}
