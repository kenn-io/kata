package replica_test

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/replica"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/pkg/federationprovider"
)

type providerLeaveStore struct {
	db.Storage
	fenced bool
}

func (s *providerLeaveStore) FenceFederationLeave(ctx context.Context, projectID int64) error {
	if err := s.Storage.(feddb.RelayDisconnectFenceStore).FenceFederationLeave(ctx, projectID); err != nil {
		return err
	}
	s.fenced = true
	return nil
}

func (s *providerLeaveStore) FenceRelayDisconnect(ctx context.Context, projectID int64) error {
	return s.Storage.(feddb.RelayDisconnectFenceStore).FenceRelayDisconnect(ctx, projectID)
}

func providerMapping(t *testing.T) (config.CatalogDaemonConfig, config.FederationProjectConfig) {
	t.Helper()
	t.Setenv("KATA_HOME", t.TempDir())
	t.Setenv("KATA_TEST_PROVIDER_PROCESS", "1")
	executable, err := os.Executable()
	require.NoError(t, err)
	return config.CatalogDaemonConfig{Name: "team-hub", URL: "https://hub.example/tasks"}, config.FederationProjectConfig{
		Hub: "team-hub", SpokeProject: "spoke-project", HubProject: "hub-project", Intent: "collaborate",
		CredentialProvider: []string{executable, "-test.run=^TestFederationProviderProcess$", "--", "literal argument $(not-a-command)"},
	}
}

type pendingProviderMove struct {
	source, target db.Project
	issue          db.Issue
	comment        db.Event
	cursor         int64
	credential     config.FederationCredential
}

func seedPendingProviderMove(t *testing.T, store db.Storage, mapping config.FederationProjectConfig) pendingProviderMove {
	t.Helper()
	ctx := t.Context()
	source, err := store.CreateProject(ctx, mapping.SpokeProject)
	require.NoError(t, err)
	target, err := store.CreateProject(ctx, "destination-project")
	require.NoError(t, err)
	for _, project := range []db.Project{source, target} {
		_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example/tasks", HubProjectID: project.ID, HubProjectUID: project.UID, Actor: "worker", Enabled: true, PushEnabled: true})
		require.NoError(t, err)
	}
	issue, created, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: source.ID, Title: "pending move", Author: "worker"})
	require.NoError(t, err)
	require.NoError(t, store.AdvanceFederationPushCursor(ctx, source.ID, created.ID))
	_, comment, err := store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "worker", Body: "unsent comment"})
	require.NoError(t, err)
	_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: source.ID, ToProjectID: target.ID, IfMatchRev: issue.Revision, Actor: "worker"})
	require.NoError(t, err)
	credential := config.FederationCredential{HubURL: "https://hub.example/tasks", HubProjectName: mapping.HubProject, SpokeProjectName: source.Name, ManagedByConfig: true, Token: "saved-token", Provider: &config.FederationProviderCredential{RequestID: uuid.New(), Command: mapping.CredentialProvider, Intent: "collaborate", Status: "ready", SpokeInstanceUID: store.InstanceUID(), LocalProjectUID: source.UID}}
	require.NoError(t, config.DefaultFederationCredentialStore().StoreFederationCredential(ctx, source.UID, credential))
	return pendingProviderMove{source, target, issue, comment, created.ID, credential}
}

type providerChangedAfterConfirm struct {
	config.FederationManagedCredentialStore
	lists int
}

func (s *providerChangedAfterConfirm) ListManagedFederationCredentials(ctx context.Context) ([]config.FederationManagedCredentialReservation, error) {
	s.lists++
	if s.lists == 2 {
		reservations, err := s.FederationManagedCredentialStore.ListManagedFederationCredentials(ctx)
		if err != nil {
			return nil, err
		}
		changed := reservations[0].Credential
		provider := *changed.Provider
		provider.RequestID = uuid.New()
		changed.Provider = &provider
		if err := s.StoreFederationCredential(ctx, reservations[0].ProjectUID, changed); err != nil {
			return nil, err
		}
	}
	return s.FederationManagedCredentialStore.ListManagedFederationCredentials(ctx)
}

func TestProviderLeaveRejectsReservationChangedAfterConfirmation(t *testing.T) {
	t.Run("after confirmation", testProviderLeaveChangedAfterConfirmation)
	t.Run("during drain", testProviderLeaveChangedDuringDrain)
}

func testProviderLeaveChangedAfterConfirmation(t *testing.T) {
	_, mapping := providerMapping(t)
	t.Setenv("KATA_TEST_PROVIDER_CONFIRM_STATUS", "released")
	store := daemontest.OpenReplicaServiceStore(t)
	f := seedPendingProviderMove(t, store, mapping)
	credentials := &providerChangedAfterConfirm{FederationManagedCredentialStore: config.DefaultFederationCredentialStore()}
	_, err := replica.PrepareFederationReplicaLeave(t.Context(), store, credentials, f.source.ID, "")
	require.ErrorIs(t, err, config.ErrFederationCredentialConflict)
	saved, found, err := credentials.FederationCredential(t.Context(), f.source.UID)
	require.NoError(t, err)
	require.True(t, found)
	require.NotEqual(t, f.credential.Provider.RequestID, saved.Provider.RequestID)
	require.False(t, saved.LeavePending)
}

func testProviderLeaveChangedDuringDrain(t *testing.T) {
	_, mapping := providerMapping(t)
	t.Setenv("KATA_TEST_PROVIDER_CONFIRM_STATUS", "released")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	store := daemontest.OpenReplicaServiceStore(t)
	f := seedPendingProviderMove(t, store, mapping)
	require.ErrorIs(t, store.ValidateFederationLeave(ctx, f.source.ID), db.ErrFederationResetBlockedByPendingPush)
	credentials := newLeavePendingBarrierCredentialStore(config.DefaultFederationCredentialStore())
	baseline := config.FederationManagedCredentialReservation{ProjectUID: f.source.UID, Credential: f.credential}
	finish, err := replica.BeginFederationReplicaHubOperation(ctx, store, credentials, f.source.Name, baseline)
	require.NoError(t, err)
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(t.Context()), time.Second)
		defer cleanupCancel()
		_, _ = finish(cleanupCtx, 0)
	})
	prepared := make(chan error, 1)
	go func() {
		_, err := replica.PrepareFederationReplicaLeave(ctx, store, credentials, f.source.ID, "")
		prepared <- err
	}()
	select {
	case <-credentials.leavePending:
	case <-ctx.Done():
		t.Fatalf("wait for pending leave: %v", ctx.Err())
	}
	current, found, err := credentials.FederationCredential(ctx, f.source.UID)
	require.NoError(t, err)
	require.True(t, found)
	changedProvider := *current.Provider
	changedProvider.Status = "released"
	current.Token = ""
	current.Provider = &changedProvider
	require.NoError(t, credentials.StoreFederationCredential(ctx, f.source.UID, current))
	_, _ = finish(ctx, 0)
	select {
	case err := <-prepared:
		require.ErrorIs(t, err, config.ErrFederationCredentialConflict)
	case <-ctx.Done():
		t.Fatalf("wait for leave preparation: %v", ctx.Err())
	}
	var fenced bool
	require.NoError(t, store.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM meta WHERE key=?)`, feddb.FederationLeaveFencePrefix+f.source.UID).Scan(&fenced))
	require.False(t, fenced, "a changed reservation must not receive the confirmed leave fence")
}

func TestProviderLeaveWithPendingMoveAfterAccessEnded(t *testing.T) {
	_, mapping := providerMapping(t)
	env := testenv.New(t)
	f := seedPendingProviderMove(t, env.DB, mapping)
	logPath := filepath.Join(t.TempDir(), "operations")
	t.Setenv("KATA_TEST_PROVIDER_LOG", logPath)
	t.Setenv("KATA_TEST_PROVIDER_STATUS", "unavailable")
	path := fmt.Sprintf("/api/v1/federation/replicas/%d/actions/leave", f.source.ID)
	for _, tc := range []struct{ phase, status string }{{"preflight", "denied"}, {"preflight", "invalid"}, {"prepare", "denied"}, {"direct", "denied"}} {
		t.Run(tc.phase+"/"+tc.status, func(t *testing.T) {
			t.Setenv("KATA_TEST_PROVIDER_CONFIRM_STATUS", tc.status)
			body := map[string]any{"actor": "worker"}
			if tc.phase != "direct" {
				body[tc.phase] = true
			}
			response, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, path, body, nil)
			require.Equal(t, http.StatusConflict, response.StatusCode, string(raw))
			assert.Contains(t, string(raw), "federation_provider_access_unconfirmed")
		})
	}
	operations, err := os.ReadFile(logPath) //nolint:gosec // The path is in this test's temporary directory.
	require.NoError(t, err)
	require.Equal(t, "confirm_ended\nconfirm_ended\nconfirm_ended\nconfirm_ended\n", string(operations))
	saved, found, err := config.DefaultFederationCredentialStore().FederationCredential(t.Context(), f.source.UID)
	require.NoError(t, err)
	require.True(t, found)
	require.True(t, f.credential.Equal(saved))
	t.Setenv("KATA_TEST_PROVIDER_CONFIRM_STATUS", "released")
	for _, phase := range []string{"preflight", "prepare"} {
		response, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, path, map[string]any{"actor": "worker", phase: true}, nil)
		require.Equal(t, http.StatusOK, response.StatusCode, string(raw))
	}
	response, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, path, map[string]any{"actor": "worker"}, nil)
	require.Equal(t, http.StatusServiceUnavailable, response.StatusCode, string(raw))
	operations, err = os.ReadFile(logPath) //nolint:gosec // The path is in this test's temporary directory.
	require.NoError(t, err)
	require.Equal(t, "confirm_ended\nconfirm_ended\nconfirm_ended\nconfirm_ended\nconfirm_ended\nconfirm_ended\nrelease\n", string(operations))
	saved, found, err = config.DefaultFederationCredentialStore().FederationCredential(t.Context(), f.source.UID)
	require.NoError(t, err)
	require.True(t, found)
	require.True(t, saved.LeavePending)
	require.Equal(t, f.credential.Token, saved.Token)
	binding, err := env.DB.FederationBindingByProject(t.Context(), f.source.ID)
	require.NoError(t, err)
	require.False(t, binding.Enabled)
	require.Equal(t, f.cursor, binding.PushCursorEventID)
	t.Setenv("KATA_TEST_PROVIDER_STATUS", "released")
	replica.ForgetFederationReplicaTransitionsForTest(env.DB)
	response, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, path, map[string]any{"actor": "worker"}, nil)
	require.Equal(t, http.StatusOK, response.StatusCode, string(raw))
	_, err = env.DB.FederationBindingByProject(t.Context(), f.source.ID)
	require.ErrorIs(t, err, db.ErrNotFound)
	issue, err := env.DB.IssueByID(t.Context(), f.issue.ID)
	require.NoError(t, err)
	require.Equal(t, f.target.ID, issue.ProjectID)
	events, err := env.DB.EventsByUIDs(t.Context(), f.source.ID, []string{f.comment.UID})
	require.NoError(t, err)
	require.Len(t, events, 1)
	require.Equal(t, f.comment.UID, events[0].UID)
}

// This executable fixture is the external provider, not the controller under
// test. It verifies that the request already exists in the real credential file
// before returning a decision. A candidate sent before persistence exits 2.
func TestFederationProviderProcess(_ *testing.T) {
	if os.Getenv("KATA_TEST_PROVIDER_PROCESS") != "1" {
		return
	}
	request, err := federationprovider.DecodeRequest(os.Stdin)
	if err != nil || !slices.Contains(os.Args, "literal argument $(not-a-command)") {
		os.Exit(2)
	}
	if path := os.Getenv("KATA_TEST_PROVIDER_LOG"); path != "" {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600) //nolint:gosec // The test supplies a temporary log path.
		if err != nil {
			os.Exit(2)
		}
		if _, err := f.WriteString(request.Operation + "\n"); err != nil {
			os.Exit(2)
		}
		if f.Close() != nil {
			os.Exit(2)
		}
	}
	entries, err := config.ReadFederationCredentials()
	if err != nil {
		os.Exit(2)
	}
	var saved config.FederationCredential
	for _, credential := range entries.Projects {
		if credential.Provider != nil && credential.Provider.RequestID == request.RequestID {
			saved = credential
		}
	}
	if saved.Provider == nil || saved.Provider.LocalProjectUID != request.LocalProjectUID ||
		saved.Provider.SpokeInstanceUID != request.SpokeInstanceUID || saved.HubProjectName != request.Project ||
		saved.HubURL != request.HubURL || saved.Provider.Intent != request.Intent ||
		(request.Operation == "authorize" && saved.Token != request.CandidateToken) ||
		(request.Operation == "release" && request.CandidateToken != "") {
		os.Exit(2)
	}
	response := federationprovider.Response{Version: 1, Operation: request.Operation, RequestID: request.RequestID, Status: federationprovider.Status(os.Getenv("KATA_TEST_PROVIDER_STATUS"))}
	if request.Operation == "confirm_ended" && os.Getenv("KATA_TEST_PROVIDER_CONFIRM_STATUS") != "" {
		response.Status = federationprovider.Status(os.Getenv("KATA_TEST_PROVIDER_CONFIRM_STATUS"))
	}
	if request.Operation == "release" && os.Getenv("KATA_TEST_PROVIDER_RELEASE_STATUS") != "" {
		response.Status = federationprovider.Status(os.Getenv("KATA_TEST_PROVIDER_RELEASE_STATUS"))
	}
	if response.Status == "ready" {
		response.HubURL = request.HubURL
		response.ProjectID = 42
		response.ProjectUID = daemontest.ReplicaHubProjectUID
		response.EnrollmentID = 7
		response.Actor = "Example User"
		if actor := os.Getenv("KATA_TEST_PROVIDER_ACTOR"); actor != "" {
			response.Actor = actor
		}
		response.Capabilities = "claim,pull,push"
		if request.Intent == "read_only" {
			response.Capabilities = "pull"
		}
		response.ExpiresAt = time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	if err := federationprovider.WriteResponse(os.Stdout, request, response); err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

func TestFederationProviderAttachesEmptyReplicaWithoutAdoption(t *testing.T) {
	catalog, mapping := providerMapping(t)
	mapping.Intent = "read_only"
	t.Setenv("KATA_TEST_PROVIDER_STATUS", "ready")
	store := daemontest.OpenReplicaServiceStore(t)
	project, err := store.CreateProject(t.Context(), mapping.SpokeProject)
	require.NoError(t, err)
	credentials := config.DefaultFederationCredentialStore()
	ready, err := replica.AuthorizeFederationProvider(t.Context(), store, credentials, catalog, mapping)
	require.NoError(t, err)
	var events []db.Event
	params := replica.EnsureFederationReplicaParams{
		HubURL: catalog.URL, HubProjectID: 42, HubProjectUID: daemontest.ReplicaHubProjectUID,
		ProjectName: project.Name, ReplayHorizonEventID: 9, Credential: ready.Credential,
		AttachEmpty:      true,
		CredentialRekey:  &replica.FederationReplicaCredentialRekeySource{ProjectUID: ready.ProjectUID, Expected: ready.Credential},
		ProjectEventSink: func(event db.Event) { events = append(events, event) },
	}
	result, err := replica.EnsureFederationReplica(t.Context(), store, credentials, nil, params)
	require.NoError(t, err)
	assert.False(t, result.Adopted)
	assert.False(t, result.Binding.PushEnabled)
	assert.Equal(t, project.ID, result.Project.ID)
	assert.Equal(t, daemontest.ReplicaHubProjectUID, result.Project.UID)
	require.Len(t, events, 1)
	assert.Equal(t, daemontest.ReplicaHubProjectUID, events[0].ProjectUID)
	assert.Equal(t, result.CreatedEvent.ID, events[0].ID)
	saved, found, err := credentials.FederationCredential(t.Context(), daemontest.ReplicaHubProjectUID)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, project.UID, saved.Provider.LocalProjectUID)
	assert.Equal(t, ready.Credential.Provider.RequestID, saved.Provider.RequestID)

	// After binding, replay does not rekey again or publish another event.
	params.CredentialRekey = nil
	_, err = replica.EnsureFederationReplica(t.Context(), store, credentials, nil, params)
	require.NoError(t, err)
	assert.Len(t, events, 1, "resuming must not create another catalog event")
}

func TestFederationProviderRejoinsDetachedProject(t *testing.T) {
	for _, intent := range []federationprovider.Intent{"read_only", "collaborate"} {
		t.Run(string(intent), func(t *testing.T) {
			catalog, mapping := providerMapping(t)
			mapping.Intent = intent
			t.Setenv("KATA_TEST_PROVIDER_STATUS", "ready")
			store := daemontest.OpenReplicaServiceStore(t)
			ctx := t.Context()
			project, err := store.CreateProjectWithUID(ctx, mapping.SpokeProject, daemontest.ReplicaHubProjectUID)
			require.NoError(t, err)
			issue, event, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "local task", Author: "Example User"})
			require.NoError(t, err)
			credentials := config.DefaultFederationCredentialStore()
			ready, err := replica.AuthorizeFederationProvider(ctx, store, credentials, catalog, mapping)
			require.NoError(t, err)
			result, err := replica.EnsureFederationReplica(ctx, store, credentials, nil, replica.EnsureFederationReplicaParams{
				HubURL: catalog.URL, HubProjectID: 42, HubProjectUID: daemontest.ReplicaHubProjectUID,
				ProjectName: project.Name, ReplayHorizonEventID: 9, Credential: ready.Credential,
				PushEnabled: intent == "collaborate", AttachEmpty: true,
				ManagedReservation: &replica.FederationReplicaManagedReservation{ProjectUID: ready.ProjectUID, Expected: ready.Credential},
			})
			require.NoError(t, err)
			assert.Equal(t, project.ID, result.Project.ID)
			binding, err := store.FederationBindingByProject(ctx, project.ID)
			require.NoError(t, err)
			assert.Equal(t, intent == "collaborate", binding.PushEnabled)
			if intent == "collaborate" {
				assert.Zero(t, binding.PushCursorEventID)
			}
			got, err := store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			assert.Equal(t, project.ID, got.ProjectID)
			events, err := store.EventsAfter(ctx, db.EventsAfterParams{ProjectID: project.ID, IssueUID: issue.UID, Limit: 10})
			require.NoError(t, err)
			assert.Contains(t, events, event)
		})
	}
}

func TestFederationProviderPersistsBeforeContactAndResumes(t *testing.T) {
	catalog, mapping := providerMapping(t)
	env := testenv.New(t)
	store := env.DB
	project, err := store.CreateProject(t.Context(), mapping.SpokeProject)
	require.NoError(t, err)
	t.Setenv("KATA_TEST_PROVIDER_STATUS", "approval_required")
	credentials := config.DefaultFederationCredentialStore()
	peer := config.FederationCredential{HubURL: "https://other.example", Token: "synthetic-peer-credential"}
	require.NoError(t, credentials.StoreFederationCredential(t.Context(), "peer-project", peer))
	pending, err := replica.AuthorizeFederationProvider(t.Context(), store, credentials, catalog, mapping)
	require.NoError(t, err)
	require.NotNil(t, pending.Credential.Provider)
	assert.Equal(t, federationprovider.StatusApprovalRequired, pending.Credential.Provider.Status)
	assert.Equal(t, project.UID, pending.ProjectUID)
	assert.Empty(t, pending.Credential.Actor)
	assert.Zero(t, pending.Credential.HubProjectID)
	_, err = store.FederationBindingByProject(t.Context(), project.ID)
	require.ErrorIs(t, err, db.ErrNotFound, "pending authorization grants no federation")

	// A new store handle rereads disk, as after a daemon restart. Readying the
	// saved request must not substitute its token or local project identity.
	t.Setenv("KATA_TEST_PROVIDER_STATUS", "ready")
	ready, err := replica.AuthorizeFederationProvider(t.Context(), store, config.DefaultFederationCredentialStore(), catalog, mapping)
	require.NoError(t, err)
	assert.Equal(t, pending.Credential.Provider.RequestID, ready.Credential.Provider.RequestID)
	assert.True(t, pending.Credential.Token == ready.Credential.Token, "the saved token must not change")
	assert.Equal(t, federationprovider.StatusReady, ready.Credential.Provider.Status)
	assert.Equal(t, int64(42), ready.Credential.HubProjectID)
	assert.Equal(t, int64(7), ready.Credential.Provider.EnrollmentID)
	assert.Equal(t, "2030-01-01T00:00:00Z", ready.Credential.Provider.ExpiresAt.Format(time.RFC3339))

	// Once ready, ordinary local reuse requires no running helper or fresh login.
	t.Setenv("KATA_TEST_PROVIDER_STATUS", "invalid-output")
	replayed, err := replica.AuthorizeFederationProvider(t.Context(), store, credentials, catalog, mapping)
	require.NoError(t, err)
	assert.True(t, ready.Credential.Equal(replayed.Credential))

	// Binding changes the local project UID to the hub UID. The existing
	// replica service rekeys credentials first; interruption in between must
	// still recover this request, not replace its token.
	require.NoError(t, credentials.RekeyFederationCredential(t.Context(), config.FederationCredentialRekey{
		FromProjectUID: project.UID, ToProjectUID: daemontest.ReplicaHubProjectUID,
		Expected: ready.Credential, Replacement: ready.Credential,
	}))
	replayed, err = replica.AuthorizeFederationProvider(t.Context(), store, credentials, catalog, mapping)
	require.NoError(t, err)
	assert.Equal(t, daemontest.ReplicaHubProjectUID, replayed.ProjectUID)
	assert.True(t, ready.Credential.Equal(replayed.Credential))

	changed := mapping
	changed.HubProject = "another-project"
	_, err = replica.AuthorizeFederationProvider(t.Context(), store, credentials, catalog, changed)
	require.ErrorIs(t, err, replica.ErrFederationReplicaCredentialConflict)
	changed = mapping
	changed.Intent = "read_only"
	_, err = replica.AuthorizeFederationProvider(t.Context(), store, credentials, catalog, changed)
	require.ErrorIs(t, err, replica.ErrFederationReplicaCredentialConflict, "an unbound request has no replica to switch in place")
	changed = mapping
	changed.CredentialProvider = append(slices.Clone(mapping.CredentialProvider), "--different-profile")
	_, err = replica.AuthorizeFederationProvider(t.Context(), store, credentials, catalog, changed)
	require.ErrorIs(t, err, replica.ErrFederationReplicaCredentialConflict)

	// Release can fail offline without losing the saved operation. It blocks
	// authorize, and a retry closes only this exact provider-owned operation.
	path := fmt.Sprintf("/api/v1/federation/replicas/%d/actions/leave", project.ID)
	response, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, path, map[string]any{"actor": "worker"}, nil)
	require.Equal(t, http.StatusServiceUnavailable, response.StatusCode, string(raw))
	retained, found, err := credentials.FindManagedFederationCredential(t.Context(), mapping.SpokeProject)
	require.NoError(t, err)
	require.True(t, found)
	assert.True(t, retained.Credential.LeavePending)
	_, err = replica.LeaveFederationReplica(t.Context(), store, credentials, nil, project.ID)
	require.ErrorIs(t, err, replica.ErrFederationReplicaLeavePending, "ordinary teardown must not discard an unconfirmed provider release")
	_, err = replica.AuthorizeFederationProvider(t.Context(), store, credentials, catalog, mapping)
	require.ErrorIs(t, err, replica.ErrFederationReplicaLeavePending)
	t.Setenv("KATA_TEST_PROVIDER_STATUS", "released")
	response, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, path, map[string]any{"actor": "worker"}, nil)
	require.Equal(t, http.StatusOK, response.StatusCode, string(raw))
	released, found, err := credentials.FindManagedFederationCredential(t.Context(), mapping.SpokeProject)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, federationprovider.StatusReleased, released.Credential.Provider.Status)
	assert.Equal(t, pending.Credential.Provider.RequestID, released.Credential.Provider.RequestID)
	_, err = store.ProjectByID(t.Context(), project.ID)
	require.NoError(t, err, "releasing authority does not delete local tasks")
	peerAfter, found, err := credentials.FederationCredential(t.Context(), "peer-project")
	require.NoError(t, err)
	require.True(t, found)
	assert.True(t, peer.Equal(peerAfter), "releasing one request must not change another credential")
	assert.Empty(t, released.Credential.Token)
}

func TestFederationProviderKeepsFailedAndDeniedRequests(t *testing.T) {
	for _, status := range []string{"invalid-output", "denied", "conflict", "sign_in_required"} {
		t.Run(status, func(t *testing.T) {
			catalog, mapping := providerMapping(t)
			store := daemontest.OpenReplicaServiceStore(t)
			_, err := store.CreateProject(t.Context(), mapping.SpokeProject)
			require.NoError(t, err)
			credentials := config.DefaultFederationCredentialStore()
			t.Setenv("KATA_TEST_PROVIDER_STATUS", status)
			_, err = replica.AuthorizeFederationProvider(t.Context(), store, credentials, catalog, mapping)
			if status == "invalid-output" {
				require.ErrorIs(t, err, federationprovider.ErrProviderFailed)
			} else {
				require.NoError(t, err)
			}
			before, found, err := credentials.FindManagedFederationCredential(t.Context(), mapping.SpokeProject)
			require.NoError(t, err)
			require.True(t, found)
			t.Setenv("KATA_TEST_PROVIDER_STATUS", "ready")
			after, err := replica.AuthorizeFederationProvider(t.Context(), store, credentials, catalog, mapping)
			require.NoError(t, err)
			assert.Equal(t, before.Credential.Provider.RequestID, after.Credential.Provider.RequestID)
			assert.True(t, before.Credential.Token == after.Credential.Token)
			if status == "conflict" {
				assert.Equal(t, federationprovider.StatusConflict, after.Credential.Provider.Status, "conflict decisions must not restart issuance")
			} else {
				assert.Equal(t, federationprovider.StatusReady, after.Credential.Provider.Status)
			}
		})
	}
}

func TestFederationProviderConfirmEndedAndReplace(t *testing.T) {
	catalog, mapping := providerMapping(t)
	logPath := filepath.Join(t.TempDir(), "provider.log")
	t.Setenv("KATA_TEST_PROVIDER_LOG", logPath)
	t.Setenv("KATA_TEST_PROVIDER_STATUS", "ready")
	store := daemontest.OpenReplicaServiceStore(t)
	ctx := t.Context()
	project, err := store.CreateProjectWithUID(ctx, mapping.SpokeProject, daemontest.ReplicaHubProjectUID)
	require.NoError(t, err)
	credentials := config.DefaultFederationCredentialStore()
	first, err := replica.AuthorizeFederationProvider(ctx, store, credentials, catalog, mapping)
	require.NoError(t, err)
	_, err = replica.EnsureFederationReplica(ctx, store, credentials, nil, replica.EnsureFederationReplicaParams{
		HubURL: catalog.URL, HubProjectID: 42, HubProjectUID: daemontest.ReplicaHubProjectUID,
		ProjectName: project.Name, ReplayHorizonEventID: 9, Credential: first.Credential,
		PushEnabled: true, AttachEmpty: true,
		ManagedReservation: &replica.FederationReplicaManagedReservation{ProjectUID: first.ProjectUID, Expected: first.Credential},
	})
	require.NoError(t, err)

	// Stale request IDs do not contact the provider; non-released keeps R1 intact.
	ended, err := replica.ConfirmEndedFederationProvider(ctx, store, credentials, catalog, mapping, uuid.New())
	require.NoError(t, err)
	assert.False(t, ended)
	t.Setenv("KATA_TEST_PROVIDER_CONFIRM_STATUS", "denied")
	ended, err = replica.ConfirmEndedFederationProvider(ctx, store, credentials, catalog, mapping, first.Credential.Provider.RequestID)
	require.NoError(t, err)
	assert.False(t, ended)

	// Once confirm_ended returns released, EndedConfirmed survives an unavailable
	// release and finishes rotation on retry without losing bound project identity.
	t.Setenv("KATA_TEST_PROVIDER_CONFIRM_STATUS", "released")
	ended, err = replica.ConfirmEndedFederationProvider(ctx, store, credentials, catalog, mapping, first.Credential.Provider.RequestID)
	require.NoError(t, err)
	assert.True(t, ended)
	marked, found, err := credentials.FindManagedFederationCredential(ctx, mapping.SpokeProject)
	require.NoError(t, err)
	require.True(t, found)
	assert.True(t, marked.Credential.Provider.EndedConfirmed)
	assert.Equal(t, "pending", marked.Credential.Metadata().ProviderStatus)
	converged, err := replica.FederationProviderReplicaConverged(ctx, store, mapping.SpokeProject, marked)
	require.NoError(t, err)
	assert.False(t, converged)

	t.Setenv("KATA_TEST_PROVIDER_STATUS", "unavailable")
	_, err = replica.AuthorizeFederationProvider(ctx, store, config.DefaultFederationCredentialStore(), catalog, mapping)
	require.Error(t, err)
	t.Setenv("KATA_TEST_PROVIDER_STATUS", "ready")
	t.Setenv("KATA_TEST_PROVIDER_RELEASE_STATUS", "released")
	rotated, err := replica.AuthorizeFederationProvider(ctx, store, config.DefaultFederationCredentialStore(), catalog, mapping)
	require.NoError(t, err)
	assert.Equal(t, federationprovider.StatusReady, rotated.Credential.Provider.Status)
	assert.False(t, rotated.Credential.Provider.EndedConfirmed)
	assert.NotEqual(t, first.Credential.Provider.RequestID, rotated.Credential.Provider.RequestID)
	assert.NotEqual(t, first.Credential.Token, rotated.Credential.Token)
	assert.Equal(t, daemontest.ReplicaHubProjectUID, rotated.Credential.Provider.HubProjectUID)
	assert.Empty(t, rotated.Credential.Provider.PreviousActor)
	assert.Equal(t, "Example User", rotated.Credential.Actor)

	operations, err := os.ReadFile(logPath) //nolint:gosec // The path is in this test's temporary directory.
	require.NoError(t, err)
	assert.Equal(t, "authorize\nconfirm_ended\nconfirm_ended\nrelease\nrelease\nauthorize\n", string(operations))
}

func TestFederationProviderEndedDowngradeDisablesPush(t *testing.T) {
	catalog, mapping := providerMapping(t)
	t.Setenv("KATA_TEST_PROVIDER_STATUS", "ready")
	t.Setenv("KATA_TEST_PROVIDER_CONFIRM_STATUS", "released")
	t.Setenv("KATA_TEST_PROVIDER_RELEASE_STATUS", "released")
	store := daemontest.OpenReplicaServiceStore(t)
	ctx := t.Context()
	project, err := store.CreateProjectWithUID(ctx, mapping.SpokeProject, daemontest.ReplicaHubProjectUID)
	require.NoError(t, err)
	credentials := config.DefaultFederationCredentialStore()
	first, err := replica.AuthorizeFederationProvider(ctx, store, credentials, catalog, mapping)
	require.NoError(t, err)
	_, err = replica.EnsureFederationReplica(ctx, store, credentials, nil, replica.EnsureFederationReplicaParams{
		HubURL: catalog.URL, HubProjectID: 42, HubProjectUID: daemontest.ReplicaHubProjectUID,
		ProjectName: project.Name, ReplayHorizonEventID: 9, Credential: first.Credential,
		PushEnabled: true, AttachEmpty: true,
		ManagedReservation: &replica.FederationReplicaManagedReservation{ProjectUID: first.ProjectUID, Expected: first.Credential},
	})
	require.NoError(t, err)
	ended, err := replica.ConfirmEndedFederationProvider(ctx, store, credentials, catalog, mapping, first.Credential.Provider.RequestID)
	require.NoError(t, err)
	require.True(t, ended)

	// Switching collaborate -> read_only while EndedConfirmed is set must still
	// run the guarded push-disable step instead of leaving PushEnabled true.
	downgrade := mapping
	downgrade.Intent = federationprovider.IntentReadOnly
	replaced, err := replica.AuthorizeFederationProvider(ctx, store, config.DefaultFederationCredentialStore(), catalog, downgrade)
	require.NoError(t, err)
	assert.Equal(t, federationprovider.IntentReadOnly, replaced.Credential.Provider.Intent)
	assert.False(t, replaced.Credential.Provider.EndedConfirmed)
	binding, err := store.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	assert.False(t, binding.PushEnabled)
}

func TestFederationProviderPreservesUnrelatedCredentials(t *testing.T) {
	catalog, mapping := providerMapping(t)
	store := daemontest.OpenReplicaServiceStore(t)
	project, err := store.CreateProject(t.Context(), mapping.SpokeProject)
	require.NoError(t, err)
	credentials := config.DefaultFederationCredentialStore()
	require.NoError(t, credentials.StoreFederationCredential(t.Context(), project.UID, config.FederationCredential{Token: "existing-owner-credential"}))
	path, err := config.FederationCredentialsPath()
	require.NoError(t, err)
	before, err := os.ReadFile(path) //nolint:gosec // credential path belongs to this test's temporary Kata home
	require.NoError(t, err)
	_, err = replica.AuthorizeFederationProvider(t.Context(), store, credentials, catalog, mapping)
	require.ErrorIs(t, err, replica.ErrFederationReplicaCredentialConflict)
	after, err := os.ReadFile(path) //nolint:gosec // credential path belongs to this test's temporary Kata home
	require.NoError(t, err)
	assert.True(t, string(before) == string(after), "existing credentials must remain untouched")
}

func TestFederationProviderValidatesActorBeforeSavingReady(t *testing.T) {
	catalog, mapping := providerMapping(t)
	store := daemontest.OpenReplicaServiceStore(t)
	_, err := store.CreateProject(t.Context(), mapping.SpokeProject)
	require.NoError(t, err)
	credentials := config.DefaultFederationCredentialStore()
	t.Setenv("KATA_TEST_PROVIDER_STATUS", "ready")
	t.Setenv("KATA_TEST_PROVIDER_ACTOR", " BOOTSTRAP ")
	_, err = replica.AuthorizeFederationProvider(t.Context(), store, credentials, catalog, mapping)
	require.ErrorIs(t, err, federationprovider.ErrProviderFailed)
	pending, found, err := credentials.FindManagedFederationCredential(t.Context(), mapping.SpokeProject)
	require.NoError(t, err)
	require.True(t, found)
	assert.Empty(t, pending.Credential.Provider.Status)
	assert.Empty(t, pending.Credential.Actor)
	t.Setenv("KATA_TEST_PROVIDER_ACTOR", " Example User ")
	ready, err := replica.AuthorizeFederationProvider(t.Context(), store, credentials, catalog, mapping)
	require.NoError(t, err)
	assert.Equal(t, "Example User", ready.Credential.Actor)
	assert.Equal(t, pending.Credential.Provider.RequestID, ready.Credential.Provider.RequestID)
	assert.True(t, pending.Credential.Token == ready.Credential.Token)
}

func TestFederationProviderOvertakenLeave(t *testing.T) {
	setup := func(t *testing.T) (*testenv.Env, db.Project, config.FederationManagedCredentialStore) {
		t.Helper()
		env := testenv.New(t)
		_, mapping := providerMapping(t)
		source := overtakenLeaveFixture(t, env.DB)
		binding, err := env.DB.FederationBindingByProject(t.Context(), source.ID)
		require.NoError(t, err)
		credentials := config.DefaultFederationCredentialStore()
		credential := config.FederationCredential{
			HubURL: binding.HubURL, HubProjectID: binding.HubProjectID, HubProjectName: source.Name, SpokeProjectName: source.Name,
			ManagedByConfig: true, Token: "provider-credential", Actor: "worker",
			Provider: &config.FederationProviderCredential{RequestID: uuid.New(), Command: mapping.CredentialProvider, Intent: mapping.Intent, SpokeInstanceUID: env.DB.InstanceUID(), LocalProjectUID: source.UID, Status: federationprovider.StatusReady},
		}
		require.NoError(t, credentials.StoreFederationCredential(t.Context(), source.UID, credential))
		return env, source, credentials
	}
	t.Run("detach", func(t *testing.T) {
		env, source, _ := setup(t)
		t.Setenv("KATA_TEST_PROVIDER_STATUS", "released")
		path := fmt.Sprintf("/api/v1/federation/replicas/%d/actions/leave", source.ID)
		response, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, path, map[string]any{"disposition": "detach", "actor": "worker"}, nil)
		require.Equal(t, http.StatusOK, response.StatusCode, string(raw))
	})
	t.Run("preparation stops transport", func(t *testing.T) {
		env, source, credentials := setup(t)
		store := &providerLeaveStore{Storage: env.DB}
		_, err := replica.PrepareFederationReplicaLeave(t.Context(), store, credentials, source.ID, "")
		require.NoError(t, err)
		require.True(t, store.fenced)
		binding, err := env.DB.FederationBindingByProject(t.Context(), source.ID)
		require.NoError(t, err)
		require.False(t, binding.Enabled, "leave preparation keeps provider transport stopped")
	})
}
