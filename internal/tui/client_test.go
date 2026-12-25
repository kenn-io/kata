package tui

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	clientpkg "go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/recurrence/recurrenceclient"
	"go.kenn.io/kata/internal/tui/tuiclient"
	"go.kenn.io/kata/pkg/client/generated"
)

// newTestClient stands up an httptest server with handler, registers
// cleanup, and returns a daemon Client pointed at it.
func newTestClient(t *testing.T, handler http.HandlerFunc) *tuiclient.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/ui/telemetry" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	return tuiclient.NewClient(srv.URL, srv.Client())
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func jsonResponse(t *testing.T, body any) *http.Response {
	t.Helper()
	bs, err := json.Marshal(body)
	require.NoError(t, err)
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(string(bs))),
	}
}

// respondJSON writes body as a JSON response with the right Content-Type.
func respondJSON(t *testing.T, w http.ResponseWriter, body any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(body); err != nil {
		t.Fatalf("encode response: %v", err)
	}
}

func TestTUIFederationClientsKeepAuthRolesSeparate(t *testing.T) {
	t.Setenv("KATA_AUTH_TOKEN", "global-token")
	ctx := t.Context()
	var spokeInstanceAuth, spokeStatusAuth, spokeJoinAuth string
	var hubListAuth, hubEnsureAuth, hubEnsureActor, hubEnableAuth, hubEnrollmentAuth, hubMetadataAuth string
	var joinBody tuiclient.CreateFederationReplicaInput
	hubProjectID := int64(42)

	spokeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/instance":
			spokeInstanceAuth = r.Header.Get("Authorization")
			respondJSON(t, w, tuiclient.InstanceInfo{
				InstanceUID:   "01HZNQ7VFPK1XGD8R5MABCD4EA",
				Version:       "dev",
				SchemaVersion: 1,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/federation/status":
			spokeStatusAuth = r.Header.Get("Authorization")
			respondJSON(t, w, api.FederationStatusBody{Statuses: []api.FederationProjectStatus{}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/federation/replicas":
			spokeJoinAuth = r.Header.Get("Authorization")
			require.NoError(t, json.NewDecoder(r.Body).Decode(&joinBody))
			respondJSON(t, w, api.CreateFederationReplicaResponseBody{})
		default:
			t.Fatalf("unexpected spoke request: %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(spokeSrv.Close)

	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects":
			hubListAuth = r.Header.Get("Authorization")
			respondJSON(t, w, map[string]any{"projects": []map[string]any{{"id": hubProjectID, "name": "spoke-project"}}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects":
			hubEnsureAuth = r.Header.Get("Authorization")
			var body struct {
				Actor string `json:"actor"`
			}
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			hubEnsureActor = body.Actor
			respondJSON(t, w, map[string]any{"project": map[string]any{"id": hubProjectID, "name": "spoke-project"}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/42/federation/enable":
			hubEnableAuth = r.Header.Get("Authorization")
			respondJSON(t, w, api.ProjectFederationBody{
				ProjectID:              hubProjectID,
				ProjectUID:             "01HZNQ7VFPK1XGD8R5MABCD4EX",
				ProjectName:            "spoke-project",
				ReplayHorizonEventID:   9,
				BaselineThroughEventID: 11,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/federation/enrollments":
			hubEnrollmentAuth = r.Header.Get("Authorization")
			respondJSON(t, w, api.FederationEnrollmentOut{
				ID:               7,
				SpokeInstanceUID: "01HZNQ7VFPK1XGD8R5MABCD4EA",
				ProjectID:        &hubProjectID,
				Capabilities:     "claim,pull,push",
				Actor:            "wesm",
				Token:            "enrollment-token",
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/42/federation/metadata":
			hubMetadataAuth = r.Header.Get("Authorization")
			respondJSON(t, w, api.ProjectFederationBody{
				ProjectID:              hubProjectID,
				ProjectUID:             "01HZNQ7VFPK1XGD8R5MABCD4EX",
				ProjectName:            "spoke-project",
				ReplayHorizonEventID:   9,
				BaselineThroughEventID: 11,
			})
		default:
			t.Fatalf("unexpected hub request: %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(hubSrv.Close)

	spokeHTTP, err := clientpkg.NewHTTPClientForTarget(ctx, spokeSrv.URL,
		clientpkg.TargetAuth{Token: "spoke-token"}, clientpkg.Opts{})
	require.NoError(t, err)
	spoke := tuiclient.NewClient(spokeSrv.URL, spokeHTTP)
	hubAdmin, _, err := newHubAdminClient(ctx, daemonTarget{
		Name:  "hub",
		Token: "hub-admin-token",
		URL:   hubSrv.URL,
		resolved: clientpkg.ResolvedDaemon{
			Source: clientpkg.DaemonSourceInjected, BaseURL: hubSrv.URL, Token: "hub-admin-token",
		},
	})
	require.NoError(t, err)

	_, err = spoke.GetInstance(ctx)
	require.NoError(t, err)
	_, err = spoke.FederationStatus(ctx)
	require.NoError(t, err)
	_, err = hubAdmin.ListProjects(ctx)
	require.NoError(t, err)
	_, err = hubAdmin.EnsureProject(ctx, "spoke-project", "user-a")
	require.NoError(t, err)
	_, err = hubAdmin.EnableFederation(ctx, hubProjectID, "requested")
	require.NoError(t, err)
	enrollment, err := hubAdmin.CreateFederationEnrollment(ctx, tuiclient.CreateFederationEnrollmentInput{
		SpokeInstanceUID: "01HZNQ7VFPK1XGD8R5MABCD4EA",
		ProjectID:        &hubProjectID,
		Capabilities:     "claim,pull,push",
		Actor:            "requested",
	})
	require.NoError(t, err)
	hubEnrollment, err := newHubEnrollmentClient(ctx, hubSrv.URL, enrollment.Token, false)
	require.NoError(t, err)
	metadata, err := hubEnrollment.ProjectFederation(ctx, hubProjectID)
	require.NoError(t, err)
	_, err = spoke.CreateFederationReplica(ctx, tuiclient.CreateFederationReplicaInput{
		HubURL:                 hubSrv.URL,
		HubProjectID:           hubProjectID,
		HubProjectUID:          metadata.ProjectUID,
		ProjectName:            metadata.ProjectName,
		ReplayHorizonEventID:   metadata.ReplayHorizonEventID,
		BaselineThroughEventID: metadata.BaselineThroughEventID,
		Token:                  enrollment.Token,
		Capabilities:           "claim,pull,push",
		Actor:                  enrollment.Actor,
		PushEnabled:            true,
		AdoptExisting:          true,
	})
	require.NoError(t, err)

	assert.Equal(t, "Bearer spoke-token", spokeInstanceAuth)
	assert.Equal(t, "Bearer spoke-token", spokeStatusAuth)
	assert.Equal(t, "Bearer spoke-token", spokeJoinAuth)
	assert.Equal(t, "Bearer hub-admin-token", hubListAuth)
	assert.Equal(t, "Bearer hub-admin-token", hubEnsureAuth)
	assert.Equal(t, "user-a", hubEnsureActor)
	assert.Equal(t, "Bearer hub-admin-token", hubEnableAuth)
	assert.Equal(t, "Bearer hub-admin-token", hubEnrollmentAuth)
	assert.Equal(t, "Bearer enrollment-token", hubMetadataAuth)
	assert.Equal(t, "enrollment-token", joinBody.Token)
	assert.Equal(t, "claim,pull,push", joinBody.Capabilities)
	assert.True(t, joinBody.PushEnabled)
	assert.True(t, joinBody.AdoptExisting)
	for _, got := range []string{
		spokeInstanceAuth, spokeStatusAuth, spokeJoinAuth,
		hubListAuth, hubEnsureAuth, hubEnableAuth, hubEnrollmentAuth, hubMetadataAuth,
	} {
		assert.NotEqual(t, "Bearer global-token", got)
	}
}

func TestTUIHubAdminClientRejectsPlainHTTPHostnameWithoutAllowInsecure(t *testing.T) {
	_, _, err := newHubAdminClient(t.Context(), daemonTarget{
		Name:  "hub",
		Token: "hub-admin-token",
		URL:   "http://hub.internal:7777",
		resolved: clientpkg.ResolvedDaemon{
			Source: clientpkg.DaemonSourceInjected, BaseURL: "http://hub.internal:7777", Token: "hub-admin-token",
		},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "allow_insecure")
}

func TestTUIHubAdminClientResolvesMatchedLeaveTargetTokenEnv(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	t.Setenv("HUB_ADMIN_TOKEN", "catalog-env-token")
	srv := startTUIPingServer(t)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(`
[[daemon]]
name = "hub"
url = "`+srv.URL+`"
token_env = "HUB_ADMIN_TOKEN"
`), 0o600))
	m := newTestModel()
	m.daemonTargets = daemonTargetsFromConfig([]config.CatalogDaemonConfig{{ //nolint:gosec // Fake credential environment name verifies catalog lookup.
		Name: "hub", URL: srv.URL, TokenEnv: "HUB_ADMIN_TOKEN",
	}})
	target := m.federationLeaveHubTarget(srv.URL, false)

	_, resolved, err := newHubAdminClient(t.Context(), target)

	require.NoError(t, err)
	assert.Equal(t, "catalog-env-token", resolved.resolved.Token)
	assert.Equal(t, srv.URL, resolved.resolved.BaseURL)
}

func TestTUIHubAdminClientDoesNotSendGlobalDaemonTokenToCatalogHub(t *testing.T) {
	for _, tt := range []struct {
		name       string
		credential string
		token      string
		tokenEnv   string
	}{
		{ //nolint:gosec // Fake credential literals exercise the catalog-token boundary.
			name:       "literal token",
			credential: "token = \"hub-token\"",
			token:      "hub-token",
		},
		{ //nolint:gosec // Fake credential literals exercise the catalog-token boundary.
			name:       "token env",
			credential: "token_env = \"HUB_CATALOG_TOKEN\"",
			tokenEnv:   "HUB_CATALOG_TOKEN",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("KATA_HOME", home)
			t.Setenv("KATA_AUTH_TOKEN", "local-daemon-token")
			if tt.tokenEnv != "" {
				t.Setenv(tt.tokenEnv, "hub-token")
			}
			var gotAuth string
			var allAuth []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if auth := r.Header.Get("Authorization"); auth != "" {
					allAuth = append(allAuth, auth)
				}
				switch r.URL.Path {
				case "/api/v1/ping":
					respondJSON(t, w, map[string]any{"ok": true, "service": "kata", "version": "test"})
				case "/api/v1/instance":
					gotAuth = r.Header.Get("Authorization")
					respondJSON(t, w, map[string]any{"instance_uid": "01HZNQ7VFPK1XGD8R5MABCD4EA"})
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(srv.Close)
			require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(`
[[daemon]]
name = "hub"
url = "`+srv.URL+`"
`+tt.credential+`
`), 0o600))
			targets := daemonTargetsFromConfig([]config.CatalogDaemonConfig{{
				Name: "hub", URL: srv.URL, Token: tt.token, TokenEnv: tt.tokenEnv,
			}})

			hub, _, err := newHubAdminClient(t.Context(), targets[0])
			require.NoError(t, err)
			_, err = hub.GetInstance(t.Context())
			require.NoError(t, err)

			assert.Equal(t, "Bearer hub-token", gotAuth)
			assert.NotContains(t, allAuth, "Bearer local-daemon-token")
		})
	}
}

func TestTUIHubAdminClientInjectedRemoteRetainsPrivateNetworkTrustWithoutGlobalToken(t *testing.T) {
	endpoint := "http://100.64.0.5:7777"
	for _, tt := range []struct {
		name   string
		target func() daemonTarget
	}{
		{
			name: "leave fallback",
			target: func() daemonTarget {
				m := newTestModel()
				m.daemonTargets = []daemonTarget{{Name: "local", Local: true}}
				return m.federationLeaveHubTarget(endpoint, false)
			},
		},
		{
			name: "empty resolved base URL",
			target: func() daemonTarget {
				return daemonTarget{
					URL: endpoint,
					resolved: clientpkg.ResolvedDaemon{
						Source: clientpkg.DaemonSourceInjected,
					},
				}
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("KATA_HOME", home)
			t.Setenv("KATA_AUTH_TOKEN", "local-daemon-token")
			t.Setenv("KATA_TRUST_PRIVATE_NETWORK", "1")
			require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("[auth\n"), 0o600))

			hub, resolved, err := newHubAdminClient(t.Context(), tt.target())

			require.NoError(t, err)
			require.NotNil(t, hub)
			assert.Equal(t, endpoint, resolved.resolved.BaseURL)
			assert.True(t, resolved.resolved.TrustPrivateNetwork)
			assert.Empty(t, resolved.resolved.Token,
				"the local daemon token must never be sent to an injected hub")
		})
	}
}

func TestTUIHubAdminClientLocalNamedTargetRetainsLocalDaemonGlobalAuth(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	t.Setenv("KATA_AUTH_TOKEN", "local-daemon-token")
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(`
[[daemon]]
name = "local"
local = true
`), 0o600))
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		respondJSON(t, w, map[string]any{"instance_uid": "01HZNQ7VFPK1XGD8R5MABCD4EA"})
	}))
	t.Cleanup(srv.Close)
	ctx := context.WithValue(t.Context(), clientpkg.BaseURLKey{}, srv.URL)
	target := daemonTargetsFromConfig([]config.CatalogDaemonConfig{{
		Name: "local", Local: true,
	}})[0]

	hub, resolved, err := newHubAdminClient(ctx, target)
	require.NoError(t, err)
	_, err = hub.GetInstance(ctx)
	require.NoError(t, err)

	assert.Equal(t, "Bearer local-daemon-token", gotAuth)
	assert.Equal(t, "local-daemon-token", resolved.resolved.Token)
}

func TestTUIHubEnrollmentClientCarriesAllowInsecureForPlainHTTPHostname(t *testing.T) {
	_, err := newHubEnrollmentClient(t.Context(), "http://hub.internal:7777", "enrollment-token", false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "allow_insecure")

	client, err := newHubEnrollmentClient(t.Context(), "http://hub.internal:7777", "enrollment-token", true)
	require.NoError(t, err)
	require.NotNil(t, client)
}

func TestModel_FetchInitialUsesQueueFetchFilter(t *testing.T) {
	var gotQuery string
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"issues":[]}`))
	})
	m := Model{
		api:   c,
		scope: scope{projectID: 7},
		list:  listModel{filter: tuiclient.ListFilter{Status: "closed"}},
	}
	msg := m.fetchInitial()()
	fetched, ok := msg.(initialFetchMsg)
	if !ok {
		t.Fatalf("fetchInitial msg = %T, want initialFetchMsg", msg)
	}
	require.NoError(t, fetched.err)
	if !strings.Contains(gotQuery, "limit=2001") {
		t.Fatalf("limit not sent: %q", gotQuery)
	}
	if strings.Contains(gotQuery, "status=") {
		t.Fatalf("render status leaked into initial fetch: %q", gotQuery)
	}
	if !cacheKeysEqual(fetched.dispatchKey, cacheKey{projectID: 7, limit: queueFetchLimit}) {
		t.Fatalf("dispatchKey = %+v", fetched.dispatchKey)
	}
}

func TestModel_FetchInitialHonorsConfiguredLimit(t *testing.T) {
	t.Run("custom positive limit", func(t *testing.T) {
		var gotQuery string
		c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			gotQuery = r.URL.RawQuery
			respondJSON(t, w, map[string]any{"issues": []any{}})
		})
		m := initialModel(Options{Limit: new(5000)})
		m.api = c
		m.scope = scope{projectID: 7}
		fetched := m.fetchInitial()().(initialFetchMsg)
		require.NoError(t, fetched.err)
		assert.Equal(t, "limit=5001", gotQuery)
		assert.Equal(t, cacheKey{projectID: 7, limit: 5001}, fetched.dispatchKey)
		assert.Equal(t, cacheKey{projectID: 7, limit: 5001}, m.currentCacheKey())
	})

	t.Run("zero disables limit", func(t *testing.T) {
		var gotQuery string
		c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			gotQuery = r.URL.RawQuery
			respondJSON(t, w, map[string]any{"issues": []any{}})
		})
		m := initialModel(Options{Limit: new(0)})
		m.api = c
		m.scope = scope{projectID: 7}
		fetched := m.fetchInitial()().(initialFetchMsg)
		require.NoError(t, fetched.err)
		assert.Empty(t, gotQuery)
		assert.Equal(t, cacheKey{projectID: 7, limit: 0}, fetched.dispatchKey)
		assert.Equal(t, cacheKey{projectID: 7, limit: 0}, m.currentCacheKey())
	})
}

func TestModel_ConfiguredLimitSurvivesScopeSwitches(t *testing.T) {
	var queries []string
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		queries = append(queries, r.URL.RawQuery)
		respondJSON(t, w, map[string]any{"issues": []any{}})
	})
	m := initialModel(Options{Limit: new(3500)})
	m.api = c
	m.scope = scope{projectID: 1}
	m.projectsByID = map[int64]string{1: "alpha", 2: "beta"}

	next, cmd := m.applyProjectsViewSelection([]projectsRow{{projectID: 2, name: "beta"}})
	require.NotNil(t, cmd)
	fetched := cmd().(initialFetchMsg)
	require.NoError(t, fetched.err)
	assert.Equal(t, []string{"limit=3501"}, queries)
	assert.Equal(t, cacheKey{projectID: 2, scopeGen: next.scope.scopeGen, limit: 3501}, next.currentCacheKey())

	refetched := next.list.refetchCmd(c, next.scope)().(refetchedMsg)
	require.NoError(t, refetched.err)
	assert.Equal(t, []string{"limit=3501", "limit=3501"}, queries)
	assert.Equal(t, cacheKey{projectID: 2, scopeGen: next.scope.scopeGen, limit: 3501}, refetched.dispatchKey)

	next.inboxPending = true
	inboxModel, inboxCmd := next.handleInboxProjectLoaded(inboxProjectLoadedMsg{
		found:   true,
		project: tuiclient.ProjectSummary{ID: 9, Name: "inbox"},
	})
	require.NotNil(t, inboxCmd)
	inboxFetched := inboxCmd().(initialFetchMsg)
	require.NoError(t, inboxFetched.err)
	assert.Equal(t, []string{"limit=3501", "limit=3501", "limit=3501&status=open"}, queries)
	assert.Equal(t, cacheKey{projectID: 9, scopeGen: inboxModel.scope.scopeGen, limit: 3501}, inboxModel.currentCacheKey())
}

func TestRecurrenceHistoricalRefUsesCurrentProject(t *testing.T) {
	h := newRecurrenceHarness(t, viewDetail)
	oldProject, oldRef := h.issue.ProjectID, h.issue.ShortID
	destination, err := h.env.DB.CreateProject(t.Context(), "destination-project")
	require.NoError(t, err)
	moved, err := h.api.MoveIssueWithResponse(t.Context(), &generated.MoveIssueRequestOptions{
		PathParams: &generated.MoveIssuePath{ProjectID: oldProject, Ref: oldRef},
		Body:       &generated.MoveIssueBody{ToProjectUID: destination.UID, Actor: new("alice")},
		Header:     &generated.MoveIssueHeaders{IfMatch: new(recurrenceclient.ETag(h.issue.Revision))},
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, moved.HTTPResponse.StatusCode, string(moved.Body))
	h.issue.ProjectID = destination.ID
	h.startBehindTheTUI("FREQ=WEEKLY", "2026-11-09", "Europe/Paris")
	detail, err := h.client.GetIssueDetail(t.Context(), oldProject, oldRef)
	require.NoError(t, err)
	assert.NotNil(t, detail.Recurrence, "historical references show the destination's recurrence")
	changed, err := h.client.SaveRecurrence(t.Context(), oldProject, oldRef, tuiclient.RecurrenceInput{
		Rule: "FREQ=DAILY", Start: "2026-11-09", Zone: "Europe/Paris", Recurrence: new(h.rows()[0]), Actor: "alice",
	})
	require.NoError(t, err)
	assert.True(t, changed.Changed)
	assert.Equal(t, "FREQ=DAILY", h.rows()[0].RRule, "saves through a historical reference use the current project")
}

// A TUI request to a daemon on another host gets enough time for a dial to move
// past an address that never answers, including through the undo wrapper the
// model holds; the local daemon keeps the 5 s budget.
func TestRequestTimeoutForFollowsTarget(t *testing.T) {
	t.Setenv(clientpkg.HTTPTimeoutEnvVar, "")
	remote := tuiclient.NewClient("https://daemon.example", nil)
	local := tuiclient.NewClient("http://kata.invalid", nil)
	assert.Equal(t, 11*time.Second, tuiclient.RequestTimeoutFor(remote))
	assert.Equal(t, 11*time.Second, tuiclient.RequestTimeoutFor(newUndoClient(remote)))
	assert.Equal(t, 5*time.Second, tuiclient.RequestTimeoutFor(local))
	assert.Equal(t, 5*time.Second, tuiclient.RequestTimeoutFor(newUndoClient(local)))
	assert.Equal(t, 5*time.Second, tuiclient.RequestTimeoutFor(struct{}{}))
}

func TestRequestTimeoutForHonorsKATAHTTPTimeout(t *testing.T) {
	remote := tuiclient.NewClient("https://daemon.example", nil)
	local := tuiclient.NewClient("http://kata.invalid", nil)

	t.Run("longer timeout applies everywhere", func(t *testing.T) {
		t.Setenv(clientpkg.HTTPTimeoutEnvVar, "30s")
		assert.Equal(t, 30*time.Second, tuiclient.RequestTimeoutFor(local))
		assert.Equal(t, 30*time.Second, tuiclient.RequestTimeoutFor(newUndoClient(local)))
		assert.Equal(t, 30*time.Second, tuiclient.RequestTimeoutFor(remote))
		assert.Equal(t, 30*time.Second, tuiclient.RequestTimeoutFor(newUndoClient(remote)))
		assert.Equal(t, 30*time.Second, tuiclient.RequestTimeoutFor(struct{}{}))
	})

	t.Run("short timeout keeps 11s remote floor", func(t *testing.T) {
		t.Setenv(clientpkg.HTTPTimeoutEnvVar, "1s")
		assert.Equal(t, time.Second, tuiclient.RequestTimeoutFor(local))
		assert.Equal(t, time.Second, tuiclient.RequestTimeoutFor(newUndoClient(local)))
		assert.Equal(t, 11*time.Second, tuiclient.RequestTimeoutFor(remote))
		assert.Equal(t, 11*time.Second, tuiclient.RequestTimeoutFor(newUndoClient(remote)))
	})

	t.Run("invalid value falls back to default", func(t *testing.T) {
		t.Setenv(clientpkg.HTTPTimeoutEnvVar, "not-a-duration")
		assert.Equal(t, tuiclient.DefaultHTTPTimeout, tuiclient.RequestTimeoutFor(local))
		assert.Equal(t, 11*time.Second, tuiclient.RequestTimeoutFor(remote))
	})
}

// A timed claim on a spoke waits for the daemon's hub forward, which can take
// longer than the 5 s local budget, so the TUI must keep waiting for it.
func TestDetailTimedClaimWaitsPastLocalBudgetForHubForward(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		forwarded := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			select {
			case <-r.Context().Done():
				return nil, r.Context().Err()
			case <-time.After(12 * time.Second):
			}
			body := `{"issue":{"short_id":"abc4","title":"t","status":"open"},"events":[],"changed":true}`
			return &http.Response{
				StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
				Body: io.NopCloser(strings.NewReader(body)), Request: r,
			}, nil
		})
		c := tuiclient.NewClient(clientpkg.UnixBase, &http.Client{Transport: forwarded, Timeout: tuiclient.DefaultHTTPTimeout})
		dm := detailModel{issue: &tuiclient.Issue{ShortID: "abc4"}, scopePID: 7, actor: "alice"}

		msg := dm.dispatchTimedAssignment(c, "1h")()

		done, ok := msg.(mutationDoneMsg)
		require.True(t, ok, "%T", msg)
		require.NoError(t, done.err)
	})
}
