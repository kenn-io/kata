package pgstore_test

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/db/pgstore"
)

// BenchmarkProjectSummaryFeatureScan times the required-features check that
// hub metadata reads, polls and ingest run, on 1,000, 10,000 and 50,000
// retained runs. Each run has one retained event and one current row with a
// 1 KiB message, matching the SQLite benchmark. "summary=v1" history never
// enters the partial indexes; "summary=structured" history fills them, so the
// check must stop at the first marked row. "unindexed" drops the schema 60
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

	for _, kind := range []struct {
		name, runPrefix, eventPrefix, summary, features string
	}{
		{"v1", "0", "E", `{"version":1,"message":"` + strings.Repeat("x", 1024) + `","input_tokens":100,"output_tokens":20}`, db.CronEventFeature},
		{"structured", "1", "F", `{"version":1,"reason":"agent_quota","message":"` + strings.Repeat("x", 1024) + `","input_tokens":100,"output_tokens":20}`, feddb.MergeEventFeatures(db.CronEventFeature, feddb.CronRunSummaryV2Feature)},
	} {
		b.Run("summary="+kind.name, func(b *testing.B) {
			benchmarkSummaryFeatureHistory(b, store, admin, "summary-bench-"+kind.name, kind.runPrefix, kind.eventPrefix, kind.summary, kind.features)
		})
	}
}

func benchmarkSummaryFeatureHistory(b *testing.B, store *pgstore.Store, admin *sql.DB, name, runPrefix, eventPrefix, summary, features string) {
	ctx := b.Context()
	project, err := store.CreateProject(ctx, name)
	require.NoError(b, err)
	workflow, _, err := store.PutCronWorkflow(ctx, db.PutCronWorkflow{ProjectID: project.ID, Name: "Review workflow", Actor: "worker", Definition: cron.WorkflowDefinition{Version: 1, Steps: []cron.WorkflowStep{{Key: "inspect", Kind: "command", Command: "git status"}}}})
	require.NoError(b, err)
	job, _, err := store.PutCronJob(ctx, db.PutCronJob{ProjectID: project.ID, Name: "Review job", Actor: "worker", Definition: cron.JobDefinition{Version: 1, Kind: "job", Trigger: cron.Trigger{Kind: "manual"}, Action: cron.Action{Kind: "execute", WorkflowUID: workflow.UID}, Issue: &cron.IssuePolicy{Kind: "per-run", Title: "Review"}, Overlap: "forbid", Catchup: "skip"}})
	require.NoError(b, err)

	seeded := 0
	for _, history := range []int{1000, 10000, 50000} {
		// Run UIDs are digit-only ULIDs; each history kind and event stream uses its own prefix.
		_, err = admin.ExecContext(ctx, `
			INSERT INTO conformance.cron_runs (uid, project_id, job_uid, definition_event_uid, actor, status, summary_json)
			SELECT $1 || lpad(n::text, 25, '0'), $2, $3, $4, 'worker', 'failed', $5
			FROM generate_series($6::bigint + 1, $7::bigint) AS n`,
			runPrefix, project.ID, job.UID, job.DefinitionEventUID, summary, seeded, history)
		require.NoError(b, err)
		_, err = admin.ExecContext(ctx, `
			INSERT INTO conformance.events (uid, origin_instance_uid, project_id, project_name, type, actor, payload, hlc_physical_ms, hlc_counter, content_hash)
			SELECT $1 || lpad(n::text, 25, '0'), $2, $3, $4, 'cron.run.observed', 'worker',
			       '{"uid":"' || $5 || lpad(n::text, 25, '0') || '","summary":' || $6 || '}', n, 0, $7
			FROM generate_series($8::bigint + 1, $9::bigint) AS n`,
			eventPrefix, store.InstanceUID(), project.ID, project.Name, runPrefix, summary, strings.Repeat("a", 64), seeded, history)
		require.NoError(b, err)
		seeded = history
		_, err = admin.ExecContext(ctx, `ANALYZE conformance.events; ANALYZE conformance.cron_runs`)
		require.NoError(b, err)

		measure := func(b *testing.B) {
			for b.Loop() {
				got, err := feddb.ProjectRequiredEventFeatures(ctx, store, project.UID, true)
				require.NoError(b, err)
				require.Equal(b, features, got)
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
		// A -bench filter can skip the drop, so the rebuild starts from no index.
		_, err = admin.ExecContext(ctx, "DROP INDEX IF EXISTS conformance.idx_events_cron_summary_v2; DROP INDEX IF EXISTS conformance.idx_cron_runs_summary_v2;\nSET search_path TO conformance;\n"+cronSummaryIndexDDL(b)+"ANALYZE conformance.events; ANALYZE conformance.cron_runs")
		require.NoError(b, err)
	}
}

// cronSummaryIndexDDL returns the canonical summary index statements from the
// schema 60 migration asset.
func cronSummaryIndexDDL(b *testing.B) string {
	b.Helper()
	for _, migration := range pgstore.Migrations() {
		if migration.Name == "000060_cron_summary_v2_indexes.up.sql" {
			ddl, _, _ := strings.Cut(migration.SQL, "ANALYZE")
			return ddl
		}
	}
	b.Fatal("schema 60 summary index migration not found")
	return ""
}
