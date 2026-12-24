package cronapi_test

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
)

func TestCronSpokeForwardRefusesProjectArchivedDuringPreflight(t *testing.T) {
	f := daemontest.NewCronForwardFixture(t, func(f *daemontest.CronForwardFixture, cfg *httpd.Config) {
		cfg.Auth = config.AuthConfig{Token: "owner-token"}
		push := cfg.FederationPushPending
		cfg.FederationPushPending = func(ctx context.Context, b db.FederationBinding, c config.FederationCredential) error {
			if err := push(ctx, b, c); err != nil {
				return err
			}
			project, _, err := f.Spoke.DB.RemoveProject(ctx, db.RemoveProjectParams{ProjectID: f.Sp.ID, Actor: "tester", Force: true})
			require.NoError(t, err)
			require.NotNil(t, project.DeletedAt)
			return nil
		}
	})
	response, raw := daemontest.EnvDoRaw(t, f.Target, http.MethodPut, fmt.Sprintf("/api/v1/projects/%d/cron/jobs/%s", f.Sp.ID, daemontest.CronHTTPUID(t)), map[string]any{"actor": "tester", "name": "Review", "definition": f.Definition}, map[string]string{"Authorization": "Bearer owner-token"})
	jobs, err := f.Hub.DB.ListCronJobs(t.Context(), db.CronList{ProjectID: f.Hp.ID})
	require.NoError(t, err)
	require.Equal(t, http.StatusNotFound, response.StatusCode, "%s", raw)
	require.Contains(t, string(raw), `"code":"project_not_found"`)
	require.Zero(t, f.Writes.Load(), "archived projects must refuse before sending a hub job mutation")
	require.Empty(t, jobs)
}
