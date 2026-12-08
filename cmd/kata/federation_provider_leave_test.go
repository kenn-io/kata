package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/testfix"
	"go.kenn.io/kata/pkg/federationprovider"
)

func TestProviderCleanupStartupReportsUnreadableCredentials(t *testing.T) {
	resetFlags(t)
	env := testenv.New(t)
	require.NoError(t, os.WriteFile(filepath.Join(env.Home, "credentials.toml"), []byte("[invalid"), 0o600))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	workers := newDaemonWorkerGroup()
	var health func() api.FederationConfigHealth
	require.NotPanics(t, func() {
		health, _ = startFederationConfigReconciler(ctx, workers, nil, &config.DaemonConfig{}, env.DB, nil, nil, nil, nil)
	})
	require.NotNil(t, health)
	waitCtx, stopWaiting := context.WithTimeout(t.Context(), 3*time.Second)
	defer stopWaiting()
	require.True(t, workers.Wait(waitCtx))
	assert.Equal(t, "credential_io", health().LastErrorCategory)
	assert.Positive(t, health().Pending)
}

func TestProviderLeaveWithPendingMoveAfterAccessEnded(t *testing.T) {
	resetFlags(t)
	t.Setenv("KATA_HTTP_TIMEOUT", "100ms")
	env := testenv.New(t)
	t.Setenv("KATA_TEST_LEAVE_PROVIDER", "1")
	t.Setenv("KATA_TEST_CONFIRM_DECISION", "denied")
	t.Setenv("KATA_TEST_LEAVE_DECISION", "unavailable")
	logPath := filepath.Join(t.TempDir(), "operations")
	t.Setenv("KATA_TEST_LEAVE_LOG", logPath)
	executable := externalFixtureBinary(t, "leave-provider")
	ctx := t.Context()
	source := seedLeaveSpoke(t, env, "source-project", "https://hub.example", 42)
	destination := seedLeaveSpoke(t, env, "destination-project", "https://hub.example", 43)
	credentials := config.DefaultFederationCredentialStore()
	c, found, err := credentials.FederationCredential(ctx, source.UID)
	require.NoError(t, err)
	require.True(t, found)
	c.ManagedByConfig, c.HubCatalog, c.HubProjectName, c.SpokeProjectName = true, "team-hub", "hub-project", source.Name
	c.Provider = &config.FederationProviderCredential{RequestID: uuid.New(), Command: []string{executable}, Intent: "collaborate", Status: "ready", SpokeInstanceUID: env.DB.InstanceUID(), LocalProjectUID: source.UID}
	require.NoError(t, credentials.StoreFederationCredential(ctx, source.UID, c))
	issue, created, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: source.ID, Title: "Keep this task", Author: "worker"})
	require.NoError(t, err)
	require.NoError(t, env.DB.AdvanceFederationPushCursor(ctx, source.ID, created.ID))
	_, comment, err := env.DB.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "worker", Body: "Keep this comment"})
	require.NoError(t, err)
	_, err = env.DB.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: source.ID, ToProjectID: destination.ID, IfMatchRev: issue.Revision, Actor: "worker"})
	require.NoError(t, err)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("%s/api/v1/federation/replicas/%d/actions/leave", env.URL, source.ID), strings.NewReader(`{"prepare":true,"actor":"worker"}`))
	require.NoError(t, err)
	request.Header.Set("Content-Type", "application/json")
	response, err := env.HTTP.Do(request)
	require.NoError(t, err)
	raw, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	require.Equal(t, http.StatusConflict, response.StatusCode, string(raw))
	for _, decision := range []string{"denied", "conflict", "unavailable", "sign_in_required", "invalid"} {
		t.Setenv("KATA_TEST_CONFIRM_DECISION", decision)
		_, _, err = runCmdCapture(t, env, "federation", "leave", "--project", source.Name, "--yes")
		require.Error(t, err, decision)
		retained, found, err := credentials.FederationCredential(ctx, source.UID)
		require.NoError(t, err)
		require.True(t, found)
		require.True(t, c.Equal(retained), decision)
	}
	operations, err := os.ReadFile(logPath) //nolint:gosec // The path is in this test's temporary directory.
	require.NoError(t, err)
	require.NotContains(t, string(operations), "release")
	require.NoError(t, os.WriteFile(logPath, nil, 0o600)) //nolint:gosec // The path is in this test's temporary directory.
	t.Setenv("KATA_TEST_CONFIRM_DECISION", "released")
	t.Setenv("KATA_TEST_CONFIRM_DELAY", "250ms")
	_, _, err = runCmdCapture(t, env, "federation", "leave", "--project", source.Name, "--yes")
	require.ErrorContains(t, err, "cleanup is pending")
	operations, err = os.ReadFile(logPath) //nolint:gosec // The path is in this test's temporary directory.
	require.NoError(t, err)
	require.Equal(t, "confirm_ended\nconfirm_ended\nrelease\n", string(operations))
	retained, found, err := credentials.FederationCredential(ctx, source.UID)
	require.NoError(t, err)
	require.True(t, found)
	require.True(t, retained.LeavePending)
	require.Equal(t, c.Token, retained.Token)
	binding, err := env.DB.FederationBindingByProject(ctx, source.ID)
	require.NoError(t, err)
	require.False(t, binding.Enabled)
	t.Setenv("KATA_TEST_LEAVE_DECISION", "released")
	_, _, err = runCmdCapture(t, env, "federation", "leave", "--project", source.Name, "--yes")
	require.NoError(t, err)
	_, err = env.DB.FederationBindingByProject(ctx, source.ID)
	require.ErrorIs(t, err, db.ErrNotFound)
	kept, err := env.DB.EventsByUIDs(ctx, source.ID, []string{comment.UID})
	require.NoError(t, err)
	require.Len(t, kept, 1)
	keptIssue, err := env.DB.IssueByID(ctx, issue.ID)
	require.NoError(t, err)
	require.Equal(t, destination.ID, keptIssue.ProjectID)
}

func TestProviderLeaveWithoutPrepareConfirmsOnce(t *testing.T) {
	resetFlags(t)
	env := testenv.New(t)
	t.Setenv("KATA_TEST_LEAVE_PROVIDER", "1")
	t.Setenv("KATA_TEST_CONFIRM_DECISION", "released")
	t.Setenv("KATA_TEST_LEAVE_DECISION", "unavailable")
	logPath := filepath.Join(t.TempDir(), "operations")
	t.Setenv("KATA_TEST_LEAVE_LOG", logPath)
	ctx := t.Context()
	source := seedLeaveSpoke(t, env, "source-project", "https://hub.example", 42)
	destination := seedLeaveSpoke(t, env, "destination-project", "https://hub.example", 43)
	credentials := config.DefaultFederationCredentialStore()
	c, found, err := credentials.FederationCredential(ctx, source.UID)
	require.NoError(t, err)
	require.True(t, found)
	c.ManagedByConfig, c.HubCatalog, c.HubProjectName, c.SpokeProjectName = true, "team-hub", "hub-project", source.Name
	c.Provider = &config.FederationProviderCredential{RequestID: uuid.New(), Command: []string{externalFixtureBinary(t, "leave-provider")}, Intent: "collaborate", Status: "ready", SpokeInstanceUID: env.DB.InstanceUID(), LocalProjectUID: source.UID}
	require.NoError(t, credentials.StoreFederationCredential(ctx, source.UID, c))
	issue, created, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: source.ID, Title: "Keep this task", Author: "worker"})
	require.NoError(t, err)
	require.NoError(t, env.DB.AdvanceFederationPushCursor(ctx, source.ID, created.ID))
	_, err = env.DB.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: source.ID, ToProjectID: destination.ID, IfMatchRev: issue.Revision, Actor: "worker"})
	require.NoError(t, err)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("%s/api/v1/federation/replicas/%d/actions/leave", env.URL, source.ID), strings.NewReader(`{"actor":"worker"}`))
	require.NoError(t, err)
	request.Header.Set("Content-Type", "application/json")
	response, err := env.HTTP.Do(request)
	require.NoError(t, err)
	raw, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	require.Equal(t, http.StatusServiceUnavailable, response.StatusCode, string(raw))
	operations, err := os.ReadFile(logPath) //nolint:gosec // The path is in this test's temporary directory.
	require.NoError(t, err)
	require.Equal(t, "confirm_ended\nrelease\n", string(operations))
}

func TestProviderPendingMoveLeaveSurvivesDaemonRestart(t *testing.T) {
	resetFlags(t)
	home := t.TempDir()
	dbPath := filepath.Join(home, "kata.db")
	t.Setenv("KATA_HOME", home)
	t.Setenv("KATA_DB", dbPath)
	t.Setenv("KATA_TEST_LEAVE_PROVIDER", "1")
	t.Setenv("KATA_TEST_CONFIRM_DECISION", "released")
	t.Setenv("KATA_TEST_LEAVE_DECISION", "unavailable")
	executable := externalFixtureBinary(t, "leave-provider")
	store, err := testfix.OpenSQLite(t.Context(), dbPath)
	require.NoError(t, err)
	require.NoError(t, store.Close())
	var source, destination db.Project
	var issue db.Issue
	var commentUID string
	var sourceCursor int64
	t.Run("leave pending", func(t *testing.T) {
		env := testenv.NewFromDB(t, dbPath)
		ctx := t.Context()
		source = seedLeaveSpoke(t, env, "source-project", "https://hub.example", 42)
		destination = seedLeaveSpoke(t, env, "destination-project", "https://hub.example", 43)
		credentials := config.DefaultFederationCredentialStore()
		c, found, err := credentials.FederationCredential(ctx, source.UID)
		require.NoError(t, err)
		require.True(t, found)
		c.ManagedByConfig, c.HubCatalog, c.HubProjectName, c.SpokeProjectName = true, "team-hub", "hub-project", source.Name
		c.Provider = &config.FederationProviderCredential{RequestID: uuid.New(), Command: []string{executable}, Intent: "collaborate", Status: "ready", SpokeInstanceUID: env.DB.InstanceUID(), LocalProjectUID: source.UID}
		require.NoError(t, credentials.StoreFederationCredential(ctx, source.UID, c))
		var created db.Event
		issue, created, err = env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: source.ID, Title: "Keep this task", Author: "worker"})
		require.NoError(t, err)
		require.NoError(t, env.DB.AdvanceFederationPushCursor(ctx, source.ID, created.ID))
		sourceCursor = created.ID
		_, comment, err := env.DB.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "worker", Body: "Keep this comment"})
		require.NoError(t, err)
		commentUID = comment.UID
		_, err = env.DB.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: source.ID, ToProjectID: destination.ID, IfMatchRev: issue.Revision, Actor: "worker"})
		require.NoError(t, err)
		_, _, err = runCmdCapture(t, env, "federation", "leave", "--project", source.Name, "--yes")
		require.ErrorContains(t, err, "cleanup is pending")
		retained, found, err := credentials.FederationCredential(ctx, source.UID)
		require.NoError(t, err)
		require.True(t, found)
		require.True(t, retained.LeavePending)
		require.Equal(t, c.Token, retained.Token)
	})
	t.Setenv("KATA_TEST_LEAVE_DECISION", "released")
	t.Run("retry after restart", func(t *testing.T) {
		env := testenv.NewFromDB(t, dbPath)
		binding, err := env.DB.FederationBindingByProject(t.Context(), source.ID)
		require.NoError(t, err)
		require.Equal(t, sourceCursor, binding.PushCursorEventID)
		_, _, err = runCmdCapture(t, env, "federation", "leave", "--project", source.Name, "--yes")
		require.NoError(t, err)
		_, err = env.DB.FederationBindingByProject(t.Context(), source.ID)
		require.ErrorIs(t, err, db.ErrNotFound)
		events, err := env.DB.EventsByUIDs(t.Context(), source.ID, []string{commentUID})
		require.NoError(t, err)
		require.Len(t, events, 1)
		kept, err := env.DB.IssueByID(t.Context(), issue.ID)
		require.NoError(t, err)
		require.Equal(t, destination.ID, kept.ProjectID)
	})
}

func TestFederationLeaveUsesProviderAndRetainsOfflineCleanup(t *testing.T) {
	resetFlags(t)
	// The HTTP request must cover the external helper's bounded attempt.
	t.Setenv("KATA_HTTP_TIMEOUT", (2 * federationprovider.AttemptTimeout).String())
	env := testenv.New(t)
	t.Setenv("KATA_TEST_LEAVE_PROVIDER", "1")
	t.Setenv("KATA_TEST_LEAVE_DECISION", "unavailable")
	executable := externalFixtureBinary(t, "leave-provider")
	var hubCalls atomic.Int32
	hub := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hubCalls.Add(1)
		w.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(hub.Close)
	previousTransport := http.DefaultTransport
	http.DefaultTransport = hub.Client().Transport
	t.Cleanup(func() { http.DefaultTransport = previousTransport })
	project := seedLeaveSpoke(t, env, "spoke-project", hub.URL, 42)
	credentials := config.DefaultFederationCredentialStore()
	c, found, err := credentials.FederationCredential(t.Context(), project.UID)
	require.NoError(t, err)
	require.True(t, found)
	c.ManagedByConfig, c.HubCatalog, c.HubProjectName, c.SpokeProjectName = true, "team-hub", "hub-project", project.Name
	c.Provider = &config.FederationProviderCredential{
		RequestID: uuid.New(), Command: []string{executable},
		Intent: "collaborate", Status: "ready", SpokeInstanceUID: env.DB.InstanceUID(),
		LocalProjectUID: project.UID, HubProjectUID: project.UID, EnrollmentID: 7,
		ExpiresAt: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC),
	}
	require.NoError(t, credentials.StoreFederationCredential(t.Context(), project.UID, c))
	peer := config.FederationCredential{HubURL: "https://other.example", Token: "synthetic-peer-token"}
	require.NoError(t, credentials.StoreFederationCredential(t.Context(), "peer-project", peer))
	_, _, err = env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Keep this task", Author: "Example User"})
	require.NoError(t, err)
	_, _, err = runCmdCapture(t, env, "federation", "leave", "--project", project.Name, "--delete", "--yes")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "open issues")
	untouched, found, err := credentials.FederationCredential(t.Context(), project.UID)
	require.NoError(t, err)
	require.True(t, found)
	assert.True(t, c.Equal(untouched), "archive refusal must precede provider release")

	_, _, err = runCmdCapture(t, env, "federation", "leave", "--project", project.Name, "--yes")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cleanup is pending")
	binding, err := env.DB.FederationBindingByProject(t.Context(), project.ID)
	require.NoError(t, err)
	assert.False(t, binding.Enabled, "offline release must stop local transport")
	retained, found, err := credentials.FindManagedFederationCredential(t.Context(), project.Name)
	require.NoError(t, err)
	require.True(t, found)
	assert.True(t, retained.Credential.LeavePending)
	assert.Equal(t, c.Provider.RequestID, retained.Credential.Provider.RequestID)
	assert.True(t, c.Token == retained.Credential.Token, "offline cleanup must retain the exact candidate")
	status, err := runCmdOutput(t, env, "federation", "status", "--project", project.Name)
	require.NoError(t, err)
	assert.Contains(t, status, "cleanup pending")
	assert.Contains(t, status, "2030-01-01")
	assert.False(t, strings.Contains(status, c.Token), "status must not expose the credential")
	statusJSON, err := runCmdOutput(t, env, "--json", "federation", "status", "--project", project.Name)
	require.NoError(t, err)
	var wire api.FederationStatusBody
	require.NoError(t, json.Unmarshal([]byte(statusJSON), &wire))
	require.Len(t, wire.Statuses, 1)
	assert.Equal(t, "cleanup_pending", wire.Statuses[0].ProviderStatus)
	require.NotNil(t, wire.Statuses[0].CredentialExpiresAt)
	assert.Equal(t, c.Provider.ExpiresAt, *wire.Statuses[0].CredentialExpiresAt)
	runner := federation.Runner{DB: env.DB, Credentials: credentials}
	require.NoError(t, runner.RunOnce(t.Context()))
	assert.Zero(t, hubCalls.Load(), "a normal sync pass must make no request while cleanup is pending")

	t.Setenv("KATA_TEST_LEAVE_DECISION", "released")
	out, _, err := runCmdCapture(t, env, "federation", "leave", "--project", project.Name, "--yes")
	require.NoError(t, err)
	assert.Contains(t, out, "standalone")
	_, err = env.DB.FederationBindingByProject(t.Context(), project.ID)
	require.ErrorIs(t, err, db.ErrNotFound)
	closed, found, err := credentials.FindManagedFederationCredential(t.Context(), project.Name)
	require.NoError(t, err)
	require.True(t, found, "retain the closed request until its config mapping is removed")
	assert.Equal(t, federationprovider.StatusReleased, closed.Credential.Provider.Status)
	assert.Empty(t, closed.Credential.Token, "confirmed cleanup no longer needs the secret")
	peerAfter, found, err := credentials.FederationCredential(t.Context(), "peer-project")
	require.NoError(t, err)
	require.True(t, found)
	assert.True(t, peer.Equal(peerAfter))
	assert.Zero(t, hubCalls.Load(), "provider leave must not try catalog administration")
	status, err = runCmdOutput(t, env, "federation", "status", "--project", project.Name)
	require.NoError(t, err)
	assert.Contains(t, status, "released")

	// Daemon composition must run cleanup even after the last mapping was
	// removed. Exercise the production startup function, not just its adapter.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	workers := newDaemonWorkerGroup()
	health, _ := startFederationConfigReconciler(ctx, workers, nil, &config.DaemonConfig{}, env.DB, cancel, nil, nil, nil)
	require.NotNil(t, health)
	waitCtx, waitCancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer waitCancel()
	require.True(t, workers.Wait(waitCtx))
	_, found, err = credentials.FindManagedFederationCredential(t.Context(), project.Name)
	require.NoError(t, err)
	assert.False(t, found, "mapping removal completes local cleanup")
}
