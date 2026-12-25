package cronapi_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/federationcoord"
	"go.kenn.io/kata/internal/federationsigning"
	"go.kenn.io/kata/internal/testenv"
)

func TestCronSummaryCapabilitiesAndAPI(t *testing.T) {
	env := testenv.New(t)
	project := daemontest.SeedProject(t, env, "example-project")
	status, raw := daemontest.CronHTTP(t, env, http.MethodGet, fmt.Sprintf("/api/v1/projects/%d/cron/capabilities", project.ID), nil)
	require.Equal(t, 200, status, string(raw))
	var caps struct {
		EventFeatures []string `json:"event_features"`
	}
	require.NoError(t, json.Unmarshal(raw, &caps))
	require.ElementsMatch(t, []string{"cron_run_summary_v2", "cron_v1", "cron_run_skipped_v1", "cron_run_sessions_v1", "cron_workflow_argv_v1"}, caps.EventFeatures)
	job, _, err := env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: project.ID, Actor: "operator", Name: "Review", Definition: daemontest.CronHTTPDefinition(t)})
	require.NoError(t, err)
	summary := map[string]any{"version": 1, "reason": "agent_quota", "trigger": "request", "usage": map[string]any{"model": "model-large", "cost_micros": 0, "currency": "USD"}, "steps": []any{map[string]any{"key": "review", "status": "failed", "exit_code": 0}}, "log_ref": "urn:example:run"}
	path := fmt.Sprintf("/api/v1/projects/%d/cron/runs/%s", project.ID, daemontest.CronHTTPUID(t))
	body := map[string]any{"actor": "operator", "job_uid": job.UID, "definition_event_uid": job.DefinitionEventUID, "status": "failed", "summary": summary, "expected_revision": 0}
	status, raw = daemontest.CronHTTP(t, env, http.MethodPut, path, body)
	require.Equal(t, 200, status, string(raw))
	var observed api.ObserveCronRunResponse
	require.NoError(t, json.Unmarshal(raw, &observed.Body))
	require.Equal(t, "agent_quota", observed.Body.Run.Summary.Reason)
	require.Equal(t, "request", observed.Body.Run.Summary.Trigger)
	require.NotNil(t, observed.Body.Run.Summary.Usage.CostMicros)
	status, raw = daemontest.CronHTTP(t, env, http.MethodPut, path, body)
	require.Equal(t, 200, status, string(raw))
	require.NoError(t, json.Unmarshal(raw, &observed.Body))
	require.True(t, observed.Body.Replayed)
	for _, invalid := range []any{nil, "", "INVALID"} {
		summary["reason"] = invalid
		status, raw = daemontest.CronHTTP(t, env, http.MethodPut, path, body)
		require.Equal(t, 400, status, string(raw))
	}
	delete(summary, "reason")
	for _, invalid := range []any{nil, "", "Scheduled", "unknown"} {
		summary["trigger"] = invalid
		status, raw = daemontest.CronHTTP(t, env, http.MethodPut, path, body)
		require.Equal(t, 400, status, string(raw))
	}
}

func TestCronSummarySpokeAdmission(t *testing.T) {
	for _, mode := range []string{"supports", "old", "trigger-old", "offline", "redirect", "credential-mismatch", "rejoin", "oversized", "v1"} {
		t.Run(mode, func(t *testing.T) {
			calls := 0
			f := daemontest.NewCronForwardFixture(t, func(f *daemontest.CronForwardFixture, cfg *httpd.Config) {
				// Spokes record fresh runs only after opting in to local execution.
				cfg.CronExecution = config.CronConfig{ReplicaExecute: "all"}
				if mode == "credential-mismatch" {
					cred := f.Credential
					cred.HubURL = "https://other.daemon.example"
					require.NoError(t, config.WriteFederationCredential(f.Sp.UID, cred))
				}
				cfg.FederationHubClient = func(_ context.Context, cred config.FederationCredential) (*http.Client, error) {
					require.Equal(t, f.Credential.HubURL, cred.HubURL)
					return &http.Client{Transport: daemontest.OutcomeTransport(func(r *http.Request) (*http.Response, error) {
						calls++
						if mode == "offline" {
							return nil, errors.New("fixture offline")
						}
						require.True(t, strings.HasSuffix(r.URL.Path, "/federation/metadata"))
						status := 200
						h := http.Header{feddb.EventFeaturesHeader: []string{"cron_run_summary_v2,cron_v1"}}
						if mode == "old" || mode == "trigger-old" {
							h.Set(feddb.EventFeaturesHeader, "cron_v1")
						}
						if mode == "redirect" {
							status = 302
							h.Set("Location", "https://other.daemon.example/metadata")
						}
						if mode == "rejoin" {
							binding, err := f.Spoke.DB.FederationBindingByProject(t.Context(), f.Sp.ID)
							require.NoError(t, err)
							binding.HubProjectID++
							_, err = f.Spoke.DB.UpsertFederationBinding(t.Context(), binding)
							require.NoError(t, err)
						}
						body := `{}`
						if mode == "oversized" {
							// Valid JSON isolates the size gate from JSON validation.
							body = `{}` + strings.Repeat(" ", federationsigning.MaxBodyBytes-1)
						}
						return &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
					})}, nil
				}
			})
			job, _, err := f.Spoke.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: f.Sp.ID, Actor: "tester", Name: "Review", Definition: daemontest.CronHTTPDefinition(t)})
			require.NoError(t, err)
			summary := map[string]any{"version": 1, "reason": "failed"}
			if mode == "trigger-old" {
				summary = map[string]any{"version": 1, "trigger": "request"}
			}
			if mode == "v1" {
				delete(summary, "reason")
			}
			id := daemontest.CronHTTPUID(t)
			before, err := f.Spoke.DB.MaxEventID(t.Context())
			require.NoError(t, err)
			status, raw := daemontest.CronHTTP(t, f.Target, http.MethodPut, fmt.Sprintf("/api/v1/projects/%d/cron/runs/%s", f.Sp.ID, id), map[string]any{"actor": "tester", "job_uid": job.UID, "definition_event_uid": job.DefinitionEventUID, "status": "failed", "summary": summary, "expected_revision": 0})
			if mode == "supports" || mode == "v1" {
				require.Equal(t, 200, status, string(raw))
			} else {
				require.Equal(t, 409, status, string(raw))
				require.Contains(t, string(raw), "unsupported_event_features")
				_, err = f.Spoke.DB.CronRun(t.Context(), f.Sp.ID, id)
				require.ErrorIs(t, err, db.ErrNotFound)
				after, err := f.Spoke.DB.MaxEventID(t.Context())
				require.NoError(t, err)
				require.Equal(t, before, after)
			}
			if mode == "v1" || mode == "credential-mismatch" {
				require.Zero(t, calls)
			} else {
				require.Equal(t, 1, calls)
			}
		})
	}
}

func TestCronSummaryAdmissionRechecksSupportAndReleasesCoordination(t *testing.T) {
	support, calls := true, 0
	f := daemontest.NewCronForwardFixture(t, func(_ *daemontest.CronForwardFixture, cfg *httpd.Config) {
		// Spokes record fresh runs only after opting in to local execution.
		cfg.CronExecution = config.CronConfig{ReplicaExecute: "all"}
		cfg.FederationHubClient = func(context.Context, config.FederationCredential) (*http.Client, error) {
			return &http.Client{Transport: daemontest.OutcomeTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				headers := http.Header{}
				if support {
					headers.Set(feddb.EventFeaturesHeader, feddb.SupportedEventFeatures)
				} else {
					headers.Set(feddb.EventFeaturesHeader, db.CronEventFeature)
				}
				return &http.Response{StatusCode: 200, Header: headers, Body: io.NopCloser(strings.NewReader(`{}`)), Request: r}, nil
			})}, nil
		}
	})
	job, _, err := f.Spoke.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: f.Sp.ID, Actor: "tester", Name: "Review", Definition: daemontest.CronHTTPDefinition(t)})
	require.NoError(t, err)
	body := map[string]any{"actor": "tester", "job_uid": job.UID, "definition_event_uid": job.DefinitionEventUID, "status": "failed", "summary": map[string]any{"version": 1, "steps": []any{}}, "expected_revision": 0}
	for _, supported := range []bool{true, false, true} {
		support = supported
		id := daemontest.CronHTTPUID(t)
		before, err := f.Spoke.DB.MaxEventID(t.Context())
		require.NoError(t, err)
		status, raw := daemontest.CronHTTP(t, f.Target, http.MethodPut, fmt.Sprintf("/api/v1/projects/%d/cron/runs/%s", f.Sp.ID, id), body)
		if support {
			require.Equal(t, 200, status, string(raw))
		} else {
			require.Equal(t, 409, status, string(raw))
			_, err := f.Spoke.DB.CronRun(t.Context(), f.Sp.ID, id)
			require.ErrorIs(t, err, db.ErrNotFound)
			after, err := f.Spoke.DB.MaxEventID(t.Context())
			require.NoError(t, err)
			require.Equal(t, before, after)
		}
	}
	require.Equal(t, 3, calls, "a previous success or failure does not bypass the next probe")
}

func TestCronSummaryAdmissionBusyRequestsRetry(t *testing.T) {
	calls := 0
	f := daemontest.NewCronForwardFixture(t, func(_ *daemontest.CronForwardFixture, cfg *httpd.Config) {
		// Spokes record fresh runs only after opting in to local execution.
		cfg.CronExecution = config.CronConfig{ReplicaExecute: "all"}
		cfg.FederationHubClient = func(context.Context, config.FederationCredential) (*http.Client, error) {
			return &http.Client{Transport: daemontest.OutcomeTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{feddb.EventFeaturesHeader: []string{feddb.SupportedEventFeatures}}, Body: io.NopCloser(strings.NewReader(`{}`)), Request: r}, nil
			})}, nil
		}
	})
	job, _, err := f.Spoke.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: f.Sp.ID, Actor: "tester", Name: "Review", Definition: daemontest.CronHTTPDefinition(t)})
	require.NoError(t, err)
	release, err := federationcoord.BeginRebind(t.Context(), federationcoord.Key(f.Spoke.DB.InstanceUID(), f.Sp.ID), f.Spoke.DB, f.Sp.ID)
	require.NoError(t, err)
	defer release()

	id := daemontest.CronHTTPUID(t)
	before, err := f.Spoke.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	status, raw := daemontest.CronHTTP(t, f.Target, http.MethodPut, fmt.Sprintf("/api/v1/projects/%d/cron/runs/%s", f.Sp.ID, id), map[string]any{
		"actor": "tester", "job_uid": job.UID, "definition_event_uid": job.DefinitionEventUID, "status": "failed",
		"summary": map[string]any{"version": 1, "reason": "failed"}, "expected_revision": 0,
	})
	require.Equal(t, http.StatusServiceUnavailable, status, string(raw))
	require.Contains(t, string(raw), "federation_busy")
	require.NotContains(t, string(raw), "unsupported_event_features")
	require.Zero(t, calls, "a busy endpoint must not probe the hub")
	_, err = f.Spoke.DB.CronRun(t.Context(), f.Sp.ID, id)
	require.ErrorIs(t, err, db.ErrNotFound)
	after, err := f.Spoke.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	require.Equal(t, before, after)
}
