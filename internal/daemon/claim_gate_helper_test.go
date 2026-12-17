package daemon

import (
	"context"
	"encoding/json"
	"errors"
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
		name       string
		rootStatus int
		rootCode   string
		offline    bool
		wantStatus int
		wantCode   string
	}{
		{name: "offline root uses leaf cached lease", offline: true},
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
					api.WriteEnvelope(w, tt.rootStatus, tt.rootCode, "root rejected claim status")
				}))
				t.Cleanup(root.Close)
				rootURL = root.URL
			}

			enableClaimGateHelperSpoke(t, relay1Store, relay1Project, rootURL, 99)
			relay1 := newClaimGateHelperStatusServer(t, relay1Store, relay1Project.ID)
			t.Cleanup(relay1.Close)
			enableClaimGateHelperSpoke(t, relay2Store, relay2Project, relay1.URL, relay1Project.ID)
			relay2 := newClaimGateHelperStatusServer(t, relay2Store, relay2Project.ID)
			t.Cleanup(relay2.Close)
			enableClaimGateHelperSpoke(t, leafStore, leafProject, relay2.URL, relay2Project.ID)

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

			err := requireFederatedIssueClaim(ctx, ServerConfig{DB: leafStore}, leafProject.ID, issue, "agent")
			if tt.offline {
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

func TestShowClaimActorThroughRelay(t *testing.T) {
	leaf := openClaimGateHelperDB(t)
	leafProject, issue := createClaimGateHelperIssue(t, leaf)
	relay := openClaimGateHelperDB(t)
	relayProject, err := relay.CreateProject(t.Context(), "claim-helper")
	require.NoError(t, err)
	_, _, err = relay.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: relayProject.ID, Title: "claim helper", Author: "tester", UID: issue.UID})
	require.NoError(t, err)
	root := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		require.NoError(t, json.NewEncoder(w).Encode(api.ClaimStatusBody{TimedClaimActor: "alice", HubNow: time.Now().UTC()}))
	}))
	t.Cleanup(root.Close)
	enableClaimGateHelperSpoke(t, relay, relayProject, root.URL, 99)
	relayServer := newClaimGateHelperStatusServer(t, relay, relayProject.ID)
	t.Cleanup(relayServer.Close)
	enableClaimGateHelperSpoke(t, leaf, leafProject, relayServer.URL, relayProject.ID)
	_, actor, err := refreshShowClaimStatus(t.Context(), ServerConfig{DB: leaf}, issue)
	require.NoError(t, err)
	assert.Equal(t, "alice", actor)
}

func newClaimGateHelperStatusServer(t *testing.T, store *sqlitestore.Store, projectID int64) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const issueMarker = "/issues/"
		start := strings.LastIndex(r.URL.Path, issueMarker)
		if start < 0 {
			api.WriteEnvelope(w, http.StatusNotFound, "route_not_found", "claim status route not found")
			return
		}
		ref := strings.TrimSuffix(r.URL.Path[start+len(issueMarker):], "/lease")
		body, err := handleClaimStatus(r.Context(), ServerConfig{DB: store}, projectID, ref, "")
		if err != nil {
			if apiErr, ok := errors.AsType[*api.APIError](err); ok {
				api.WriteEnvelope(w, apiErr.Status, apiErr.Code, apiErr.Message)
				return
			}
			api.WriteEnvelope(w, http.StatusInternalServerError, "internal", err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(body)
	}))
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
