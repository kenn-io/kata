package croncmd

import (
	"bytes"
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/testenv"
)

func TestCronPruneOlderThan(t *testing.T) {
	for _, valid := range []struct {
		raw  string
		want time.Duration
	}{
		{"24h", 24 * time.Hour},
		{"30d", 30 * 24 * time.Hour},
		{"720h", 720 * time.Hour},
	} {
		got, err := parseCronPruneAge(valid.raw)
		require.NoError(t, err, valid.raw)
		require.Equal(t, valid.want, got)
	}
	for _, invalid := range []string{"", "0d", "23h", "1.5d", "-30d", "nonsense"} {
		_, err := parseCronPruneAge(invalid)
		require.Error(t, err, invalid)
	}
}

func TestCronRunPruneCLIPreviewAndConfirmation(t *testing.T) {
	t.Setenv("KATA_AUTHOR", "operator")
	env := testenv.New(t)
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	def, err := cron.ParseJob([]byte(`{"version":1,"kind":"job","trigger":{"kind":"manual"},"action":{"kind":"execute","prompt":"Review"},"issue":{"kind":"per-run","title":"Review"},"overlap":"forbid","catchup":"skip"}`))
	require.NoError(t, err)
	job, _, err := env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: project.ID, Name: "確認", Actor: "operator", Definition: def})
	require.NoError(t, err)
	for i := range 3 {
		dbtest.ObserveAgedCronRun(t, env.DB, project, job, "operator", time.Now().Add(-72*time.Hour+time.Duration(i)*time.Minute).UTC())
	}

	runCLI := func(args ...string) (string, error) {
		clitest.ResetFlags(t)
		root := clitest.NewRootCmd()
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetErr(&out)
		root.SetContext(clitest.ContextWithBaseURL(t.Context(), env.URL))
		root.SetArgs(append([]string{"--project", "example-project"}, args...))
		err := root.Execute()
		return out.String(), err
	}

	// Human preview reports pruned/retained counts and does not delete runs.
	human, err := runCLI("cron", "run", "prune", "--older-than", "2d", "--keep", "1")
	require.NoError(t, err, human)
	require.Contains(t, human, "Would prune 2 runs (1 retained) and 2 observation events (more: false).")
	require.Contains(t, human, job.UID)
	require.Contains(t, human, "NAME  PRUNED")
	require.Contains(t, human, "確認  2")
	require.NotContains(t, human, "Replicas will rebuild.")

	// --force without --confirm fails non-interactively.
	_, err = runCLI("cron", "run", "prune", "--older-than", "2d", "--keep", "1", "--force")
	require.Error(t, err)

	// --force with exact confirmation commits deletion and returns JSON result.
	rawJSON, err := runCLI("--json", "cron", "run", "prune", "--older-than", "2d", "--keep", "1", "--force", "--confirm", "PRUNE example-project cron runs")
	require.NoError(t, err, rawJSON)
	var committed db.CronRunPruneResult
	require.NoError(t, json.Unmarshal([]byte(rawJSON), &committed))
	require.False(t, committed.DryRun)
	require.Equal(t, 2, committed.Pruned)
	require.Equal(t, 1, committed.Retained)
	require.True(t, committed.ReplicasWillRebuild)

	// Human render of a committed result announces replica rebuild.
	var rendered bytes.Buffer
	require.NoError(t, renderCronRunPrune(&rendered, committed))
	require.Contains(t, rendered.String(), "Pruned 2 runs (1 retained)")
	require.Contains(t, rendered.String(), "Replicas will rebuild.")
}
