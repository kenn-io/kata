package pgstore_test

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
)

// BenchmarkProjectSummaryFeatureScan times the required-features check that
// hub metadata reads, polls and ingest run, on 1,000, 10,000 and 50,000
// retained v1 runs. Each run has one retained event and one current row with a
// 1 KiB message, matching the SQLite benchmark. "unindexed" drops the schema 57
// summary indexes to show what the same query costs without them. Run with
// -benchtime=10x; seeding is not timed.
func BenchmarkProjectSummaryFeatureScan(b *testing.B) {
	ctx := b.Context()
	dsn, cleanup := conformanceTemplate.NewDatabase(b, ctx)
	b.Cleanup(cleanup)
	store, err := pgstore.OpenWithConfig(ctx, dsn, conformanceConfig())
	require.NoError(b, err)
	b.Cleanup(func() { require.NoError(b, store.Close()) })
	admin, err := sql.Open("pgx", dsn)
	require.NoError(b, err)
	b.Cleanup(func() { _ = admin.Close() })

	project, err := store.CreateProject(ctx, "summary-bench-project")
	require.NoError(b, err)
	workflow, _, err := store.PutCronWorkflow(ctx, db.PutCronWorkflow{ProjectID: project.ID, Name: "Review workflow", Actor: "worker", Definition: cron.WorkflowDefinition{Version: 1, Steps: []cron.WorkflowStep{{Key: "inspect", Kind: "command", Command: "git status"}}}})
	require.NoError(b, err)
	job, _, err := store.PutCronJob(ctx, db.PutCronJob{ProjectID: project.ID, Name: "Review job", Actor: "worker", Definition: cron.JobDefinition{Version: 1, Kind: "job", Trigger: cron.Trigger{Kind: "manual"}, Action: cron.Action{Kind: "execute", WorkflowUID: workflow.UID}, Issue: &cron.IssuePolicy{Kind: "per-run", Title: "Review"}, Overlap: "forbid", Catchup: "skip"}})
	require.NoError(b, err)
	summary := `{"version":1,"message":"` + strings.Repeat("x", 1024) + `","input_tokens":100,"output_tokens":20}`

	seeded := 0
	for _, history := range []int{1000, 10000, 50000} {
		// Run UIDs are digit-only ULIDs; event UIDs use a distinct prefix.
		_, err = admin.ExecContext(ctx, `
			INSERT INTO conformance.cron_runs (uid, project_id, job_uid, definition_event_uid, actor, status, summary_json)
			SELECT '0' || lpad(n::text, 25, '0'), $1, $2, $3, 'worker', 'failed', $4
			FROM generate_series($5::bigint + 1, $6::bigint) AS n`,
			project.ID, job.UID, job.DefinitionEventUID, summary, seeded, history)
		require.NoError(b, err)
		_, err = admin.ExecContext(ctx, `
			INSERT INTO conformance.events (uid, origin_instance_uid, project_id, project_name, type, actor, payload, hlc_physical_ms, hlc_counter, content_hash)
			SELECT 'E' || lpad(n::text, 25, '0'), $1, $2, $3, 'cron.run.observed', 'worker',
			       '{"uid":"0' || lpad(n::text, 25, '0') || '","summary":' || $4 || '}', n, 0, $5
			FROM generate_series($6::bigint + 1, $7::bigint) AS n`,
			store.InstanceUID(), project.ID, project.Name, summary, strings.Repeat("a", 64), seeded, history)
		require.NoError(b, err)
		seeded = history
		_, err = admin.ExecContext(ctx, `ANALYZE conformance.events; ANALYZE conformance.cron_runs`)
		require.NoError(b, err)

		measure := func(b *testing.B) {
			for b.Loop() {
				features, err := db.ProjectRequiredEventFeatures(ctx, store, project.UID, true)
				require.NoError(b, err)
				require.Equal(b, db.CronEventFeature, features)
			}
		}
		b.Run(fmt.Sprintf("history=%d/requirements", history), measure)
		// The body can run more than once, so the drop is idempotent and the
		// indexes are rebuilt after the sub-benchmark returns.
		b.Run(fmt.Sprintf("history=%d/unindexed", history), func(b *testing.B) {
			_, err := admin.ExecContext(ctx, `DROP INDEX IF EXISTS conformance.idx_events_cron_summary_v2; DROP INDEX IF EXISTS conformance.idx_cron_runs_summary_v2`)
			require.NoError(b, err)
			measure(b)
		})
		_, err = admin.ExecContext(ctx, "SET search_path TO conformance;\n"+cronSummaryIndexDDL(b)+"ANALYZE conformance.events; ANALYZE conformance.cron_runs")
		require.NoError(b, err)
	}
}

// cronSummaryIndexDDL returns the canonical summary index statements from the
// schema 57 migration asset.
func cronSummaryIndexDDL(b *testing.B) string {
	b.Helper()
	for _, migration := range pgstore.Migrations() {
		if migration.Name == "000057_cron_summary_v2_indexes.up.sql" {
			ddl, _, _ := strings.Cut(migration.SQL, "ANALYZE")
			return ddl
		}
	}
	b.Fatal("schema 57 summary index migration not found")
	return ""
}
