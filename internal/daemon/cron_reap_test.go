package daemon_test

import (
	"context"
	"encoding/json/v2"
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
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

// The operator's authenticated identity belongs to the event; the starter
// remains the immutable run actor, even when the request tries to spoof it.
func TestCronReapAuthenticatedOperator(t *testing.T) {
	env := testenv.New(t)
	p := seedProject(t, env, "example-project")
	job, _, err := env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: p.ID, Name: "Example job", Actor: "starter", Definition: cronHTTPDefinition(t)})
	require.NoError(t, err)
	r, err := env.DB.ObserveCronRun(t.Context(), db.ObserveCronRun{ProjectID: p.ID, UID: cronHTTPUID(t), JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID, Actor: "starter", Status: "running", Summary: cron.Summary{Version: 1, Message: "Existing evidence"}})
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
	app := daemon.NewServer(daemon.ServerConfig{DB: store, Broadcaster: env.Broadcaster, UIClock: func() time.Time { return now }, Auth: config.AuthConfig{Token: "tok", RequireTokenIdentity: true}})
	t.Cleanup(func() { require.NoError(t, app.Close()) })
	s := httptest.NewServer(app.Handler())
	t.Cleanup(s.Close)
	sub := env.Broadcaster.Subscribe(daemon.SubFilter{ProjectID: p.ID})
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
		next, err := env.DB.ObserveCronRun(t.Context(), db.ObserveCronRun{ProjectID: p.ID, UID: cronHTTPUID(t), JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID, Actor: "starter", Status: "running", Summary: cron.Summary{Version: 1}})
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
	env := testenv.New(t, testenv.WithAuthToken("tok"), func(cfg *daemon.ServerConfig) { cfg.UIClock = func() time.Time { return now } })
	p := seedProject(t, env, "example-project")
	job, _, err := env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: p.ID, Name: "Example job", Actor: "starter", Definition: cronHTTPDefinition(t)})
	require.NoError(t, err)
	r, err := env.DB.ObserveCronRun(t.Context(), db.ObserveCronRun{ProjectID: p.ID, UID: cronHTTPUID(t), JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID, Actor: "starter", Status: "running", Summary: cron.Summary{Version: 1}})
	require.NoError(t, err)
	now = r.Run.UpdatedAt
	path := fmt.Sprintf("/api/v1/projects/%d/cron/runs/%s/reap", p.ID, r.Run.UID)
	body := map[string]any{"actor": "operator", "expected_revision": r.Run.Revision}
	status, raw := cronHTTP(t, env, http.MethodPost, path, body)
	require.Equalf(t, 409, status, "%s", raw)
	require.Contains(t, string(raw), "cron_run_not_stale")
	require.Contains(t, string(raw), now.Add(24*time.Hour).Format(time.RFC3339Nano))
	body["force"] = true
	status, raw = cronHTTP(t, env, http.MethodPost, path, body)
	require.Equalf(t, 200, status, "%s", raw)
	body["expected_revision"] = r.Run.Revision + 1
	status, raw = cronHTTP(t, env, http.MethodPost, path, body)
	require.Equalf(t, 409, status, "%s", raw)
	require.Contains(t, string(raw), "cron_run_not_running")
}

// Malformed run paths have the same not-found behavior for show and reap.
func TestCronReapMalformedRunMatchesShow(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	p := seedProject(t, env, "example-project")
	path := fmt.Sprintf("/api/v1/projects/%d/cron/runs/not-a-uid", p.ID)
	status, raw := cronHTTP(t, env, http.MethodGet, path, nil)
	require.Equalf(t, 404, status, "%s", raw)
	status, raw = cronHTTP(t, env, http.MethodPost, path+"/reap", map[string]any{"actor": "operator", "expected_revision": 1})
	require.Equalf(t, 404, status, "%s", raw)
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
