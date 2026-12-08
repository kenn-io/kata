package daemon_test

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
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
