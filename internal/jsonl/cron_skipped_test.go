package jsonl_test

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/jsonl"
	"go.kenn.io/kata/internal/uid"
)

func exportSkippedRun(t *testing.T) (data []byte, project db.Project, runUID string, decided time.Time) {
	t.Helper()
	ctx := t.Context()
	source := openExportTestDB(t)
	project, err := source.CreateProject(ctx, "example-skipped")
	require.NoError(t, err)
	definition, err := cron.ParseJob([]byte(`{"version":1,"kind":"job","trigger":{"kind":"manual"},"action":{"kind":"execute","prompt":"Review"},"issue":{"kind":"per-run","title":"Review"},"overlap":"forbid","catchup":"skip"}`))
	require.NoError(t, err)
	job, _, err := source.PutCronJob(ctx, db.PutCronJob{ProjectID: project.ID, Name: "Review", Definition: definition, Actor: "worker"})
	require.NoError(t, err)
	runUID, err = uid.New()
	require.NoError(t, err)
	decided = time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)
	_, err = source.ObserveCronRun(ctx, db.ObserveCronRun{ProjectID: project.ID, UID: runUID, JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID, Actor: "worker", Status: "skipped", Summary: cron.Summary{Version: 1, Message: "reason: overlap"}, EndedAt: &decided})
	require.NoError(t, err)
	var exported bytes.Buffer
	require.NoError(t, jsonl.Export(ctx, source, &exported, jsonl.ExportOptions{IncludeDeleted: true}))
	return exported.Bytes(), project, runUID, decided
}

func TestSkippedRunJSONLRoundTrip(t *testing.T) {
	data, project, runUID, decided := exportSkippedRun(t)
	restored := openImportTargetDB(t)
	require.NoError(t, jsonl.Import(t.Context(), bytes.NewReader(data), restored))
	run, err := restored.CronRun(t.Context(), project.ID, runUID)
	require.NoError(t, err)
	require.Equal(t, "skipped", run.Status)
	require.Nil(t, run.StartedAt)
	require.Nil(t, run.IssueUID)
	require.True(t, decided.Equal(*run.EndedAt))
	var again bytes.Buffer
	require.NoError(t, jsonl.Export(t.Context(), restored, &again, jsonl.ExportOptions{IncludeDeleted: true}))
	require.Contains(t, again.String(), `"status":"skipped"`)
}

// An import whose run record disagrees with its own history about a skipped
// status is refused whole.
func TestSkippedRunJSONLRefusesStatusChange(t *testing.T) {
	data, _, _, _ := exportSkippedRun(t)
	lines := strings.Split(string(data), "\n")
	changed := 0
	for i, line := range lines {
		if strings.Contains(line, `"cron_run"`) && strings.Contains(line, `"status":"skipped"`) {
			lines[i] = strings.Replace(line, `"status":"skipped"`, `"status":"succeeded"`, 1)
			changed++
		}
	}
	require.Equal(t, 1, changed, string(data))
	target := openImportTargetDB(t)
	err := jsonl.Import(t.Context(), strings.NewReader(strings.Join(lines, "\n")), target)
	require.Error(t, err)
	require.Contains(t, err.Error(), "skipped status changed")
}
