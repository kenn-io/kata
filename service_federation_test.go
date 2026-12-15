package kata

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
)

func TestServiceRunWakesFederationOnCommittedEvent(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	ctx := t.Context()
	hubService, err := New(ctx, Config{
		DSN:  filepath.Join(t.TempDir(), "hub.db"),
		Auth: AuthConfig{TrustCallerAuthentication: true},
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, hubService.Close()) })
	hubServer := httptest.NewServer(hubService.Handler())
	t.Cleanup(hubServer.Close)

	hubProject, err := hubService.store.CreateProject(ctx, "hub-project")
	require.NoError(t, err)
	hubBinding, err := hubService.store.EnableProjectFederation(ctx, hubProject.ID, "example-user")
	require.NoError(t, err)

	credentials := newServiceFederationCredentialStore()
	spokeService, err := New(ctx, Config{
		DSN:                   filepath.Join(t.TempDir(), "spoke.db"),
		Auth:                  AuthConfig{TrustCallerAuthentication: true},
		FederationCredentials: credentials,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, spokeService.Close()) })
	spokeProject, err := spokeService.store.CreateProjectWithUID(ctx, "spoke-project", hubProject.UID)
	require.NoError(t, err)
	enrollment, err := hubService.store.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		SpokeInstanceUID: spokeService.store.InstanceUID(),
		ProjectID:        &hubProject.ID,
		Capabilities:     "pull,push",
		Actor:            "example-user",
	})
	require.NoError(t, err)

	offlineHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
	}))
	t.Cleanup(offlineHub.Close)
	_, err = spokeService.store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            spokeProject.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               offlineHub.URL,
		HubProjectID:         hubProject.ID,
		HubProjectUID:        hubProject.UID,
		ReplayHorizonEventID: hubBinding.ReplayHorizonEventID,
		PushEnabled:          true,
		Actor:                "example-user",
		AllowInsecure:        true,
		Enabled:              true,
	})
	require.NoError(t, err)
	require.NoError(t, credentials.StoreFederationCredential(ctx, spokeProject.UID, FederationCredential{
		HubURL: offlineHub.URL, HubProjectID: hubProject.ID,
		Token: enrollment.Token, AllowInsecure: true,
	}))

	runCtx, cancelRun := context.WithCancel(ctx)
	runDone := make(chan error, 1)
	go func() { runDone <- spokeService.Run(runCtx) }()
	t.Cleanup(func() {
		cancelRun()
		require.NoError(t, <-runDone)
	})
	require.Eventually(t, func() bool {
		status, statusErr := spokeService.store.FederationSyncStatusByProject(ctx, spokeProject.ID)
		return statusErr == nil && status.LastError != nil
	}, 2*time.Second, 10*time.Millisecond)

	binding, err := spokeService.store.FederationBindingByProject(ctx, spokeProject.ID)
	require.NoError(t, err)
	binding.HubURL = hubServer.URL
	_, err = spokeService.store.UpsertFederationBinding(ctx, binding)
	require.NoError(t, err)
	require.NoError(t, credentials.StoreFederationCredential(ctx, spokeProject.UID, FederationCredential{
		HubURL: hubServer.URL, HubProjectID: hubProject.ID,
		Token: enrollment.Token, AllowInsecure: true,
	}))
	issue, event, err := spokeService.store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: spokeProject.ID, Title: "wake federation", Author: "example-user",
	})
	require.NoError(t, err)
	spokeService.broadcaster.Broadcast(daemon.NewEventMsg(spokeProject.ID, event))

	require.Eventually(t, func() bool {
		_, issueErr := hubService.store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
		status, statusErr := spokeService.store.FederationSyncStatusByProject(ctx, spokeProject.ID)
		// The hub commit becomes visible before the spoke finishes pulling its echo.
		// Keep Run alive until that successful pass clears the seeded offline error.
		return issueErr == nil && statusErr == nil && status.LastError == nil
	}, 2*time.Second, 10*time.Millisecond, "federation push should be event-driven, not wait for the 30-second poll")
}

func TestMountedServiceOmitsUnsupportedFederationRebindRoute(t *testing.T) {
	service, err := New(t.Context(), Config{
		DSN:  filepath.Join(t.TempDir(), "service.db"),
		Auth: AuthConfig{TrustCallerAuthentication: true},
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, service.Close()) })
	server := httptest.NewServer(service.Handler())
	t.Cleanup(server.Close)

	req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/api/v1/federation/replicas/1/actions/rebind", bytes.NewBufferString(`{"hub_catalog":"primary-hub"}`))
	require.NoError(t, reqErr)
	req.Header.Set("Content-Type", "application/json")
	response, err := server.Client().Do(req)
	require.NoError(t, err)
	defer func() { _ = response.Body.Close() }()

	assert.Equal(t, http.StatusNotFound, response.StatusCode)
}

func TestServicesIsolateFederationCredentialsForSharedProjectUID(t *testing.T) {
	ctx := t.Context()
	projectUID := "01HZNQ7VFPK1XGD8R5MABCD4EX"
	capabilities := []string{"pull", "pull,push"}
	services := make([]*Service, len(capabilities))
	projectIDs := make([]int64, len(capabilities))
	for i := range capabilities {
		service, err := New(ctx, Config{
			DSN:  filepath.Join(t.TempDir(), "service.db"),
			Auth: AuthConfig{TrustCallerAuthentication: true},
		})
		require.NoError(t, err)
		services[i] = service
		t.Cleanup(func() { require.NoError(t, service.Close()) })
		requestBody, err := json.Marshal(map[string]any{
			"hub_url":                 "https://hub.example",
			"hub_project_id":          42,
			"hub_project_uid":         projectUID,
			"project_name":            "shared-project",
			"replay_horizon_event_id": 1,
			"actor":                   "example-user",
			"token":                   "token-" + capabilities[i],
			"capabilities":            capabilities[i],
		})
		require.NoError(t, err)
		request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/federation/replicas", bytes.NewReader(requestBody))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		service.Handler().ServeHTTP(response, request)
		require.Equal(t, http.StatusOK, response.Code)
		var created api.CreateFederationReplicaResponseBody
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &created))
		projectIDs[i] = created.Project.ID
	}

	for i := range services {
		statuses := serviceFederationStatuses(t, services[i])
		require.Len(t, statuses, 1)
		assert.Equal(t, capabilities[i], statuses[0].Capabilities)
	}

	leaveBody, err := json.Marshal(map[string]any{"actor": "example-user"})
	require.NoError(t, err)
	request := httptest.NewRequestWithContext(t.Context(),
		http.MethodPost,
		"/api/v1/federation/replicas/"+fmt.Sprint(projectIDs[0])+"/actions/leave",
		bytes.NewReader(leaveBody),
	)
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	services[0].Handler().ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code)
	assert.Empty(t, serviceFederationStatuses(t, services[0]))
	secondStatuses := serviceFederationStatuses(t, services[1])
	require.Len(t, secondStatuses, 1)
	assert.Equal(t, capabilities[1], secondStatuses[0].Capabilities)
}

func serviceFederationStatuses(t *testing.T, service *Service) []api.FederationProjectStatus {
	t.Helper()
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/federation/status", nil)
	response := httptest.NewRecorder()
	service.Handler().ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code)
	var body api.FederationStatusBody
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
	return body.Statuses
}

type serviceFederationCredentialStore struct {
	mu      sync.Mutex
	entries map[string]FederationCredential
}

var _ FederationCredentialStore = (*serviceFederationCredentialStore)(nil)
var _ config.FederationManagedCredentialStore = serviceCredentialStoreAdapter{}

func newServiceFederationCredentialStore() *serviceFederationCredentialStore {
	return &serviceFederationCredentialStore{entries: make(map[string]FederationCredential)}
}

func (s *serviceFederationCredentialStore) FederationCredential(
	_ context.Context, projectUID string,
) (FederationCredential, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	credential, ok := s.entries[projectUID]
	return credential, ok, nil
}

func (s *serviceFederationCredentialStore) StoreFederationCredential(
	_ context.Context, projectUID string, credential FederationCredential,
) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries[projectUID] = credential
	return nil
}

func (s *serviceFederationCredentialStore) DeleteFederationCredential(
	_ context.Context, projectUID string,
) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.entries, projectUID)
	return nil
}

// recordingHookSink is a hooks.Sink that keeps every enqueued event so a test
// can assert which events reached webhook delivery.
type recordingHookSink struct {
	mu     sync.Mutex
	events []db.Event
}

func (s *recordingHookSink) Enqueue(evt db.Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, evt)
}

func (s *recordingHookSink) snapshot() []db.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]db.Event(nil), s.events...)
}

// TestServiceRunEnqueuesHooksForFederationPulledEvents pins that a mounted
// service delivers hooks for events it pulled from a hub, matching the
// standalone daemon's federation callback. Before the fix the mounted service
// only broadcast pulled events over SSE, so webhooks never fired for them.
func TestServiceRunEnqueuesHooksForFederationPulledEvents(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	ctx := t.Context()
	hubService, err := New(ctx, Config{
		DSN:  filepath.Join(t.TempDir(), "hub.db"),
		Auth: AuthConfig{TrustCallerAuthentication: true},
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, hubService.Close()) })
	hubServer := httptest.NewServer(hubService.Handler())
	t.Cleanup(hubServer.Close)

	hubProject, err := hubService.store.CreateProject(ctx, "hub-project")
	require.NoError(t, err)
	hubBinding, err := hubService.store.EnableProjectFederation(ctx, hubProject.ID, "example-user")
	require.NoError(t, err)

	credentials := newServiceFederationCredentialStore()
	spokeService, err := New(ctx, Config{
		DSN:                   filepath.Join(t.TempDir(), "spoke.db"),
		Auth:                  AuthConfig{TrustCallerAuthentication: true},
		FederationCredentials: credentials,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, spokeService.Close()) })
	sink := &recordingHookSink{}
	spokeService.publish = daemon.NewEventPublisher(spokeService.broadcaster, sink)

	spokeProject, err := spokeService.store.CreateProjectWithUID(ctx, "spoke-project", hubProject.UID)
	require.NoError(t, err)
	enrollment, err := hubService.store.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		SpokeInstanceUID: spokeService.store.InstanceUID(),
		ProjectID:        &hubProject.ID,
		Capabilities:     "pull,push",
		Actor:            "example-user",
	})
	require.NoError(t, err)
	_, err = spokeService.store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            spokeProject.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               hubServer.URL,
		HubProjectID:         hubProject.ID,
		HubProjectUID:        hubProject.UID,
		ReplayHorizonEventID: hubBinding.ReplayHorizonEventID,
		PushEnabled:          true,
		Actor:                "example-user",
		AllowInsecure:        true,
		Enabled:              true,
	})
	require.NoError(t, err)
	require.NoError(t, credentials.StoreFederationCredential(ctx, spokeProject.UID, FederationCredential{
		HubURL: hubServer.URL, HubProjectID: hubProject.ID,
		Token: enrollment.Token, AllowInsecure: true,
	}))

	// Create the hub-side issue before Run starts: the runner syncs once
	// immediately, so the first pull carries this issue's events.
	hubIssue, _, err := hubService.store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: hubProject.ID, Title: "pulled to spoke", Author: "example-user",
	})
	require.NoError(t, err)

	runCtx, cancelRun := context.WithCancel(ctx)
	runDone := make(chan error, 1)
	go func() { runDone <- spokeService.Run(runCtx) }()
	t.Cleanup(func() {
		cancelRun()
		require.NoError(t, <-runDone)
	})

	require.Eventually(t, func() bool {
		_, issueErr := spokeService.store.IssueByUID(ctx, hubIssue.UID, db.IncludeDeletedNo)
		return issueErr == nil
	}, 5*time.Second, 20*time.Millisecond, "spoke should pull the hub issue")

	require.Eventually(t, func() bool {
		for _, evt := range sink.snapshot() {
			if evt.Type == "issue.created" && evt.IssueUID != nil && *evt.IssueUID == hubIssue.UID {
				return true
			}
		}
		return false
	}, 5*time.Second, 20*time.Millisecond,
		"federation-pulled events must reach the hook sink, not only the SSE broadcaster")
}

func TestServiceEmbeddingsOffUsesLocalSearch(t *testing.T) {
	for _, embeddings := range []EmbeddingsConfig{
		{Off: true, Local: true, Dims: -1},
		{Off: true, BaseURL: "http://127.0.0.1:1234", Model: "test", Dims: 2},
	} {
		t.Run(fmt.Sprintf("local=%t", embeddings.Local), func(t *testing.T) {
			ctx := t.Context()
			var calls atomic.Int32
			hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				http.Error(w, "unexpected hub request", http.StatusInternalServerError)
			}))
			t.Cleanup(hub.Close)
			credentials := newServiceFederationCredentialStore()
			service, err := New(ctx, Config{
				DSN: filepath.Join(t.TempDir(), "service.db"), Auth: AuthConfig{TrustCallerAuthentication: true},
				Embeddings: embeddings, FederationCredentials: credentials,
			})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, service.Close()) })
			project, err := service.store.CreateProject(ctx, "spoke-project")
			require.NoError(t, err)
			_, _, err = service.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "pending zebra", Author: "tester"})
			require.NoError(t, err)
			_, err = service.store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: hub.URL, HubProjectID: 1, HubProjectUID: project.UID, Enabled: true})
			require.NoError(t, err)
			require.NoError(t, credentials.StoreFederationCredential(ctx, project.UID, FederationCredential{HubURL: hub.URL, HubProjectID: 1, Token: "test-token", AllowInsecure: true}))
			server := httptest.NewServer(service.Handler())
			t.Cleanup(server.Close)
			request, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/api/v1/projects/%d/search?q=zebra", server.URL, project.ID), nil)
			require.NoError(t, err)
			response, err := server.Client().Do(request)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, response.Body.Close()) })
			body, err := io.ReadAll(response.Body)
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, response.StatusCode, string(body))
			require.Contains(t, string(body), "pending zebra")
			require.Equal(t, "false", response.Header.Get("X-Kata-Embeddings-Configured"))
			require.Zero(t, calls.Load())
		})
	}
}
