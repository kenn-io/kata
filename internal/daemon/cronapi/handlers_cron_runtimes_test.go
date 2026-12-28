package cronapi_test

import (
	"encoding/json/v2"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func runtimeHTTPBody() map[string]any {
	return map[string]any{"actor": "operator", "label": "example-worker", "adapter": "example"}
}

func TestCronRuntimeHTTP(t *testing.T) {
	now := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	registry := httpd.NewCronRuntimeRegistry(now, func() time.Time { return now })
	env := testenv.New(t, func(c *httpd.Config) { c.CronRuntimes = registry })
	p := daemontest.SeedProject(t, env, "example-project")
	other := daemontest.SeedProject(t, env, "other-project")
	path := fmt.Sprintf("/api/v1/projects/%d/cron/runtimes", p.ID)
	id := daemontest.CronHTTPUID(t)
	status, raw := daemontest.CronHTTP(t, env, http.MethodGet, path, nil)
	require.Equalf(t, 200, status, "%s", raw)
	require.Contains(t, string(raw), `"runtimes":[]`)
	before, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	status, raw = daemontest.CronHTTP(t, env, http.MethodPut, path+"/"+id, runtimeHTTPBody())
	require.Equalf(t, 200, status, "%s", raw)
	var response api.BeatCronRuntimeResponse
	require.NoError(t, json.Unmarshal(raw, &response.Body))
	require.Equal(t, "live", response.Body.Runtime.Status)
	status, raw = daemontest.CronHTTP(t, env, http.MethodGet, path, nil)
	require.Equal(t, 200, status)
	require.Contains(t, string(raw), id)
	status, raw = daemontest.CronHTTP(t, env, http.MethodGet, fmt.Sprintf("/api/v1/projects/%d/cron/runtimes", other.ID), nil)
	require.Equal(t, 200, status)
	require.NotContains(t, string(raw), id)
	after, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	require.Equal(t, before, after, "heartbeats never produce events")
}

func TestCronRuntimeHTTPValidationAndCapacity(t *testing.T) {
	now := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	registry := httpd.NewCronRuntimeRegistry(now, func() time.Time { return now })
	registry.MaxEntries = 4
	env := testenv.New(t, func(c *httpd.Config) { c.CronRuntimes = registry })
	p := daemontest.SeedProject(t, env, "example-project")
	path := fmt.Sprintf("/api/v1/projects/%d/cron/runtimes/", p.ID)
	for _, tc := range []struct {
		name  string
		patch map[string]any
		field string
	}{
		{"blank label", map[string]any{"label": " "}, "label"},
		{"empty state", map[string]any{"state": ""}, "state"},
		{"zero interval", map[string]any{"interval_seconds": 0}, "interval_seconds"},
		{"interval below minimum", map[string]any{"interval_seconds": 9}, "interval_seconds"},
		{"interval above maximum", map[string]any{"interval_seconds": 3601}, "interval_seconds"},
		{"unknown field", map[string]any{"unknown": true}, "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := runtimeHTTPBody()
			maps.Copy(body, tc.patch)
			status, raw := daemontest.CronHTTP(t, env, http.MethodPut, path+daemontest.CronHTTPUID(t), body)
			require.Equal(t, http.StatusBadRequest, status, string(raw))
			var response api.ErrorEnvelope
			require.NoError(t, json.Unmarshal(raw, &response))
			require.Equal(t, "validation", response.Error.Code)
			require.Contains(t, response.Error.Message, tc.field)
		})
	}
	canonicalBody := runtimeHTTPBody()
	canonicalBody["interval_seconds"] = 60
	canonicalBody["state"] = "active"
	for _, id := range []string{strings.ToLower(daemontest.CronHTTPUID(t)), "invalid"} {
		status, raw := daemontest.CronHTTP(t, env, http.MethodPut, path+id, canonicalBody)
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		var response api.ErrorEnvelope
		require.NoError(t, json.Unmarshal(raw, &response))
		require.Equal(t, "validation", response.Error.Code)
		require.Contains(t, response.Error.Message, "runtime identity")
	}
	for range 4 {
		_, err := registry.Beat(p.ID, daemontest.CronHTTPUID(t), "operator", cron.RuntimeBeat{Label: "worker", Adapter: "example"})
		require.NoError(t, err)
	}
	status, raw := daemontest.CronHTTP(t, env, http.MethodPut, path+daemontest.CronHTTPUID(t), runtimeHTTPBody())
	require.Equal(t, http.StatusTooManyRequests, status, string(raw))
	var response api.ErrorEnvelope
	require.NoError(t, json.Unmarshal(raw, &response))
	require.Equal(t, "cron_runtime_limit", response.Error.Code)
}

func TestCronRuntimeHTTPBodyLimit(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	p := daemontest.SeedProject(t, env, "example-project")
	url := fmt.Sprintf("%s/api/v1/projects/%d/cron/runtimes/%s", env.URL, p.ID, daemontest.CronHTTPUID(t))
	raw, err := json.Marshal(runtimeHTTPBody())
	require.NoError(t, err)
	body := string(raw) + strings.Repeat(" ", cron.RuntimeBeatLimit-len(raw))
	response := daemontest.DoReqEnv(t, env, http.MethodPut, url, body, "")
	responseBody := daemontest.ReadClose(t, response)
	require.Equal(t, http.StatusOK, response.StatusCode, string(responseBody))

	response = daemontest.DoReqEnv(t, env, http.MethodPut, url, body+" ", "")
	responseBody = daemontest.ReadClose(t, response)
	require.Equal(t, http.StatusRequestEntityTooLarge, response.StatusCode, string(responseBody))
}

func TestCronRuntimeHTTPAuthority(t *testing.T) {
	for _, kind := range []string{"readonly", "identity"} {
		t.Run(kind, func(t *testing.T) {
			opts := []testenv.Option{testenv.WithAuthToken("tok"), testenv.WithRequireTokenIdentity()}
			token := "tok"
			want := 200
			if kind == "readonly" {
				opts = []testenv.Option{testenv.WithInsecureReadonly()}
				token = ""
				want = 401
			}
			env := testenv.New(t, opts...)
			p := daemontest.SeedProject(t, env, "example-project")
			path := fmt.Sprintf("/api/v1/projects/%d/cron/runtimes", p.ID)
			if kind == "identity" {
				_, _, err := env.DB.CreateAPIToken(t.Context(), db.CreateAPITokenParams{PlaintextToken: "identity-token", Actor: "bound-actor", AdminActor: db.BootstrapActor})
				require.NoError(t, err)
				token = "identity-token"
				want = 200
			}
			headers := map[string]string{}
			if token != "" {
				headers["Authorization"] = "Bearer " + token
			}
			if kind == "readonly" {
				resp, raw := daemontest.EnvDoRaw(t, env, http.MethodGet, path, nil, headers)
				require.Equalf(t, 200, resp.StatusCode, "%s", raw)
			}
			resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPut, path+"/"+daemontest.CronHTTPUID(t), runtimeHTTPBody(), headers)
			require.Equalf(t, want, resp.StatusCode, "%s", raw)
			if kind == "identity" {
				require.Contains(t, string(raw), `"actor":"bound-actor"`)
			}
		})
	}
}
