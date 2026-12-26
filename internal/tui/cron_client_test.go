package tui

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/tui/tuiclient"
	"go.kenn.io/kata/pkg/client/generated"
)

func TestCronClientJobLastRuns(t *testing.T) {
	for _, tc := range []struct {
		name string
		runs map[string]generated.CronRun
	}{
		{"older daemon", nil},
		{"empty", map[string]generated.CronRun{}},
		{"failed", map[string]generated.CronRun{historyJob: historyRun("01", "failed", "failed", time.Hour)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := map[string]any{"jobs": cronFixture(t).cron.data.jobs}
			if tc.runs != nil {
				body["last_runs"] = tc.runs
			}
			client := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
				respondJSON(t, w, body)
			})
			list, err := client.ListCronJobs(t.Context(), 7, false)
			require.NoError(t, err)
			require.Equal(t, tc.runs, list.LastRuns)
		})
	}
}

func TestCronClientPagesSelectedJobRuns(t *testing.T) {
	env := testenv.New(t)
	c := tuiclient.NewClient(env.URL, env.HTTP)
	ctx := t.Context()
	project, err := c.EnsureProject(ctx, "cron-paging-example", "worker")
	require.NoError(t, err)
	client, err := c.GeneratedClient()
	require.NoError(t, err)
	const selected, other = "01ARZ3NDEKTSV4RRFFQ69G5FAV", "01ARZ3NDEKTSV4RRFFQ69G5FAW"
	for _, uid := range []string{selected, other} {
		require.NoError(t, c.PutCronJob(ctx, project.ID, uid, api.PutCronJobBody{Name: uid, Actor: "worker", Definition: api.CronJobDefinitionFrom(manualExecuteJob(`{}`))}))
	}
	// Runs of another job sit between the selected job's runs.
	for i, job := range []string{selected, other, selected, other, selected} {
		shown, err := c.ShowCronJob(ctx, project.ID, job)
		require.NoError(t, err)
		run, err := client.ObserveCronRunWithResponse(ctx, &generated.ObserveCronRunRequestOptions{
			PathParams: &generated.ObserveCronRunPath{ProjectID: project.ID, RunUID: fmt.Sprintf("01ARZ3NDEKTSV4RRFFQ69G5FB%d", i)},
			Body: &generated.ObserveCronRunBody{
				Actor: new("worker"), Status: "succeeded", JobUID: new(job), DefinitionEventUID: &shown.Job.DefinitionEventUID,
				Summary: generated.Summary{Version: 1, Message: new(fmt.Sprint("run ", i))},
			},
		})
		require.NoError(t, err)
		require.Equal(t, 200, run.HTTPResponse.StatusCode, string(run.Body))
	}
	var pages [][]string
	before := ""
	for {
		runs, next, err := c.ListCronJobRuns(ctx, project.ID, selected, before, 2)
		require.NoError(t, err)
		var page []string
		for _, r := range runs {
			require.Equal(t, selected, deref(r.JobUID))
			page = append(page, deref(r.Summary.Message))
		}
		pages = append(pages, page)
		if next == "" {
			break
		}
		before = next
	}
	require.Equal(t, [][]string{{"run 4", "run 2"}, {"run 0"}}, pages)
}
