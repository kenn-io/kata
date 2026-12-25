package crontest

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/uid"
)

var summaryV2Required = feddb.MergeEventFeatures(feddb.CronRunSummaryV2Feature, db.CronEventFeature)

type summaryExecer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

// observeSummaryRun records one run so the project has both a retained
// cron.run.observed event and a current cron_runs row.
func observeSummaryRun(t *testing.T, store db.Storage, project db.Project, job db.CronJob, summary cron.Summary) string {
	t.Helper()
	id, err := uid.New()
	require.NoError(t, err)
	_, err = store.ObserveCronRun(t.Context(), db.ObserveCronRun{ProjectID: project.ID, UID: id, Actor: "operator", JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID, Status: "failed", Summary: summary})
	require.NoError(t, err)
	return id
}

// Retained event bytes keep their original encoding, so a structured member
// may arrive with an escaped name. Every one of the five structured members
// must still require v2, while escapes inside ordinary v1 message text must
// not make a retained v1 observation a decoding candidate.
func checkCronSummaryEscapedMembers(t *testing.T, store db.Storage, backend dbtest.Backend) error {
	postgres := backend.Name == "postgres"
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "summary-escape-project")
	require.NoError(t, err)
	job, _ := dbtest.NativeFederationDefinitions(t, store, project)
	observeSummaryRun(t, store, project, job, cron.Summary{Version: 1, Message: "reason: timeout"})
	exec := store.(summaryExecer)
	setEvent := func(payload string) {
		t.Helper()
		_, err := exec.ExecContext(ctx, `UPDATE events SET payload=$1 WHERE project_id=$2 AND type='cron.run.observed'`, payload, project.ID)
		require.NoError(t, err)
	}
	read := func(want string) []int {
		t.Helper()
		probe := &dbtest.RecurringCountingProbe{RecurringProbeQuerier: store.(dbtest.RecurringProbeQuerier)}
		features, err := feddb.ProjectRequiredEventFeatures(ctx, probe, project.UID, postgres)
		require.NoError(t, err)
		require.Equal(t, want, features)
		require.NotEmpty(t, probe.Candidates)
		return probe.Candidates
	}
	members := []struct{ plain, escaped, value string }{
		{"reason", `\u0072eason`, `"timeout"`},
		{"trigger", `\u0074rigger`, `"scheduled"`},
		{"usage", `\u0075sage`, `{"model":"model-large"}`},
		{"steps", `\u0073teps`, `[]`},
		{"log_ref", `\u006cog_ref`, `"https://logs.daemon.example/runs/1"`},
	}
	for _, member := range members {
		for _, name := range []string{member.plain, member.escaped} {
			setEvent(`{"summary":{"version":1,"` + name + `":` + member.value + `}}`)
			candidates := read(summaryV2Required)
			require.Equal(t, 1, candidates[0], "retained %s evidence is the only candidate", name)
		}
	}
	// JSON encoders may escape markup in message text; quoted member names in
	// text are escaped quotes, not members.
	setEvent(`{"summary":{"version":1,"message":"build \u003cmain\u003e \u0026 \"steps\" \"reason\" usage trigger log_ref"}}`)
	candidates := read(db.CronEventFeature)
	require.Equal(t, 0, candidates[0], "v1 message text must not reach summary decoding")
	return nil
}

// A requirement is derived state: removing the last structured evidence drops
// it in the same transaction, a rollback restores it, and each source (retained
// event, current row) keeps the requirement on its own. Another project's
// evidence never leaks.
func checkCronSummaryLastEvidenceRemoval(t *testing.T, store db.Storage, backend dbtest.Backend) error {
	postgres := backend.Name == "postgres"
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "summary-removal-project")
	require.NoError(t, err)
	job, _ := dbtest.NativeFederationDefinitions(t, store, project)
	observeSummaryRun(t, store, project, job, cron.Summary{Version: 1, Message: "plain"})
	runUID := observeSummaryRun(t, store, project, job, cron.Summary{Version: 1, Reason: "agent_quota"})
	other, err := store.CreateProject(ctx, "summary-removal-other")
	require.NoError(t, err)
	otherJob, _ := dbtest.NativeFederationDefinitions(t, store, other)
	observeSummaryRun(t, store, other, otherJob, cron.Summary{Version: 1, Steps: []cron.SummaryStep{}})
	q := store.(dbtest.RecurringProbeQuerier)
	required := func(q dbtest.RecurringProbeQuerier, p db.Project) string {
		t.Helper()
		features, err := feddb.ProjectRequiredEventFeatures(ctx, q, p.UID, postgres)
		require.NoError(t, err)
		return features
	}
	require.Equal(t, summaryV2Required, required(q, project))
	beginner := store.(interface {
		BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error)
	})
	const dropEvents = `DELETE FROM events WHERE project_id=$1 AND type IN ('cron.run.observed','cron.run.snapshot')`
	const rewriteRow = `UPDATE cron_runs SET summary_json='{"version":1}' WHERE uid=$1`

	// Rewriting the current row alone leaves the retained event's requirement;
	// removing the retained events too clears it inside the transaction, and a
	// rollback restores the committed answer.
	tx, err := beginner.BeginTx(ctx, nil)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, rewriteRow, runUID)
	require.NoError(t, err)
	require.Equal(t, summaryV2Required, required(tx, project), "retained event still requires v2")
	_, err = tx.ExecContext(ctx, dropEvents, project.ID)
	require.NoError(t, err)
	require.Equal(t, db.CronEventFeature, required(tx, project), "last evidence removed in this transaction")
	require.Equal(t, summaryV2Required, required(tx, other), "other project's evidence stays")
	require.NoError(t, tx.Rollback())
	require.Equal(t, summaryV2Required, required(q, project), "rollback restores the requirement")

	// Removing only the retained events leaves the current row's requirement.
	tx, err = beginner.BeginTx(ctx, nil)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, dropEvents, project.ID)
	require.NoError(t, err)
	require.Equal(t, summaryV2Required, required(tx, project), "current row still requires v2")
	_, err = tx.ExecContext(ctx, rewriteRow, runUID)
	require.NoError(t, err)
	require.Equal(t, db.CronEventFeature, required(tx, project))
	require.NoError(t, tx.Commit())
	require.Equal(t, db.CronEventFeature, required(q, project), "committed removal drops the requirement")
	require.Equal(t, summaryV2Required, required(q, other))
	return nil
}
