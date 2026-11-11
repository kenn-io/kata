package daemon_test

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/agentsview"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestCronCapabilitiesEmptyProjectReadOnly(t *testing.T) {
	env := testenv.New(t, testenv.WithInsecureReadonly())
	project, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	before, err := env.DB.UIEventCursor(t.Context())
	require.NoError(t, err)
	response, raw := envDoRaw(t, env, http.MethodGet, fmt.Sprintf("/api/v1/projects/%d/cron/capabilities", project.ID), nil, nil)
	require.Equalf(t, 200, response.StatusCode, "%s", raw)
	require.Equal(t, db.SupportedEventFeatures, response.Header.Get(db.EventFeaturesHeader))
	var body struct {
		EventFeatures []string `json:"event_features"`
	}
	require.NoError(t, json.Unmarshal(raw, &body))
	want := []string{"cron_v1", "cron_run_skipped_v1", "cron_run_sessions_v1"}
	if db.RequireEventFeatures(db.SupportedEventFeatures, db.CronWorkflowArgvEventFeature) == nil {
		want = append(want, db.CronWorkflowArgvEventFeature)
	}
	require.ElementsMatch(t, want, body.EventFeatures)
	require.Contains(t, string(raw), project.UID)
	after, err := env.DB.UIEventCursor(t.Context())
	require.NoError(t, err)
	require.Equal(t, before, after)
}

type capabilitiesReadHost struct {
	projectID int64
	calls     []daemon.HostOperation
}

func (h *capabilitiesReadHost) Authorize(_ context.Context, r daemon.HostAccessRequest) (daemon.HostAccessDecision, error) {
	h.calls = append(h.calls, r.Operation)
	if r.Operation.Policy.Mutation || len(r.Operation.ProjectIDs) != 1 || r.Operation.ProjectIDs[0] != h.projectID {
		return daemon.HostAccessDecision{}, daemon.ErrHostAccessDenied
	}
	return daemon.HostAccessDecision{}, nil
}
func TestCronCapabilitiesProjectScopedHostRead(t *testing.T) {
	env := testenv.New(t)
	project, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	other, err := env.DB.CreateProject(t.Context(), "other-project")
	require.NoError(t, err)
	service, err := agentsview.NewService(config.ResolvedAgentsView{}, false)
	require.NoError(t, err)
	for _, op := range []struct {
		method, path, body, id string
		allowed                int
	}{
		{http.MethodGet, "/api/v1/projects/%d/cron/capabilities", "", "getCronCapabilities", http.StatusOK},
		{http.MethodPost, "/api/v1/projects/%d/cron/jobs/validate", `{"name":"Inspect","definition":{"version":1,"kind":"job","enabled":true,"trigger":{"kind":"manual"},"action":{"kind":"execute","prompt":"Review"},"issue":{"kind":"per-run","title":"Review"},"overlap":"forbid","catchup":"latest"}}`, "validateCronJob", http.StatusOK},
		{http.MethodGet, fmt.Sprintf("/api/v1/projects/%%d/cron/runs/%s/usage", cronHTTPUID(t)), "", "getCronRunUsage", http.StatusServiceUnavailable},
	} {
		t.Run(op.id, func(t *testing.T) {
			host := &capabilitiesReadHost{projectID: project.ID}
			server := daemon.NewServer(daemon.ServerConfig{DB: env.DB, HostAccess: host, AgentsView: service})
			t.Cleanup(func() { require.NoError(t, server.Close()) })
			for _, tc := range []struct {
				id   int64
				want int
			}{{project.ID, op.allowed}, {other.ID, http.StatusNotFound}} {
				request := httptest.NewRequestWithContext(t.Context(), op.method, fmt.Sprintf(op.path, tc.id), strings.NewReader(op.body))
				if op.body != "" {
					request.Header.Set("Content-Type", "application/json")
				}
				request = request.WithContext(daemon.WithPrincipal(request.Context(), daemon.Principal{Kind: daemon.PrincipalHost, Subject: "reader", Actor: "reader"}))
				recorder := httptest.NewRecorder()
				server.Handler().ServeHTTP(recorder, request)
				require.Equalf(t, tc.want, recorder.Code, "%s", recorder.Body.String())
			}
			require.Len(t, host.calls, 2)
			require.Equal(t, op.id, host.calls[0].ID)
			require.Equal(t, "read", string(host.calls[0].Policy.Capability))
			require.False(t, host.calls[0].Policy.Mutation)
		})
	}
}
