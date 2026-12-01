package daemon_test

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/db/pgstore/pgstoretest"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/testenv"
)

func TestClaimPushPartialAcknowledgementPostgres(t *testing.T) {
	ctx := t.Context()
	hub := testenv.New(t)
	hubProject, _ := createClaimHubIssue(t, hub)
	target, err := url.Parse(hub.URL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	var ingests, claims atomic.Int32
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/federation/events:ingest") && ingests.Add(1) == 2 {
			http.Error(w, "ingest failed", http.StatusServiceUnavailable)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/actions/claim") {
			claims.Add(1)
		}
		r.Host = target.Host
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(front.Close)
	dsn, cleanup := pgstoretest.NewDatabase(t, ctx)
	t.Cleanup(cleanup)
	store, err := pgstore.Open(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	cfg := daemon.ServerConfig{DB: store}
	cfg.FederationPushPending = federation.DirectSpokePushPending(store, cfg.Publish().Events)
	spokeDaemon := daemon.NewServer(cfg)
	t.Cleanup(func() { _ = spokeDaemon.Close() })
	server := httptest.NewServer(spokeDaemon.Handler())
	t.Cleanup(server.Close)
	project, err := store.CreateProjectWithUID(ctx, "spoke-project", hubProject.UID)
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: front.URL, HubProjectID: hubProject.ID, HubProjectUID: hubProject.UID, ReplayHorizonEventID: 1, Actor: "tester", Enabled: true, PushEnabled: true})
	require.NoError(t, err)
	enrollment := createClaimEnrollment(t, hub, hubProject.ID, store.InstanceUID(), "claim,push")
	require.NoError(t, config.WriteFederationCredential(project.UID, config.FederationCredential{HubURL: front.URL, HubProjectID: hubProject.ID, Token: enrollment.Token, Capabilities: "claim,push"}))
	var firstUID string
	for i := range 35 {
		_, event, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Earlier " + strconv.Itoa(i), Body: strings.Repeat("example issue body\n", 1536), Author: "tester"})
		require.NoError(t, err)
		if i == 0 {
			firstUID = event.UID
		}
	}
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Target", Author: "tester"})
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+issuePathRef(project.ID, issue.ShortID, "actions/claim"), bytes.NewBufferString(`{"actor":"tester","ttl_seconds":120}`))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assertAPIError(t, resp.StatusCode, raw, http.StatusServiceUnavailable, "federation_offline")
	require.EqualValues(t, 2, ingests.Load())
	require.Zero(t, claims.Load())
	binding, err := store.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	require.Positive(t, binding.PushCursorEventID)
	acked, err := store.IsFederationEventAcknowledged(ctx, project.ID, firstUID)
	require.NoError(t, err)
	require.True(t, acked)
	pending, err := store.PendingFederationPushEvents(ctx, project.ID, store.InstanceUID(), binding.PushCursorEventID, 1000)
	require.NoError(t, err)
	require.NotEmpty(t, pending)
}
