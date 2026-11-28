package daemon_test

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestCronDispatchContractRoute(t *testing.T) {
	env := testenv.New(t)
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	job, _, err := env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: project.ID, Name: "Inspect", Actor: "operator", Definition: cronHTTPDefinition(t)})
	require.NoError(t, err)
	path := fmt.Sprintf("/api/v1/projects/%d/cron/jobs/%s/dispatch", project.ID, job.UID)
	status, body := cronHTTP(t, env, http.MethodGet, path, nil)
	require.Equal(t, http.StatusOK, status, string(body))
	require.Contains(t, string(body), `"reason":"external_adapter"`)
	require.Contains(t, string(body), `"last":null`)
	require.Contains(t, string(body), `"last_non_idle":null`)
}

func TestCronDispatchContractObservation(t *testing.T) {
	env := testenv.New(t)
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	job := nativeDispatchJob(t, env.DB, project.ID)
	recorder := daemon.NewCronDispatchRecorder(filepath.Join(t.TempDir(), "dispatch.jsonl"))
	t.Cleanup(func() { require.NoError(t, recorder.Close()) })
	server := daemon.NewServer(daemon.ServerConfig{DB: env.DB, CronRecorder: recorder})
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	read := func() string {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("/api/v1/projects/%d/cron/jobs/%s/dispatch", project.ID, job.UID), nil)
		res := httptest.NewRecorder()
		server.Handler().ServeHTTP(res, req)
		require.Equal(t, http.StatusOK, res.Code, res.Body.String())
		return res.Body.String()
	}
	initial := read()
	require.Contains(t, initial, `"observing_since":`)
	require.Contains(t, initial, `"last":null`)
	require.Contains(t, initial, `"last_non_idle":null`)
	candidate := db.RecurringCronCandidate{ProjectID: project.ID, ProjectUID: project.UID, JobUID: job.UID}
	require.NoError(t, recorder.Record(t.Context(), candidate, db.DispatchRecurringCronOut{Reason: cron.DispatchIdle}, nil, time.Now()))
	idle := read()
	var observed api.CronDispatchExplanation
	require.NoError(t, json.Unmarshal([]byte(idle), &observed))
	require.NotNil(t, observed.Last)
	require.Equal(t, cron.DispatchIdle, observed.Last.Reason)
	require.Contains(t, idle, `"last_non_idle":null`)
}
