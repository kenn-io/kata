package mcpserver

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/pkg/client/generated"
)

// deref prints a nil editor as a marker so a failure shows the value, not a pointer.
func deref(value *string) string {
	if value == nil {
		return "<nil>"
	}
	return *value
}

func TestCronResultDisplaysUpdatedBy(t *testing.T) {
	const id = "11111111-1111-4111-8111-111111111111"
	const suffixed = "example-editor [member:" + id + "; enrollment:" + id + "]"
	const creator = "example-creator [member:" + id + "; enrollment:" + id + "]"
	editor := func(value string) *string { return &value }

	t.Run("job", func(t *testing.T) {
		_, got, err := cronResult(&generated.CronJobResponseBody{Job: generated.CronJob{Author: creator, UpdatedBy: editor(suffixed)}}, nil)
		require.NoError(t, err)
		require.Equal(t, "example-creator", got.Job.Author)
		require.Equal(t, "example-editor", deref(got.Job.UpdatedBy))
	})
	t.Run("job show", func(t *testing.T) {
		_, got, err := cronResult(&generated.ShowCronJobResponseBody{Job: generated.CronJob{Author: creator, UpdatedBy: editor(suffixed)}, LastRun: &generated.ShowCronJobResponseBody_LastRun{Actor: suffixed}}, nil)
		require.NoError(t, err)
		require.Equal(t, "example-creator", got.Job.Author)
		require.Equal(t, "example-editor", deref(got.Job.UpdatedBy))
		require.Equal(t, "example-editor", got.LastRun.Actor)
	})
	t.Run("job list", func(t *testing.T) {
		_, got, err := cronResult(&generated.ListCronJobsResponseBody{Jobs: []generated.CronJob{
			{Author: creator, UpdatedBy: editor(suffixed)},
			{Author: creator, UpdatedBy: nil},
		}, LastRuns: map[string]generated.CronRun{"job": {Actor: suffixed}}}, nil)
		require.NoError(t, err)
		require.Equal(t, "example-editor", got.LastRuns["job"].Actor)
		require.Equal(t, "example-editor", deref(got.Jobs[0].UpdatedBy))
		require.Nil(t, got.Jobs[1].UpdatedBy)
	})
	t.Run("workflow", func(t *testing.T) {
		_, got, err := cronResult(&generated.CronWorkflowResponseBody{Workflow: generated.CronWorkflow{Author: creator, UpdatedBy: editor(suffixed)}}, nil)
		require.NoError(t, err)
		require.Equal(t, "example-creator", got.Workflow.Author)
		require.Equal(t, "example-editor", deref(got.Workflow.UpdatedBy))
	})
	t.Run("workflow list", func(t *testing.T) {
		_, got, err := cronResult(&generated.ListCronWorkflowsResponseBody{Workflows: []generated.CronWorkflow{
			{Author: creator, UpdatedBy: editor(suffixed)},
			{Author: creator, UpdatedBy: nil},
		}}, nil)
		require.NoError(t, err)
		require.Equal(t, "example-editor", deref(got.Workflows[0].UpdatedBy))
		require.Nil(t, got.Workflows[1].UpdatedBy)
	})
	t.Run("null stays null", func(t *testing.T) {
		_, job, err := cronResult(&generated.CronJobResponseBody{Job: generated.CronJob{Author: creator}}, nil)
		require.NoError(t, err)
		require.Nil(t, job.Job.UpdatedBy)
		_, workflow, err := cronResult(&generated.CronWorkflowResponseBody{Workflow: generated.CronWorkflow{Author: creator}}, nil)
		require.NoError(t, err)
		require.Nil(t, workflow.Workflow.UpdatedBy)
	})
	t.Run("plain name is unchanged", func(t *testing.T) {
		_, got, err := cronResult(&generated.CronJobResponseBody{Job: generated.CronJob{Author: "example-creator", UpdatedBy: editor("example-editor")}}, nil)
		require.NoError(t, err)
		require.Equal(t, "example-editor", deref(got.Job.UpdatedBy))
	})
}
