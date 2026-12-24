package federationapi_test

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/federation/federationtest"
	"go.kenn.io/kata/internal/testenv"
)

func TestClaimNextReadyFederation(t *testing.T) {
	for _, relay := range []bool{false, true} {
		name := "direct"
		if relay {
			name = "relay"
		}
		t.Run(name, func(t *testing.T) {
			var target *testenv.Env
			var store db.Storage
			var project db.Project
			var issue db.Issue
			headers := map[string]string{"Idempotency-Key": "run-one"}
			if relay {
				root := federationtest.NewRecoveryRoot(t, "sqlite")
				node := federationtest.NewRelayMatrixNode(t, "sqlite", "local-member")
				i, _, err := root.Store.CreateIssue(db.WithRootAttribution(t.Context(), root.Signer, root.Account), db.CreateIssueParams{ProjectID: root.Project.ID, Author: root.Account, Title: "claim target"})
				require.NoError(t, err)
				federationtest.EnrollRelayMatrixReplica(t, root, node, "relay-project", false)
				federationtest.SyncRelayMatrixNode(t, node)
				target = &testenv.Env{URL: node.HTTP.URL, HTTP: node.HTTP.Client()}
				store, project, issue = node.Store, node.Project, i
				headers["Authorization"] = "Bearer " + node.UserToken
			} else {
				target, _, project, issue = directNextClaim(t, "")
				store = target.DB
			}
			claim := func() api.ClaimNextReadyIssueResponseBody {
				t.Helper()
				resp, raw := daemontest.EnvDoRaw(t, target, http.MethodPost, daemontest.ProjectPath(project.ID)+"/ready/actions/claim", map[string]any{"actor": "local-user", "ttl_seconds": 300}, headers)
				require.Equal(t, 200, resp.StatusCode, string(raw))
				var out api.ClaimNextReadyIssueResponseBody
				require.NoError(t, json.Unmarshal(raw, &out))
				return out
			}
			first := claim()
			require.True(t, first.Changed)
			require.True(t, first.Held)
			require.Equal(t, issue.UID, first.Issue.UID)
			require.False(t, claim().Changed)
			delete(headers, "Idempotency-Key")
			require.Nil(t, claim().Issue)
			_, err := store.LeaveFederationReplica(t.Context(), project.ID)
			require.NoError(t, err)
			headers["Idempotency-Key"] = "run-one"
			replay := claim()
			require.False(t, replay.Changed)
			require.NotNil(t, replay.Issue)
			require.Equal(t, issue.UID, replay.Issue.UID)
		})
	}
}

func directNextClaim(t *testing.T, mode string) (*testenv.Env, *testenv.Env, db.Project, db.Issue) {
	t.Helper()
	hub, spoke, hp, sp, issue, token := daemontest.CreateClaimForwardingPair(t, "claim,pull,push")
	endpoint := hub.URL
	if mode == "denied" {
		token = "invalid-token"
	}
	if mode == "old" || mode == "lost" {
		upstream, err := url.Parse(hub.URL)
		require.NoError(t, err)
		proxy := httputil.NewSingleHostReverseProxy(upstream)
		var dropped atomic.Bool
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if mode == "old" && strings.HasSuffix(r.URL.Path, "/federation/metadata") {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte("{}"))
				return
			}
			if mode == "lost" && strings.HasSuffix(r.URL.Path, "/ready/actions/claim") && !dropped.Swap(true) {
				proxy.ServeHTTP(httptest.NewRecorder(), r)
				w.Header().Set("Content-Length", "100")
				w.WriteHeader(200)
				_, _ = w.Write([]byte("{"))
				return
			}
			proxy.ServeHTTP(w, r)
		}))
		t.Cleanup(server.Close)
		endpoint = server.URL
		daemontest.SetClaimBindingHubURL(t, spoke, sp.ID, endpoint)
	}
	require.NoError(t, config.WriteFederationCredential(sp.UID, config.FederationCredential{HubURL: endpoint, HubProjectID: hp.ID, Token: token, Actor: "tester", Capabilities: "claim,pull,push"}))
	cfg := daemontest.ForwardingTestConfig(httpd.Config{DB: spoke.DB})
	cfg.FederationPullOnce = func(ctx context.Context, b db.FederationBinding, c config.FederationCredential) error {
		return federation.SyncFederationPullOnlyOnce(ctx, spoke.DB, b, c)
	}
	if mode == "busy" {
		push := cfg.FederationPushPending
		cfg.FederationPushPending = func(ctx context.Context, b db.FederationBinding, c config.FederationCredential) error {
			_, _, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: sp.ID, Author: "tester", Title: "Later work"})
			if err != nil {
				return err
			}
			return push(ctx, b, c)
		}
	}
	srv := testenv.NewServer(cfg)
	t.Cleanup(func() { require.NoError(t, srv.Close()) })
	server := httptest.NewServer(srv.Handler())
	t.Cleanup(server.Close)
	return &testenv.Env{URL: server.URL, HTTP: server.Client(), DB: spoke.DB}, hub, sp, issue
}

func TestClaimNextReadyFederationPush(t *testing.T) {
	target, hub, sp, issue := directNextClaim(t, "busy")
	local, err := target.DB.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	_, _, _, err = target.DB.CloseIssue(t.Context(), local.ID, "done", "tester", "", nil)
	require.NoError(t, err)
	resp, raw := daemontest.EnvDoRaw(t, target, http.MethodPost, daemontest.ProjectPath(sp.ID)+"/ready/actions/claim", map[string]any{"actor": "tester", "ttl_seconds": 300}, nil)
	require.Equal(t, 200, resp.StatusCode, string(raw))
	require.Contains(t, string(raw), `"issue":null`)
	current, err := hub.DB.IssueByID(t.Context(), issue.ID)
	require.NoError(t, err)
	require.Equal(t, "closed", current.Status)
}

func TestClaimNextReadyFederationFailure(t *testing.T) {
	for _, mode := range []string{"old", "lost"} {
		t.Run(mode, func(t *testing.T) {
			target, hub, sp, issue := directNextClaim(t, mode)
			claim := func() (*http.Response, []byte) {
				return daemontest.EnvDoRaw(t, target, http.MethodPost, daemontest.ProjectPath(sp.ID)+"/ready/actions/claim", map[string]any{"actor": "tester", "ttl_seconds": 300}, map[string]string{"Idempotency-Key": "run-one"})
			}
			resp, raw := claim()
			current, err := hub.DB.IssueByID(t.Context(), issue.ID)
			require.NoError(t, err)
			if mode == "old" {
				daemontest.AssertAPIError(t, resp.StatusCode, raw, 409, "federated_claim_next_unsupported")
				require.Nil(t, current.Owner)
				return
			}
			daemontest.AssertAPIError(t, resp.StatusCode, raw, 504, api.CodeClaimPending)
			require.Contains(t, string(raw), "same --idempotency-key")
			require.NotNil(t, current.Owner)
			resp, raw = claim()
			require.Equal(t, 200, resp.StatusCode, string(raw))
			require.Contains(t, string(raw), issue.UID)
			require.Contains(t, string(raw), `"changed":false`)
		})
	}
}

func TestClaimNextReadyRelayPushBoundary(t *testing.T) {
	root := federationtest.NewRecoveryRoot(t, "sqlite")
	node := federationtest.NewRelayMatrixNode(t, "sqlite", "local-member")
	federationtest.EnrollRelayMatrixReplica(t, root, node, "relay-project", false)
	federationtest.SyncRelayMatrixNode(t, node)
	initial, _, err := node.Store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: node.Project.ID, Title: "Existing work", Author: node.Account})
	require.NoError(t, err)
	original := root.Handler.Load()
	var added atomic.Bool
	var handler http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/federation/metadata") && !added.Swap(true) {
			_, _, err := node.Store.CreateIssue(r.Context(), db.CreateIssueParams{ProjectID: node.Project.ID, Title: "Later work", Author: node.Account})
			if err != nil {
				t.Error(err)
			}
		}
		(*original).ServeHTTP(w, r)
	})
	root.Handler.Store(&handler)
	target := &testenv.Env{URL: node.HTTP.URL, HTTP: node.HTTP.Client()}
	resp, raw := daemontest.EnvDoRaw(t, target, http.MethodPost, daemontest.ProjectPath(node.Project.ID)+"/ready/actions/claim", map[string]any{"ttl_seconds": 300}, map[string]string{"Authorization": "Bearer " + node.UserToken})
	require.Equal(t, 200, resp.StatusCode, string(raw))
	require.True(t, added.Load())
	require.Contains(t, string(raw), initial.UID)
	events, err := root.Store.EventsAfter(t.Context(), db.EventsAfterParams{ProjectID: root.Project.ID, Types: []string{"issue.created"}, Limit: 2})
	require.NoError(t, err)
	require.Len(t, events, 1)
}

func TestClaimNextReadyMissingCredential(t *testing.T) {
	target, _, sp, _ := directNextClaim(t, "")
	require.NoError(t, config.DeleteFederationCredential(sp.UID))
	resp, raw := daemontest.EnvDoRaw(t, target, http.MethodPost, daemontest.ProjectPath(sp.ID)+"/ready/actions/claim", map[string]any{"actor": "local", "ttl_seconds": 300}, nil)
	daemontest.AssertAPIError(t, resp.StatusCode, raw, 503, "federation_offline")
	require.Contains(t, string(raw), "federation claim credentials are unavailable")
}

func TestClaimNextReadyDenied(t *testing.T) {
	target, _, sp, _ := directNextClaim(t, "denied")
	resp, raw := daemontest.EnvDoRaw(t, target, http.MethodPost, daemontest.ProjectPath(sp.ID)+"/ready/actions/claim", map[string]any{"actor": "local", "ttl_seconds": 300}, nil)
	daemontest.AssertAPIError(t, resp.StatusCode, raw, 502, "hub_credential_rejected")
}

func TestClaimNextReadyQuarantine(t *testing.T) {
	target, _, sp, _ := directNextClaim(t, "")
	_, event, err := target.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: sp.ID, Author: "tester", Title: "Blocked push"})
	require.NoError(t, err)
	_, err = target.DB.RecordFederationQuarantine(t.Context(), db.RecordFederationQuarantineParams{ProjectID: sp.ID, Direction: db.FederationQuarantineDirectionPush, FirstEventID: event.ID, LastEventID: event.ID, EventUIDs: []string{event.UID}, Error: "poison", CreatedAt: time.Now().UTC()})
	require.NoError(t, err)
	resp, raw := daemontest.EnvDoRaw(t, target, http.MethodPost, daemontest.ProjectPath(sp.ID)+"/ready/actions/claim", map[string]any{"actor": "local", "ttl_seconds": 300}, nil)
	daemontest.AssertAPIError(t, resp.StatusCode, raw, 409, "federation_push_quarantined")
}
