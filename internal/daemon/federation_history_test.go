package daemon_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestFederationHistoryAudit(t *testing.T) {
	ctx := t.Context()
	var uid string
	var reset atomic.Bool
	var unknown atomic.Bool
	var unsupported atomic.Bool
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/projects/42/federation/events", r.URL.Path)
		assert.Equal(t, uid, r.URL.Query().Get("issue_uid"))
		assert.Equal(t, db.SupportedEventFeatures, r.Header.Get("X-Kata-Event-Features"))
		assert.Equal(t, "1", r.URL.Query().Get("limit"))
		if unsupported.Load() {
			w.Header().Set(db.RequiredEventFeaturesHeader, "future_feature_v999")
		}
		if reset.Load() {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"events":[],"reset_required":true,"reset_after_id":12}`)
			return
		}
		if unknown.Load() {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"events":[{"event_id":3,"event_uid":"01HZNQ7VFPK1XGD8R5MABCD4H1","issue_uid":%q,"content_hash":"hash","future_field":true}],"next_after_id":3}`, uid)
			return
		}
		id := 3
		if r.URL.Query().Get("after_id") == "3" {
			id = 12
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"events":[{"event_id":%d,"event_uid":"01HZNQ7VFPK1XGD8R5MABCD4H1","issue_uid":%q,"type":"issue.edited","content_hash":"hash","actor":"alice","payload":{}}],"next_after_id":%d}`, id, uid, id)
	}))
	defer hub.Close()
	credentials := newReplicaCredentialStore()
	env := testenv.New(t, func(cfg *daemon.ServerConfig) {
		cfg.FederationCredentials = credentials
		cfg.FederationHubClient = func(context.Context, config.FederationCredential) (*http.Client, error) { return hub.Client(), nil }
	})
	p, err := env.DB.CreateProject(ctx, "audit-spoke")
	require.NoError(t, err)
	issue, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: "Current", Author: "tester"})
	require.NoError(t, err)
	uid = issue.UID
	b, err := env.DB.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: p.ID, Role: db.FederationRoleSpoke, HubURL: hub.URL, HubProjectID: 42, HubProjectUID: p.UID, ReplayHorizonEventID: 10, PullCursorEventID: 15, Actor: "tester", Enabled: true})
	require.NoError(t, err)
	require.NoError(t, credentials.StoreFederationCredential(ctx, p.UID, config.FederationCredential{HubURL: hub.URL, HubProjectID: 42, Token: "test"}))
	path := fmt.Sprintf("/api/v1/projects/%d/issues/%s/federation/history", p.ID, uid)
	var out struct {
		Transfer struct {
			Complete bool
			Ack      int64 `json:"acknowledged_through_event_id"`
		}
		Events []struct {
			Actor   string
			Payload map[string]any
		}
	}
	envPostJSON(t, env, path+"?limit=1", nil, &out)
	require.False(t, out.Transfer.Complete)
	require.Equal(t, int64(3), out.Transfer.Ack)
	envPostJSON(t, env, path+"?limit=1", nil, &out)
	require.True(t, out.Transfer.Complete)
	envGetJSON(t, env, path, &out)
	require.Len(t, out.Events, 1)
	require.Equal(t, "alice", out.Events[0].Actor)
	require.NotNil(t, out.Events[0].Payload)
	_, err = env.DB.ExecContext(ctx, `UPDATE issues SET deleted_at=$1 WHERE uid=$2`, "2026-01-01T00:00:00Z", uid)
	require.NoError(t, err)
	respDeleted, _ := envGetRaw(t, env, path)
	require.Equal(t, http.StatusOK, respDeleted.StatusCode)
	respDeleted, _ = envDoRaw(t, env, http.MethodPost, path+"?limit=1", nil, nil)
	require.Equal(t, http.StatusOK, respDeleted.StatusCode)
	current, err := env.DB.FederationBindingByProject(ctx, p.ID)
	require.NoError(t, err)
	require.Equal(t, b, current)
	got, err := env.DB.IssueByUID(ctx, uid, db.IncludeDeletedYes)
	require.NoError(t, err)
	require.Equal(t, issue.Title, got.Title)
	resp, _ := envDoRaw(t, env, http.MethodDelete, path, nil, nil)
	require.GreaterOrEqual(t, resp.StatusCode, 400)
	resp, body := envDoRaw(t, env, http.MethodDelete, path, nil, map[string]string{"X-Kata-Confirm": "CLEAR FEDERATION AUDIT HISTORY"})
	require.Equal(t, 200, resp.StatusCode, string(body))
	resp, _ = envGetRaw(t, env, path)
	require.Equal(t, 404, resp.StatusCode)
	unsupported.Store(true)
	resp, _ = envDoRaw(t, env, http.MethodPost, path+"?limit=1", nil, nil)
	require.Equal(t, http.StatusBadGateway, resp.StatusCode)
	unsupported.Store(false)
	unknown.Store(true)
	resp, _ = envDoRaw(t, env, http.MethodPost, path+"?limit=1", nil, nil)
	require.Equal(t, http.StatusBadGateway, resp.StatusCode)
	unknown.Store(false)
	reset.Store(true)
	resp, _ = envDoRaw(t, env, http.MethodPost, path+"?limit=1", nil, nil)
	require.Equal(t, http.StatusConflict, resp.StatusCode)
	envGetJSON(t, env, path, &out)
	require.False(t, out.Transfer.Complete)
	require.Zero(t, out.Transfer.Ack)
	require.Empty(t, out.Events)
	_, err = env.DB.ExecContext(ctx, `UPDATE federation_bindings SET replay_horizon_event_id=$1 WHERE project_id=$2`, 11, p.ID)
	require.NoError(t, err)
	resp, _ = envGetRaw(t, env, path)
	require.Equal(t, http.StatusConflict, resp.StatusCode)
	resp, _ = envDoRaw(t, env, http.MethodPost, path+"?limit=1", nil, nil)
	require.Equal(t, http.StatusConflict, resp.StatusCode)
}
