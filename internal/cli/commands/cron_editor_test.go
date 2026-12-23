package commands

import (
	"bytes"
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

// The CLI forwards the daemon's last editor on mutation, show and list
// responses, independently of the preserved creator, and keeps an unknown
// editor as an explicit null.
func TestCronCLIDefinitionEditors(t *testing.T) {
	t.Setenv("KATA_AUTHOR", "creator")
	env := testenv.New(t)
	project, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	run := func(args ...string) map[string]any {
		t.Helper()
		clitest.ResetFlags(t)
		command := clitest.NewRootCmd()
		var out, diagnostic bytes.Buffer
		command.SetOut(&out)
		command.SetErr(&diagnostic)
		command.SetContext(clitest.ContextWithBaseURL(t.Context(), env.URL))
		command.SetArgs(append([]string{"--project", "spoke-project", "--json", "cron"}, args...))
		require.NoError(t, command.Execute(), diagnostic.String())
		var result map[string]any
		require.NoError(t, json.Unmarshal(out.Bytes(), &result))
		return result
	}
	check := func(value any, editor any) map[string]any {
		t.Helper()
		fields := value.(map[string]any)
		require.Contains(t, fields, "updated_by")
		require.Equal(t, editor, fields["updated_by"])
		require.Equal(t, "creator", fields["author"])
		return fields
	}
	for _, resource := range []string{"job", "workflow"} {
		id := cronCLIUID(t)
		var input any = cronCLIJob(t)
		if resource == "workflow" {
			input = api.PutCronWorkflowBody{Name: "Inspection", Definition: api.CronWorkflowDefinition{Version: 1, Steps: []api.CronWorkflowStep{{Key: "inspect", Kind: "command", Command: "git status"}}}}
		}
		file := cronCLIFile(t, input)
		fields := check(run(resource, "create", "--uid", id, "--file", file)[resource], "creator")
		t.Setenv("KATA_AUTHOR", "editor")
		fields = check(run(resource, "update", id, "--expected-event-uid", fields["definition_event_uid"].(string), "--file", file)[resource], "editor")
		check(run(resource, "show", id)[resource], "editor")
		values := run(resource, "list")[resource+"s"].([]any)
		require.Len(t, values, 1)
		check(values[0], "editor")
		// Archive and restore respond through their own handlers, so each
		// must report its own actor rather than the creator or prior editor.
		for _, step := range []struct{ operation, actor string }{{"delete", "archiver"}, {"restore", "restorer"}} {
			t.Setenv("KATA_AUTHOR", step.actor)
			fields = check(run(resource, step.operation, id, "--expected-event-uid", fields["definition_event_uid"].(string))[resource], step.actor)
		}
		t.Setenv("KATA_AUTHOR", "creator")
	}
	// Adoption keeps definition UIDs but discards their original events.
	_, err = env.DB.AdoptProjectIntoFederation(t.Context(), db.AdoptProjectIntoFederationParams{ProjectID: project.ID, HubURL: "https://daemon.example", HubProjectID: 42, HubProjectUID: cronCLIUID(t), ReplayHorizonEventID: 1, Actor: "snapshot-actor"})
	require.NoError(t, err)
	for _, resource := range []string{"job", "workflow"} {
		values := run(resource, "list")[resource+"s"].([]any)
		require.Len(t, values, 1)
		fields := check(values[0], nil)
		check(run(resource, "show", fields["uid"].(string))[resource], nil)
	}
}
