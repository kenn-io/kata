package claimapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/testfix"
	katauid "go.kenn.io/kata/internal/uid"
)

func TestClaimGateHelperBypassesProjectsWithoutEnabledFederation(t *testing.T) {
	ctx := t.Context()
	store := testfix.OpenStore(t)
	project, issue := daemontest.CreateClaimGateHelperIssue(t, store)

	err := RequireFederatedIssueClaim(ctx, httpd.Config{DB: store}, project.ID, issue, "agent")

	require.NoError(t, err)
}

func TestClaimGateHelperHubAllowsUnclaimedIssue(t *testing.T) {
	ctx := t.Context()
	store := testfix.OpenStore(t)
	project, issue := daemontest.CreateClaimGateHelperIssue(t, store)
	daemontest.EnableClaimGateHelperHub(t, store, project.ID)

	err := RequireFederatedIssueClaim(ctx, httpd.Config{DB: store}, project.ID, issue, "agent")
	require.NoError(t, err)
}

func TestClaimGateHelperHubDeniesOtherLiveClaimHolder(t *testing.T) {
	ctx := t.Context()
	store := testfix.OpenStore(t)
	project, issue := daemontest.CreateClaimGateHelperIssue(t, store)
	daemontest.EnableClaimGateHelperHub(t, store, project.ID)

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

	err = RequireFederatedIssueClaim(ctx, httpd.Config{DB: store}, project.ID, issue, "agent")
	daemontest.AssertClaimGateHelperAPIError(t, err, http.StatusConflict, "claim_denied")
}

func TestClaimGateHelperPendingClaimDoesNotBlockUnclaimedIssue(t *testing.T) {
	ctx := t.Context()
	store := testfix.OpenStore(t)
	project, issue := daemontest.CreateClaimGateHelperIssue(t, store)
	daemontest.EnableClaimGateHelperHub(t, store, project.ID)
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

	err = RequireFederatedIssueClaim(ctx, httpd.Config{DB: store}, project.ID, issue, "agent")

	require.NoError(t, err)
}

func TestClaimGateHelperSpokeRefreshesHubStatusBeforeCheckingCache(t *testing.T) {
	ctx := t.Context()
	store := testfix.OpenStore(t)
	project, issue := daemontest.CreateClaimGateHelperIssue(t, store)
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
	daemontest.EnableClaimGateHelperSpoke(t, store, project, hub.URL, 99)

	err := RequireFederatedIssueClaim(ctx, httpd.Config{DB: store}, project.ID, issue, "agent")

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
	store := testfix.OpenStore(t)
	project, issue := daemontest.CreateClaimGateHelperIssue(t, store)
	daemontest.EnableClaimGateHelperSpoke(t, store, project, "http://127.0.0.1:1", 99)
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

	err := RequireFederatedIssueClaim(ctx, httpd.Config{DB: store}, project.ID, issue, "agent")

	require.NoError(t, err)
}

func TestClaimGateHelperRelayOfflineResponseFallsBackToCachedClaim(t *testing.T) {
	ctx := t.Context()
	store := testfix.OpenStore(t)
	project, issue := daemontest.CreateClaimGateHelperIssue(t, store)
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
	daemontest.EnableClaimGateHelperSpoke(t, store, project, hub.URL, 99)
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

	err := RequireFederatedIssueClaim(ctx, httpd.Config{DB: store}, project.ID, issue, "agent")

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
			leafStore := testfix.OpenStore(t)
			leafProject, issue := daemontest.CreateClaimGateHelperIssue(t, leafStore)
			relay2Store := testfix.OpenStore(t)
			relay2Project, _ := daemontest.CreateClaimGateHelperIssue(t, relay2Store)
			relay1Store := testfix.OpenStore(t)
			relay1Project, _ := daemontest.CreateClaimGateHelperIssue(t, relay1Store)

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

			daemontest.EnableClaimGateHelperSpoke(t, relay1Store, relay1Project, rootURL, 99)
			relay1 := newClaimGateHelperStatusServer(t, relay1Store, relay1Project.ID)
			t.Cleanup(relay1.Close)
			daemontest.EnableClaimGateHelperSpoke(t, relay2Store, relay2Project, relay1.URL, relay1Project.ID)
			relay2 := newClaimGateHelperStatusServer(t, relay2Store, relay2Project.ID)
			t.Cleanup(relay2.Close)
			daemontest.EnableClaimGateHelperSpoke(t, leafStore, leafProject, relay2.URL, relay2Project.ID)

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

			err := RequireFederatedIssueClaim(ctx, httpd.Config{DB: leafStore}, leafProject.ID, issue, "agent")
			if tt.offline {
				require.NoError(t, err, "offline status must survive both relays so the leaf can use its cached lease")
				status, statusErr := leafStore.ClaimStatusReadOnly(ctx, leafProject.ID, issue.UID, now)
				require.NoError(t, statusErr)
				require.True(t, status.Held)
				require.NotNil(t, status.Claim)
				assert.Equal(t, claimUID, status.Claim.ClaimUID)
				return
			}
			daemontest.AssertClaimGateHelperAPIError(t, err, tt.wantStatus, tt.wantCode)
		})
	}
}

func TestShowClaimActorThroughRelay(t *testing.T) {
	relay := testfix.OpenStore(t)
	relayProject, issue := daemontest.CreateClaimGateHelperIssue(t, relay)
	root := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		require.NoError(t, json.NewEncoder(w).Encode(api.ClaimStatusBody{TimedClaimActor: "alice", HubNow: time.Now().UTC()}))
	}))
	t.Cleanup(root.Close)
	daemontest.EnableClaimGateHelperSpoke(t, relay, relayProject, root.URL, 99)
	body, err := handleClaimStatus(t.Context(), httpd.Config{DB: relay}, relayProject.ID, issue.UID, "bob")
	require.NoError(t, err)
	assert.Equal(t, "alice", body.TimedClaimActor)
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
		body, err := handleClaimStatus(r.Context(), httpd.Config{DB: store}, projectID, ref, "")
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
			store := testfix.OpenStore(t)
			project, issue := daemontest.CreateClaimGateHelperIssue(t, store)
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
			daemontest.EnableClaimGateHelperSpoke(t, store, project, hub.URL, 99)
			if keptLocal {
				events, err := store.PendingFederationPushEvents(ctx, project.ID, store.InstanceUID(), 0, 10)
				require.NoError(t, err)
				require.Len(t, events, 1)
				kept, err := store.KeepFederationEventLocal(ctx, project.ID, events[0].ID)
				require.NoError(t, err)
				require.True(t, kept)
			}

			err := RequireFederatedIssueClaim(ctx, httpd.Config{DB: store}, project.ID, issue, "agent")

			require.NoError(t, err)
		})
	}
}

func TestClaimGateHelperSpokeHubNotFoundStillFailsAfterIssuePushed(t *testing.T) {
	ctx := t.Context()
	store := testfix.OpenStore(t)
	project, issue := daemontest.CreateClaimGateHelperIssue(t, store)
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
	daemontest.EnableClaimGateHelperSpoke(t, store, project, hub.URL, 99)
	events, err := store.PendingFederationPushEvents(ctx, project.ID, store.InstanceUID(), 0, 10)
	require.NoError(t, err)
	require.NotEmpty(t, events)
	require.NoError(t, store.AdvanceFederationPushCursor(ctx, project.ID, events[len(events)-1].ID))

	err = RequireFederatedIssueClaim(ctx, httpd.Config{DB: store}, project.ID, issue, "agent")

	daemontest.AssertClaimGateHelperAPIError(t, err, http.StatusNotFound, "hub_claim_failed")
}

func TestClaimGateHelperSpokeHubProjectNotFoundStillFailsForPendingPushIssue(t *testing.T) {
	ctx := t.Context()
	store := testfix.OpenStore(t)
	project, issue := daemontest.CreateClaimGateHelperIssue(t, store)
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
	daemontest.EnableClaimGateHelperSpoke(t, store, project, hub.URL, 99)

	err := RequireFederatedIssueClaim(ctx, httpd.Config{DB: store}, project.ID, issue, "agent")

	daemontest.AssertClaimGateHelperAPIError(t, err, http.StatusNotFound, "hub_claim_failed")
}

func TestClaimGateHelperPushSpokeUsesBoundActorForGate(t *testing.T) {
	ctx := t.Context()
	store := testfix.OpenStore(t)
	project, issue := daemontest.CreateClaimGateHelperIssue(t, store)
	daemontest.EnableClaimGateHelperSpoke(t, store, project, "http://127.0.0.1:1", 99)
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

	err := RequireFederatedIssueClaim(ctx, httpd.Config{DB: store}, project.ID, issue, "client-actor")

	require.NoError(t, err)
}

func TestClaimGateHelperPullOnlySpokeRejectsEvenWithCachedClaim(t *testing.T) {
	ctx := t.Context()
	store := testfix.OpenStore(t)
	project, issue := daemontest.CreateClaimGateHelperIssue(t, store)
	daemontest.EnableClaimGateHelperSpokeWithPush(t, store, project, "http://127.0.0.1:1", 99, false)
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

	err := RequireFederatedIssueClaim(ctx, httpd.Config{DB: store}, project.ID, issue, "agent")

	daemontest.AssertClaimGateHelperAPIError(t, err, http.StatusConflict, "federated_read_only")
}

func newClaimGateHelperUID(t *testing.T) string {
	t.Helper()
	uid, err := katauid.New()
	require.NoError(t, err)
	return uid
}
