package sqlitestore_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/uid"
)

// Contract: schema 59 upgrades to 60 in place by building both partial summary
// indexes from existing rows, matching a fresh install, and required features
// stay exact for v1 history and existing structured evidence.
func TestCronSummaryIndexesUpgradeVersion59InPlace(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "kata.db")
	d, err := sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	observe := func(name string, summary cron.Summary) db.Project {
		t.Helper()
		project, err := d.CreateProject(ctx, name)
		require.NoError(t, err)
		workflow, _, err := d.PutCronWorkflow(ctx, db.PutCronWorkflow{ProjectID: project.ID, Name: "Review workflow", Actor: "worker", Definition: cron.WorkflowDefinition{Version: 1, Steps: []cron.WorkflowStep{{Key: "inspect", Kind: "command", Command: "git status"}}}})
		require.NoError(t, err)
		job, _, err := d.PutCronJob(ctx, db.PutCronJob{ProjectID: project.ID, Name: "Review job", Actor: "worker", Definition: cron.JobDefinition{Version: 1, Kind: "job", Trigger: cron.Trigger{Kind: "manual"}, Action: cron.Action{Kind: "execute", WorkflowUID: workflow.UID}, Issue: &cron.IssuePolicy{Kind: "per-run", Title: "Review"}, Overlap: "forbid", Catchup: "skip"}})
		require.NoError(t, err)
		for _, s := range []cron.Summary{{Version: 1, Message: "reason: timeout"}, {Version: 1, Message: "plain"}, summary} {
			id, err := uid.New()
			require.NoError(t, err)
			_, err = d.ObserveCronRun(ctx, db.ObserveCronRun{ProjectID: project.ID, UID: id, Actor: "worker", JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID, Status: "failed", Summary: s})
			require.NoError(t, err)
		}
		return project
	}
	legacy := observe("legacy-project", cron.Summary{Version: 1})
	structured := observe("structured-project", cron.Summary{Version: 1, Steps: []cron.SummaryStep{}})
	definitions := func(d *sqlitestore.Store) map[string]string {
		t.Helper()
		rows, err := d.QueryContext(ctx, `SELECT name, sql FROM sqlite_master WHERE type='index' AND name IN ('idx_events_cron_summary_v2','idx_cron_runs_summary_v2')`)
		require.NoError(t, err)
		defer func() { _ = rows.Close() }()
		out := map[string]string{}
		for rows.Next() {
			var name, definition string
			require.NoError(t, rows.Scan(&name, &definition))
			out[name] = definition
		}
		require.NoError(t, rows.Err())
		return out
	}
	fresh := definitions(d)
	require.Len(t, fresh, 2)
	for _, name := range []string{"idx_events_cron_summary_v2", "idx_cron_runs_summary_v2"} {
		_, err = d.ExecContext(ctx, `DROP INDEX `+name)
		require.NoError(t, err)
	}
	_, err = d.ExecContext(ctx, `DROP TABLE cron_access_teams; DROP TABLE cron_access_policies`)
	require.NoError(t, err)
	_, err = d.ExecContext(ctx, `UPDATE meta SET value='59' WHERE key='schema_version'`)
	require.NoError(t, err)
	// A conflict in the last step must roll back the earlier index builds.
	require.ErrorContains(t, sqlitestore.UpgradeTo62ForTest(ctx, path), "add index idx_events_close_idempotency")
	require.Empty(t, definitions(d))
	before, err := d.SchemaVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, 59, before)
	_, err = d.ExecContext(ctx, `DROP INDEX idx_events_close_idempotency`)
	require.NoError(t, err)
	require.NoError(t, d.Close())

	require.False(t, sqlitestore.UpgradesInPlace(59), "schema 63 requires JSONL cutover")
	require.NoError(t, sqlitestore.UpgradeTo62ForTest(ctx, path))
	d, err = sqlitestore.Open(ctx, path, db.ReadOnly())
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.Close() })
	version, err := d.SchemaVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, 62, version)
	require.Equal(t, fresh, definitions(d), "migrated and fresh schemas must agree")
	for project, want := range map[db.Project]string{
		legacy:     db.CronEventFeature,
		structured: db.MergeEventFeatures(db.CronRunSummaryV2Feature, db.CronEventFeature),
	} {
		features, err := db.ProjectRequiredEventFeatures(ctx, d, project.UID, false)
		require.NoError(t, err)
		require.Equal(t, want, features, project.Name)
	}
}
