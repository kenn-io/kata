package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/testfix"
	katauid "go.kenn.io/kata/internal/uid"
)

func TestClaimGateHelperBypassesProjectsWithoutEnabledFederation(t *testing.T) {
	ctx := t.Context()
	store := openClaimGateHelperDB(t)
	project, issue := createClaimGateHelperIssue(t, store)

	err := requireFederatedIssueClaim(ctx, ServerConfig{DB: store}, project.ID, issue, "agent")

	require.NoError(t, err)
}

func TestClaimGateHelperHubAllowsUnclaimedIssue(t *testing.T) {
	ctx := t.Context()
	store := openClaimGateHelperDB(t)
	project, issue := createClaimGateHelperIssue(t, store)
	enableClaimGateHelperHub(t, store, project.ID)

	err := requireFederatedIssueClaim(ctx, ServerConfig{DB: store}, project.ID, issue, "agent")
	require.NoError(t, err)
}

func TestClaimGateHelperHubDeniesOtherLiveClaimHolder(t *testing.T) {
	ctx := t.Context()
	store := openClaimGateHelperDB(t)
	project, issue := createClaimGateHelperIssue(t, store)
	enableClaimGateHelperHub(t, store, project.ID)

	_, err := store.AcquireClaim(ctx, db.AcquireClaimParams{
		ProjectID: project.ID,
		IssueRef:  issue.ShortID,
		Principal: db.ClaimPrincipal{
			HolderInstanceUID: store.InstanceUID(),
			Holder:            "other",
			ClientKind:        "",
		},
		ClaimKind: "hard",
		Now:       time.Now().UTC(),
	})
	require.NoError(t, err)

	err = requireFederatedIssueClaim(ctx, ServerConfig{DB: store}, project.ID, issue, "agent")
	assertClaimGateHelperAPIError(t, err, http.StatusConflict, "claim_denied")
}

func TestClaimGateHelperPendingClaimDoesNotBlockUnclaimedIssue(t *testing.T) {
	ctx := t.Context()
	store := openClaimGateHelperDB(t)
	project, issue := createClaimGateHelperIssue(t, store)
	enableClaimGateHelperHub(t, store, project.ID)
	_, err := store.EnqueuePendingClaim(ctx, db.PendingClaimParams{
		ProjectID: project.ID,
		IssueRef:  issue.ShortID,
		Principal: db.ClaimPrincipal{
			HolderInstanceUID: store.InstanceUID(),
			Holder:            "agent",
			ClientKind:        "",
		},
		ClaimKind: "hard",
		Now:       time.Now().UTC(),
	})
	require.NoError(t, err)

	err = requireFederatedIssueClaim(ctx, ServerConfig{DB: store}, project.ID, issue, "agent")

	require.NoError(t, err)
}

func TestClaimGateHelperSpokeRefreshesHubStatusBeforeCheckingCache(t *testing.T) {
	ctx := t.Context()
	store := openClaimGateHelperDB(t)
	project, issue := createClaimGateHelperIssue(t, store)
	claimUID := newClaimGateHelperUID(t)
	called := false
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		require.Equal(t, "/api/v1/projects/99/issues/"+issue.UID+"/lease", r.URL.Path)
		_ = json.NewEncoder(w).Encode(api.ClaimStatusBody{
			Held: true,
			Holder: api.ClaimPrincipalOut{
				HolderInstanceUID: store.InstanceUID(),
				Holder:            "agent",
				ClientKind:        "",
			},
			Claim: &api.IssueClaimOut{
				ClaimUID:          claimUID,
				IssueUID:          issue.UID,
				Holder:            "agent",
				HolderInstanceUID: store.InstanceUID(),
				ClientKind:        "",
				ClaimKind:         "hard",
				AcquiredAt:        time.Now().Add(-time.Minute).UTC(),
				Revision:          1,
				UpdatedAt:         time.Now().UTC(),
			},
			HubNow: time.Now().UTC(),
		})
	}))
	t.Cleanup(hub.Close)
	enableClaimGateHelperSpoke(t, store, project, hub.URL, 99)

	err := requireFederatedIssueClaim(ctx, ServerConfig{DB: store}, project.ID, issue, "agent")

	require.NoError(t, err)
	assert.True(t, called)
	status, err := store.ClaimStatus(ctx, project.ID, issue.ShortID, time.Now().UTC())
	require.NoError(t, err)
	require.True(t, status.Held)
	require.NotNil(t, status.Claim)
	assert.Equal(t, claimUID, status.Claim.ClaimUID)
}

func TestClaimGateHelperSpokeTransportFailureFallsBackToCachedClaim(t *testing.T) {
	ctx := t.Context()
	store := openClaimGateHelperDB(t)
	project, issue := createClaimGateHelperIssue(t, store)
	enableClaimGateHelperSpoke(t, store, project, "http://127.0.0.1:1", 99)
	require.NoError(t, store.ApplyClaimStatus(ctx, project.ID, issue.UID, db.ClaimStatus{
		Held: true,
		Holder: db.ClaimPrincipal{
			HolderInstanceUID: store.InstanceUID(),
			Holder:            "agent",
			ClientKind:        "",
		},
		Claim: &db.IssueClaim{
			ClaimUID:          newClaimGateHelperUID(t),
			IssueUID:          issue.UID,
			Holder:            "agent",
			HolderInstanceUID: store.InstanceUID(),
			ClientKind:        "",
			ClaimKind:         "hard",
			AcquiredAt:        time.Now().Add(-time.Minute).UTC(),
			Revision:          1,
			UpdatedAt:         time.Now().UTC(),
		},
		HubNow: time.Now().UTC(),
	}))

	err := requireFederatedIssueClaim(ctx, ServerConfig{DB: store}, project.ID, issue, "agent")

	require.NoError(t, err)
}

func TestClaimGateHelperRelayOfflineResponseFallsBackToCachedClaim(t *testing.T) {
	ctx := t.Context()
	store := openClaimGateHelperDB(t)
	project, issue := createClaimGateHelperIssue(t, store)
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/api/v1/projects/99/issues/"+issue.UID+"/lease", r.URL.Path)
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": http.StatusServiceUnavailable,
			"error": map[string]any{
				"code": "federation_offline", "message": "the upstream hub is unavailable",
			},
		})
	}))
	t.Cleanup(hub.Close)
	enableClaimGateHelperSpoke(t, store, project, hub.URL, 99)
	now := time.Now().UTC()
	claimUID := newClaimGateHelperUID(t)
	require.NoError(t, store.ApplyClaimStatus(ctx, project.ID, issue.UID, db.ClaimStatus{
		Held: true,
		Holder: db.ClaimPrincipal{
			HolderInstanceUID: store.InstanceUID(), Holder: "agent", ClientKind: "",
		},
		Claim: &db.IssueClaim{
			ClaimUID: claimUID, ProjectID: project.ID, IssueID: issue.ID, IssueUID: issue.UID,
			Holder: "agent", HolderInstanceUID: store.InstanceUID(), ClaimKind: "hard",
			AcquiredAt: now.Add(-time.Minute), Revision: 1, UpdatedAt: now,
		},
		HubNow: now,
	}))

	err := requireFederatedIssueClaim(ctx, ServerConfig{DB: store}, project.ID, issue, "agent")

	require.NoError(t, err, "a relay's offline status is equivalent to transport unavailability for cached gate state")
	status, err := store.ClaimStatusReadOnly(ctx, project.ID, issue.UID, now)
	require.NoError(t, err)
	require.True(t, status.Held)
	require.NotNil(t, status.Claim)
	assert.Equal(t, claimUID, status.Claim.ClaimUID)
}

func TestClaimGateHelperTwoRelaysPreserveOfflineFallbackAndErrors(t *testing.T) {
	tests := []struct {
		name        string
		rootMessage string
		rootStatus  int
		rootCode    string
		offline     bool
		wantStatus  int
		wantCode    string
	}{
		{name: "offline root uses leaf cached lease", offline: true},
		{name: "plain busy uses cached lease", rootStatus: 429},
		{name: "coded busy remains an error", rootStatus: 429, rootCode: "server_busy", wantStatus: 429, wantCode: "server_busy"},
		{name: "older relay refusal remains an error", rootStatus: 429, rootCode: "hub_claim_failed", wantStatus: 429, wantCode: "hub_claim_failed"},
		{name: "older relay expanded gateway response remains an error", rootStatus: 502, rootCode: "hub_claim_failed", rootMessage: strings.Repeat("x", 4096), wantStatus: 503, wantCode: "hub_claim_failed"},
		{name: "credential rejection remains an error", rootStatus: 401, wantStatus: 502, wantCode: "hub_credential_rejected"},
		{name: "relayed credential rejection remains an error", rootStatus: 502, rootCode: "hub_credential_rejected", wantStatus: 502, wantCode: "hub_credential_rejected"},
		{name: "authorization failure remains an error", rootStatus: http.StatusForbidden, rootCode: "forbidden", wantStatus: http.StatusForbidden, wantCode: "hub_claim_failed"},
		{name: "lease denial remains an error", rootStatus: http.StatusConflict, rootCode: "claim_denied", wantStatus: http.StatusConflict, wantCode: "hub_claim_failed"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			leafStore := openClaimGateHelperDB(t)
			leafProject, issue := createClaimGateHelperIssue(t, leafStore)
			relay2Store := openClaimGateHelperDB(t)
			relay2Project, _ := createClaimGateHelperIssue(t, relay2Store)
			relay1Store := openClaimGateHelperDB(t)
			relay1Project, _ := createClaimGateHelperIssue(t, relay1Store)

			var rootURL string
			if tt.offline {
				root := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
				rootURL = root.URL
				root.Close()
			} else {
				root := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Retry-After", "60")
					message := tt.rootMessage
					if message == "" {
						message = "root rejected claim status"
					}
					api.WriteEnvelope(w, tt.rootStatus, tt.rootCode, message)
				}))
				t.Cleanup(root.Close)
				rootURL = root.URL
			}

			enableClaimGateHelperSpoke(t, relay1Store, relay1Project, rootURL, 99)
			relay1 := newClaimGateHelperStatusServer(t, relay1Store, relay1Project.ID, issue.UID)
			t.Cleanup(relay1.Close)
			enableClaimGateHelperSpoke(t, relay2Store, relay2Project, relay1.URL, relay1Project.ID)
			relay2 := newClaimGateHelperStatusServer(t, relay2Store, relay2Project.ID, issue.UID)
			t.Cleanup(relay2.Close)
			enableClaimGateHelperSpoke(t, leafStore, leafProject, relay2.URL, relay2Project.ID)
			if (tt.rootStatus == 429 && tt.rootCode == "") || tt.rootCode == "hub_credential_rejected" {
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/api/v1/projects/%d/issues/%s/lease", relay2.URL, relay2Project.ID, issue.UID), nil)
				require.NoError(t, err)
				req.Header.Set("Authorization", "Bearer claim-helper-token")
				resp, err := http.DefaultClient.Do(req) //nolint:gosec // loopback fixture
				require.NoError(t, err)
				defer func() { _ = resp.Body.Close() }()
				var envelope api.ErrorEnvelope
				require.NoError(t, json.NewDecoder(resp.Body).Decode(&envelope))
				if tt.rootCode == "hub_credential_rejected" {
					require.Equal(t, http.StatusBadGateway, resp.StatusCode)
					require.Equal(t, "hub_credential_rejected", envelope.Error.Code)
				} else {
					require.Equal(t, 429, resp.StatusCode)
					require.Equal(t, "60", resp.Header.Get("Retry-After"))
					require.Empty(t, envelope.Error.Code)
				}
			}

			now := time.Now().UTC()
			claimUID := newClaimGateHelperUID(t)
			require.NoError(t, leafStore.ApplyClaimStatus(ctx, leafProject.ID, issue.UID, db.ClaimStatus{
				Held: true,
				Holder: db.ClaimPrincipal{
					HolderInstanceUID: leafStore.InstanceUID(),
					Holder:            "agent",
				},
				Claim: &db.IssueClaim{
					ClaimUID: claimUID, ProjectID: leafProject.ID, IssueID: issue.ID, IssueUID: issue.UID,
					Holder: "agent", HolderInstanceUID: leafStore.InstanceUID(), ClaimKind: "hard",
					AcquiredAt: now.Add(-time.Minute), Revision: 1, UpdatedAt: now,
				},
				HubNow: now,
			}))

			err := requireFederatedIssueClaim(context.WithValue(ctx, hubBusyKey{}, true), ServerConfig{DB: leafStore}, leafProject.ID, issue, "agent")
			if tt.offline || (tt.rootStatus == 429 && tt.rootCode == "") {
				require.NoError(t, err, "offline status must survive both relays so the leaf can use its cached lease")
				status, statusErr := leafStore.ClaimStatusReadOnly(ctx, leafProject.ID, issue.UID, now)
				require.NoError(t, statusErr)
				require.True(t, status.Held)
				require.NotNil(t, status.Claim)
				assert.Equal(t, claimUID, status.Claim.ClaimUID)
				return
			}
			assertClaimGateHelperAPIError(t, err, tt.wantStatus, tt.wantCode)
		})
	}
}

func newClaimGateHelperStatusServer(t *testing.T, store *sqlitestore.Store, projectID int64, issueUID string) *httptest.Server {
	t.Helper()
	_, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: projectID, UID: issueUID, Title: "replicated issue", Author: "tester"})
	require.NoError(t, err)
	server := NewServer(ServerConfig{DB: store, StartedAt: time.Now().UTC(), Auth: config.AuthConfig{Token: "claim-helper-token"}})
	t.Cleanup(func() { _ = server.Close() })
	return httptest.NewServer(server.Handler())
}

func TestClaimGateHelperSpokeHubNotFoundFallsBackForPendingPushIssue(t *testing.T) {
	for _, keptLocal := range []bool{false, true} {
		t.Run(fmt.Sprintf("kept=%t", keptLocal), func(t *testing.T) {
			ctx := t.Context()
			store := openClaimGateHelperDB(t)
			project, issue := createClaimGateHelperIssue(t, store)
			hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, "/api/v1/projects/99/issues/"+issue.UID+"/lease", r.URL.Path)
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status": http.StatusNotFound,
					"error": map[string]any{
						"code":    "issue_not_found",
						"message": "issue not found",
					},
				})
			}))
			t.Cleanup(hub.Close)
			enableClaimGateHelperSpoke(t, store, project, hub.URL, 99)
			if keptLocal {
				events, err := store.PendingFederationPushEvents(ctx, project.ID, store.InstanceUID(), 0, 10)
				require.NoError(t, err)
				require.Len(t, events, 1)
				kept, err := store.KeepFederationEventLocal(ctx, project.ID, events[0].ID)
				require.NoError(t, err)
				require.True(t, kept)
			}

			err := requireFederatedIssueClaim(ctx, ServerConfig{DB: store}, project.ID, issue, "agent")

			require.NoError(t, err)
		})
	}
}

func TestClaimGateHelperSpokeHubNotFoundStillFailsAfterIssuePushed(t *testing.T) {
	ctx := t.Context()
	store := openClaimGateHelperDB(t)
	project, issue := createClaimGateHelperIssue(t, store)
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/api/v1/projects/99/issues/"+issue.UID+"/lease", r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": http.StatusNotFound,
			"error": map[string]any{
				"code":    "issue_not_found",
				"message": "issue not found",
			},
		})
	}))
	t.Cleanup(hub.Close)
	enableClaimGateHelperSpoke(t, store, project, hub.URL, 99)
	events, err := store.PendingFederationPushEvents(ctx, project.ID, store.InstanceUID(), 0, 10)
	require.NoError(t, err)
	require.NotEmpty(t, events)
	require.NoError(t, store.AdvanceFederationPushCursor(ctx, project.ID, events[len(events)-1].ID))

	err = requireFederatedIssueClaim(ctx, ServerConfig{DB: store}, project.ID, issue, "agent")

	assertClaimGateHelperAPIError(t, err, http.StatusNotFound, "hub_claim_failed")
}

func TestClaimGateHelperSpokeHubProjectNotFoundStillFailsForPendingPushIssue(t *testing.T) {
	ctx := t.Context()
	store := openClaimGateHelperDB(t)
	project, issue := createClaimGateHelperIssue(t, store)
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/api/v1/projects/99/issues/"+issue.UID+"/lease", r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": http.StatusNotFound,
			"error": map[string]any{
				"code":    "project_not_found",
				"message": "project not found",
			},
		})
	}))
	t.Cleanup(hub.Close)
	enableClaimGateHelperSpoke(t, store, project, hub.URL, 99)

	err := requireFederatedIssueClaim(ctx, ServerConfig{DB: store}, project.ID, issue, "agent")

	assertClaimGateHelperAPIError(t, err, http.StatusNotFound, "hub_claim_failed")
}

func TestClaimGateHelperPushSpokeUsesBoundActorForGate(t *testing.T) {
	ctx := t.Context()
	store := openClaimGateHelperDB(t)
	project, issue := createClaimGateHelperIssue(t, store)
	enableClaimGateHelperSpoke(t, store, project, "http://127.0.0.1:1", 99)
	require.NoError(t, store.ApplyClaimStatus(ctx, project.ID, issue.UID, db.ClaimStatus{
		Held: true,
		Holder: db.ClaimPrincipal{
			HolderInstanceUID: store.InstanceUID(),
			Holder:            "agent",
			ClientKind:        "",
		},
		Claim: &db.IssueClaim{
			ClaimUID:          newClaimGateHelperUID(t),
			IssueUID:          issue.UID,
			Holder:            "agent",
			HolderInstanceUID: store.InstanceUID(),
			ClientKind:        "",
			ClaimKind:         "hard",
			AcquiredAt:        time.Now().Add(-time.Minute).UTC(),
			Revision:          1,
			UpdatedAt:         time.Now().UTC(),
		},
		HubNow: time.Now().UTC(),
	}))

	err := requireFederatedIssueClaim(ctx, ServerConfig{DB: store}, project.ID, issue, "client-actor")

	require.NoError(t, err)
}

func TestClaimGateHelperPullOnlySpokeRejectsEvenWithCachedClaim(t *testing.T) {
	ctx := t.Context()
	store := openClaimGateHelperDB(t)
	project, issue := createClaimGateHelperIssue(t, store)
	enableClaimGateHelperSpokeWithPush(t, store, project, "http://127.0.0.1:1", 99, false)
	require.NoError(t, store.ApplyClaimStatus(ctx, project.ID, issue.UID, db.ClaimStatus{
		Held: true,
		Holder: db.ClaimPrincipal{
			HolderInstanceUID: store.InstanceUID(),
			Holder:            "agent",
			ClientKind:        "",
		},
		Claim: &db.IssueClaim{
			ClaimUID:          newClaimGateHelperUID(t),
			IssueUID:          issue.UID,
			Holder:            "agent",
			HolderInstanceUID: store.InstanceUID(),
			ClientKind:        "",
			ClaimKind:         "hard",
			AcquiredAt:        time.Now().Add(-time.Minute).UTC(),
			Revision:          1,
			UpdatedAt:         time.Now().UTC(),
		},
		HubNow: time.Now().UTC(),
	}))

	err := requireFederatedIssueClaim(ctx, ServerConfig{DB: store}, project.ID, issue, "agent")

	assertClaimGateHelperAPIError(t, err, http.StatusConflict, "federated_read_only")
}

func openClaimGateHelperDB(t *testing.T) *sqlitestore.Store {
	t.Helper()
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	ctx := t.Context()
	store, err := testfix.OpenSQLite(ctx, filepath.Join(home, "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func createClaimGateHelperIssue(t *testing.T, store *sqlitestore.Store) (db.Project, db.Issue) {
	t.Helper()
	project, err := store.CreateProject(t.Context(), "claim-helper")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "claim helper",
		Author:    "tester",
	})
	require.NoError(t, err)
	return project, issue
}

func enableClaimGateHelperHub(t *testing.T, store *sqlitestore.Store, projectID int64) {
	t.Helper()
	_, err := store.EnableProjectFederation(t.Context(), projectID, "tester")
	require.NoError(t, err)
}

func enableClaimGateHelperSpoke(t *testing.T, store *sqlitestore.Store, project db.Project, hubURL string, hubProjectID int64) {
	t.Helper()
	enableClaimGateHelperSpokeWithPush(t, store, project, hubURL, hubProjectID, true)
}

func enableClaimGateHelperSpokeWithPush(t *testing.T, store *sqlitestore.Store, project db.Project, hubURL string, hubProjectID int64, pushEnabled bool) {
	t.Helper()
	_, err := store.UpsertFederationBinding(t.Context(), db.FederationBinding{
		ProjectID:     project.ID,
		Role:          db.FederationRoleSpoke,
		HubURL:        hubURL,
		HubProjectID:  hubProjectID,
		HubProjectUID: project.UID,
		PushEnabled:   pushEnabled,
		Actor:         "agent",
		Enabled:       true,
	})
	require.NoError(t, err)
	require.NoError(t, config.WriteFederationCredential(project.UID, config.FederationCredential{
		HubURL:       hubURL,
		HubProjectID: hubProjectID,
		Token:        "claim-helper-token",
		Capabilities: "claim",
		Actor:        "agent",
	}))
}

func newClaimGateHelperUID(t *testing.T) string {
	t.Helper()
	uid, err := katauid.New()
	require.NoError(t, err)
	return uid
}

func assertClaimGateHelperAPIError(t *testing.T, err error, status int, code string) {
	t.Helper()
	require.Error(t, err)
	var apiErr *api.APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, status, apiErr.Status)
	assert.Equal(t, code, apiErr.Code)
}

// A refusal of a soft-deleted issue's history read answers issue_not_found,
// including federation refusals, so a caller restore would refuse cannot tell
// the issue exists. A hub error forwarded with its status is a fault, not a
// refusal, and keeps that status and code.
func TestRequireDeletedHistoryAccessMapsRefusalsToNotFoundAndKeepsHubErrors(t *testing.T) {
	tests := []struct {
		name       string
		hubStatus  int // zero: spoke with push disabled, no hub involved
		wantStatus int
		wantCode   string
	}{
		{name: "federated read only is refused", wantStatus: http.StatusNotFound, wantCode: "issue_not_found"},
		{name: "hub rate limit keeps its status", hubStatus: http.StatusTooManyRequests, wantStatus: http.StatusTooManyRequests, wantCode: "server_busy"},
		{name: "hub claim refusal keeps its status", hubStatus: http.StatusConflict, wantStatus: http.StatusConflict, wantCode: "hub_claim_failed"},
		{name: "hub unauthorized reports a rejected hub credential", hubStatus: http.StatusUnauthorized, wantStatus: http.StatusBadGateway, wantCode: "hub_credential_rejected"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			ctx = context.WithValue(ctx, hubBusyKey{}, true)
			store := openClaimGateHelperDB(t)
			project, issue := createClaimGateHelperIssue(t, store)
			if tt.hubStatus == 0 {
				enableClaimGateHelperSpokeWithPush(t, store, project, "http://127.0.0.1:1", 99, false)
			} else {
				hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					code := "hub_rejected"
					if tt.hubStatus == http.StatusTooManyRequests {
						code = "admission_limited"
					}
					api.WriteEnvelope(w, tt.hubStatus, code, "hub rejected claim status")
				}))
				t.Cleanup(hub.Close)
				enableClaimGateHelperSpoke(t, store, project, hub.URL, 99)
			}

			err := requireDeletedHistoryAccess(ctx, ServerConfig{DB: store}, project.ID, issue, "agent")

			assertClaimGateHelperAPIError(t, err, tt.wantStatus, tt.wantCode)
		})
	}
}

func TestClaimGateHubStatusFallback(t *testing.T) {
	for _, tc := range []struct {
		status  int
		code    string
		offline bool
	}{
		{429, "", true}, {429, "server_busy", false}, {429, "admission_limited", false},
		{401, "", false}, {403, "", false}, {404, "", false}, {409, "", false},
		{500, "", true}, {502, "", true}, {504, "", true}, {502, "hub_credential_rejected", false},
		{503, "federation_offline", true}, {503, "", false},
	} {
		t.Run(fmt.Sprintf("%d-%s", tc.status, tc.code), func(t *testing.T) {
			body := fmt.Sprintf(`{"error":{"code":%q}}`, tc.code)
			assert.Equal(t, tc.offline, isOfflineClaimHubStatusError(&claimHubStatusError{StatusCode: tc.status, Body: body}))
		})
	}
}

func TestClaimGateRefreshesLeaseAfterGatewayRecovers(t *testing.T) {
	ctx := t.Context()
	store := openClaimGateHelperDB(t)
	project, issue := createClaimGateHelperIssue(t, store)
	now := time.Now().UTC()
	require.NoError(t, store.ApplyClaimStatus(ctx, project.ID, issue.UID, db.ClaimStatus{
		Held: true, Holder: db.ClaimPrincipal{HolderInstanceUID: store.InstanceUID(), Holder: "other"},
		Claim: &db.IssueClaim{ClaimUID: newClaimGateHelperUID(t), IssueUID: issue.UID, HolderInstanceUID: store.InstanceUID(), Holder: "other", ClaimKind: "hard", AcquiredAt: now.Add(-time.Minute), UpdatedAt: now, Revision: 1}, HubNow: now,
	}))
	unavailable := true
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if unavailable {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_ = json.NewEncoder(w).Encode(api.ClaimStatusBody{Held: false, HubNow: time.Now().UTC()})
	}))
	t.Cleanup(hub.Close)
	enableClaimGateHelperSpoke(t, store, project, hub.URL, 99)
	err := requireFederatedIssueClaim(ctx, ServerConfig{DB: store}, project.ID, issue, "agent")
	assertClaimGateHelperAPIError(t, err, http.StatusConflict, "claim_denied")
	unavailable = false
	require.NoError(t, requireFederatedIssueClaim(ctx, ServerConfig{DB: store}, project.ID, issue, "agent"))
	status, err := store.ClaimStatusReadOnly(ctx, project.ID, issue.UID, time.Now().UTC())
	require.NoError(t, err)
	require.False(t, status.Held)
}

func TestClaimGateRejectsTruncatedHubResponse(t *testing.T) {
	for _, tc := range []struct {
		status, relays, want int
		oversized            bool
	}{
		{429, 0, 429, false}, {429, 1, 429, false}, {429, 2, 429, false},
		{500, 0, 503, false}, {500, 1, 503, false}, {502, 0, 503, false}, {502, 1, 503, false}, {504, 0, 503, false}, {504, 1, 503, false},
		{429, 0, 429, true}, {429, 1, 429, true}, {429, 2, 429, true},
		{502, 0, 503, true}, {502, 1, 503, true}, {502, 2, 503, true},
	} {
		t.Run(fmt.Sprintf("status-%d-relays-%d-oversized-%t", tc.status, tc.relays, tc.oversized), func(t *testing.T) {
			root := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.oversized {
					w.WriteHeader(tc.status)
					code := "hub_credential_rejected"
					if tc.status == 429 {
						code = "hub_claim_failed"
					}
					_, _ = w.Write([]byte(`{"error":{"message":"` + strings.Repeat("x", 4096) + `","code":"` + code + `"}}`))
				} else {
					w.Header().Set("Content-Length", "100")
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(`{"error":{"code":"server_`))
				}
			}))
			t.Cleanup(root.Close)
			var relayStores []*sqlitestore.Store
			var relayProjects []db.Project
			for range tc.relays {
				relayStore := openClaimGateHelperDB(t)
				relayProject, _ := createClaimGateHelperIssue(t, relayStore)
				relayStores = append(relayStores, relayStore)
				relayProjects = append(relayProjects, relayProject)
			}
			store := openClaimGateHelperDB(t)
			project, issue := createClaimGateHelperIssue(t, store)
			hubURL, hubProjectID := root.URL, int64(99)
			for i, relayStore := range relayStores {
				relayProject := relayProjects[i]
				enableClaimGateHelperSpoke(t, relayStore, relayProject, hubURL, hubProjectID)
				relay := newClaimGateHelperStatusServer(t, relayStore, relayProject.ID, issue.UID)
				t.Cleanup(relay.Close)
				hubURL, hubProjectID = relay.URL, relayProject.ID
			}
			enableClaimGateHelperSpoke(t, store, project, hubURL, hubProjectID)
			server := NewServer(ServerConfig{DB: store, StartedAt: time.Now().UTC()})
			t.Cleanup(func() { _ = server.Close() })
			spoke := httptest.NewServer(server.Handler())
			t.Cleanup(spoke.Close)
			endpoint := fmt.Sprintf("%s/api/v1/projects/%d/issues/%s", spoke.URL, project.ID, issue.ShortID)
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPatch, endpoint, strings.NewReader(`{"actor":"agent","title":"updated"}`))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")
			resp, err := http.DefaultClient.Do(req) //nolint:gosec // loopback fixture
			require.NoError(t, err)
			defer func() { _ = resp.Body.Close() }()
			require.Equal(t, tc.want, resp.StatusCode)
			var envelope api.ErrorEnvelope
			require.NoError(t, json.NewDecoder(resp.Body).Decode(&envelope))
			require.Equal(t, "hub_claim_failed", envelope.Error.Code)
			stored, err := store.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			require.Equal(t, issue.Title, stored.Title)
		})
	}
}

func TestClaimGateAcceptsComplete4KBHubResponse(t *testing.T) {
	for _, status := range []int{429, 500, 502, 504} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			store := openClaimGateHelperDB(t)
			project, issue := createClaimGateHelperIssue(t, store)
			hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Retry-After", "60")
				w.WriteHeader(status)
				_, _ = w.Write([]byte(strings.Repeat("x", 4096)))
			}))
			t.Cleanup(hub.Close)
			var relayStores []*sqlitestore.Store
			var relayProjects []db.Project
			for range 2 {
				relayStore := openClaimGateHelperDB(t)
				relayProject, _ := createClaimGateHelperIssue(t, relayStore)
				relayStores = append(relayStores, relayStore)
				relayProjects = append(relayProjects, relayProject)
			}
			hubURL, hubProjectID := hub.URL, int64(99)
			for i, relayStore := range relayStores {
				relayProject := relayProjects[i]
				enableClaimGateHelperSpoke(t, relayStore, relayProject, hubURL, hubProjectID)
				relay := newClaimGateHelperStatusServer(t, relayStore, relayProject.ID, issue.UID)
				t.Cleanup(relay.Close)
				hubURL, hubProjectID = relay.URL, relayProject.ID
			}
			enableClaimGateHelperSpoke(t, store, project, hubURL, hubProjectID)
			require.NoError(t, requireFederatedIssueClaim(context.WithValue(t.Context(), hubBusyKey{}, true), ServerConfig{DB: store}, project.ID, issue, "agent"))
		})
	}
}

func TestClaimForwardRejectsIncompleteOfflineResponse(t *testing.T) {
	err := claimForwardError(&claimHubStatusError{StatusCode: http.StatusServiceUnavailable, Body: `{"error":{"code":"federation_offline"}}`, Partial: true})
	assertClaimGateHelperAPIError(t, err, http.StatusServiceUnavailable, "hub_claim_failed")
}
