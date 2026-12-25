package cronapi_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/testenv"
)

// The operator's authenticated identity belongs to the event; the starter
// remains the immutable run actor, even when the request tries to spoof it.
func TestCronReapAuthenticatedOperator(t *testing.T) {
	env := testenv.New(t)
	p := daemontest.SeedProject(t, env, "example-project")
	job, _, err := env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: p.ID, Name: "Example job", Actor: "starter", Definition: daemontest.CronHTTPDefinition(t)})
	require.NoError(t, err)
	r, err := env.DB.ObserveCronRun(t.Context(), db.ObserveCronRun{ProjectID: p.ID, UID: daemontest.CronHTTPUID(t), JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID, Actor: "starter", Status: "running", Summary: cron.Summary{Version: 1, Message: "Existing evidence"}})
	require.NoError(t, err)
	token, _, err := env.DB.CreateAPIToken(t.Context(), db.CreateAPITokenParams{PlaintextToken: "example-operator-token", Actor: "operator", AdminActor: db.BootstrapActor})
	require.NoError(t, err)
	var revoke atomic.Bool
	store := reapFencedStore{Storage: env.DB, before: func(ctx context.Context) error {
		if !revoke.Load() {
			return nil
		}
		_, _, err := env.DB.RevokeAPIToken(ctx, token.ID, db.BootstrapActor)
		return err
	}}
	now := r.Run.UpdatedAt.Add(24 * time.Hour)
	app := testenv.NewServer(httpd.Config{DB: store, Broadcaster: env.Broadcaster, UIClock: func() time.Time { return now }, Auth: config.AuthConfig{Token: "tok", RequireTokenIdentity: true}})
	t.Cleanup(func() { require.NoError(t, app.Close()) })
	s := httptest.NewServer(app.Handler())
	t.Cleanup(s.Close)
	sub := env.Broadcaster.Subscribe(httpd.SubFilter{ProjectID: p.ID})
	defer sub.Unsub()
	raw, err := json.Marshal(map[string]any{"actor": "starter", "expected_revision": r.Run.Revision})
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, s.URL+fmt.Sprintf("/api/v1/projects/%d/cron/runs/%s/reap", p.ID, r.Run.UID), strings.NewReader(string(raw)))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer example-operator-token")
	req.Header.Set("Content-Type", "application/json")
	res, err := s.Client().Do(req)
	require.NoError(t, err)
	defer func() { require.NoError(t, res.Body.Close()) }()
	data, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	require.Equalf(t, 200, res.StatusCode, "%s", data)
	var out struct {
		Run    db.CronRun `json:"run"`
		Events []db.Event `json:"events"`
	}
	require.NoError(t, json.Unmarshal(data, &out))
	require.Equal(t, "starter", out.Run.Actor)
	require.Len(t, out.Events, 1)
	require.Equal(t, "operator", out.Events[0].Actor)
	select {
	case event := <-sub.Ch:
		require.Equal(t, out.Events[0].UID, event.Event.UID)
	default:
		t.Fatal("committed reap was not broadcast before response")
	}

	t.Run("revoked token is fenced", func(t *testing.T) {
		next, err := env.DB.ObserveCronRun(t.Context(), db.ObserveCronRun{ProjectID: p.ID, UID: daemontest.CronHTTPUID(t), JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID, Actor: "starter", Status: "running", Summary: cron.Summary{Version: 1}})
		require.NoError(t, err)
		revoke.Store(true)
		body := fmt.Sprintf(`{"actor":"starter","expected_revision":%d,"force":true}`, next.Run.Revision)
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, s.URL+fmt.Sprintf("/api/v1/projects/%d/cron/runs/%s/reap", p.ID, next.Run.UID), strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer example-operator-token")
		req.Header.Set("Content-Type", "application/json")
		res, err := s.Client().Do(req)
		require.NoError(t, err)
		data, err := io.ReadAll(res.Body)
		require.NoError(t, err)
		require.NoError(t, res.Body.Close())
		require.Equalf(t, 401, res.StatusCode, "%s", data)
		stored, err := env.DB.CronRun(t.Context(), p.ID, next.Run.UID)
		require.NoError(t, err)
		require.Equal(t, next.Run, stored)
	})
}

func TestCronReapConflictsAndForce(t *testing.T) {
	var now time.Time
	env := testenv.New(t, testenv.WithAuthToken("tok"), func(cfg *httpd.Config) { cfg.UIClock = func() time.Time { return now } })
	p := daemontest.SeedProject(t, env, "example-project")
	job, _, err := env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: p.ID, Name: "Example job", Actor: "starter", Definition: daemontest.CronHTTPDefinition(t)})
	require.NoError(t, err)
	r, err := env.DB.ObserveCronRun(t.Context(), db.ObserveCronRun{ProjectID: p.ID, UID: daemontest.CronHTTPUID(t), JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID, Actor: "starter", Status: "running", Summary: cron.Summary{Version: 1}})
	require.NoError(t, err)
	now = r.Run.UpdatedAt
	path := fmt.Sprintf("/api/v1/projects/%d/cron/runs/%s/reap", p.ID, r.Run.UID)
	body := map[string]any{"actor": "operator", "expected_revision": r.Run.Revision}
	status, raw := daemontest.CronHTTP(t, env, http.MethodPost, path, body)
	require.Equalf(t, 409, status, "%s", raw)
	require.Contains(t, string(raw), "cron_run_not_stale")
	require.Contains(t, string(raw), now.Add(24*time.Hour).Format(time.RFC3339Nano))
	body["force"] = true
	status, raw = daemontest.CronHTTP(t, env, http.MethodPost, path, body)
	require.Equalf(t, 200, status, "%s", raw)
	body["expected_revision"] = r.Run.Revision + 1
	status, raw = daemontest.CronHTTP(t, env, http.MethodPost, path, body)
	require.Equalf(t, 409, status, "%s", raw)
	require.Contains(t, string(raw), "cron_run_not_running")
}

// Malformed run paths have the same not-found behavior for show and reap.
func TestCronReapMalformedRunMatchesShow(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	p := daemontest.SeedProject(t, env, "example-project")
	path := fmt.Sprintf("/api/v1/projects/%d/cron/runs/not-a-uid", p.ID)
	status, raw := daemontest.CronHTTP(t, env, http.MethodGet, path, nil)
	require.Equalf(t, 404, status, "%s", raw)
	status, raw = daemontest.CronHTTP(t, env, http.MethodPost, path+"/reap", map[string]any{"actor": "operator", "expected_revision": 1})
	require.Equalf(t, 404, status, "%s", raw)
}

func TestCronReapUndecodableJobRequiresForce(t *testing.T) {
	var now time.Time
	env := testenv.New(t, testenv.WithAuthToken("tok"), func(cfg *httpd.Config) { cfg.UIClock = func() time.Time { return now } })
	p := daemontest.SeedProject(t, env, "example-project")
	job, _, err := env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: p.ID, Name: "Future job", Actor: "starter", Definition: daemontest.CronHTTPDefinition(t)})
	require.NoError(t, err)
	r, err := env.DB.ObserveCronRun(t.Context(), db.ObserveCronRun{ProjectID: p.ID, UID: daemontest.CronHTTPUID(t), JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID, Actor: "starter", Status: "running", Summary: cron.Summary{Version: 1}})
	require.NoError(t, err)
	_, err = env.DB.ExecContext(t.Context(), `UPDATE cron_jobs SET definition_json=$1 WHERE uid=$2`, `{"version":1,"unexpected":true}`, job.UID)
	require.NoError(t, err)
	now = r.Run.UpdatedAt.Add(25 * time.Hour)
	runPath := fmt.Sprintf("/api/v1/projects/%d/cron/runs/%s", p.ID, r.Run.UID)
	status, raw := daemontest.CronHTTP(t, env, http.MethodGet, runPath, nil)
	require.Equalf(t, 200, status, "%s", raw)
	require.NotContains(t, string(raw), `"staleness"`)
	body := map[string]any{"actor": "operator", "expected_revision": r.Run.Revision}
	status, raw = daemontest.CronHTTP(t, env, http.MethodPost, runPath+"/reap", body)
	require.Equalf(t, 409, status, "%s", raw)
	require.Contains(t, string(raw), "cron_run_unevaluated")
	body["force"] = true
	status, raw = daemontest.CronHTTP(t, env, http.MethodPost, runPath+"/reap", body)
	require.Equalf(t, 200, status, "%s", raw)
	require.Contains(t, string(raw), `"status":"unknown"`)
}

func TestCronReapFederationFeatureAdmission(t *testing.T) {
	sessionSummary := cron.Summary{
		Version:  1,
		Message:  "existing session progress",
		Sessions: &[]cron.Session{{Agent: "codex", SessionID: "00000000-0000-4000-8000-000000000001"}},
	}
	v2Summary := cron.Summary{
		Version: 1,
		Message: "existing structured progress",
		Reason:  "agent_quota",
	}
	bothSummary := cron.Summary{
		Version:  1,
		Message:  "existing combined progress",
		Reason:   "agent_quota",
		Sessions: &[]cron.Session{{Agent: "codex", SessionID: "00000000-0000-4000-8000-000000000002"}},
	}
	cases := []struct {
		name        string
		summary     cron.Summary
		hubSupport  string
		unreachable bool
		wantStatus  int
		wantCode    string
	}{
		{
			name:       "sessions blocked when hub lacks sessions",
			summary:    sessionSummary,
			hubSupport: db.CronEventFeature,
			wantStatus: http.StatusConflict,
			wantCode:   "unsupported_event_features",
		},
		{
			name:       "summary v2 blocked when hub lacks summary v2",
			summary:    v2Summary,
			hubSupport: db.CronEventFeature + "," + feddb.CronRunSessionsEventFeature,
			wantStatus: http.StatusConflict,
			wantCode:   "unsupported_event_features",
		},
		{
			name:       "combined blocked when hub lacks summary v2",
			summary:    bothSummary,
			hubSupport: db.CronEventFeature + "," + feddb.CronRunSessionsEventFeature,
			wantStatus: http.StatusConflict,
			wantCode:   "unsupported_event_features",
		},
		{
			name:        "sessions blocked when hub is unreachable",
			summary:     sessionSummary,
			unreachable: true,
			wantStatus:  http.StatusServiceUnavailable,
			wantCode:    "federation_offline",
		},
		{
			name:        "summary v2 blocked when hub is unreachable",
			summary:     v2Summary,
			unreachable: true,
			wantStatus:  http.StatusConflict,
			wantCode:    "unsupported_event_features",
		},
		{
			name:       "combined succeeds when hub supports both",
			summary:    bothSummary,
			hubSupport: feddb.SupportedEventFeatures,
			wantStatus: http.StatusOK,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := daemontest.NewCronForwardFixture(t, func(_ *daemontest.CronForwardFixture, cfg *httpd.Config) {
				base := cfg.FederationHubClient
				cfg.FederationHubClient = func(ctx context.Context, cred config.FederationCredential) (*http.Client, error) {
					client, err := base(ctx, cred)
					if err != nil {
						return nil, err
					}
					transport := client.Transport
					if transport == nil {
						transport = http.DefaultTransport
					}
					client.Transport = daemontest.OutcomeTransport(func(r *http.Request) (*http.Response, error) {
						if tc.unreachable {
							return nil, errors.New("hub unreachable")
						}
						resp, err := transport.RoundTrip(r)
						if err == nil && strings.HasSuffix(r.URL.Path, "/federation/metadata") {
							resp.Header.Set(feddb.EventFeaturesHeader, tc.hubSupport)
						}
						return resp, err
					})
					return client, nil
				}
			})
			job, _, err := f.Spoke.DB.PutCronJob(t.Context(), db.PutCronJob{
				ProjectID: f.Sp.ID, Actor: "starter", Name: "Review", Definition: daemontest.CronHTTPDefinition(t),
			})
			require.NoError(t, err)
			binding, err := f.Spoke.DB.FederationBindingByProject(t.Context(), f.Sp.ID)
			require.NoError(t, err)
			seedCtx := db.WithCronSummaryBinding(t.Context(), &binding)
			id := daemontest.CronHTTPUID(t)
			observed, err := f.Spoke.DB.ObserveCronRun(seedCtx, db.ObserveCronRun{
				ProjectID: f.Sp.ID, UID: id, JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID,
				Actor: "starter", Status: "running", Summary: tc.summary,
			})
			require.NoError(t, err)
			before, err := f.Spoke.DB.MaxEventID(t.Context())
			require.NoError(t, err)

			// Force only bypasses staleness; it never bypasses hub feature checks.
			path := fmt.Sprintf("/api/v1/projects/%d/cron/runs/%s/reap", f.Sp.ID, id)
			status, raw := daemontest.CronHTTP(t, f.Target, http.MethodPost, path, map[string]any{
				"actor":             "operator",
				"expected_revision": observed.Run.Revision,
				"force":             true,
			})
			require.Equalf(t, tc.wantStatus, status, "%s", raw)
			if tc.wantStatus == http.StatusOK {
				saved, err := f.Spoke.DB.CronRun(t.Context(), f.Sp.ID, id)
				require.NoError(t, err)
				require.Equal(t, "unknown", saved.Status)
				require.Equal(t, observed.Run.Actor, saved.Actor)
				require.Equal(t, tc.summary, saved.Summary)
			} else {
				require.Contains(t, string(raw), `"code":"`+tc.wantCode+`"`)
				saved, err := f.Spoke.DB.CronRun(t.Context(), f.Sp.ID, id)
				require.NoError(t, err)
				require.Equal(t, observed.Run, saved)
				after, err := f.Spoke.DB.MaxEventID(t.Context())
				require.NoError(t, err)
				require.Equal(t, before, after)
			}
		})
	}
}

type reapFencedStore struct {
	db.Storage
	before func(context.Context) error
}

func (s reapFencedStore) ReapCronRun(ctx context.Context, in db.ReapCronRun) (db.CronRunObservationResult, error) {
	if err := s.before(ctx); err != nil {
		return db.CronRunObservationResult{}, err
	}
	return s.Storage.ReapCronRun(ctx, in)
}
