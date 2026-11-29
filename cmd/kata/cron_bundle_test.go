package main

import (
	"encoding/json/v2"
	"os"
	"path/filepath"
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
