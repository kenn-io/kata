package croncmd

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/testenv"
)

func TestCronBundleExportClosureAndFiles(t *testing.T) {
	t.Setenv("KATA_AUTHOR", "operator")
	env := testenv.New(t)
	project, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	workflowUID := cronCLIUID(t)
	workflow := api.PutCronWorkflowBody{Name: "Inspect", Definition: api.CronWorkflowDefinition{Version: 1, Steps: []api.CronWorkflowStep{{Key: "inspect", Kind: "command", Command: "git status", Options: api.JSONRawObject(`{"large":9007199254740993}`)}}}}
	_, _, err = executeCronCLI(t, env.URL, nil, "workflow", "create", "--uid", workflowUID, "--file", cronCLIFile(t, workflow))
	require.NoError(t, err)
	var ids []string
	for range 2 {
		id := cronCLIUID(t)
		ids = append(ids, id)
		job := cronCLIJob(t)
		job.Definition.Action = cron.Action{Kind: "execute", WorkflowUID: workflowUID}
		job.Definition.SecretRefs = map[string]string{"Z": "z", "A": "a"}
		_, _, err = executeCronCLI(t, env.URL, nil, "job", "create", "--uid", id, "--file", cronCLIFile(t, job))
		require.NoError(t, err)
	}
	before, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	args := []string{"export", "--job", ids[1], "--job", strings.ToLower(ids[0]), "--job", ids[1]}
	out, diagnostic, err := executeCronCLI(t, env.URL, nil, args...)
	require.NoError(t, err)
	require.Empty(t, diagnostic)
	var b cron.Bundle
	require.NoError(t, json.Unmarshal([]byte(out), &b))
	require.Equal(t, project.UID, b.Source.ProjectUID)
	require.Len(t, b.Workflows, 1)
	require.Len(t, b.Jobs, 2)
	require.Equal(t, ids[0], b.Jobs[0].UID)
	require.Equal(t, ids[1], b.Jobs[1].UID)
	require.Contains(t, out, "9007199254740993")
	for _, key := range []string{`"author":`, `"revision":`, `"definition_event_uid":`, `"runs":`, `"deleted_at":`, `"project_id":`} {
		require.NotContains(t, out, key)
	}
	for range 8 {
		again, _, err := executeCronCLI(t, env.URL, nil, "export", "--all")
		require.NoError(t, err)
		var repeated cron.Bundle
		require.NoError(t, json.Unmarshal([]byte(again), &repeated))
		repeated.Source.ExportedAt = b.Source.ExportedAt
		require.Equal(t, b, repeated)
	}
	file := filepath.Join(t.TempDir(), "bundle.json")
	fileOut, _, err := executeCronCLI(t, env.URL, nil, "export", "--all", "--output", file)
	require.NoError(t, err)
	require.Empty(t, fileOut)
	if runtime.GOOS != "windows" {
		info, statErr := os.Stat(file)
		require.NoError(t, statErr)
		require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}
	raw, err := os.ReadFile(file) //nolint:gosec // G304: export path is test-owned under t.TempDir.
	require.NoError(t, err)
	var fromFile cron.Bundle
	require.NoError(t, json.Unmarshal(raw, &fromFile))
	after, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestCronBundleExportSelectionAndTombstones(t *testing.T) {
	env := testenv.New(t)
	_, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	for _, args := range [][]string{{"export"}, {"export", "--all", "--job", cronCLIUID(t)}, {"export", "--job", "bad"}} {
		out, _, err := executeCronCLI(t, env.URL, nil, args...)
		require.Error(t, err)
		require.Empty(t, out)
	}
	out, _, err := executeCronCLI(t, env.URL, nil, "export", "--all")
	require.NoError(t, err)
	var b cron.Bundle
	require.NoError(t, json.Unmarshal([]byte(out), &b))
	require.Empty(t, b.Jobs)
	require.Empty(t, b.Workflows)
	id := cronCLIUID(t)
	input := api.PutCronWorkflowBody{Name: "Inspect", Definition: api.CronWorkflowDefinition{Version: 1, Steps: []api.CronWorkflowStep{{Key: "inspect", Kind: "command", Command: "git status"}}}}
	out, _, err = executeCronCLI(t, env.URL, nil, "workflow", "create", "--uid", id, "--file", cronCLIFile(t, input))
	require.NoError(t, err)
	var created struct {
		Workflow struct {
			DefinitionEventUID string `json:"definition_event_uid"`
		} `json:"workflow"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &created))
	_, _, err = executeCronCLI(t, env.URL, nil, "workflow", "delete", id, "--expected-event-uid", created.Workflow.DefinitionEventUID)
	require.NoError(t, err)
	out, _, err = executeCronCLI(t, env.URL, nil, "export", "--workflow", id)
	require.ErrorContains(t, err, "cannot export deleted workflow")
	require.Empty(t, out)
	out, _, err = executeCronCLI(t, env.URL, nil, "export", "--all")
	require.NoError(t, err)
	require.NotContains(t, out, id)
}

// A workflow stored with a reserved step kind is held: ordinary lists omit it,
// so a whole-project export would drop it and replace the archive without it.
func TestCronBundleExportAllRefusesHeldWorkflowsBeforeWriting(t *testing.T) {
	t.Setenv("KATA_AUTHOR", "operator")
	env := testenv.New(t)
	_, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	supported, held, tombstoned := cronCLIUID(t), cronCLIUID(t), cronCLIUID(t)
	workflow := api.PutCronWorkflowBody{Name: "Inspect", Definition: api.CronWorkflowDefinition{Version: 1, Steps: []api.CronWorkflowStep{{Key: "inspect", Kind: "command", Command: "git status"}}}}
	for _, id := range []string{supported, held, tombstoned} {
		_, _, err = executeCronCLI(t, env.URL, nil, "workflow", "create", "--uid", id, "--file", cronCLIFile(t, workflow))
		require.NoError(t, err)
	}
	// Test-local row fixture: an older daemon stored the reserved argv step kind.
	reserved := `{"version":1,"steps":[{"key":"reserved","kind":"argv"}]}`
	_, err = env.DB.ExecContext(t.Context(), `UPDATE cron_workflows SET definition_json=$1 WHERE uid=$2`, reserved, held)
	require.NoError(t, err)
	_, err = env.DB.ExecContext(t.Context(), `UPDATE cron_workflows SET definition_json=$1, deleted_at='2026-11-08T12:00:00Z' WHERE uid=$2`, reserved, tombstoned)
	require.NoError(t, err)

	file := filepath.Join(t.TempDir(), "backup.json")
	require.NoError(t, os.WriteFile(file, []byte("previous archive\n"), 0o600))
	out, _, err := executeCronCLI(t, env.URL, nil, "export", "--all", "--output", file)
	require.ErrorContains(t, err, held)
	require.ErrorContains(t, err, "--workflow")
	require.NotContains(t, err.Error(), tombstoned)
	require.Empty(t, out)
	raw, err := os.ReadFile(file) //nolint:gosec // G304: export path is test-owned under t.TempDir.
	require.NoError(t, err)
	require.Equal(t, "previous archive\n", string(raw))

	out, _, err = executeCronCLI(t, env.URL, nil, "export", "--all")
	require.ErrorContains(t, err, held)
	require.Empty(t, out)

	out, _, err = executeCronCLI(t, env.URL, nil, "export", "--workflow", supported)
	require.NoError(t, err)
	var b cron.Bundle
	require.NoError(t, json.Unmarshal([]byte(out), &b))
	require.Len(t, b.Workflows, 1)
	require.Equal(t, supported, b.Workflows[0].UID)
}

// An owner restore keeps a workflow's retained `null` revision but stores no
// row for it, so the held check must come from the retained event.
func TestCronBundleExportAllRefusesRestoredUnsupportedWorkflow(t *testing.T) {
	t.Setenv("KATA_AUTHOR", "operator")
	env := testenv.New(t)
	_, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	supported, restored := cronCLIUID(t), cronCLIUID(t)
	workflow := api.PutCronWorkflowBody{Name: "Inspect", Definition: api.CronWorkflowDefinition{Version: 1, Steps: []api.CronWorkflowStep{{Key: "inspect", Kind: "command", Command: "git status"}}}}
	for _, id := range []string{supported, restored} {
		_, _, err = executeCronCLI(t, env.URL, nil, "workflow", "create", "--uid", id, "--file", cronCLIFile(t, workflow))
		require.NoError(t, err)
	}
	// Test-local fixture of the restored state: the retained event carries
	// `null` and the workflow has no row.
	var eventUID, payload string
	require.NoError(t, env.DB.QueryRowContext(t.Context(), `SELECT definition_event_uid FROM cron_workflows WHERE uid=$1`, restored).Scan(&eventUID))
	require.NoError(t, env.DB.QueryRowContext(t.Context(), `SELECT payload FROM events WHERE uid=$1`, eventUID).Scan(&payload))
	body := map[string]jsontext.Value{}
	require.NoError(t, json.Unmarshal([]byte(payload), &body))
	body["definition"] = jsontext.Value(`null`)
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	_, err = env.DB.ExecContext(t.Context(), `UPDATE events SET payload=$1 WHERE uid=$2`, string(raw), eventUID)
	require.NoError(t, err)
	_, err = env.DB.ExecContext(t.Context(), `DELETE FROM cron_workflows WHERE uid=$1`, restored)
	require.NoError(t, err)

	file := filepath.Join(t.TempDir(), "backup.json")
	require.NoError(t, os.WriteFile(file, []byte("previous archive\n"), 0o600))
	out, _, err := executeCronCLI(t, env.URL, nil, "export", "--all", "--output", file)
	require.ErrorContains(t, err, restored)
	require.Empty(t, out)
	kept, err := os.ReadFile(file) //nolint:gosec // G304: export path is test-owned under t.TempDir.
	require.NoError(t, err)
	require.Equal(t, "previous archive\n", string(kept))

	out, _, err = executeCronCLI(t, env.URL, nil, "export", "--workflow", supported, "--output", file)
	require.NoError(t, err)
	require.Empty(t, out)
	exported, err := os.ReadFile(file) //nolint:gosec // G304: export path is test-owned under t.TempDir.
	require.NoError(t, err)
	var b cron.Bundle
	require.NoError(t, json.Unmarshal(exported, &b))
	require.Len(t, b.Workflows, 1)
	require.Equal(t, supported, b.Workflows[0].UID)

	// A supported workflow under the same UID supersedes the retained revision.
	_, _, err = executeCronCLI(t, env.URL, nil, "workflow", "create", "--uid", restored, "--file", cronCLIFile(t, workflow))
	require.NoError(t, err)
	_, _, err = executeCronCLI(t, env.URL, nil, "export", "--all", "--output", file)
	require.NoError(t, err)
}
