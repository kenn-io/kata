package federationapi_test

import (
	"context"
	"encoding/json/jsontext"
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
	"go.kenn.io/kata/internal/uid"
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
				rec := httptest.NewRecorder()
				proxy.ServeHTTP(rec, r)
				var metadata map[string]jsontext.Value
				if err := json.Unmarshal(rec.Body.Bytes(), &metadata); err != nil {
					t.Error(err)
					http.Error(w, err.Error(), http.StatusInternalServerError)
					return
				}
				delete(metadata, "claim_next_ready")
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(rec.Code)
				if err := json.MarshalWrite(w, metadata); err != nil {
					t.Error(err)
				}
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

func TestClaimNextReadyKeyBelongsToOneSpoke(t *testing.T) {
	target, hub, sp, first := directNextClaim(t, "")
	second, _, err := hub.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: first.ProjectID, Author: "tester", Title: "Second"})
	require.NoError(t, err)
	claim := func(env *testenv.Env, projectID int64, token, key string) (int, []byte) {
		headers := map[string]string{"Idempotency-Key": key}
		if token != "" {
			headers["Authorization"] = "Bearer " + token
		}
		resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ProjectPath(projectID)+"/ready/actions/claim", map[string]any{"actor": "tester", "ttl_seconds": 300}, headers)
		return resp.StatusCode, raw
	}
	other, err := uid.New()
	require.NoError(t, err)
	enrolled := daemontest.CreateClaimEnrollment(t, hub, first.ProjectID, other, "claim,pull,push")
	status, raw := claim(hub, first.ProjectID, enrolled.Token, "shared")
	require.Equal(t, 200, status, string(raw))
	require.Contains(t, string(raw), `"changed":true`)

	again, err := hub.DB.CreateFederationEnrollment(t.Context(), db.CreateFederationEnrollmentParams{Token: "new-token", SpokeInstanceUID: other, ProjectID: &first.ProjectID, Capabilities: "claim,pull,push", Actor: "tester"})
	require.NoError(t, err)
	status, raw = claim(hub, first.ProjectID, again.Token, "shared")
	require.Equal(t, 200, status, string(raw))
	require.Contains(t, string(raw), `"changed":false`)

	status, raw = claim(target, sp.ID, "", "shared")
	daemontest.AssertAPIError(t, status, raw, 409, "idempotency_mismatch")
	status, raw = claim(target, sp.ID, "", "mine")
	require.Equal(t, 200, status, string(raw))
	require.Contains(t, string(raw), `"changed":true`)
	owned, err := hub.DB.IssueByID(t.Context(), second.ID)
	require.NoError(t, err)
	require.NotNil(t, owned.Owner)

	_, err = target.DB.LeaveFederationReplica(t.Context(), sp.ID)
	require.NoError(t, err)
	status, raw = claim(target, sp.ID, "", "shared")
	daemontest.AssertAPIError(t, status, raw, 409, "idempotency_mismatch")
	status, raw = claim(target, sp.ID, "", "mine")
	require.Equal(t, 200, status, string(raw))
	require.Contains(t, string(raw), `"changed":false`)
}

func TestClaimNextReadyWithMovedIssueHistory(t *testing.T) {
	target, hub, sp, issue := directNextClaim(t, "")
	moved, _, err := hub.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: issue.ProjectID, Author: "tester", Title: "Moved away"})
	require.NoError(t, err)
	elsewhere := daemontest.CreateFederatedHubProject(t, hub, "elsewhere")
	_, err = hub.DB.MoveIssueProject(t.Context(), db.MoveIssueProjectIn{IssueID: moved.ID, FromProjectID: issue.ProjectID, ToProjectID: elsewhere.ID, IfMatchRev: moved.Revision, Actor: "tester"})
	require.NoError(t, err)
	resp, raw := daemontest.EnvDoRaw(t, target, http.MethodPost, daemontest.ProjectPath(sp.ID)+"/ready/actions/claim", map[string]any{"actor": "tester", "ttl_seconds": 300}, nil)
	require.Equal(t, 200, resp.StatusCode, string(raw))
	require.Contains(t, string(raw), issue.UID)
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
	for _, tc := range []struct {
		mode   string
		status int
		code   string
	}{
		{"old", 409, "federated_claim_next_unsupported"},
		{"lost", 504, api.CodeClaimPending},
		{"missing", 503, "federation_offline"},
		{"denied", 502, "hub_credential_rejected"},
		{"quarantine", 409, "federation_push_quarantined"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			target, hub, sp, issue := directNextClaim(t, tc.mode)
			switch tc.mode {
			case "missing":
				require.NoError(t, config.DeleteFederationCredential(sp.UID))
			case "quarantine":
				_, event, err := target.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: sp.ID, Author: "tester", Title: "Blocked push"})
				require.NoError(t, err)
				_, err = target.DB.RecordFederationQuarantine(t.Context(), db.RecordFederationQuarantineParams{ProjectID: sp.ID, Direction: db.FederationQuarantineDirectionPush, FirstEventID: event.ID, LastEventID: event.ID, EventUIDs: []string{event.UID}, Error: "poison", CreatedAt: time.Now().UTC()})
				require.NoError(t, err)
			}

			claim := func() (*http.Response, []byte) {
				return daemontest.EnvDoRaw(t, target, http.MethodPost, daemontest.ProjectPath(sp.ID)+"/ready/actions/claim", map[string]any{"actor": "tester", "ttl_seconds": 300}, map[string]string{"Idempotency-Key": "run-one"})
			}
			resp, raw := claim()
			current, err := hub.DB.IssueByID(t.Context(), issue.ID)
			require.NoError(t, err)
			daemontest.AssertAPIError(t, resp.StatusCode, raw, tc.status, tc.code)
			if tc.mode == "missing" {
				require.Contains(t, string(raw), "federation claim credentials are unavailable")
			}
			if tc.mode != "lost" {
				require.Nil(t, current.Owner)
				return
			}
			require.Contains(t, string(raw), "same --idempotency-key")
			require.NotNil(t, current.Owner)
			resp, raw = claim()
			require.Equal(t, 200, resp.StatusCode, string(raw))
			require.Contains(t, string(raw), issue.UID)
			require.Contains(t, string(raw), `"changed":false`)
		})
	}
}

func TestClaimNextReadyFederationTeammate(t *testing.T) {
	spoke, hub, sp, issue := directNextClaim(t, "")
	resp, raw := daemontest.EnvDoRaw(t, spoke, http.MethodPost, daemontest.ProjectPath(sp.ID)+"/ready/actions/claim",
		map[string]any{"actor": "local-user", "ttl_seconds": 300},
		map[string]string{"X-Kata-Teammate": "worker-1"})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))

	for name, store := range map[string]db.Storage{"hub": hub.DB, "spoke": spoke.DB} {
		events, err := store.EventsAfter(t.Context(), db.EventsAfterParams{
			IssueUID: issue.UID, Types: []string{"issue.assigned"}, Limit: 10,
		})
		require.NoError(t, err, name)
		require.Len(t, events, 1, name)
		require.Contains(t, events[0].Payload, `"attributed_teammate":"worker-1"`, name)
	}
}

func TestSpokeTimedClaimDeniedCachesLeaseForReady(t *testing.T) {
	spoke, hub, sp, firstIssue := directNextClaim(t, "")
	hubProject, err := hub.DB.ProjectByUID(t.Context(), sp.UID)
	require.NoError(t, err)

	// Make firstIssue P0 and create a P1 free issue on the hub, then sync to the spoke.
	p0 := int64(0)
	_, _, _, err = hub.DB.UpdatePriority(t.Context(), firstIssue.ID, &p0, "setup")
	require.NoError(t, err)
	p1 := int64(1)
	secondIssue, _, err := hub.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: hubProject.ID, Title: "Unleased fallback task", Author: "setup", Priority: &p1,
	})
	require.NoError(t, err)

	// Sync the new issue and priority down to the spoke.
	binding, err := spoke.DB.FederationBindingByProject(t.Context(), sp.ID)
	require.NoError(t, err)
	cred, ok, err := config.DefaultFederationCredentialStore().FederationCredential(t.Context(), sp.UID)
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, federation.SyncFederationPullOnlyOnce(t.Context(), spoke.DB, binding, cred))

	// Another peer acquires a live lease on the P0 issue on the hub (without owning it).
	otherPeerUID, err := uid.New()
	require.NoError(t, err)
	_, err = hub.DB.AcquireClaim(t.Context(), db.AcquireClaimParams{
		ProjectID: hubProject.ID,
		IssueRef:  firstIssue.UID,
		Principal: db.ClaimPrincipal{HolderInstanceUID: otherPeerUID, Holder: "other-spoke", ClientKind: "agent"},
		ClaimKind: "timed",
		TTL:       time.Hour,
		Now:       time.Now().UTC(),
	})
	require.NoError(t, err)

	// Spoke tries to claim the P0 issue with TTL; hub refuses with 409 claim_denied,
	// and the spoke caches the hub's holding lease locally.
	resp, raw := daemontest.EnvDoRaw(t, spoke, http.MethodPost,
		daemontest.IssuePathRef(sp.ID, firstIssue.UID, "actions/claim"),
		map[string]any{"actor": "local-user", "if_unowned": true, "ttl_seconds": 3600}, nil)
	daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusConflict, "claim_denied")

	// Subsequent ready/next on the spoke skips the foreign-leased P0 issue and offers P1.
	readyResp, readyRaw := daemontest.EnvDoRaw(t, spoke, http.MethodGet,
		daemontest.ProjectPath(sp.ID)+"/ready?sort=priority&limit=1&unowned=true", nil, nil)
	require.Equal(t, http.StatusOK, readyResp.StatusCode, string(readyRaw))
	var readyOut struct {
		Issues []struct {
			UID string `json:"uid"`
		} `json:"issues"`
	}
	require.NoError(t, json.Unmarshal(readyRaw, &readyOut))
	require.Len(t, readyOut.Issues, 1)
	require.Equal(t, secondIssue.UID, readyOut.Issues[0].UID)
}
