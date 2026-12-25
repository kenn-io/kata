package cronapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/uid"
)

// Session-bearing observations are admitted only after the hub confirms support,
// and a permanent enrollment or project mismatch must not masquerade as an
// offline hub. Rows that succeed (the supported hub, and a session-free
// observation while the hub client is unavailable) record the run; every other
// row rejects it and leaves no run or event behind.
func TestCronSessionProbeClassifiesHubFailures(t *testing.T) {
	env := testenv.New(t)
	store := env.DB
	for _, tc := range []struct {
		name                                  string
		status                                int
		features                              string
		wrongID, wrongUID, transport, changed bool
		pushOff, clientErr, sessionFree       bool
		retryAfter                            string
		wantStatus                            int
		wantCode, wantText                    string
	}{
		{name: "supported", status: 200, wantStatus: 200},
		// The binding gate refuses before any hub contact.
		{name: "push disabled", pushOff: true, wantStatus: 409, wantCode: "federated_read_only", wantText: "run sessions"},
		// The client factory fails before any request, unlike the transport row below.
		{name: "client factory error", clientErr: true, wantStatus: 503, wantCode: "federation_offline"},
		{name: "session-free with unavailable hub", clientErr: true, sessionFree: true, wantStatus: 200},
		{name: "unauthorized", status: 401, wantStatus: 409, wantCode: "federation_credential_conflict"},
		{name: "forbidden", status: 403, wantStatus: 409, wantCode: "federation_credential_conflict"},
		{name: "signing required", status: 428, wantStatus: 428, wantCode: "hub_signing_required", wantText: "signed"},
		{name: "rate limited", status: 429, retryAfter: "7", wantStatus: 429, wantCode: "server_busy"},
		{name: "missing project", status: 404, wantStatus: 409, wantCode: "federation_binding_conflict"},
		{name: "wrong ID", status: 200, wrongID: true, wantStatus: 409, wantCode: "federation_binding_conflict"},
		{name: "wrong UID", status: 200, wrongUID: true, wantStatus: 409, wantCode: "federation_binding_conflict"},
		{name: "binding changed", status: 200, changed: true, wantStatus: 503, wantCode: "federation_offline"},
		{name: "unsupported", status: 200, features: db.CronEventFeature, wantStatus: 409, wantCode: "unsupported_event_features"},
		{name: "unavailable", status: 503, wantStatus: 503, wantCode: "federation_offline"},
		{name: "transport", transport: true, wantStatus: 503, wantCode: "federation_offline"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			projectUID, err := uid.New()
			require.NoError(t, err)
			project, err := store.CreateProject(t.Context(), "probe-"+projectUID)
			require.NoError(t, err)
			definition := cron.JobDefinition{Version: 1, Kind: "job", Trigger: cron.Trigger{Kind: "manual"}, Action: cron.Action{Kind: "execute", Prompt: "Review"}, Issue: &cron.IssuePolicy{Kind: "per-run", Title: "Review"}, Overlap: "forbid", Catchup: "skip"}
			job, _, err := store.PutCronJob(t.Context(), db.PutCronJob{ProjectID: project.ID, Name: "Review", Actor: "worker", Definition: definition})
			require.NoError(t, err)
			hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.changed {
					binding, err := store.FederationBindingByProject(t.Context(), project.ID)
					if err != nil {
						http.Error(w, "binding read failed", 500)
						return
					}
					binding.PushEnabled = false
					_, err = store.UpsertFederationBinding(t.Context(), binding)
					if err != nil {
						http.Error(w, "binding write failed", 500)
						return
					}
				}
				if tc.status != http.StatusOK {
					if tc.retryAfter != "" {
						w.Header().Set("Retry-After", tc.retryAfter)
					}
					http.Error(w, "private-hub-response", tc.status)
					return
				}
				id, projectUID := int64(42), project.UID
				if tc.wrongID {
					id++
				}
				if tc.wrongUID {
					projectUID = "01HZNQ7VFPK1XGD8R5MABCD4EX"
				}
				advertised := feddb.SupportedEventFeatures
				if tc.features != "" {
					advertised = tc.features
				}
				w.Header().Set(feddb.EventFeaturesHeader, advertised)
				_, _ = fmt.Fprintf(w, `{"project_id":%d,"project_uid":%q}`, id, projectUID)
			}))
			t.Cleanup(hub.Close)
			if tc.transport {
				hub.Close()
			}
			_, err = store.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: hub.URL, HubProjectID: 42, HubProjectUID: project.UID, Actor: "worker", Enabled: true, PushEnabled: !tc.pushOff})
			require.NoError(t, err)
			credentials := daemontest.NewReplicaCredentialStore()
			credentials.Put(project.UID, config.FederationCredential{HubURL: hub.URL, HubProjectID: 42, Token: "private-enrollment-token", Actor: "worker"})
			cfg := daemontest.ForwardingTestConfig(httpd.Config{DB: store, FederationCredentials: credentials})
			cfg.FederationHubClient = func(context.Context, config.FederationCredential) (*http.Client, error) {
				if tc.clientErr {
					return nil, errors.New("hub client unavailable")
				}
				return hub.Client(), nil
			}
			server := testenv.NewServer(cfg)
			t.Cleanup(func() { require.NoError(t, server.Close()) })
			web := httptest.NewServer(server.Handler())
			t.Cleanup(web.Close)
			before, err := store.EventsAfter(t.Context(), db.EventsAfterParams{ProjectID: project.ID, Limit: 100})
			require.NoError(t, err)
			runUID, err := uid.New()
			require.NoError(t, err)
			summary := `{"version":1,"sessions_incomplete":true}`
			if tc.sessionFree {
				summary = `{"version":1}`
			}
			body := fmt.Sprintf(`{"job_uid":%q,"definition_event_uid":%q,"actor":"worker","status":"succeeded","expected_revision":0,"summary":%s}`, job.UID, job.DefinitionEventUID, summary)
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, fmt.Sprintf("%s/api/v1/projects/%d/cron/runs/%s", web.URL, project.ID, runUID), bytes.NewBufferString(body))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")
			resp, err := web.Client().Do(req)
			require.NoError(t, err)
			raw, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
			require.Equal(t, tc.wantStatus, resp.StatusCode, string(raw))
			if tc.wantStatus == http.StatusOK {
				run, err := store.CronRun(t.Context(), project.ID, runUID)
				require.NoError(t, err)
				require.Equal(t, !tc.sessionFree, run.Summary.HasSessions())
				return
			}
			var result api.ErrorEnvelope
			require.NoError(t, json.Unmarshal(raw, &result))
			require.Equal(t, tc.wantCode, result.Error.Code)
			if tc.retryAfter != "" {
				require.Equal(t, tc.retryAfter, resp.Header.Get("Retry-After"))
			} else {
				require.NotEmpty(t, result.Error.Hint)
			}
			require.NotContains(t, string(raw), "private-enrollment-token")
			require.NotContains(t, string(raw), "private-hub-response")
			require.Contains(t, result.Error.Message, tc.wantText)
			require.NotContains(t, string(raw), "native recurring")
			_, err = store.CronRun(t.Context(), project.ID, runUID)
			require.ErrorIs(t, err, db.ErrNotFound)
			after, err := store.EventsAfter(t.Context(), db.EventsAfterParams{ProjectID: project.ID, Limit: 100})
			require.NoError(t, err)
			require.Equal(t, before, after)
		})
	}
}

// A lost-response retry of an already-committed session-bearing observation
// must return the stored replay even when the hub is offline, without writing
// a duplicate event, while a fresh or changed observation still requires hub
// admission.
func TestCronSessionOfflineHubReplaysStoredObservation(t *testing.T) {
	env := testenv.New(t)
	store := env.DB
	projectUID, err := uid.New()
	require.NoError(t, err)
	project, err := store.CreateProject(t.Context(), "replay-"+projectUID)
	require.NoError(t, err)
	definition := cron.JobDefinition{Version: 1, Kind: "job", Trigger: cron.Trigger{Kind: "manual"}, Action: cron.Action{Kind: "execute", Prompt: "Review"}, Issue: &cron.IssuePolicy{Kind: "per-run", Title: "Review"}, Overlap: "forbid", Catchup: "skip"}
	job, _, err := store.PutCronJob(t.Context(), db.PutCronJob{ProjectID: project.ID, Name: "Review", Actor: "worker", Definition: definition})
	require.NoError(t, err)
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(feddb.EventFeaturesHeader, feddb.SupportedEventFeatures)
		_, _ = fmt.Fprintf(w, `{"project_id":42,"project_uid":%q}`, project.UID)
	}))
	t.Cleanup(hub.Close)
	_, err = store.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: hub.URL, HubProjectID: 42, HubProjectUID: project.UID, Actor: "worker", Enabled: true, PushEnabled: true})
	require.NoError(t, err)
	credentials := daemontest.NewReplicaCredentialStore()
	credentials.Put(project.UID, config.FederationCredential{HubURL: hub.URL, HubProjectID: 42, Token: "enrollment-token", Actor: "worker"})
	cfg := daemontest.ForwardingTestConfig(httpd.Config{DB: store, FederationCredentials: credentials})
	cfg.FederationHubClient = func(context.Context, config.FederationCredential) (*http.Client, error) {
		return hub.Client(), nil
	}
	server := testenv.NewServer(cfg)
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	web := httptest.NewServer(server.Handler())
	t.Cleanup(web.Close)

	runUID, err := uid.New()
	require.NoError(t, err)
	put := func(body string) (*http.Response, []byte) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, fmt.Sprintf("%s/api/v1/projects/%d/cron/runs/%s", web.URL, project.ID, runUID), bytes.NewBufferString(body))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		resp, err := web.Client().Do(req)
		require.NoError(t, err)
		raw, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		return resp, raw
	}

	firstBody := fmt.Sprintf(`{"job_uid":%q,"definition_event_uid":%q,"actor":"worker","status":"running","expected_revision":0,"summary":{"version":1,"sessions":[{"agent":"codex","session_id":"00000000-0000-4000-8000-000000000001","step":"main"}],"sessions_incomplete":true}}`, job.UID, job.DefinitionEventUID)
	resp, raw := put(firstBody)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	var firstResult struct {
		Replayed bool             `json:"replayed"`
		Events   []map[string]any `json:"events"`
		Run      struct {
			Revision int64          `json:"revision"`
			Summary  map[string]any `json:"summary"`
		} `json:"run"`
	}
	require.NoError(t, json.Unmarshal(raw, &firstResult))
	require.False(t, firstResult.Replayed)
	require.Len(t, firstResult.Events, 1)

	eventsAfterFirst, err := store.EventsAfter(t.Context(), db.EventsAfterParams{ProjectID: project.ID, Limit: 100})
	require.NoError(t, err)

	// Take the hub offline and retry the identical observation.
	hub.Close()
	resp, raw = put(firstBody)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	var retryResult struct {
		Replayed bool             `json:"replayed"`
		Events   []map[string]any `json:"events"`
		Run      struct {
			Revision int64          `json:"revision"`
			Summary  map[string]any `json:"summary"`
		} `json:"run"`
	}
	require.NoError(t, json.Unmarshal(raw, &retryResult))
	require.True(t, retryResult.Replayed)
	require.Empty(t, retryResult.Events)
	require.Equal(t, firstResult.Run.Summary, retryResult.Run.Summary)
	require.Equal(t, firstResult.Run.Revision, retryResult.Run.Revision)

	eventsAfterRetry, err := store.EventsAfter(t.Context(), db.EventsAfterParams{ProjectID: project.ID, Limit: 100})
	require.NoError(t, err)
	require.Len(t, eventsAfterRetry, len(eventsAfterFirst), "exact replay must not append an event")

	// A changed session-bearing write while the hub is offline still fails closed.
	changedBody := fmt.Sprintf(`{"job_uid":%q,"definition_event_uid":%q,"actor":"worker","status":"succeeded","expected_revision":%d,"summary":{"version":1,"sessions":[{"agent":"codex","session_id":"00000000-0000-4000-8000-000000000001","step":"main"}],"sessions_incomplete":true}}`, job.UID, job.DefinitionEventUID, firstResult.Run.Revision)
	resp, raw = put(changedBody)
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode, string(raw))
	var errEnvelope api.ErrorEnvelope
	require.NoError(t, json.Unmarshal(raw, &errEnvelope))
	require.Equal(t, "federation_offline", errEnvelope.Error.Code)

	eventsAfterReject, err := store.EventsAfter(t.Context(), db.EventsAfterParams{ProjectID: project.ID, Limit: 100})
	require.NoError(t, err)
	require.Len(t, eventsAfterReject, len(eventsAfterFirst))
}
