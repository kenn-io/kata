package federation_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/pkg/federationprovider"
)

// TestProviderRecoveryHelperProcess acts as a real executable credential
// provider helper that delegates authorize, confirm_ended, and release to an
// in-test HTTP controller URL in KATA_TEST_PROVIDER_CONTROL_URL.
func TestProviderRecoveryHelperProcess(_ *testing.T) {
	controlURL := os.Getenv("KATA_TEST_PROVIDER_CONTROL_URL")
	if controlURL == "" {
		return
	}
	request, err := federationprovider.DecodeRequest(os.Stdin)
	if err != nil {
		os.Exit(2)
	}
	payload, err := json.Marshal(request)
	if err != nil {
		os.Exit(1)
	}
	resp, err := http.Post(controlURL, "application/json", bytes.NewReader(payload)) //nolint:gosec,noctx // Test helper posts to its parent test's loopback server.
	if err != nil {
		os.Exit(1)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		os.Exit(1)
	}
	var decision federationprovider.Response
	if err := json.NewDecoder(resp.Body).Decode(&decision); err != nil {
		os.Exit(1)
	}
	if err := federationprovider.WriteResponse(os.Stdout, request, decision); err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

type providerRecoveryHarness struct {
	hubDB       *sqlitestore.Store
	spokeDB     *sqlitestore.Store
	hubProject  db.Project
	hubServer   *httptest.Server
	credentials config.FederationManagedCredentialStore
	catalog     config.CatalogDaemonConfig
	mapping     config.FederationProjectConfig
	requestCh   chan federationprovider.Request

	mu                  sync.Mutex
	allowGrant          bool
	temporaryRefusal    bool
	requests            []federationprovider.Request
	enrollmentByRequest map[uuid.UUID]int64
	endedRequests       map[uuid.UUID]bool
	seenTokens          map[string]int
}

func newProviderRecoveryHarness(t *testing.T) *providerRecoveryHarness {
	t.Helper()
	ctx := t.Context()
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)

	hubDB, err := sqlitestore.Open(ctx, filepath.Join(home, "hub.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = hubDB.Close() })
	spokeDB, err := sqlitestore.Open(ctx, filepath.Join(home, "spoke.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = spokeDB.Close() })

	hubProject, err := hubDB.CreateProject(ctx, "hub-project")
	require.NoError(t, err)
	_, err = hubDB.EnableProjectFederation(ctx, hubProject.ID, "hub-owner")
	require.NoError(t, err)

	h := &providerRecoveryHarness{
		hubDB:               hubDB,
		spokeDB:             spokeDB,
		hubProject:          hubProject,
		credentials:         config.DefaultFederationCredentialStore(),
		requestCh:           make(chan federationprovider.Request, 32),
		allowGrant:          true,
		enrollmentByRequest: map[uuid.UUID]int64{},
		endedRequests:       map[uuid.UUID]bool{},
		seenTokens:          map[string]int{},
	}

	hubDaemon := daemon.NewServer(daemon.ServerConfig{DB: hubDB, StartedAt: time.Now().UTC()})
	t.Cleanup(func() { _ = hubDaemon.Close() })
	h.hubServer = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		h.mu.Lock()
		if token != "" {
			h.seenTokens[token]++
		}
		refuse := h.temporaryRefusal
		h.mu.Unlock()
		if refuse && strings.Contains(r.URL.Path, "/federation/") {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		hubDaemon.Handler().ServeHTTP(&shortPollWaitWriter{ResponseWriter: w}, r)
	}))
	t.Cleanup(h.hubServer.Close)
	previousTransport := http.DefaultTransport
	http.DefaultTransport = h.hubServer.Client().Transport
	t.Cleanup(func() { http.DefaultTransport = previousTransport })

	controlServer := httptest.NewServer(http.HandlerFunc(h.handleProviderControl))
	t.Cleanup(controlServer.Close)
	t.Setenv("KATA_TEST_PROVIDER_CONTROL_URL", controlServer.URL)

	executable, err := os.Executable()
	require.NoError(t, err)
	h.catalog = config.CatalogDaemonConfig{Name: "team-hub", URL: h.hubServer.URL}
	h.mapping = config.FederationProjectConfig{
		Hub:                h.catalog.Name,
		SpokeProject:       "spoke-project",
		HubProject:         h.hubProject.Name,
		Intent:             federationprovider.IntentCollaborate,
		CredentialProvider: []string{executable, "-test.run=^TestProviderRecoveryHelperProcess$"},
	}
	return h
}

func (h *providerRecoveryHarness) handleProviderControl(w http.ResponseWriter, r *http.Request) {
	var req federationprovider.Request
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	logged := req
	logged.CandidateToken = ""

	h.mu.Lock()
	h.requests = append(h.requests, logged)
	allowGrant := h.allowGrant
	enrollmentID := h.enrollmentByRequest[req.RequestID]
	ended := h.endedRequests[req.RequestID]
	h.mu.Unlock()

	resp := federationprovider.Response{
		Version:   1,
		Operation: req.Operation,
		RequestID: req.RequestID,
	}
	switch req.Operation {
	case "authorize":
		if !allowGrant {
			resp.Status = federationprovider.StatusDenied
			break
		}
		created, err := h.hubDB.CreateFederationEnrollment(r.Context(), db.CreateFederationEnrollmentParams{
			Token:            req.CandidateToken,
			SpokeInstanceUID: req.SpokeInstanceUID,
			ProjectID:        &h.hubProject.ID,
			Capabilities:     "claim,pull,push",
			Actor:            "Example User",
		})
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		h.mu.Lock()
		h.enrollmentByRequest[req.RequestID] = created.Enrollment.ID
		h.mu.Unlock()
		resp.Status = federationprovider.StatusReady
		resp.HubURL = req.HubURL
		resp.ProjectID = h.hubProject.ID
		resp.ProjectUID = h.hubProject.UID
		resp.EnrollmentID = created.Enrollment.ID
		resp.Actor = "Example User"
		resp.Capabilities = "claim,pull,push"
	case "confirm_ended":
		if ended {
			resp.Status = federationprovider.StatusReleased
		} else {
			resp.Status = federationprovider.StatusDenied
		}
	case "release":
		if enrollmentID > 0 {
			_ = h.hubDB.RevokeFederationEnrollment(r.Context(), enrollmentID)
		}
		h.mu.Lock()
		h.endedRequests[req.RequestID] = true
		h.mu.Unlock()
		resp.Status = federationprovider.StatusReleased
	default:
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	_ = json.NewEncoder(w).Encode(resp)
	select {
	case h.requestCh <- logged:
	default:
	}
}

func (h *providerRecoveryHarness) revokeRequestOnHub(t *testing.T, requestID uuid.UUID) {
	t.Helper()
	h.mu.Lock()
	enrollmentID := h.enrollmentByRequest[requestID]
	h.mu.Unlock()
	require.Positive(t, enrollmentID)
	require.NoError(t, h.hubDB.RevokeFederationEnrollment(t.Context(), enrollmentID))
	h.mu.Lock()
	h.endedRequests[requestID] = true
	h.mu.Unlock()
}

func (h *providerRecoveryHarness) recordedRequests() []federationprovider.Request {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]federationprovider.Request, len(h.requests))
	copy(out, h.requests)
	return out
}

func (h *providerRecoveryHarness) tokenRequestCount(token string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.seenTokens[token]
}

func waitForSignal(t *testing.T, ch <-chan struct{}, check func() bool, timeout time.Duration, message string) {
	t.Helper()
	if check() {
		return
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case <-ch:
			if check() {
				return
			}
		case <-timer.C:
			require.FailNow(t, message)
		}
	}
}

func waitForProviderOp(t *testing.T, ch <-chan federationprovider.Request, match func(federationprovider.Request) bool, timeout time.Duration, message string) {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case req := <-ch:
			if match(req) {
				return
			}
		case <-timer.C:
			require.FailNow(t, message)
		}
	}
}

func notifyChannel(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// shortPollWaitWriter caps the advertised long-poll wait to 1s so real held
// polls observe revocations promptly without waiting 45s in tests.
type shortPollWaitWriter struct {
	http.ResponseWriter
}

func (w *shortPollWaitWriter) WriteHeader(statusCode int) {
	if w.Header().Get("X-Kata-Federation-Poll-Wait-Max") != "" {
		w.Header().Set("X-Kata-Federation-Poll-Wait-Max", "1")
	}
	w.ResponseWriter.WriteHeader(statusCode)
}

func TestProviderTemporaryRefusalKeepsActiveRequest(t *testing.T) {
	h := newProviderRecoveryHarness(t)
	ctx := t.Context()

	hubIssue, _, err := h.hubDB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: h.hubProject.ID, Title: "Hub task before temporary refusal", Author: "hub-owner",
	})
	require.NoError(t, err)

	wakes := federation.NewWakeQueue()
	synced := make(chan struct{}, 16)
	reconciler := federation.NewReconciler(federation.ReconcilerConfig{
		Store:       h.spokeDB,
		Credentials: h.credentials,
		Targets:     []federation.Target{{Catalog: h.catalog, Mapping: h.mapping}},
		Wake:        wakes.WakeAll,
	})
	runner := &federation.Runner{
		DB:                h.spokeDB,
		Credentials:       h.credentials,
		Interval:          time.Hour,
		Wake:              wakes,
		Retries:           federation.NewSyncRetries(),
		OnProviderRefused: reconciler.NotifyProviderRefused,
		OnSpokeResult:     func(int64, error) { notifyChannel(synced) },
	}

	runCtx, cancel := context.WithCancel(ctx)
	reconcilerDone := make(chan error, 1)
	go func() { reconcilerDone <- reconciler.Run(runCtx) }()
	runnerDone := make(chan error, 1)
	go func() { runnerDone <- runner.Run(runCtx) }()
	defer func() {
		cancel()
		require.ErrorIs(t, <-reconcilerDone, context.Canceled)
		require.ErrorIs(t, <-runnerDone, context.Canceled)
	}()

	const wait = 2 * federationprovider.AttemptTimeout
	waitForSignal(t, synced, func() bool {
		_, err := h.spokeDB.IssueByUID(ctx, hubIssue.UID, db.IncludeDeletedNo)
		return err == nil
	}, wait, "initial hub task did not sync to spoke")

	initialSaved, found, err := h.credentials.FindManagedFederationCredential(ctx, h.mapping.SpokeProject)
	require.NoError(t, err)
	require.True(t, found)
	initialReqID := initialSaved.Credential.Provider.RequestID

	// Temporary 403 refusal while the enrollment is still active (confirm_ended
	// returns denied) must NOT revoke or replace the credential.
	h.mu.Lock()
	h.temporaryRefusal = true
	h.mu.Unlock()
	wakes.WakeAll()
	waitForProviderOp(t, h.requestCh, func(req federationprovider.Request) bool {
		return req.Operation == "confirm_ended" && req.RequestID == initialReqID
	}, wait, "reconciler did not run confirm_ended after temporary refusal")

	afterTempRefusal, found, err := h.credentials.FindManagedFederationCredential(ctx, h.mapping.SpokeProject)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, initialReqID, afterTempRefusal.Credential.Provider.RequestID, "temporary refusal must keep the saved request")
	assert.Equal(t, federationprovider.StatusReady, afterTempRefusal.Credential.Provider.Status)
	assert.False(t, afterTempRefusal.Credential.Provider.EndedConfirmed)
	assert.Equal(t, 1, reconciler.Health().Reconciled)
}

func TestProviderEndedConnectionRecoversAfterCredentialRotation(t *testing.T) {
	h := newProviderRecoveryHarness(t)
	ctx := t.Context()

	hubIssue1, _, err := h.hubDB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: h.hubProject.ID, Title: "Hub task before rotation", Author: "hub-owner",
	})
	require.NoError(t, err)

	wakes := federation.NewWakeQueue()
	retries := federation.NewSyncRetries()
	synced := make(chan struct{}, 16)
	reconciler := federation.NewReconciler(federation.ReconcilerConfig{
		Store:       h.spokeDB,
		Credentials: h.credentials,
		Targets:     []federation.Target{{Catalog: h.catalog, Mapping: h.mapping}},
		Wake:        wakes.WakeAll,
	})
	runner := &federation.Runner{
		DB:                h.spokeDB,
		Credentials:       h.credentials,
		Interval:          time.Hour,
		Wake:              wakes,
		Retries:           retries,
		OnProviderRefused: reconciler.NotifyProviderRefused,
		OnSpokeResult:     func(int64, error) { notifyChannel(synced) },
	}

	runCtx, cancel := context.WithCancel(ctx)
	reconcilerDone := make(chan error, 1)
	go func() { reconcilerDone <- reconciler.Run(runCtx) }()
	runnerDone := make(chan error, 1)
	go func() { runnerDone <- runner.Run(runCtx) }()
	defer func() {
		cancel()
		require.ErrorIs(t, <-reconcilerDone, context.Canceled)
		require.ErrorIs(t, <-runnerDone, context.Canceled)
	}()

	const wait = 2 * federationprovider.AttemptTimeout
	// Initial reconciliation attaches the spoke and pulls hubIssue1.
	waitForSignal(t, synced, func() bool {
		_, err := h.spokeDB.IssueByUID(ctx, hubIssue1.UID, db.IncludeDeletedNo)
		return err == nil
	}, wait, "initial hub task did not sync to spoke")

	spokeProject, err := h.spokeDB.ProjectByName(ctx, h.mapping.SpokeProject)
	require.NoError(t, err)
	initialSaved, found, err := h.credentials.FindManagedFederationCredential(ctx, h.mapping.SpokeProject)
	require.NoError(t, err)
	require.True(t, found)
	initialReqID := initialSaved.Credential.Provider.RequestID
	initialToken := initialSaved.Credential.Token

	// Revoke the old enrollment on the hub (simulating credential rotation) and
	// create an unsent local task on the spoke. Runner observes the real 401
	// from the hub and triggers Reconciler automatically — no manual trigger.
	h.revokeRequestOnHub(t, initialReqID)
	localBeforeRotation, _, err := h.spokeDB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: spokeProject.ID, Title: "Unsent spoke task before rotation", Author: "Example User",
	})
	require.NoError(t, err)
	wakes.WakeAll()

	// Reconciler confirms ended, releases R1, authorizes R2, and wakes Runner,
	// which automatically clears SyncRetry and pushes the unsent local task.
	waitForSignal(t, synced, func() bool {
		_, err := h.hubDB.IssueByUID(ctx, localBeforeRotation.UID, db.IncludeDeletedNo)
		return err == nil
	}, wait, "unsent spoke task did not reach hub after automatic rotation recovery")

	// Hub work created after rotation also syncs to the same local project.
	hubIssueAfter, _, err := h.hubDB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: h.hubProject.ID, Title: "Hub task after rotation", Author: "hub-owner",
	})
	require.NoError(t, err)
	wakes.WakeAll()
	waitForSignal(t, synced, func() bool {
		_, err := h.spokeDB.IssueByUID(ctx, hubIssueAfter.UID, db.IncludeDeletedNo)
		return err == nil
	}, wait, "post-rotation hub task did not reach spoke")

	// Verify local project identity and history were preserved with a new token.
	spokeAfter, err := h.spokeDB.ProjectByName(ctx, h.mapping.SpokeProject)
	require.NoError(t, err)
	assert.Equal(t, spokeProject.ID, spokeAfter.ID)
	assert.Equal(t, h.hubProject.UID, spokeAfter.UID)
	rotatedSaved, found, err := h.credentials.FindManagedFederationCredential(ctx, h.mapping.SpokeProject)
	require.NoError(t, err)
	require.True(t, found)
	assert.NotEqual(t, initialReqID, rotatedSaved.Credential.Provider.RequestID)
	assert.NotEqual(t, initialToken, rotatedSaved.Credential.Token)
	assert.Equal(t, federationprovider.StatusReady, rotatedSaved.Credential.Provider.Status)
	assert.False(t, rotatedSaved.Credential.Provider.EndedConfirmed)

	// Confirm the exact protocol sequence: authorize(R1) -> confirm_ended(R1) ->
	// release(R1) -> authorize(R2).
	reqs := h.recordedRequests()
	require.Len(t, reqs, 4)
	assert.Equal(t, []string{"authorize", "confirm_ended", "release", "authorize"},
		[]string{reqs[0].Operation, reqs[1].Operation, reqs[2].Operation, reqs[3].Operation})
	assert.Equal(t, initialReqID, reqs[1].RequestID)
	assert.Equal(t, initialReqID, reqs[2].RequestID)
	assert.Equal(t, rotatedSaved.Credential.Provider.RequestID, reqs[3].RequestID)
}

func TestProviderEndedConnectionDeniedThenRecoversOnRestart(t *testing.T) {
	h := newProviderRecoveryHarness(t)
	ctx := t.Context()

	// Initial reconcile binds the spoke project with R1/T1.
	require.NoError(t, federation.ReconcileMapping(ctx, h.spokeDB, h.credentials, nil, h.catalog, h.mapping, nil))
	initialSaved, found, err := h.credentials.FindManagedFederationCredential(ctx, h.mapping.SpokeProject)
	require.NoError(t, err)
	require.True(t, found)
	initialReqID := initialSaved.Credential.Provider.RequestID

	// End R1 on the hub AND temporarily remove the grant so R2 is denied.
	h.revokeRequestOnHub(t, initialReqID)
	h.mu.Lock()
	h.allowGrant = false
	h.mu.Unlock()

	const wait = 2 * federationprovider.AttemptTimeout
	// Run Reconciler + Runner: Runner gets 401 -> notifies Reconciler ->
	// Reconciler replaces R1 with R2 and gets denied -> enters pending backoff.
	func() {
		wakes := federation.NewWakeQueue()
		clock := newManualClock(time.Now())
		reconciler := federation.NewReconciler(federation.ReconcilerConfig{
			Store:       h.spokeDB,
			Credentials: h.credentials,
			Targets:     []federation.Target{{Catalog: h.catalog, Mapping: h.mapping}},
			Clock:       clock,
			Wake:        wakes.WakeAll,
		})
		runner := &federation.Runner{
			DB:                h.spokeDB,
			Credentials:       h.credentials,
			Interval:          time.Hour,
			Wake:              wakes,
			Retries:           federation.NewSyncRetries(),
			OnProviderRefused: reconciler.NotifyProviderRefused,
		}
		runCtx, cancel := context.WithCancel(ctx)
		reconcilerDone := make(chan error, 1)
		go func() { reconcilerDone <- reconciler.Run(runCtx) }()
		runnerDone := make(chan error, 1)
		go func() { runnerDone <- runner.Run(runCtx) }()
		defer func() {
			cancel()
			require.ErrorIs(t, <-reconcilerDone, context.Canceled)
			require.ErrorIs(t, <-runnerDone, context.Canceled)
		}()

		// Wait until Reconciler schedules the post-denial backoff timer for R2.
		waitForProviderOp(t, h.requestCh, func(req federationprovider.Request) bool {
			return req.Operation == "authorize" && req.RequestID != initialReqID
		}, wait, "reconciler did not authorize replacement request")
		waitForTimerCount(t, clock, 1)
		status, ok := reconciler.ProjectStatus(h.mapping.SpokeProject)
		require.True(t, ok)
		assert.Equal(t, "pending", status.State)
		assert.Equal(t, "denied", status.LastErrorCategory)
		assert.NotNil(t, status.NextAttemptAt)
		assert.Equal(t, 1, reconciler.Health().Pending)
		assert.Zero(t, reconciler.Health().Conflicted)
	}()

	deniedSaved, found, err := h.credentials.FindManagedFederationCredential(ctx, h.mapping.SpokeProject)
	require.NoError(t, err)
	require.True(t, found)
	assert.NotEqual(t, initialReqID, deniedSaved.Credential.Provider.RequestID)
	assert.Equal(t, federationprovider.StatusDenied, deniedSaved.Credential.Provider.Status)
	assert.Equal(t, "denied", deniedSaved.Credential.Metadata().ProviderStatus)

	// While R2 is denied (unapproved), Runner must not send R2's candidate token
	// to the hub.
	dryRunner := &federation.Runner{DB: h.spokeDB, Credentials: h.credentials}
	require.NoError(t, dryRunner.RunOnce(ctx))
	assert.Zero(t, h.tokenRequestCount(deniedSaved.Credential.Token), "unapproved candidate token must never be sent to the hub")

	// Grant is restored on the hub and the daemon restarts: Reconciler retries
	// R2 immediately on startup, converges, wakes Runner, and syncs new work.
	h.mu.Lock()
	h.allowGrant = true
	h.mu.Unlock()
	hubIssue, _, err := h.hubDB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: h.hubProject.ID, Title: "Hub task synced after restart recovery", Author: "hub-owner",
	})
	require.NoError(t, err)

	wakes := federation.NewWakeQueue()
	synced := make(chan struct{}, 16)
	var woken atomic.Int32
	restartedReconciler := federation.NewReconciler(federation.ReconcilerConfig{
		Store:       h.spokeDB,
		Credentials: config.DefaultFederationCredentialStore(),
		Targets:     []federation.Target{{Catalog: h.catalog, Mapping: h.mapping}},
		Wake: func() {
			woken.Add(1)
			wakes.WakeAll()
		},
	})
	restartedRunner := &federation.Runner{
		DB:                h.spokeDB,
		Credentials:       config.DefaultFederationCredentialStore(),
		Interval:          time.Hour,
		Wake:              wakes,
		Retries:           federation.NewSyncRetries(),
		OnProviderRefused: restartedReconciler.NotifyProviderRefused,
		OnSpokeResult:     func(int64, error) { notifyChannel(synced) },
	}
	runCtx, cancel := context.WithCancel(ctx)
	reconcilerDone := make(chan error, 1)
	go func() { reconcilerDone <- restartedReconciler.Run(runCtx) }()
	runnerDone := make(chan error, 1)
	go func() { runnerDone <- restartedRunner.Run(runCtx) }()
	defer func() {
		cancel()
		require.ErrorIs(t, <-reconcilerDone, context.Canceled)
		require.ErrorIs(t, <-runnerDone, context.Canceled)
	}()

	waitForSignal(t, synced, func() bool {
		_, err := h.spokeDB.IssueByUID(ctx, hubIssue.UID, db.IncludeDeletedNo)
		return err == nil
	}, wait, "hub task did not sync after restart recovery")
	assert.Equal(t, 1, restartedReconciler.Health().Reconciled)
	assert.GreaterOrEqual(t, woken.Load(), int32(1))

	recoveredSaved, found, err := h.credentials.FindManagedFederationCredential(ctx, h.mapping.SpokeProject)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, deniedSaved.Credential.Provider.RequestID, recoveredSaved.Credential.Provider.RequestID)
	assert.Equal(t, federationprovider.StatusReady, recoveredSaved.Credential.Provider.Status)
}
