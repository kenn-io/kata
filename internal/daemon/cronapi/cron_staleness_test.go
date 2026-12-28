package cronapi_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

// Reads use the current (even tombstoned) job policy, without modifying the
// run's historical references, timestamps, revision, or event history.
func TestCronRunStalenessReads(t *testing.T) {
	newFixture := func(t *testing.T) (env *testenv.Env, now *time.Time, fault func(string) error, setFault func(func(string) error), calls *[]string, scans *int) {
		t.Helper()
		var clock time.Time
		var jobErr func(string) error
		var jobCalls []string
		var jobScans int
		env = testenv.New(t, testenv.WithAuthToken("tok"), func(cfg *httpd.Config) {
			cfg.DB = stalenessJobFaultStore{Storage: cfg.DB, fault: &jobErr, calls: &jobCalls, scans: &jobScans}
			cfg.UIClock = func() time.Time { return clock }
		})
		return env, &clock, jobErr, func(fn func(string) error) { jobErr = fn }, &jobCalls, &jobScans
	}
	t.Run("current policy and no writes", func(t *testing.T) {
		env, now, _, _, _, _ := newFixture(t)
		project := daemontest.SeedProject(t, env, "example-project")
		definition := daemontest.CronHTTPDefinition(t)
		definition.TimeoutSeconds = 3600
		job, _, err := env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: project.ID, Name: "Example job", Actor: "worker", Definition: definition})
		require.NoError(t, err)
		input := db.ObserveCronRun{ProjectID: project.ID, UID: daemontest.CronHTTPUID(t), Actor: "worker", JobUID: new(job.UID), DefinitionEventUID: new(job.DefinitionEventUID), Status: "running", Summary: cron.Summary{Version: 1}}
		result, err := env.DB.ObserveCronRun(t.Context(), input)
		require.NoError(t, err)
		path := fmt.Sprintf("/api/v1/projects/%d/cron/runs", project.ID)
		read := func(stale bool, delay time.Duration, basis string) {
			t.Helper()
			beforeRead, err := env.DB.MaxEventID(t.Context())
			require.NoError(t, err)
			for _, route := range []string{path + "/" + input.UID, path, "/api/v1/cron/runs"} {
				status, raw := daemontest.CronHTTP(t, env, http.MethodGet, route, nil)
				require.Equalf(t, 200, status, "%s", raw)
				var response struct {
					Run  map[string]any   `json:"run"`
					Runs []map[string]any `json:"runs"`
				}
				require.NoError(t, json.Unmarshal(raw, &response))
				run := response.Run
				if route != path+"/"+input.UID {
					require.Len(t, response.Runs, 1)
					run = response.Runs[0]
				}
				require.Equal(t, map[string]any{"stale": stale, "basis": basis, "stale_at": result.Run.UpdatedAt.Add(delay).Format(time.RFC3339Nano)}, run["staleness"])
			}
			afterRead, err := env.DB.MaxEventID(t.Context())
			require.NoError(t, err)
			require.Equal(t, beforeRead, afterRead, "read-time age emits no events")
		}
		before, err := env.DB.MaxEventID(t.Context())
		require.NoError(t, err)
		*now = result.Run.UpdatedAt.Add(60 * time.Minute)
		read(false, 75*time.Minute, "timeout_seconds")
		*now = now.Add(30 * time.Minute)
		read(true, 75*time.Minute, "timeout_seconds")
		definition.TimeoutSeconds = 7200
		job, _, err = env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: project.ID, UID: job.UID, ExpectedEventUID: job.DefinitionEventUID, Name: job.Name, Actor: "worker", Definition: definition, Deleted: true})
		require.NoError(t, err)
		read(false, 135*time.Minute, "timeout_seconds")
		afterJob, err := env.DB.MaxEventID(t.Context())
		require.NoError(t, err)
		require.Greater(t, afterJob, before)
		input.Status, input.ExpectedRevision = "succeeded", result.Run.Revision
		_, err = env.DB.ObserveCronRun(t.Context(), input)
		require.NoError(t, err)
		status, raw := daemontest.CronHTTP(t, env, http.MethodGet, path+"/"+input.UID, nil)
		require.Equalf(t, 200, status, "%s", raw)
		require.NotContains(t, string(raw), `"staleness"`)
		// All reads above left the original evidence unchanged.
		stored, err := env.DB.CronRun(t.Context(), project.ID, input.UID)
		require.NoError(t, err)
		require.Equal(t, result.Run.Revision+1, stored.Revision)
	})
	t.Run("undecodable job definition omits staleness", func(t *testing.T) {
		env, now, _, setFault, _, _ := newFixture(t)
		project := daemontest.SeedProject(t, env, "decode-project")
		badJob, _, err := env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: project.ID, Name: "Future job", Actor: "worker", Definition: daemontest.CronHTTPDefinition(t)})
		require.NoError(t, err)
		goodJob, _, err := env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: project.ID, Name: "Valid job", Actor: "worker", Definition: daemontest.CronHTTPDefinition(t)})
		require.NoError(t, err)
		badRun, err := env.DB.ObserveCronRun(t.Context(), db.ObserveCronRun{ProjectID: project.ID, UID: daemontest.CronHTTPUID(t), Actor: "worker", JobUID: &badJob.UID, DefinitionEventUID: &badJob.DefinitionEventUID, Status: "running", Summary: cron.Summary{Version: 1}})
		require.NoError(t, err)
		goodRun, err := env.DB.ObserveCronRun(t.Context(), db.ObserveCronRun{ProjectID: project.ID, UID: daemontest.CronHTTPUID(t), Actor: "worker", JobUID: &goodJob.UID, DefinitionEventUID: &goodJob.DefinitionEventUID, Status: "running", Summary: cron.Summary{Version: 1}})
		require.NoError(t, err)
		*now = goodRun.Run.UpdatedAt.Add(25 * time.Hour)
		setFault(func(id string) error {
			if id == badJob.UID {
				return fmt.Errorf("%w: unknown member from newer release", cron.ErrInvalid)
			}
			return nil
		})
		base := fmt.Sprintf("/api/v1/projects/%d/cron/runs", project.ID)
		status, raw := daemontest.CronHTTP(t, env, http.MethodGet, base+"/"+badRun.Run.UID, nil)
		require.Equalf(t, 200, status, "%s", raw)
		require.NotContains(t, string(raw), `"staleness"`)

		status, raw = daemontest.CronHTTP(t, env, http.MethodGet, base, nil)
		require.Equalf(t, 200, status, "%s", raw)
		var response struct {
			Runs []map[string]any `json:"runs"`
		}
		require.NoError(t, json.Unmarshal(raw, &response))
		require.Len(t, response.Runs, 2)
		byUID := map[string]map[string]any{}
		for _, run := range response.Runs {
			byUID[run["uid"].(string)] = run
		}
		require.NotContains(t, byUID[badRun.Run.UID], "staleness")
		require.Contains(t, byUID[goodRun.Run.UID], "staleness")
	})
	t.Run("store error", func(t *testing.T) {
		env, _, _, setFault, _, _ := newFixture(t)
		project := daemontest.SeedProject(t, env, "error-project")
		job, _, err := env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: project.ID, Name: "Example job", Actor: "worker", Definition: daemontest.CronHTTPDefinition(t)})
		require.NoError(t, err)
		result, err := env.DB.ObserveCronRun(t.Context(), db.ObserveCronRun{ProjectID: project.ID, UID: daemontest.CronHTTPUID(t), Actor: "worker", JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID, Status: "running", Summary: cron.Summary{Version: 1}})
		require.NoError(t, err)
		setFault(func(string) error { return errors.New("storage unavailable") })
		base := fmt.Sprintf("/api/v1/projects/%d/cron/runs", project.ID)
		for _, route := range []string{base, base + "/" + result.Run.UID} {
			status, raw := daemontest.CronHTTP(t, env, http.MethodGet, route, nil)
			require.Equalf(t, 500, status, "%s", raw)
		}
	})
	t.Run("workflow default", func(t *testing.T) {
		env, now, _, _, _, _ := newFixture(t)
		project := daemontest.SeedProject(t, env, "workflow-project")
		w, _, err := env.DB.PutCronWorkflow(t.Context(), db.PutCronWorkflow{ProjectID: project.ID, Name: "Example flow", Actor: "worker", Definition: cron.WorkflowDefinition{Version: 1, Steps: []cron.WorkflowStep{{Key: "inspect", Kind: "command", Command: "true"}}}})
		require.NoError(t, err)
		r, err := env.DB.ObserveCronRun(t.Context(), db.ObserveCronRun{ProjectID: project.ID, UID: daemontest.CronHTTPUID(t), Actor: "worker", WorkflowUID: &w.UID, WorkflowDefinitionEventUID: &w.DefinitionEventUID, Status: "running", Summary: cron.Summary{Version: 1}})
		require.NoError(t, err)
		*now = r.Run.UpdatedAt.Add(25 * time.Hour)
		for _, suffix := range []string{"", "/" + r.Run.UID} {
			status, raw := daemontest.CronHTTP(t, env, http.MethodGet, fmt.Sprintf("/api/v1/projects/%d/cron/runs%s", project.ID, suffix), nil)
			require.Equalf(t, 200, status, "%s", raw)
			require.Contains(t, string(raw), `"basis":"default"`)
			require.Contains(t, string(raw), `"stale":true`)
		}
	})
	t.Run("page only distinct running jobs", func(t *testing.T) {
		env, _, _, _, calls, scans := newFixture(t)
		project := daemontest.SeedProject(t, env, "page-project")
		job, _, err := env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: project.ID, Name: "Example job", Actor: "worker", Definition: daemontest.CronHTTPDefinition(t)})
		require.NoError(t, err)
		terminalJob, _, err := env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: project.ID, Name: "Terminal job", Actor: "worker", Definition: daemontest.CronHTTPDefinition(t)})
		require.NoError(t, err)
		_, _, err = env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: project.ID, Name: "Unrelated job", Actor: "worker", Definition: daemontest.CronHTTPDefinition(t)})
		require.NoError(t, err)
		for range 2 {
			_, err = env.DB.ObserveCronRun(t.Context(), db.ObserveCronRun{ProjectID: project.ID, UID: daemontest.CronHTTPUID(t), Actor: "worker", JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID, Status: "running", Summary: cron.Summary{Version: 1}})
			require.NoError(t, err)
		}
		_, err = env.DB.ObserveCronRun(t.Context(), db.ObserveCronRun{ProjectID: project.ID, UID: daemontest.CronHTTPUID(t), Actor: "worker", JobUID: &terminalJob.UID, DefinitionEventUID: &terminalJob.DefinitionEventUID, Status: "succeeded", Summary: cron.Summary{Version: 1}})
		require.NoError(t, err)
		*calls, *scans = nil, 0
		before, err := env.DB.MaxEventID(t.Context())
		require.NoError(t, err)
		status, raw := daemontest.CronHTTP(t, env, http.MethodGet, fmt.Sprintf("/api/v1/projects/%d/cron/runs", project.ID), nil)
		require.Equalf(t, 200, status, "%s", raw)
		var response struct {
			Runs []map[string]any `json:"runs"`
		}
		require.NoError(t, json.Unmarshal(raw, &response))
		require.Len(t, response.Runs, 3)
		require.Equal(t, []string{job.UID}, *calls)
		require.Zero(t, *scans)
		after, err := env.DB.MaxEventID(t.Context())
		require.NoError(t, err)
		require.Equal(t, before, after)
	})
}

type stalenessJobFaultStore struct {
	db.Storage
	fault *func(string) error
	calls *[]string
	scans *int
}

func (s stalenessJobFaultStore) CronJob(ctx context.Context, project int64, id string) (db.CronJob, error) {
	*s.calls = append(*s.calls, id)
	if *s.fault != nil {
		if err := (*s.fault)(id); err != nil {
			return db.CronJob{}, err
		}
	}
	return s.Storage.CronJob(ctx, project, id)
}
func (s stalenessJobFaultStore) ListCronJobs(ctx context.Context, in db.CronList) ([]db.CronJob, error) {
	*s.scans++
	return s.Storage.ListCronJobs(ctx, in)
}
