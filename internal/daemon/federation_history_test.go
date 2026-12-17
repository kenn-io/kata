package daemon_test

import (
	"context"
	"encoding/json/v2"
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
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/testenv"
)

func TestFederationHistoryAudit(t *testing.T) {
	ctx := t.Context()
	var uid string
	var reset atomic.Bool
	var unknown atomic.Bool
	var unsupported atomic.Bool
	var status atomic.Int32
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/projects/42/federation/events", r.URL.Path)
		assert.Equal(t, uid, r.URL.Query().Get("issue_uid"))
		assert.Equal(t, db.SupportedEventFeatures, r.Header.Get("X-Kata-Event-Features"))
		assert.Equal(t, "1", r.URL.Query().Get("limit"))
		if code := status.Load(); code != 0 {
			if code == -1 {
				conn, _, err := w.(http.Hijacker).Hijack()
				if err == nil {
					_ = conn.Close()
				}
				return
			}
			if code == -2 {
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, `{bad`)
				return
			}
			w.WriteHeader(int(code))
			_, _ = fmt.Fprint(w, "secret hub response")
			return
		}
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
			eventUID := "01HZNQ7VFPK1XGD8R5MABCD4H1"
			hash, err := db.RemoteEventContentHash(db.RemoteEvent{EventUID: eventUID, IssueUID: &uid, Type: "issue.edited", Actor: "alice"})
			require.NoError(t, err)
			_, _ = fmt.Fprintf(w, `{"events":[{"event_id":3,"event_uid":%q,"issue_uid":%q,"type":"issue.edited","actor":"alice","content_hash":%q,"future_field":true}],"next_after_id":3}`, eventUID, uid, hash)
			return
		}
		id := 3
		if r.URL.Query().Get("after_id") == "3" {
			id = 7
		} else if r.URL.Query().Get("after_id") == "7" {
			id = 12
		}
		w.Header().Set("Content-Type", "application/json")
		eventUID := fmt.Sprintf("01HZNQ7VFPK1XGD8R5MABCD4H%d", id)
		hash, err := db.RemoteEventContentHash(db.RemoteEvent{EventUID: eventUID, IssueUID: &uid, Type: "issue.edited", Actor: "alice"})
		require.NoError(t, err)
		_, _ = fmt.Fprintf(w, `{"events":[{"event_id":%d,"event_uid":%q,"issue_uid":%q,"type":"issue.edited","content_hash":%q,"actor":"alice"}],"next_after_id":%d}`, id, eventUID, uid, hash, id)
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
			Complete bool  `json:"complete"`
			Ack      int64 `json:"acknowledged_through_event_id"`
		} `json:"transfer"`
		Events []struct {
			EventID int64 `json:"event_id"`
			Actor   string
			Payload map[string]any
		} `json:"events"`
	}
	envPostJSON(t, env, path+"?limit=1", nil, &out)
	require.False(t, out.Transfer.Complete)
	require.Equal(t, int64(3), out.Transfer.Ack)
	envPostJSON(t, env, path+"?limit=1", nil, &out)
	require.False(t, out.Transfer.Complete)
	require.Len(t, out.Events, 1)
	require.Equal(t, int64(7), out.Events[0].EventID)
	envPostJSON(t, env, path+"?limit=1", nil, &out)
	require.Empty(t, out.Events)
	envGetJSON(t, env, path, &out)
	require.Len(t, out.Events, 2)
	require.Equal(t, "alice", out.Events[0].Actor)
	require.Empty(t, out.Events[0].Payload)
	_, err = env.DB.ExecContext(ctx, `UPDATE federation_history_events SET envelope=$1 WHERE hub_event_id=$2`, `{"future_field":true}`, 3)
	require.NoError(t, err)
	respUnknown, _ := envGetRaw(t, env, path)
	require.Equal(t, http.StatusConflict, respUnknown.StatusCode)
	valid, err := json.Marshal(map[string]any{"event_id": 3, "actor": "alice", "payload": map[string]any{}})
	require.NoError(t, err)
	_, err = env.DB.ExecContext(ctx, `UPDATE federation_history_events SET envelope=$1 WHERE hub_event_id=$2`, valid, 3)
	require.NoError(t, err)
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
	for _, tc := range []struct {
		status int32
		code   string
	}{
		{401, "federation_history_unauthorized"}, {403, "federation_history_forbidden"},
		{404, "federation_history_hub_not_found"}, {500, "federation_history_unavailable"},
		{-1, "federation_history_unavailable"}, {-2, "invalid_hub_response"},
	} {
		status.Store(tc.status)
		resp, body = envDoRaw(t, env, http.MethodPost, path+"?limit=1", nil, nil)
		require.Equal(t, http.StatusBadGateway, resp.StatusCode)
		require.Contains(t, string(body), tc.code)
		require.NotContains(t, string(body), "secret hub response")
		checkpoint, readErr := env.DB.FederationHistory(ctx, p.ID, uid, 0, 1)
		require.NoError(t, readErr)
		require.Zero(t, checkpoint.Transfer.AcknowledgedThroughEventID)
		require.Empty(t, checkpoint.Events)
	}
	status.Store(0)
	unsupported.Store(true)
	resp, body = envDoRaw(t, env, http.MethodPost, path+"?limit=1", nil, nil)
	require.Equal(t, http.StatusBadGateway, resp.StatusCode)
	require.Contains(t, string(body), "federation_history_unsupported_features")
	unsupported.Store(false)
	unknown.Store(true)
	resp, body = envDoRaw(t, env, http.MethodPost, path+"?limit=1", nil, nil)
	require.Equal(t, http.StatusBadGateway, resp.StatusCode)
	require.Contains(t, string(body), "invalid_hub_response")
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

func TestFederationHistoryRealHub(t *testing.T) {
	ctx := t.Context()
	hub, hp, issue, _ := nativeCronEnrollmentFixture(t)
	_, _, err := hub.DB.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "tester", Body: "Older update"})
	require.NoError(t, err)
	_, _, _, err = hub.DB.CloseIssue(ctx, issue.ID, "done", "tester", "Completed fixture work", nil)
	require.NoError(t, err)
	_, reopened, _, err := hub.DB.ReopenIssue(ctx, issue.ID, "tester")
	require.NoError(t, err)
	// Exercise a valid empty-object event on the real hub wire with its matching hash.
	hash, err := db.EventContentHash(db.EventHashInput{UID: reopened.UID, OriginInstanceUID: reopened.OriginInstanceUID, ProjectUID: reopened.ProjectUID, IssueUID: reopened.IssueUID, RelatedIssueUID: reopened.RelatedIssueUID, Type: reopened.Type, Actor: reopened.Actor, HLCPhysicalMS: reopened.HLCPhysicalMS, HLCCounter: reopened.HLCCounter, CreatedAt: reopened.CreatedAt.UTC().Format(db.EventTimestampFormat), Payload: []byte(`{}`)})
	require.NoError(t, err)
	_, err = hub.DB.ExecContext(ctx, `UPDATE events SET payload=$1, content_hash=$2 WHERE id=$3`, `{}`, hash, reopened.ID)
	require.NoError(t, err)
	credentials := newReplicaCredentialStore()
	spoke := testenv.New(t, func(cfg *daemon.ServerConfig) {
		cfg.FederationCredentials = credentials
		cfg.FederationHubClient = federation.CredentialHTTPClient
	})
	sp, err := spoke.DB.CreateProjectWithUID(ctx, "spoke-project", hp.UID)
	require.NoError(t, err)
	_, _, err = spoke.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: sp.ID, UID: issue.UID, Title: "Current", Author: "tester"})
	require.NoError(t, err)
	grant := createClaimEnrollment(t, hub, hp.ID, spoke.DB.InstanceUID(), "pull")
	_, err = spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: sp.ID, Role: db.FederationRoleSpoke, HubURL: hub.URL, HubProjectID: hp.ID, HubProjectUID: hp.UID, Actor: "tester", Enabled: true, ReplayHorizonEventID: 100})
	require.NoError(t, err)
	credential := config.FederationCredential{HubURL: hub.URL, HubProjectID: hp.ID, Token: "invalid", Actor: "tester", Capabilities: "pull", AllowInsecure: true}
	require.NoError(t, credentials.StoreFederationCredential(ctx, sp.UID, credential))
	path := fmt.Sprintf("/api/v1/projects/%d/issues/%s/federation/history", sp.ID, issue.UID)
	livePath := fmt.Sprintf("/api/v1/projects/%d/events?issue=%s", sp.ID, issue.UID)
	_, before := envGetRaw(t, spoke, livePath)
	resp, _ := envDoRaw(t, spoke, http.MethodPost, path+"?limit=1", nil, nil)
	require.Equal(t, http.StatusBadGateway, resp.StatusCode)
	var out struct {
		Transfer struct {
			Complete bool  `json:"complete"`
			Ack      int64 `json:"acknowledged_through_event_id"`
		} `json:"transfer"`
		Events []struct {
			EventID int64          `json:"event_id"`
			Payload map[string]any `json:"payload"`
		} `json:"events"`
	}
	envGetJSON(t, spoke, path, &out)
	require.Zero(t, out.Transfer.Ack)
	credential.Token = grant.Token
	require.NoError(t, credentials.StoreFederationCredential(ctx, sp.UID, credential))
	var firstID int64
	var originalHash string
	err = hub.DB.QueryRowContext(ctx, `SELECT id, content_hash FROM events WHERE issue_uid=$1 ORDER BY id LIMIT 1`, issue.UID).Scan(&firstID, &originalHash)
	require.NoError(t, err)
	_, err = hub.DB.ExecContext(ctx, `UPDATE events SET content_hash=$1 WHERE id=$2`, "0000000000000000000000000000000000000000000000000000000000000000", firstID)
	require.NoError(t, err)
	resp, raw := envDoRaw(t, spoke, http.MethodPost, path+"?limit=1", nil, nil)
	require.Equal(t, http.StatusBadGateway, resp.StatusCode, string(raw))
	require.Contains(t, string(raw), "invalid_hub_response")
	_, err = hub.DB.ExecContext(ctx, `UPDATE events SET content_hash=$1 WHERE id=$2`, originalHash, firstID)
	require.NoError(t, err)
	var last int64
	count := 0
	seenEmpty := false
	for range 10 {
		resp, raw := envDoRaw(t, spoke, http.MethodPost, path+"?limit=1", nil, nil)
		require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
		require.NoError(t, json.Unmarshal(raw, &out))
		for _, event := range out.Events {
			require.Greater(t, event.EventID, last)
			last = event.EventID
			if event.EventID == reopened.ID {
				require.Empty(t, event.Payload)
				seenEmpty = true
			}
			count++
		}
		if out.Transfer.Complete {
			break
		}
	}
	require.True(t, out.Transfer.Complete)
	require.GreaterOrEqual(t, count, 2)
	require.True(t, seenEmpty)
	_, after := envGetRaw(t, spoke, livePath)
	require.JSONEq(t, string(before), string(after))
}

func TestFederationHistoryHostBoundary(t *testing.T) {
	f := newCronForwardFixture(t, func(_ *cronForwardFixture, cfg *daemon.ServerConfig) { cfg.HostAccess = &hostAccess{} })
	ctx := t.Context()
	path := fmt.Sprintf("/api/v1/projects/%d/issues/%s/federation/history", f.sp.ID, f.parent.UID)
	require.NoError(t, f.spoke.DB.PutFederationHistoryPage(ctx, db.FederationHistoryPage{Transfer: db.FederationHistoryTransfer{ProjectID: f.sp.ID, IssueUID: f.parent.UID, HorizonEventID: 1}}))
	resp, _ := envGetRaw(t, f.spoke, path)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodDelete} {
		resp, _ = envDoRaw(t, f.target, method, path, nil, map[string]string{"X-Kata-Confirm": "CLEAR FEDERATION AUDIT HISTORY"})
		require.Equal(t, http.StatusNotFound, resp.StatusCode, method)
	}
}
