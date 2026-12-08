package federation_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/federationsigning/signingpolicy"
	"go.kenn.io/kata/pkg/federationprovider"
)

type unavailableProviderProjectStore struct {
	db.Storage
	lookupFailed atomic.Bool
}

func (s *unavailableProviderProjectStore) ProjectByUID(ctx context.Context, uid string) (db.Project, error) {
	if !s.lookupFailed.Swap(true) {
		return db.Project{}, errors.New("database connection interrupted")
	}
	return s.Storage.ProjectByUID(ctx, uid)
}

func TestRemovedProviderCleanupSurvivesPurgedProjectAndDatabaseRetry(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	t.Setenv("KATA_TEST_RECONCILE_PROVIDER", "1")
	t.Setenv("KATA_TEST_PROVIDER_DECISION", "approval_required")
	store := openReconcileStore(t)
	credentials := config.DefaultFederationCredentialStore()
	executable, err := os.Executable()
	require.NoError(t, err)
	project, err := store.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	_, err = daemon.AuthorizeFederationProvider(t.Context(), store, credentials,
		config.CatalogDaemonConfig{Name: "team-hub", URL: "https://hub.example/tasks"},
		config.FederationProjectConfig{Hub: "team-hub", SpokeProject: project.Name, HubProject: "hub-project", Intent: "collaborate", CredentialProvider: []string{executable, "-test.run=^TestReconcileProviderProcess$"}})
	require.NoError(t, err)
	_, _, err = store.RemoveProject(t.Context(), db.RemoveProjectParams{ProjectID: project.ID, Actor: "Example User"})
	require.NoError(t, err)
	_, err = store.PurgeProject(t.Context(), db.PurgeProjectParams{ProjectID: project.ID, Actor: "Example User"})
	require.NoError(t, err)
	t.Setenv("KATA_TEST_PROVIDER_DECISION", "released")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	clock := newManualClock(time.Now())
	r := federation.NewReconciler(federation.ReconcilerConfig{Store: &unavailableProviderProjectStore{Storage: store}, Credentials: credentials, Clock: clock, Wake: cancel})
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	require.Eventually(t, func() bool { return r.Health().LastErrorCategory != "" }, 3*time.Second, 10*time.Millisecond)
	assert.Equal(t, "local_storage", r.Health().LastErrorCategory)
	waitForTimerCount(t, clock, 1)
	clock.Advance(time.Second)
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(federationprovider.AttemptTimeout + time.Second):
		require.FailNow(t, "cleanup did not retry the retained request")
	}
	_, found, err := credentials.FindManagedFederationCredential(t.Context(), project.Name)
	require.NoError(t, err)
	assert.False(t, found)
}

func TestReconcileProviderProcess(_ *testing.T) {
	if os.Getenv("KATA_TEST_RECONCILE_PROVIDER") != "1" {
		return
	}
	request, err := federationprovider.DecodeRequest(os.Stdin)
	if err != nil {
		os.Exit(2)
	}
	if os.Getenv("KATA_TEST_PROVIDER_DECISION") == "exit-two" {
		os.Exit(2)
	}
	if os.Getenv("KATA_TEST_PROVIDER_DECISION") == "exit-one" {
		os.Exit(1)
	}
	if path := os.Getenv("KATA_TEST_PROVIDER_LOG"); path != "" {
		logged := request
		logged.CandidateToken = ""
		line, err := json.Marshal(logged)
		if err != nil {
			os.Exit(1)
		}
		// #nosec G304 G703 -- the parent test supplies a log path inside its own t.TempDir.
		file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			os.Exit(1)
		}
		_, writeErr := file.Write(append(line, '\n'))
		if errors.Join(writeErr, file.Close()) != nil {
			os.Exit(1)
		}
	}
	if request.Operation == "release" && os.Getenv("KATA_TEST_PROVIDER_RELEASE_DECISION") == "exit-two" {
		// The provider may have released the request before failing, so
		// Kata cannot tell whether the old approval still works.
		os.Exit(2)
	}
	if request.Operation == "release" {
		saved, err := config.ReadFederationCredentials()
		if err != nil {
			os.Exit(2)
		}
		// Leave fences the request first. Ended-connection recovery persists
		// EndedConfirmed before release. An intent change keeps the saved
		// request, unfenced, until this release is confirmed.
		intentChange := os.Getenv("KATA_TEST_PROVIDER_INTENT_CHANGE") == "1"
		found := false
		for _, credential := range saved.Projects {
			if credential.Provider != nil && (credential.LeavePending || credential.Provider.EndedConfirmed || intentChange) && credential.Provider.RequestID == request.RequestID {
				found = true
			}
		}
		if !found {
			os.Exit(2)
		}
	}
	response := federationprovider.Response{Version: 1, Operation: request.Operation, RequestID: request.RequestID, Status: federationprovider.Status(os.Getenv("KATA_TEST_PROVIDER_DECISION"))}
	if request.Operation == "confirm_ended" && os.Getenv("KATA_TEST_PROVIDER_CONFIRM_DECISION") != "" {
		response.Status = federationprovider.Status(os.Getenv("KATA_TEST_PROVIDER_CONFIRM_DECISION"))
	}
	if request.Operation == "release" && os.Getenv("KATA_TEST_PROVIDER_RELEASE_DECISION") != "" {
		response.Status = federationprovider.Status(os.Getenv("KATA_TEST_PROVIDER_RELEASE_DECISION"))
	}
	if response.Status == "ready" {
		response.HubURL, response.ProjectID, response.ProjectUID = request.HubURL, 42, hubProjectUID
		if other := os.Getenv("KATA_TEST_PROVIDER_PROJECT_UID"); other != "" {
			response.ProjectUID = other
		}
		response.EnrollmentID, response.Actor = 7, "Example User"
		if os.Getenv("KATA_TEST_PROVIDER_INTENT_CHANGE") == "1" {
			// Each approval names its own actor, as a provider may.
			response.Actor = "Example User (approval " + request.RequestID.String() + ")"
		}
		response.Capabilities = "claim,pull,push"
		if os.Getenv("KATA_TEST_PROVIDER_NO_CLAIM") == "1" {
			response.Capabilities = "pull,push"
		}
		if request.Intent == "read_only" {
			response.Capabilities = "pull"
		}
		response.ExpiresAt = time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	if federationprovider.WriteResponse(os.Stdout, request, response) != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

func waitForTimerCount(t *testing.T, clock *manualClock, count int) {
	t.Helper()
	require.Eventually(t, func() bool {
		return len(clock.snapshotDurations()) == count
	}, time.Second, time.Millisecond)
}

func TestRemovedProviderCleanupDoesNotFollowReusedName(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		rekeyed, createReplacement bool
	}{
		{name: "pending attachment", createReplacement: true},
		{name: "interrupted after rekey", rekeyed: true, createReplacement: true},
		{name: "replacement created by reconciler"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("KATA_HOME", t.TempDir())
			t.Setenv("KATA_TEST_RECONCILE_PROVIDER", "1")
			t.Setenv("KATA_TEST_PROVIDER_DECISION", "ready")
			store := openReconcileStore(t)
			credentials := config.DefaultFederationCredentialStore()
			executable, err := os.Executable()
			require.NoError(t, err)
			catalog := config.CatalogDaemonConfig{Name: "team-hub", URL: "https://hub.example/tasks"}
			mapping := config.FederationProjectConfig{
				Hub: catalog.Name, SpokeProject: "spoke-project", HubProject: "hub-project", Intent: "collaborate",
				CredentialProvider: []string{executable, "-test.run=^TestReconcileProviderProcess$"},
			}
			original, err := store.CreateProject(t.Context(), mapping.SpokeProject)
			require.NoError(t, err)
			saved, err := daemon.AuthorizeFederationProvider(t.Context(), store, credentials, catalog, mapping)
			require.NoError(t, err)
			if tc.rekeyed {
				require.NoError(t, credentials.RekeyFederationCredential(t.Context(), config.FederationCredentialRekey{
					FromProjectUID: saved.ProjectUID, ToProjectUID: hubProjectUID,
					Expected: saved.Credential, Replacement: saved.Credential,
				}))
				saved.ProjectUID = hubProjectUID
			}
			_, _, _, err = store.RenameProjectAndEvent(t.Context(), original.ID, "renamed-project", "Example User")
			require.NoError(t, err)
			if tc.createReplacement {
				_, err = store.CreateProject(t.Context(), mapping.SpokeProject)
				require.NoError(t, err)
			}
			t.Setenv("KATA_TEST_PROVIDER_DECISION", "approval_required")
			t.Setenv("KATA_TEST_PROVIDER_RELEASE_DECISION", "released")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			r := federation.NewReconciler(federation.ReconcilerConfig{
				Store: store, Credentials: credentials, Targets: []federation.Target{{Catalog: catalog, Mapping: mapping}},
				Wake: cancel,
			})
			done := runReconciler(ctx, t, r)
			select {
			case err := <-done:
				require.ErrorIs(t, err, context.Canceled)
			case <-time.After(2 * federationprovider.AttemptTimeout):
				cancel()
				<-done
				require.FailNow(t, "renamed project's request was not cleaned up", "health: %+v", r.Health())
			}
			_, found, err := credentials.FederationCredential(t.Context(), saved.ProjectUID)
			require.NoError(t, err)
			assert.False(t, found, "only the original request should be removed")
			replacement, err := store.ProjectByName(t.Context(), mapping.SpokeProject)
			require.NoError(t, err)
			retained, found, err := credentials.FederationCredential(t.Context(), replacement.UID)
			require.NoError(t, err)
			require.True(t, found, "the new project's pending request must survive cleanup")
			next, err := daemon.AuthorizeFederationProvider(t.Context(), store, credentials, catalog, mapping)
			require.NoError(t, err, "cleanup must not block the project that reused the name")
			assert.Equal(t, retained.Provider.RequestID, next.Credential.Provider.RequestID)
			assert.Equal(t, replacement.UID, next.Credential.Provider.LocalProjectUID)
			assert.NotEqual(t, saved.Credential.Provider.RequestID, next.Credential.Provider.RequestID)
			assert.Equal(t, federationprovider.StatusApprovalRequired, next.Credential.Provider.Status)
			assert.False(t, next.Credential.LeavePending)
			_, err = store.ProjectByID(t.Context(), original.ID)
			require.NoError(t, err, "cleanup must keep local data")
		})
	}
}

func TestReconcilerRemovesProviderMappingAndRetriesExactCleanup(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	t.Setenv("KATA_TEST_RECONCILE_PROVIDER", "1")
	t.Setenv("KATA_TEST_PROVIDER_DECISION", "ready")
	store := openReconcileStore(t)
	credentials := config.DefaultFederationCredentialStore()
	executable, err := os.Executable()
	require.NoError(t, err)
	catalog := config.CatalogDaemonConfig{Name: "team-hub", URL: "https://hub.example/tasks"}
	mapping := config.FederationProjectConfig{
		Hub: catalog.Name, SpokeProject: "spoke-project", HubProject: "hub-project", Intent: "collaborate",
		CredentialProvider: []string{executable, "-test.run=^TestReconcileProviderProcess$"},
	}
	project, err := store.CreateProject(t.Context(), mapping.SpokeProject)
	require.NoError(t, err)
	saved, err := daemon.AuthorizeFederationProvider(t.Context(), store, credentials, catalog, mapping)
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(t.Context(), db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: catalog.URL,
		HubProjectID: 42, HubProjectUID: project.UID, ReplayHorizonEventID: 1, Enabled: true,
	})
	require.NoError(t, err)
	peer := config.FederationCredential{HubURL: "https://other.example", Token: "synthetic-peer-token"}
	require.NoError(t, credentials.StoreFederationCredential(t.Context(), "peer-project", peer))
	_, _, _, err = store.RenameProjectAndEvent(t.Context(), project.ID, "renamed-project", "Example User")
	require.NoError(t, err)

	// The process starts with no configured mappings. Its first cleanup attempt
	// cannot reach the provider; cancellation models shutting down that process.
	t.Setenv("KATA_TEST_PROVIDER_DECISION", "unavailable")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	clock := newManualClock(time.Now())
	r := federation.NewReconciler(federation.ReconcilerConfig{
		Store: store, Credentials: credentials, Clock: clock,
	})
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	//nolint:kennlint // sleeptest: Native database and HTTP worker progress requires real I/O; bounded polling observes retained state.
	require.Eventually(t, func() bool { return r.Health().LastErrorCategory != "" }, federationprovider.AttemptTimeout+time.Second, 10*time.Millisecond)
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	binding, err := store.FederationBindingByProject(t.Context(), project.ID)
	require.NoError(t, err)
	assert.False(t, binding.Enabled)
	pending, found, err := credentials.FindManagedFederationCredential(t.Context(), project.Name)
	require.NoError(t, err)
	require.True(t, found)
	assert.True(t, pending.Credential.LeavePending)
	assert.Equal(t, saved.Credential.Provider.RequestID, pending.Credential.Provider.RequestID)
	assert.True(t, saved.Credential.Token == pending.Credential.Token)

	// A new controller and credential handle recover the saved helper/request,
	// without a catalog entry or a new authorization request.
	t.Setenv("KATA_TEST_PROVIDER_DECISION", "released")
	ctx, cancel = context.WithCancel(t.Context())
	defer cancel()
	r = federation.NewReconciler(federation.ReconcilerConfig{
		Store: store, Credentials: config.DefaultFederationCredentialStore(), Wake: cancel,
	})
	require.ErrorIs(t, r.Run(ctx), context.Canceled)
	_, err = store.FederationBindingByProject(t.Context(), project.ID)
	require.ErrorIs(t, err, db.ErrNotFound)
	_, found, err = credentials.FindManagedFederationCredential(t.Context(), project.Name)
	require.NoError(t, err)
	assert.False(t, found)
	_, err = store.ProjectByID(t.Context(), project.ID)
	require.NoError(t, err, "removing a mapping must not remove local tasks")
	peerAfter, found, err := credentials.FederationCredential(t.Context(), "peer-project")
	require.NoError(t, err)
	require.True(t, found)
	assert.True(t, peer.Equal(peerAfter))
}

func TestReconcileProviderUsesApprovedMetadataWithoutCatalogAdministration(t *testing.T) {
	for _, tc := range []struct {
		name, intent string
		existingData bool
		signed       bool
	}{
		{name: "read_only", intent: "read_only"},
		{name: "signed collaborate", intent: "collaborate", signed: true},
		{name: "collaborate", intent: "collaborate"},
		{name: "collaborate without claiming", intent: "collaborate"},
		{name: "migrate", intent: "migrate", existingData: true},
		{name: "collaborate refuses existing data", intent: "collaborate", existingData: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "collaborate without claiming" {
				t.Setenv("KATA_TEST_PROVIDER_NO_CLAIM", "1")
			}
			intent := tc.intent
			t.Setenv("KATA_HOME", t.TempDir())
			t.Setenv("KATA_TEST_RECONCILE_PROVIDER", "1")
			t.Setenv("KATA_TEST_PROVIDER_DECISION", "approval_required")
			store := openReconcileStore(t)
			credentials := config.DefaultFederationCredentialStore()
			metadataCalls := 0
			badMetadata := true
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				metadataCalls++
				if tc.signed {
					assert.NotEmpty(t, r.Header.Get("Signature"), "saved signing selection applies to provider metadata")
				}
				assert.Equal(t, "/tasks/api/v1/projects/42/federation/metadata", r.URL.Path)
				assert.Equal(t, http.MethodGet, r.Method)
				saved, found, err := credentials.FindManagedFederationCredential(r.Context(), "spoke-project")
				if !assert.NoError(t, err) || !assert.True(t, found) {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				assert.Equal(t, federationprovider.StatusReady, saved.Credential.Provider.Status, "ready must be durable before metadata retrieval")
				assert.True(t, r.Header.Get("Authorization") == "Bearer "+saved.Credential.Token, "metadata must use the reserved federation token")
				projectUID := hubProjectUID
				if badMetadata {
					projectUID = recreatedProjectUID
				}
				// A host-facing key need not be the embedded project's name.
				// Identity checks must still reject the changed UID above.
				assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{
					"project_id": 42, "project_uid": projectUID, "project_name": "embedded-project",
					"replay_horizon_event_id": 9, "baseline_through_event_id": 12,
				}))
			}))
			t.Cleanup(server.Close)
			previousTransport := http.DefaultTransport
			http.DefaultTransport = server.Client().Transport
			t.Cleanup(func() { http.DefaultTransport = previousTransport })
			executable, err := os.Executable()
			require.NoError(t, err)
			catalog := config.CatalogDaemonConfig{Name: "team-hub", URL: server.URL + "/tasks"}
			mapping := config.FederationProjectConfig{
				Hub: catalog.Name, SpokeProject: "spoke-project", HubProject: "hub-project", Intent: federationprovider.Intent(intent),
				CredentialProvider: []string{executable, "-test.run=^TestReconcileProviderProcess$"},
			}
			hub := newFakeHub()
			err = federation.ReconcileMapping(t.Context(), store, credentials, hub, catalog, mapping, nil)
			require.Error(t, err)
			assert.Zero(t, metadataCalls, "pending approval must make no federation request")
			pending, found, err := credentials.FindManagedFederationCredential(t.Context(), mapping.SpokeProject)
			require.NoError(t, err)
			require.True(t, found)
			assert.Equal(t, federationprovider.StatusApprovalRequired, pending.Credential.Provider.Status)
			if tc.signed {
				t.Setenv("TEST_PROVIDER_SIGNING_KEY", strings.Repeat("k", 64))
				replacement := pending
				replacement.Credential.Signing = &signingpolicy.Source{KeyID: "key-a", KeyEnv: "TEST_PROVIDER_SIGNING_KEY", HubURL: catalog.URL}
				require.NoError(t, credentials.ReplaceManagedFederationCredential(t.Context(), pending, replacement))
				pending = replacement
			}

			if tc.existingData {
				local, err := store.ProjectByName(t.Context(), mapping.SpokeProject)
				require.NoError(t, err)
				require.NotEqual(t, hubProjectUID, local.UID)
				_, _, err = store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: local.ID, Title: "Import this task", Author: "Original Author"})
				require.NoError(t, err)
			}
			t.Setenv("KATA_TEST_PROVIDER_DECISION", "ready")
			err = federation.ReconcileMapping(t.Context(), store, credentials, hub, catalog, mapping, nil)
			require.ErrorIs(t, err, federation.ErrBindingConflict, "metadata cannot change the approved project")
			badMetadata = false
			// A saved ready result must work even if the helper becomes unavailable.
			t.Setenv("KATA_TEST_PROVIDER_DECISION", "invalid")
			err = federation.ReconcileMapping(t.Context(), store, credentials, hub, catalog, mapping, nil)
			if tc.existingData && intent != "migrate" {
				require.ErrorIs(t, err, federation.ErrBindingConflict)
				project, err := store.ProjectByName(t.Context(), mapping.SpokeProject)
				require.NoError(t, err)
				assert.Equal(t, pending.ProjectUID, project.UID)
				_, err = store.FederationBindingByProject(t.Context(), project.ID)
				require.ErrorIs(t, err, db.ErrNotFound)
				return
			}
			require.NoError(t, err)
			project, err := store.ProjectByName(t.Context(), mapping.SpokeProject)
			require.NoError(t, err)
			assert.Equal(t, hubProjectUID, project.UID)
			binding, err := store.FederationBindingByProject(t.Context(), project.ID)
			require.NoError(t, err)
			assert.Equal(t, intent != "read_only", binding.PushEnabled)
			assert.Equal(t, int64(8), binding.PullCursorEventID)
			saved, found, err := credentials.FindManagedFederationCredential(t.Context(), mapping.SpokeProject)
			require.NoError(t, err)
			require.True(t, found)
			assert.Equal(t, pending.Credential.Provider.RequestID, saved.Credential.Provider.RequestID)
			assert.True(t, pending.Credential.Token == saved.Credential.Token, "retry must preserve the candidate")
			assert.Equal(t, pending.Credential.Signing, saved.Credential.Signing, "attachment retains the signing selection")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			factoryCalls := 0
			reconciler := federation.NewReconciler(federation.ReconcilerConfig{
				Store: store, Credentials: credentials,
				Targets: []federation.Target{{Catalog: catalog, Mapping: mapping}}, Wake: cancel,
				HubFactory: func(context.Context, config.CatalogDaemonConfig) (federation.Hub, error) {
					factoryCalls++
					return hub, nil
				},
			})
			require.ErrorIs(t, reconciler.Run(ctx), context.Canceled)
			assert.Zero(t, factoryCalls, "provider mappings must not construct an admin client")
			assert.Zero(t, hub.resolveCalls)
			assert.Zero(t, hub.ensureCalls)
			assert.Empty(t, hub.enrollmentCalls)
			assert.Empty(t, hub.rotationCalls)
		})
	}
}

func TestProviderInputErrorIsVisibleAndRetainsExactRequest(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	t.Setenv("KATA_TEST_RECONCILE_PROVIDER", "1")
	t.Setenv("KATA_TEST_PROVIDER_DECISION", "exit-two")
	store := openReconcileStore(t)
	credentials := config.DefaultFederationCredentialStore()
	executable, err := os.Executable()
	require.NoError(t, err)
	catalog := config.CatalogDaemonConfig{Name: "team-hub", URL: "https://hub.example/tasks"}
	mapping := config.FederationProjectConfig{
		Hub: catalog.Name, SpokeProject: "spoke-project", HubProject: "hub-project", Intent: "collaborate",
		CredentialProvider: []string{executable, "-test.run=^TestReconcileProviderProcess$"},
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r := federation.NewReconciler(federation.ReconcilerConfig{
		Store: store, Credentials: credentials, Targets: []federation.Target{{Catalog: catalog, Mapping: mapping}},
	})
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	//nolint:kennlint // sleeptest: Native database and HTTP worker progress requires real I/O; bounded polling observes retained state.
	require.Eventually(t, func() bool { return r.Health().LastErrorCategory != "" }, federationprovider.AttemptTimeout+time.Second, 10*time.Millisecond)
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	assert.Equal(t, "configuration_conflict", r.Health().LastErrorCategory)
	saved, found, err := credentials.FindManagedFederationCredential(t.Context(), mapping.SpokeProject)
	require.NoError(t, err)
	require.True(t, found)
	t.Setenv("KATA_TEST_PROVIDER_DECISION", "approval_required")
	retried, err := daemon.AuthorizeFederationProvider(t.Context(), store, credentials, catalog, mapping)
	require.NoError(t, err)
	assert.Equal(t, saved.Credential.Provider.RequestID, retried.Credential.Provider.RequestID)
	assert.True(t, saved.Credential.Token == retried.Credential.Token)
}

func TestReconcilerStopsTerminalProviderDecisionsWithoutDroppingCleanup(t *testing.T) {
	const status = "conflict"
	t.Setenv("KATA_TEST_RECONCILE_PROVIDER", "1")
	t.Setenv("KATA_TEST_PROVIDER_DECISION", status)
	store := openReconcileStore(t)
	credentials := config.DefaultFederationCredentialStore()
	executable, err := os.Executable()
	require.NoError(t, err)
	target := federation.Target{
		Catalog: config.CatalogDaemonConfig{Name: "team-hub", URL: "https://hub.example/tasks"},
		Mapping: config.FederationProjectConfig{
			Hub: "team-hub", SpokeProject: "spoke-project", HubProject: "hub-project", Intent: "collaborate",
			CredentialProvider: []string{executable, "-test.run=^TestReconcileProviderProcess$"},
		},
	}
	for range 2 {
		// Restarting reloads the saved conflict decision, not a new authorization.
		func() {
			clock := newManualClock(time.Now())
			r := federation.NewReconciler(federation.ReconcilerConfig{
				Store: store, Credentials: credentials, Targets: []federation.Target{target}, Clock: clock,
			})
			ctx, cancel := context.WithCancel(t.Context())
			done := runReconciler(ctx, t, r)
			defer func() {
				cancel()
				require.ErrorIs(t, <-done, context.Canceled)
			}()
			//nolint:kennlint // sleeptest: Native database and HTTP worker progress requires real I/O; bounded polling observes retained state.
			require.Eventually(t, func() bool { return r.Health().LastErrorCategory == status }, federationprovider.AttemptTimeout+time.Second, time.Millisecond)
			assert.Equal(t, 1, r.Health().Conflicted)
			assert.Zero(t, r.Health().Pending)
			attemptAt := *r.Health().LastAttemptAt
			clock.Advance(24 * time.Hour)
			//nolint:kennlint // sleeptest: Real subprocess provider execution cannot run inside synctest.
			assert.Never(t, func() bool {
				return !r.Health().LastAttemptAt.Equal(attemptAt) || len(clock.snapshotDurations()) != 0
			}, 20*time.Millisecond, time.Millisecond,
				"conflict authorization must not schedule another attempt")
		}()
		t.Setenv("KATA_TEST_PROVIDER_DECISION", "ready")
	}

	// Removing the mapping still releases the original request. The peer
	// checks that release carries the saved request ID and a leave fence.
	saved, found, err := credentials.FindManagedFederationCredential(t.Context(), target.Mapping.SpokeProject)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, federationprovider.StatusConflict, saved.Credential.Provider.Status)
	t.Setenv("KATA_TEST_PROVIDER_DECISION", "released")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r := federation.NewReconciler(federation.ReconcilerConfig{Store: store, Credentials: credentials, Wake: cancel})
	require.ErrorIs(t, r.Run(ctx), context.Canceled)
	_, found, err = credentials.FindManagedFederationCredential(t.Context(), target.Mapping.SpokeProject)
	require.NoError(t, err)
	assert.False(t, found)
}

func TestReconcilerRetriesWaitingProviderDecisions(t *testing.T) {
	for _, status := range []string{"approval_required", "sign_in_required", "unavailable", "denied"} {
		t.Run(status, func(t *testing.T) {
			t.Setenv("KATA_TEST_RECONCILE_PROVIDER", "1")
			t.Setenv("KATA_TEST_PROVIDER_DECISION", status)
			store := openReconcileStore(t)
			credentials := config.DefaultFederationCredentialStore()
			executable, err := os.Executable()
			require.NoError(t, err)
			clock := newManualClock(time.Now())
			r := federation.NewReconciler(federation.ReconcilerConfig{
				Store: store, Credentials: credentials, Clock: clock,
				Targets: []federation.Target{{
					Catalog: config.CatalogDaemonConfig{Name: "team-hub", URL: "https://hub.example/tasks"},
					Mapping: config.FederationProjectConfig{
						Hub: "team-hub", SpokeProject: "spoke-project", HubProject: "hub-project", Intent: "collaborate",
						CredentialProvider: []string{executable, "-test.run=^TestReconcileProviderProcess$"},
					},
				}},
			})
			ctx, cancel := context.WithCancel(t.Context())
			done := runReconciler(ctx, t, r)
			defer func() {
				cancel()
				require.ErrorIs(t, <-done, context.Canceled)
			}()
			// Real provider processes use their own attempt budget; only retry time is fake.
			const providerWait = 2 * federationprovider.AttemptTimeout
			require.Eventually(t, func() bool { return r.Health().LastErrorCategory == status }, providerWait, 10*time.Millisecond)
			waitForTimerCount(t, clock, 1)
			assert.Equal(t, 1, r.Health().Pending)
			assert.Zero(t, r.Health().Conflicted)
			projectStatus, ok := r.ProjectStatus("spoke-project")
			require.True(t, ok)
			assert.Equal(t, "pending", projectStatus.State)
			assert.Equal(t, status, projectStatus.LastErrorCategory)
			assert.NotNil(t, projectStatus.NextAttemptAt)
			saved, found, err := credentials.FindManagedFederationCredential(t.Context(), "spoke-project")
			require.NoError(t, err)
			require.True(t, found)
			t.Setenv("KATA_TEST_PROVIDER_DECISION", "conflict")
			clock.Advance(time.Second)
			//nolint:kennlint // sleeptest: Real subprocess provider execution cannot run inside synctest.
			require.Eventually(t, func() bool { return r.Health().LastErrorCategory == "conflict" }, providerWait, 10*time.Millisecond)
			retried, found, err := credentials.FindManagedFederationCredential(t.Context(), "spoke-project")
			require.NoError(t, err)
			require.True(t, found)
			assert.Equal(t, saved.Credential.Provider.RequestID, retried.Credential.Provider.RequestID)
			assert.True(t, saved.Credential.Token == retried.Credential.Token)
		})
	}
}

func TestReconcilerRecoversFromProviderDenialAcrossRetriesAndRestart(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	t.Setenv("KATA_TEST_RECONCILE_PROVIDER", "1")
	t.Setenv("KATA_TEST_PROVIDER_DECISION", "denied")
	store := openReconcileStore(t)
	credentials := config.DefaultFederationCredentialStore()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{
			"project_id": 42, "project_uid": hubProjectUID, "project_name": "hub-project",
			"replay_horizon_event_id": 9, "baseline_through_event_id": 12,
		}))
	}))
	t.Cleanup(server.Close)
	previousTransport := http.DefaultTransport
	http.DefaultTransport = server.Client().Transport
	t.Cleanup(func() { http.DefaultTransport = previousTransport })
	executable, err := os.Executable()
	require.NoError(t, err)
	target := federation.Target{
		Catalog: config.CatalogDaemonConfig{Name: "team-hub", URL: server.URL + "/tasks"},
		Mapping: config.FederationProjectConfig{
			Hub: "team-hub", SpokeProject: "spoke-project", HubProject: "hub-project", Intent: "collaborate",
			CredentialProvider: []string{executable, "-test.run=^TestReconcileProviderProcess$"},
		},
	}

	const providerWait = 2 * federationprovider.AttemptTimeout
	// First run observes denial and schedules bounded exponential backoff.
	func() {
		clock := newManualClock(time.Now())
		r := federation.NewReconciler(federation.ReconcilerConfig{
			Store: store, Credentials: credentials, Targets: []federation.Target{target}, Clock: clock,
		})
		ctx, cancel := context.WithCancel(t.Context())
		done := runReconciler(ctx, t, r)
		defer func() {
			cancel()
			require.ErrorIs(t, <-done, context.Canceled)
		}()
		//nolint:kennlint // sleeptest: Real subprocess provider execution cannot run inside synctest.
		require.Eventually(t, func() bool { return r.Health().LastErrorCategory == "denied" }, providerWait, 10*time.Millisecond)
		waitForTimerCount(t, clock, 1)
		assert.Equal(t, []time.Duration{time.Second}, clock.snapshotDurations())
		status, ok := r.ProjectStatus(target.Mapping.SpokeProject)
		require.True(t, ok)
		assert.Equal(t, "pending", status.State)
		assert.Equal(t, "denied", status.LastErrorCategory)
		require.NotNil(t, status.NextAttemptAt)

		// Second denial doubles the backoff delay.
		clock.Advance(time.Second)
		waitForTimerCount(t, clock, 2)
		assert.Equal(t, []time.Duration{time.Second, 2 * time.Second}, clock.snapshotDurations())
	}()

	denied, found, err := credentials.FindManagedFederationCredential(t.Context(), target.Mapping.SpokeProject)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, federationprovider.StatusDenied, denied.Credential.Provider.Status)
	assert.Equal(t, "denied", denied.Credential.Metadata().ProviderStatus)

	// Restarting while still denied re-checks immediately, then recovers
	// automatically once access is granted on the hub without config removal.
	clock := newManualClock(time.Now())
	var woken atomic.Int32
	r := federation.NewReconciler(federation.ReconcilerConfig{
		Store: store, Credentials: config.DefaultFederationCredentialStore(),
		Targets: []federation.Target{target}, Clock: clock,
		Wake: func() { woken.Add(1) },
	})
	ctx, cancel := context.WithCancel(t.Context())
	done := runReconciler(ctx, t, r)
	defer func() {
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
	}()
	//nolint:kennlint // sleeptest: Real subprocess provider execution cannot run inside synctest.
	require.Eventually(t, func() bool { return r.Health().LastErrorCategory == "denied" }, providerWait, 10*time.Millisecond)
	waitForTimerCount(t, clock, 1)

	t.Setenv("KATA_TEST_PROVIDER_DECISION", "ready")
	clock.Advance(time.Second)
	//nolint:kennlint // sleeptest: Real subprocess provider execution cannot run inside synctest.
	require.Eventually(t, func() bool { return r.Health().Reconciled == 1 }, providerWait, 10*time.Millisecond)
	assert.Zero(t, r.Health().Pending)
	assert.Zero(t, r.Health().Conflicted)
	assert.GreaterOrEqual(t, woken.Load(), int32(1))

	project, err := store.ProjectByName(t.Context(), target.Mapping.SpokeProject)
	require.NoError(t, err)
	assert.Equal(t, hubProjectUID, project.UID)
	binding, err := store.FederationBindingByProject(t.Context(), project.ID)
	require.NoError(t, err)
	assert.True(t, binding.Enabled)
	assert.True(t, binding.PushEnabled)
	recovered, found, err := credentials.FindManagedFederationCredential(t.Context(), target.Mapping.SpokeProject)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, denied.Credential.Provider.RequestID, recovered.Credential.Provider.RequestID)
	assert.True(t, denied.Credential.Token == recovered.Credential.Token)
	assert.Equal(t, federationprovider.StatusReady, recovered.Credential.Provider.Status)
}

func TestReconcileProviderMetadataRefusalRecoversEndedUnboundRequest(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	t.Setenv("KATA_TEST_RECONCILE_PROVIDER", "1")
	t.Setenv("KATA_TEST_PROVIDER_DECISION", "ready")
	t.Setenv("KATA_TEST_PROVIDER_CONFIRM_DECISION", "released")
	t.Setenv("KATA_TEST_PROVIDER_RELEASE_DECISION", "released")
	store := openReconcileStore(t)
	credentials := config.DefaultFederationCredentialStore()
	var revokedToken atomic.Value
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if dead, _ := revokedToken.Load().(string); dead != "" && r.Header.Get("Authorization") == "Bearer "+dead {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{
			"project_id": 42, "project_uid": hubProjectUID, "project_name": "hub-project",
			"replay_horizon_event_id": 9, "baseline_through_event_id": 12,
		}))
	}))
	t.Cleanup(server.Close)
	previousTransport := http.DefaultTransport
	http.DefaultTransport = server.Client().Transport
	t.Cleanup(func() { http.DefaultTransport = previousTransport })
	executable, err := os.Executable()
	require.NoError(t, err)
	catalog := config.CatalogDaemonConfig{Name: "team-hub", URL: server.URL + "/tasks"}
	mapping := config.FederationProjectConfig{
		Hub: catalog.Name, SpokeProject: "spoke-project", HubProject: "hub-project", Intent: "collaborate",
		CredentialProvider: []string{executable, "-test.run=^TestReconcileProviderProcess$"},
	}

	// Authorize and save ready before binding, then revoke that token on the hub.
	_, err = store.CreateProject(t.Context(), mapping.SpokeProject)
	require.NoError(t, err)
	first, err := daemon.AuthorizeFederationProvider(t.Context(), store, credentials, catalog, mapping)
	require.NoError(t, err)
	require.Equal(t, federationprovider.StatusReady, first.Credential.Provider.Status)
	revokedToken.Store(first.Credential.Token)

	// Reconciliation sees 401 on metadata, confirms the request ended, releases
	// it, authorizes a fresh token, and attaches the replica cleanly.
	require.NoError(t, federation.ReconcileMapping(t.Context(), store, credentials, nil, catalog, mapping, nil))
	project, err := store.ProjectByName(t.Context(), mapping.SpokeProject)
	require.NoError(t, err)
	assert.Equal(t, hubProjectUID, project.UID)
	binding, err := store.FederationBindingByProject(t.Context(), project.ID)
	require.NoError(t, err)
	assert.True(t, binding.Enabled)
	after, found, err := credentials.FindManagedFederationCredential(t.Context(), mapping.SpokeProject)
	require.NoError(t, err)
	require.True(t, found)
	assert.NotEqual(t, first.Credential.Provider.RequestID, after.Credential.Provider.RequestID)
	assert.NotEqual(t, first.Credential.Token, after.Credential.Token)
	assert.Equal(t, federationprovider.StatusReady, after.Credential.Provider.Status)
}

// A provider mapping joins a placeholder the operator restored and renamed to
// the mapping's spoke project, keeping the issues parked in it.
func TestReconcileProviderJoinsRestoredPlaceholder(t *testing.T) {
	for _, intent := range []federationprovider.Intent{"collaborate", "migrate"} {
		t.Run(string(intent), func(t *testing.T) {
			t.Setenv("KATA_HOME", t.TempDir())
			t.Setenv("KATA_TEST_RECONCILE_PROVIDER", "1")
			t.Setenv("KATA_TEST_PROVIDER_DECISION", "ready")
			store := openReconcileStore(t)
			ctx := t.Context()
			project, err := store.CreateProjectWithUID(ctx, "spoke-project", hubProjectUID)
			require.NoError(t, err)
			parked, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "parked", Author: "worker"})
			require.NoError(t, err)
			_, err = store.ExecContext(ctx, `INSERT INTO meta(key, value) VALUES(?, '1')`, db.FederationRetainedProjectPrefix+hubProjectUID)
			require.NoError(t, err)
			credentials := config.DefaultFederationCredentialStore()
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{
					"project_id": 42, "project_uid": hubProjectUID, "project_name": "hub-project",
					"replay_horizon_event_id": 9, "baseline_through_event_id": 12,
				}))
			}))
			t.Cleanup(server.Close)
			previousTransport := http.DefaultTransport
			http.DefaultTransport = server.Client().Transport
			t.Cleanup(func() { http.DefaultTransport = previousTransport })
			executable, err := os.Executable()
			require.NoError(t, err)
			catalog := config.CatalogDaemonConfig{Name: "team-hub", URL: server.URL + "/tasks"}
			mapping := config.FederationProjectConfig{
				Hub: catalog.Name, SpokeProject: "spoke-project", HubProject: "hub-project", Intent: intent,
				CredentialProvider: []string{executable, "-test.run=^TestReconcileProviderProcess$"},
			}

			require.NoError(t, federation.ReconcileMapping(ctx, store, credentials, newFakeHub(), catalog, mapping, nil))

			joined, err := store.ProjectByName(ctx, mapping.SpokeProject)
			require.NoError(t, err)
			assert.Equal(t, project.ID, joined.ID)
			_, err = store.FederationBindingByProject(ctx, joined.ID)
			require.NoError(t, err)
			got, err := store.IssueByUID(ctx, parked.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			assert.Equal(t, joined.ID, got.ProjectID)
		})
	}
}

func TestReconcileProviderOperationalReplicaSkipsHubMetadata(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	t.Setenv("KATA_TEST_RECONCILE_PROVIDER", "1")
	t.Setenv("KATA_TEST_PROVIDER_DECISION", "ready")
	store := openReconcileStore(t)
	credentials := config.DefaultFederationCredentialStore()
	var metadataCalls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		metadataCalls.Add(1)
		assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{
			"project_id": 42, "project_uid": hubProjectUID, "project_name": "hub-project",
			"replay_horizon_event_id": 9, "baseline_through_event_id": 12,
		}))
	}))
	t.Cleanup(server.Close)
	previousTransport := http.DefaultTransport
	http.DefaultTransport = server.Client().Transport
	t.Cleanup(func() { http.DefaultTransport = previousTransport })
	executable, err := os.Executable()
	require.NoError(t, err)
	catalog := config.CatalogDaemonConfig{Name: "team-hub", URL: server.URL + "/tasks"}
	mapping := config.FederationProjectConfig{
		Hub: catalog.Name, SpokeProject: "spoke-project", HubProject: "hub-project", Intent: "collaborate",
		CredentialProvider: []string{executable, "-test.run=^TestReconcileProviderProcess$"},
	}

	require.NoError(t, federation.ReconcileMapping(t.Context(), store, credentials, nil, catalog, mapping, nil))
	require.Equal(t, int32(1), metadataCalls.Load())

	// On daemon restart, an already-bound operational provider replica must not
	// hit the hub again before newer mappings can reconcile.
	require.NoError(t, federation.ReconcileMapping(t.Context(), store, credentials, nil, catalog, mapping, nil))
	assert.Equal(t, int32(1), metadataCalls.Load())
}

func TestReconcilerClassifiesProviderFailureAndExposesProjectStatus(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	t.Setenv("KATA_TEST_RECONCILE_PROVIDER", "1")
	t.Setenv("KATA_TEST_PROVIDER_DECISION", "exit-one")
	store := openReconcileStore(t)
	credentials := config.DefaultFederationCredentialStore()
	executable, err := os.Executable()
	require.NoError(t, err)
	clock := newManualClock(time.Now())
	catalog := config.CatalogDaemonConfig{Name: "team-hub", URL: "https://hub.example/tasks"}
	mapping := config.FederationProjectConfig{
		Hub: catalog.Name, SpokeProject: "spoke-project", HubProject: "hub-project", Intent: "migrate",
		CredentialProvider: []string{executable, "-test.run=^TestReconcileProviderProcess$"},
	}
	r := federation.NewReconciler(federation.ReconcilerConfig{
		Store: store, Credentials: credentials, Clock: clock,
		Targets: []federation.Target{{Catalog: catalog, Mapping: mapping}},
	})
	ctx, cancel := context.WithCancel(t.Context())
	done := runReconciler(ctx, t, r)
	defer func() {
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
	}()
	//nolint:kennlint // sleeptest: Native database and subprocess execution requires real I/O; bounded polling observes retained state.
	require.Eventually(t, func() bool {
		return r.Health().LastErrorCategory == "provider_failed"
	}, federationprovider.AttemptTimeout+time.Second, 10*time.Millisecond)
	assert.Equal(t, 1, r.Health().Pending)
	assert.Zero(t, r.Health().Conflicted)
	projectStatus, ok := r.ProjectStatus(mapping.SpokeProject)
	require.True(t, ok)
	assert.Equal(t, "pending", projectStatus.State)
	assert.Equal(t, "provider_failed", projectStatus.LastErrorCategory)
	assert.Zero(t, projectStatus.LastErrorStatus)
	assert.NotNil(t, projectStatus.LastAttemptAt)
	assert.NotNil(t, projectStatus.NextAttemptAt)

	_, missing := r.ProjectStatus("other-project")
	assert.False(t, missing)
}
