package tui

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/uid"
	"go.kenn.io/kata/pkg/client/generated"
)

func TestCronClientEnabledTimeoutDoesNotChangeReadTimeout(t *testing.T) {
	var remaining []time.Duration
	hc := &http.Client{Timeout: defaultHTTPTimeout, Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		deadline, ok := req.Context().Deadline()
		require.True(t, ok)
		remaining = append(remaining, time.Until(deadline))
		return nil, errors.New("request stopped after capturing its deadline")
	})}
	c := NewClient("https://daemon.example", hc)
	_, err := c.CronJobEnabled(t.Context(), 42, "example-job", "example-event", "operator", false, false)
	require.Error(t, err)
	_, err = c.ListCronJobs(t.Context(), 42, false)
	require.Error(t, err)

	require.Len(t, remaining, 2)
	require.Greater(t, remaining[0], 15*time.Second, "enabled actions must outlive the daemon's 15-second federation forward")
	require.Greater(t, remaining[1], 4*time.Second)
	require.LessOrEqual(t, remaining[1], defaultHTTPTimeout, "ordinary reads keep the default timeout")
	require.Equal(t, defaultHTTPTimeout, hc.Timeout, "the shared client keeps its default timeout")
}

func TestCronClientReadsStoredRecords(t *testing.T) {
	env := testenv.New(t)
	c := NewClient(env.URL, env.HTTP)
	ctx := t.Context()
	project, err := c.EnsureProject(ctx, "cron-example", "worker")
	require.NoError(t, err)
	client, err := c.generatedClient()
	require.NoError(t, err)
	workflow, err := client.CreateCronWorkflowWithResponse(ctx, &generated.CreateCronWorkflowRequestOptions{
		PathParams: &generated.CreateCronWorkflowPath{ProjectID: project.ID},
		Body: &generated.CreateCronWorkflowBody{
			Actor: new("worker"), Name: "Summary flow",
			Definition: generated.CronWorkflowDefinition{
				Version: 1,
				Steps: []generated.CronWorkflowStep{{
					Key: "summarize", Kind: "prompt", Prompt: new("Summarize"),
				}},
			},
		},
	})
	require.NoError(t, err)
	require.Equal(t, 201, workflow.HTTPResponse.StatusCode, string(workflow.Body))
	var w struct {
		Workflow api.CronWorkflow `json:"workflow"`
	}
	require.NoError(t, json.Unmarshal(workflow.Body, &w))
	job, err := client.CreateCronJobWithResponse(ctx, &generated.CreateCronJobRequestOptions{
		PathParams: &generated.CreateCronJobPath{ProjectID: project.ID},
		Body: &generated.CreateCronJobBody{
			Actor: new("worker"), Name: "Daily summary",
			Definition: generated.CronJobDefinition{
				Version: 1, Kind: "job", Enabled: true,
				Trigger: generated.Trigger{Kind: "manual"},
				Action:  generated.Action{Kind: "execute", WorkflowUID: &w.Workflow.UID},
				Issue:   &generated.IssuePolicy{Kind: "per-run", Title: new("Summary result")},
				Overlap: "forbid", Catchup: "skip",
			},
		},
	})
	require.NoError(t, err)
	require.Equal(t, 201, job.HTTPResponse.StatusCode, string(job.Body))
	var j struct {
		Job api.CronJob `json:"job"`
	}
	require.NoError(t, json.Unmarshal(job.Body, &j))
	run, err := client.ObserveCronRunWithResponse(ctx, &generated.ObserveCronRunRequestOptions{
		PathParams: &generated.ObserveCronRunPath{ProjectID: project.ID, RunUID: "01ARZ3NDEKTSV4RRFFQ69G5FAV"},
		Body: &generated.ObserveCronRunBody{
			Actor: new("worker"), Status: "succeeded",
			JobUID: &j.Job.UID, DefinitionEventUID: &j.Job.DefinitionEventUID,
			WorkflowUID: &w.Workflow.UID, WorkflowDefinitionEventUID: &w.Workflow.DefinitionEventUID,
			Summary: generated.Summary{Version: 1, Message: new("Report ready")},
		},
	})
	require.NoError(t, err)
	require.Equal(t, 200, run.HTTPResponse.StatusCode, string(run.Body))
	list, err := c.ListCronJobs(ctx, project.ID, false)
	require.NoError(t, err)
	jobs := list.Jobs
	require.Len(t, jobs, 1)
	require.Equal(t, "Daily summary", jobs[0].Name)
	require.Equal(t, project.ID, jobs[0].ProjectID)
	workflows, err := c.ListCronWorkflows(ctx, project.ID, false)
	require.NoError(t, err)
	require.Len(t, workflows, 1)
	require.Equal(t, "Summary flow", workflows[0].Name)
	runList, err := c.ListCronRuns(ctx, project.ID)
	require.NoError(t, err)
	runs := runList.runs
	require.Len(t, runs, 1)
	require.Equal(t, "Report ready", deref(runs[0].Summary.Message))
	require.Equal(t, project.ID, runs[0].ProjectID)
}

// Archive and restore reach the daemon's guarded routes for both definition
// kinds: a stale revision is refused with nothing changed, and the lists hide
// archived definitions unless asked.
func TestCronClientArchiveAndRestore(t *testing.T) {
	env := testenv.New(t)
	c := NewClient(env.URL, env.HTTP)
	ctx := t.Context()
	project, err := c.EnsureProject(ctx, "cron-archive-example", "alice")
	require.NoError(t, err)
	const jobUID, workflowUID = "01ARZ3NDEKTSV4RRFFQ69G5FAV", "01ARZ3NDEKTSV4RRFFQ69G5FAW"
	require.NoError(t, c.PutCronWorkflow(ctx, project.ID, workflowUID, api.PutCronWorkflowBody{Name: "Deploy", Actor: "alice", Definition: api.CronWorkflowDefinitionFrom(workflowRecord().Definition)}))
	require.NoError(t, c.PutCronJob(ctx, project.ID, jobUID, api.PutCronJobBody{Name: "Digest", Actor: "alice", Definition: api.CronJobDefinitionFrom(manualExecuteJob(`{}`))}))
	job, err := c.ShowCronJob(ctx, project.ID, jobUID)
	require.NoError(t, err)
	workflow, err := c.ShowCronWorkflow(ctx, project.ID, workflowUID)
	require.NoError(t, err)

	counts := func(includeDeleted bool) (jobs, workflows int) {
		list, err := c.ListCronJobs(ctx, project.ID, includeDeleted)
		require.NoError(t, err)
		flows, err := c.ListCronWorkflows(ctx, project.ID, includeDeleted)
		require.NoError(t, err)
		return len(list.Jobs), len(flows)
	}
	for _, tc := range []struct {
		name   string
		change CronArchiveChange
	}{
		{"job", CronArchiveChange{UID: jobUID, ExpectedEventUID: job.Job.DefinitionEventUID, Actor: "alice"}},
		{"workflow", CronArchiveChange{UID: workflowUID, ExpectedEventUID: workflow.DefinitionEventUID, Actor: "alice", Workflow: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stale := tc.change
			stale.ExpectedEventUID = "01ARZ3NDEKTSV4RRFFQ69G5FB9"
			var apiErr *APIError
			require.ErrorAs(t, c.ArchiveCronDefinition(ctx, project.ID, stale), &apiErr)
			require.Equal(t, 409, apiErr.Status)
			require.Equal(t, "cron_conflict", apiErr.Code)
			jobs, workflows := counts(false)
			require.Equal(t, 1, jobs)
			require.Equal(t, 1, workflows, "a refused archive changes nothing")

			require.NoError(t, c.ArchiveCronDefinition(ctx, project.ID, tc.change))
			jobs, workflows = counts(false)
			archivedJobs, archivedWorkflows := counts(true)
			if tc.change.Workflow {
				require.Equal(t, []int{1, 0, 1, 1}, []int{jobs, workflows, archivedJobs, archivedWorkflows})
				shown, err := c.ShowCronWorkflow(ctx, project.ID, workflowUID)
				require.NoError(t, err)
				require.NotNil(t, shown.DeletedAt)
				tc.change.ExpectedEventUID = shown.DefinitionEventUID
			} else {
				require.Equal(t, []int{0, 1, 1, 1}, []int{jobs, workflows, archivedJobs, archivedWorkflows})
				shown, err := c.ShowCronJob(ctx, project.ID, jobUID)
				require.NoError(t, err)
				require.NotNil(t, shown.Job.DeletedAt)
				tc.change.ExpectedEventUID = shown.Job.DefinitionEventUID
			}

			tc.change.Restore = true
			require.NoError(t, c.ArchiveCronDefinition(ctx, project.ID, tc.change))
			jobs, workflows = counts(false)
			require.Equal(t, []int{1, 1}, []int{jobs, workflows})
		})
	}
}

func TestCronClientWriteGuardsEdits(t *testing.T) {
	env := testenv.New(t)
	c := NewClient(env.URL, env.HTTP)
	project, err := c.EnsureProject(t.Context(), "cron-write-example", "alice")
	require.NoError(t, err)
	ctx := t.Context()
	const uid = "01ARZ3NDEKTSV4RRFFQ69G5FAV"

	require.NoError(t, c.PutCronJob(ctx, project.ID, uid, api.PutCronJobBody{Name: "Digest", Actor: "alice", Definition: api.CronJobDefinitionFrom(manualExecuteJob(`{}`))}))
	read, err := c.ShowCronJob(ctx, project.ID, uid)
	require.NoError(t, err)
	shown := read.Job

	shown.Definition.Enabled = false
	err = c.PutCronJob(ctx, project.ID, uid, api.PutCronJobBody{Name: "Digest", Actor: "alice", Definition: api.CronJobDefinitionFrom(shown.Definition), ExpectedEventUID: "01ARZ3NDEKTSV4RRFFQ69G5FB9"})
	var apiErr *APIError
	require.ErrorAs(t, err, &apiErr)
	require.Equal(t, "cron_conflict", apiErr.Code)
	require.Equal(t, 409, apiErr.Status)

	require.NoError(t, c.PutCronJob(ctx, project.ID, uid, api.PutCronJobBody{Name: "Digest", Actor: "alice", Definition: api.CronJobDefinitionFrom(shown.Definition), ExpectedEventUID: shown.DefinitionEventUID}))
	updated, err := c.ShowCronJob(ctx, project.ID, uid)
	require.NoError(t, err)
	require.False(t, updated.Job.Definition.Enabled)
}

func TestCronJobRecordRefusesDefinitionsItWouldDrop(t *testing.T) {
	body := `{"job":{"uid":"01ARZ3NDEKTSV4RRFFQ69G5FAV","name":"Digest","definition_event_uid":"01ARZ3NDEKTSV4RRFFQ69G5FB2","definition":{"version":1,"kind":"job","enabled":true,"trigger":{"kind":"manual"},"action":{"kind":"execute","prompt":"x"},"issue":{"kind":"per-run","title":"t"},"overlap":"forbid","catchup":"latest","options":{"free":1},"newer_member":{"a":1}}}}`
	_, err := decodeCronJobRecord([]byte(body))
	require.ErrorContains(t, err, "newer_member")
	require.ErrorContains(t, err, "newer kata")
}
func TestCronClientRunFetchFiltersSkippedOnlyOnCapableDaemons(t *testing.T) {
	for _, tc := range []struct {
		version string
		want    []string
	}{
		{"0.92.0", []string{"running", "succeeded", "failed", "cancelled", "unknown"}},
		{"0.91.0", nil},
	} {
		t.Run(tc.version, func(t *testing.T) {
			var got []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/api/v1/health" {
					_, _ = w.Write([]byte(`{"ok":true,"api_schema_version":"` + tc.version + `"}`))
					return
				}
				got = r.URL.Query()["status"]
				_, _ = w.Write([]byte(`{"runs":[]}`))
			}))
			t.Cleanup(server.Close)
			list, err := NewClient(server.URL, server.Client()).ListCronRuns(t.Context(), 1)
			require.NoError(t, err)
			require.ElementsMatch(t, tc.want, got)
			require.Equal(t, tc.want != nil, list.filtered)
		})
	}
}

func TestCronClientProbesHealthOncePerConnection(t *testing.T) {
	version := "0.92.0"
	var health, runs int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/health" {
			health++
			_, _ = w.Write([]byte(`{"ok":true,"api_schema_version":"` + version + `"}`))
			return
		}
		runs++
		_, _ = w.Write([]byte(`{"runs":[]}`))
	}))
	t.Cleanup(server.Close)
	c := NewClient(server.URL, server.Client())
	for range 3 {
		list, err := c.ListCronRuns(t.Context(), 1)
		require.NoError(t, err)
		require.True(t, list.filtered)
	}
	require.Equal(t, 1, health)
	require.Equal(t, 3, runs)

	version = "0.91.0"
	c.setHTTPClient(server.Client())
	list, err := c.ListCronRuns(t.Context(), 1)
	require.NoError(t, err)
	require.False(t, list.filtered)
	require.Equal(t, 2, health)

	list, err = NewClient(server.URL, server.Client()).ListCronRuns(t.Context(), 1)
	require.NoError(t, err)
	require.False(t, list.filtered)
	require.Equal(t, 3, health)
}

func TestCronClientFailedProbeDoesNotFlipFiltering(t *testing.T) {
	healthy := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/health" {
			if !healthy {
				http.Error(w, `{}`, http.StatusInternalServerError)
				return
			}
			_, _ = w.Write([]byte(`{"ok":true,"api_schema_version":"0.92.0"}`))
			return
		}
		_, _ = w.Write([]byte(`{"runs":[]}`))
	}))
	t.Cleanup(server.Close)
	c := NewClient(server.URL, server.Client())
	_, err := c.ListCronRuns(t.Context(), 1)
	require.Error(t, err)
	healthy = true
	list, err := c.ListCronRuns(t.Context(), 1)
	require.NoError(t, err)
	require.True(t, list.filtered)
}

// Pause, resume, and discard choose their route and body, and the returned
// job keeps options exact through the envelope that also carries a cutoff.
func TestCronClientEnabledWire(t *testing.T) {
	for _, tc := range []struct {
		name, path       string
		enabled, discard bool
	}{
		{name: "pause", path: "/pause"},
		{name: "resume", path: "/resume", enabled: true},
		{name: "discard", path: "/resume", enabled: true, discard: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			record := pausedNative()
			record.Definition.Options = []byte(`{"large":9007199254740993}`)
			client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, http.MethodPost, r.Method)
				require.True(t, strings.HasSuffix(r.URL.Path, "/cron/jobs/"+record.UID+tc.path), r.URL.Path)
				var body map[string]jsontext.Value
				require.NoError(t, json.UnmarshalRead(r.Body, &body))
				if tc.discard {
					require.Equal(t, "true", string(body["discard_missed"]))
				} else {
					require.NotContains(t, body, "discard_missed")
				}
				require.JSONEq(t, fmt.Sprintf("%q", record.DefinitionEventUID), string(body["expected_event_uid"]))
				respondJSON(t, w, map[string]any{"job": api.CronJobFrom(record), "passover": db.CronPassoverState{Through: time.Now().UTC(), Scope: "job"}})
			})
			got, err := client.CronJobEnabled(t.Context(), 7, record.UID, record.DefinitionEventUID, "operator", tc.enabled, tc.discard)
			require.NoError(t, err)
			require.Equal(t, string(record.Definition.Options), string(got.Definition.Options))
		})
	}
}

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

func TestCronClientPassoverEnvelope(t *testing.T) {
	record := pausedNative()
	record.Definition.Options = []byte(`{"large":9007199254740993}`)
	cutoff := time.Now().UTC().Truncate(time.Second)
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		state := db.CronPassoverState{Through: cutoff, Scope: "job"}
		if strings.HasSuffix(r.URL.Path, "/jobs") {
			respondJSON(t, w, map[string]any{"jobs": []api.CronJob{api.CronJobFrom(record)}, "passovers": map[string]any{record.UID: state}})
			return
		}
		respondJSON(t, w, map[string]any{"job": api.CronJobFrom(record), "passover": state})
	})
	one, err := client.ShowCronJob(t.Context(), 7, record.UID)
	require.NoError(t, err)
	require.Equal(t, cutoff, one.Passover.Through)
	require.Equal(t, string(record.Definition.Options), string(one.Job.Definition.Options))
	list, err := client.ListCronJobs(t.Context(), 7, false)
	require.NoError(t, err)
	require.Len(t, list.Jobs, 1)
	require.Equal(t, one.Passover, list.Passovers[record.UID])
}

// Run requests target a job and cancellation requests a run; both are listed
// with the caller's UID, and the run read returns the live observation.
func TestCronClientRuntimeRequestsRoundTrip(t *testing.T) {
	env := testenv.New(t)
	c := NewClient(env.URL, env.HTTP)
	ctx := t.Context()
	project, err := env.DB.CreateProject(ctx, "request-project")
	require.NoError(t, err)
	job, _, err := env.DB.PutCronJob(ctx, db.PutCronJob{ProjectID: project.ID, Name: "Summary", Actor: "operator", Definition: executeRecord(`{}`).Definition})
	require.NoError(t, err)
	runID, err := uid.New()
	require.NoError(t, err)
	observed, err := env.DB.ObserveCronRun(ctx, db.ObserveCronRun{ProjectID: project.ID, UID: runID, Actor: "operator", JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID, Status: "running", Summary: cron.Summary{Version: 1}})
	require.NoError(t, err)
	shown, err := c.ShowCronRun(ctx, project.ID, runID)
	require.NoError(t, err)
	require.Equal(t, observed.Run, shown)

	runRequest, err := uid.New()
	require.NoError(t, err)
	require.NoError(t, c.RequestCron(ctx, project.ID, runRequest, db.CronRequestKindRun, job.UID, "operator"))
	cancelRequest, err := uid.New()
	require.NoError(t, err)
	require.NoError(t, c.RequestCron(ctx, project.ID, cancelRequest, db.CronRequestKindCancel, runID, "operator"))
	requests, err := c.ListCronRequests(ctx, project.ID)
	require.NoError(t, err)
	byUID := map[string]db.CronRequest{}
	for _, request := range requests {
		byUID[request.UID] = request
	}
	require.Len(t, byUID, 2)
	require.Equal(t, db.CronRequestKindRun, byUID[runRequest].Kind)
	require.Equal(t, job.UID, byUID[runRequest].JobUID)
	require.Equal(t, "pending", byUID[runRequest].State)
	require.Equal(t, db.CronRequestKindCancel, byUID[cancelRequest].Kind)
	require.Equal(t, runID, *byUID[cancelRequest].RunUID)
}
func TestCronClientPagesSelectedJobRuns(t *testing.T) {
	env := testenv.New(t)
	c := NewClient(env.URL, env.HTTP)
	ctx := t.Context()
	project, err := c.EnsureProject(ctx, "cron-paging-example", "worker")
	require.NoError(t, err)
	client, err := c.generatedClient()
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

func TestListCronRuntimesInventoryResponses(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		status                     int
		contentType, body, wantErr string
	}{
		{"empty inventory", http.StatusOK, "application/json", `{"daemon_started_at":"2030-01-01T00:00:00Z","runtimes":[],"warnings":[]}`, ""},
		{"non-JSON", http.StatusOK, "text/plain", "not JSON", "decod"},
		{"no content", http.StatusNoContent, "text/plain", "", "unexpected status code: 204"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				called = true
				require.Equal(t, "/api/v1/projects/1/cron/runtimes", r.URL.Path)
				w.Header().Set("Content-Type", tc.contentType)
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			})
			inventory, err := c.ListCronRuntimes(t.Context(), 1)
			require.True(t, called)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				require.Nil(t, inventory)
			} else {
				require.NoError(t, err)
				require.Empty(t, inventory.Runtimes)
			}
		})
	}
}
