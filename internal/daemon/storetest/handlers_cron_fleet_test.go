package storetest

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/db"
)

func TestCronFleetProjectAuthorization(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		f := daemontest.NewProjectAccessFixture(t, store)
		visible, hidden := map[string]string{}, map[string]string{}
		for _, p := range []db.Project{f.Public, f.Private} {
			job, _, err := store.PutCronJob(t.Context(), db.PutCronJob{ProjectID: p.ID, Name: "Inspect", Actor: "member", Definition: daemontest.CronHTTPDefinition(t)})
			require.NoError(t, err)
			runUID := daemontest.CronHTTPUID(t)
			_, err = store.ObserveCronRun(t.Context(), db.ObserveCronRun{ProjectID: p.ID, UID: runUID, JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID, Actor: "member", Status: "failed", Summary: cron.Summary{Version: 1}})
			require.NoError(t, err)
			uids := hidden
			if p.ID == f.Public.ID {
				uids = visible
			}
			uids["/api/v1/cron/jobs"], uids["/api/v1/cron/runs"] = job.UID, runUID
		}
		for _, path := range []string{"/api/v1/cron/jobs", "/api/v1/cron/runs"} {
			code, _, raw := f.Request(t, http.MethodGet, path, "nonmember", nil, nil)
			require.Equalf(t, 200, code, "%s", raw)
			require.Contains(t, string(raw), visible[path])
			require.Contains(t, string(raw), f.Public.UID)
			require.NotContains(t, string(raw), hidden[path])
			require.NotContains(t, string(raw), f.Private.UID)
			code, _, raw = f.Request(t, http.MethodGet, fmt.Sprintf("%s?project_ids=%d", path, f.Private.ID), "nonmember", nil, nil)
			require.Equalf(t, 404, code, "%s", raw)
		}
	})
}
