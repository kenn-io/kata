package federation_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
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

// TestProviderRecoveryHelperProcess proxies provider requests to the in-test
// HTTP controller named by KATA_TEST_PROVIDER_CONTROL_URL.
func TestProviderRecoveryHelperProcess(_ *testing.T) {
	controlURL := os.Getenv("KATA_TEST_PROVIDER_CONTROL_URL")
	if controlURL == "" {
		return
	}
	req, err := federationprovider.DecodeRequest(os.Stdin)
	if err != nil {
		os.Exit(2)
	}
	payload, err := json.Marshal(req)
	if err != nil {
		os.Exit(1)
	}
	resp, err := http.Post(controlURL, "application/json", bytes.NewReader(payload)) //nolint:gosec,noctx // Test helper posts to its parent test's loopback server.
	if err != nil {
		os.Exit(1)
	}
	defer func() { _ = resp.Body.Close() }()
	var decision federationprovider.Response
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&decision) != nil || federationprovider.WriteResponse(os.Stdout, req, decision) != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

type providerRecoveryHarness struct {
	hubDB, spokeDB   *sqlitestore.Store
	hubProject       db.Project
	credentials      config.FederationManagedCredentialStore
	catalog          config.CatalogDaemonConfig
	mapping          config.FederationProjectConfig
	requestCh        chan federationprovider.Request
	allowGrant       atomic.Bool
	temporaryRefusal atomic.Bool

	mu          sync.Mutex
	enrollments map[uuid.UUID]int64
	ended       map[uuid.UUID]bool
	seenTokens  map[string]int
}

type shortPollWaitWriter struct{ http.ResponseWriter }

func (w *shortPollWaitWriter) WriteHeader(code int) {
	if w.Header().Get("X-Kata-Federation-Poll-Wait-Max") != "" {
		w.Header().Set("X-Kata-Federation-Poll-Wait-Max", "1")
	}
	w.ResponseWriter.WriteHeader(code)
}

func newProviderRecoveryHarness(t *testing.T) *providerRecoveryHarness {
	t.Helper()
	ctx := t.Context()
	hubDB, spokeDB := openReconcileStore(t), openReconcileStore(t)
	t.Setenv("KATA_HOME", t.TempDir())
	hubProject, err := hubDB.CreateProject(ctx, "hub-project")
	require.NoError(t, err)
	_, err = hubDB.EnableProjectFederation(ctx, hubProject.ID, "hub-owner")
	require.NoError(t, err)

	h := &providerRecoveryHarness{
		hubDB: hubDB, spokeDB: spokeDB, hubProject: hubProject,
		credentials: config.DefaultFederationCredentialStore(),
		requestCh:   make(chan federationprovider.Request, 32),
		enrollments: map[uuid.UUID]int64{}, ended: map[uuid.UUID]bool{}, seenTokens: map[string]int{},
	}
	h.allowGrant.Store(true)
	hubDaemon := daemon.NewServer(daemon.ServerConfig{DB: hubDB, StartedAt: time.Now().UTC()})
	t.Cleanup(func() { _ = hubDaemon.Close() })
	hubServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "); token != "" {
			h.mu.Lock()
			h.seenTokens[token]++
			h.mu.Unlock()
		}
		if h.temporaryRefusal.Load() && strings.Contains(r.URL.Path, "/federation/") {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		hubDaemon.Handler().ServeHTTP(&shortPollWaitWriter{w}, r)
	}))
	t.Cleanup(hubServer.Close)
	prevTransport := http.DefaultTransport
	http.DefaultTransport = hubServer.Client().Transport
	t.Cleanup(func() { http.DefaultTransport = prevTransport })

	control := httptest.NewServer(http.HandlerFunc(h.handleControl))
	t.Cleanup(control.Close)
	t.Setenv("KATA_TEST_PROVIDER_CONTROL_URL", control.URL)
	exe, err := os.Executable()
	require.NoError(t, err)
	h.catalog = config.CatalogDaemonConfig{Name: "team-hub", URL: hubServer.URL}
	h.mapping = config.FederationProjectConfig{
		Hub: h.catalog.Name, SpokeProject: "spoke-project", HubProject: hubProject.Name,
		Intent: federationprovider.IntentCollaborate, CredentialProvider: []string{exe, "-test.run=^TestProviderRecoveryHelperProcess$"},
	}
	return h
}

func (h *providerRecoveryHarness) handleControl(w http.ResponseWriter, r *http.Request) {
	var req federationprovider.Request
	if json.NewDecoder(r.Body).Decode(&req) != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	h.mu.Lock()
	enrollmentID, ended := h.enrollments[req.RequestID], h.ended[req.RequestID]
	h.mu.Unlock()
	resp := federationprovider.Response{Version: 1, Operation: req.Operation, RequestID: req.RequestID}
	switch req.Operation {
	case "authorize":
		if !h.allowGrant.Load() {
			resp.Status = federationprovider.StatusDenied
			break
		}
		created, err := h.hubDB.CreateFederationEnrollment(r.Context(), db.CreateFederationEnrollmentParams{
			Token: req.CandidateToken, SpokeInstanceUID: req.SpokeInstanceUID,
			ProjectID: &h.hubProject.ID, Capabilities: "claim,pull,push", Actor: "Example User",
		})
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		h.mu.Lock()
		h.enrollments[req.RequestID] = created.Enrollment.ID
		h.mu.Unlock()
		resp.Status, resp.HubURL, resp.ProjectID, resp.ProjectUID = federationprovider.StatusReady, req.HubURL, h.hubProject.ID, h.hubProject.UID
		resp.EnrollmentID, resp.Actor, resp.Capabilities = created.Enrollment.ID, "Example User", "claim,pull,push"
	case "confirm_ended":
		resp.Status = federationprovider.StatusDenied
		if ended {
			resp.Status = federationprovider.StatusReleased
		}
	case "release":
		if enrollmentID > 0 {
			_ = h.hubDB.RevokeFederationEnrollment(r.Context(), enrollmentID)
		}
		h.mu.Lock()
		h.ended[req.RequestID] = true
		h.mu.Unlock()
		resp.Status = federationprovider.StatusReleased
	}
	_ = json.NewEncoder(w).Encode(resp)
	req.CandidateToken = ""
	select {
	case h.requestCh <- req:
	default:
	}
}

func (h *providerRecoveryHarness) startStack(t *testing.T, clock federation.Clock) (*federation.Reconciler, *federation.WakeQueue, <-chan struct{}, func()) {
	t.Helper()
	wakes, synced := federation.NewWakeQueue(), make(chan struct{}, 16)
	creds := config.DefaultFederationCredentialStore()
	rec := federation.NewReconciler(federation.ReconcilerConfig{
		Store: h.spokeDB, Credentials: creds, Targets: []federation.Target{{Catalog: h.catalog, Mapping: h.mapping}},
		Clock: clock, Wake: wakes.WakeAll,
	})
	runner := &federation.Runner{
		DB: h.spokeDB, Credentials: creds, Interval: time.Hour, Wake: wakes,
		Retries: federation.NewSyncRetries(), OnProviderRefused: rec.NotifyProviderRefused,
		OnSpokeResult: func(int64, error) {
			select {
			case synced <- struct{}{}:
			default:
			}
		},
	}
	runCtx, cancel := context.WithCancel(t.Context())
	recDone, runDone := make(chan error, 1), make(chan error, 1)
	go func() { recDone <- rec.Run(runCtx) }()
	go func() { runDone <- runner.Run(runCtx) }()
	stop := sync.OnceFunc(func() {
		cancel()
		require.ErrorIs(t, <-recDone, context.Canceled)
		require.ErrorIs(t, <-runDone, context.Canceled)
	})
	t.Cleanup(stop)
	return rec, wakes, synced, stop
}

func (h *providerRecoveryHarness) revokeOnHub(t *testing.T, reqID uuid.UUID) {
	t.Helper()
	h.mu.Lock()
	id := h.enrollments[reqID]
	h.ended[reqID] = true
	h.mu.Unlock()
	require.Positive(t, id)
	require.NoError(t, h.hubDB.RevokeFederationEnrollment(t.Context(), id))
}

func (h *providerRecoveryHarness) saved(t *testing.T) config.FederationManagedCredentialReservation {
	t.Helper()
	saved, found, err := h.credentials.FindManagedFederationCredential(t.Context(), h.mapping.SpokeProject)
	require.NoError(t, err)
	require.True(t, found)
	return saved
}

func waitSignal[T any](t *testing.T, ch <-chan T, done func(T) bool, msg string) {
	t.Helper()
	timer := time.NewTimer(2 * federationprovider.AttemptTimeout)
	defer timer.Stop()
	for {
		select {
		case v := <-ch:
			if done(v) {
				return
			}
		case <-timer.C:
			require.FailNow(t, msg)
		}
	}
}

func waitIssue(t *testing.T, ch <-chan struct{}, store db.Storage, uid, msg string) {
	t.Helper()
	if _, err := store.IssueByUID(t.Context(), uid, db.IncludeDeletedNo); err == nil {
		return
	}
	waitSignal(t, ch, func(struct{}) bool {
		_, err := store.IssueByUID(t.Context(), uid, db.IncludeDeletedNo)
		return err == nil
	}, msg)
}

func TestProviderEndedConnectionRecoversLiveAfterCredentialRotation(t *testing.T) {
	h := newProviderRecoveryHarness(t)
	ctx := t.Context()
	hubIssue1, _, err := h.hubDB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: h.hubProject.ID, Title: "Before rotation", Author: "hub-owner"})
	require.NoError(t, err)

	_, wakes, synced, _ := h.startStack(t, nil)
	waitIssue(t, synced, h.spokeDB, hubIssue1.UID, "initial sync failed")
	spokeProject, err := h.spokeDB.ProjectByName(ctx, h.mapping.SpokeProject)
	require.NoError(t, err)
	first := h.saved(t)

	// Revoking the old enrollment and writing an unsent local task triggers
	// live confirm_ended -> release -> authorize -> sync without restarting or purging.
	h.revokeOnHub(t, first.Credential.Provider.RequestID)
	localPending, _, err := h.spokeDB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: spokeProject.ID, Title: "Unsent before rotation", Author: "Example User"})
	require.NoError(t, err)
	wakes.WakeAll()
	waitIssue(t, synced, h.hubDB, localPending.UID, "unsent task did not sync after live rotation")

	hubIssue2, _, err := h.hubDB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: h.hubProject.ID, Title: "After rotation", Author: "hub-owner"})
	require.NoError(t, err)
	wakes.WakeAll()
	waitIssue(t, synced, h.spokeDB, hubIssue2.UID, "post-rotation hub task did not sync")

	spokeAfter, err := h.spokeDB.ProjectByName(ctx, h.mapping.SpokeProject)
	require.NoError(t, err)
	assert.Equal(t, spokeProject.ID, spokeAfter.ID)
	rotated := h.saved(t)
	assert.NotEqual(t, first.Credential.Provider.RequestID, rotated.Credential.Provider.RequestID)
	assert.NotEqual(t, first.Credential.Token, rotated.Credential.Token)
	assert.Equal(t, federationprovider.StatusReady, rotated.Credential.Provider.Status)

	// Temporary refusal on an active enrollment must not replace the request.
	h.temporaryRefusal.Store(true)
	wakes.WakeAll()
	waitSignal(t, h.requestCh, func(req federationprovider.Request) bool {
		return req.Operation == "confirm_ended" && req.RequestID == rotated.Credential.Provider.RequestID
	}, "missing confirm_ended on temporary refusal")
	assert.Equal(t, rotated.Credential.Provider.RequestID, h.saved(t).Credential.Provider.RequestID)
}

func TestProviderDenialAndEndedRotationRecoverAcrossRestart(t *testing.T) {
	h := newProviderRecoveryHarness(t)
	ctx := t.Context()
	h.allowGrant.Store(false)

	// Initial denial enters bounded backoff (1s -> 2s), stays visible, and
	// recovers automatically after restart once the grant is restored.
	clock := newManualClock(time.Now())
	rec, _, _, stop := h.startStack(t, clock)
	waitForTimerCount(t, clock, 1)
	status, ok := rec.ProjectStatus(h.mapping.SpokeProject)
	require.True(t, ok)
	assert.Equal(t, "pending", status.State)
	assert.Equal(t, "denied", status.LastErrorCategory)
	require.NotNil(t, status.NextAttemptAt)
	clock.Advance(time.Second)
	waitForTimerCount(t, clock, 2)
	assert.Equal(t, []time.Duration{time.Second, 2 * time.Second}, clock.snapshotDurations())
	deniedFirst := h.saved(t)
	assert.Equal(t, "denied", deniedFirst.Credential.Metadata().ProviderStatus)
	stop()

	h.allowGrant.Store(true)
	hubIssue1, _, err := h.hubDB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: h.hubProject.ID, Title: "After grant restored", Author: "hub-owner"})
	require.NoError(t, err)
	_, _, synced, stop2 := h.startStack(t, nil)
	waitIssue(t, synced, h.spokeDB, hubIssue1.UID, "did not recover from initial denial after restart")
	bound := h.saved(t)
	assert.Equal(t, deniedFirst.Credential.Provider.RequestID, bound.Credential.Provider.RequestID)
	stop2()

	// Ending the bound enrollment while new grants are denied replaces R1 with
	// a denied R2, never sends unapproved T2 to the hub, and recovers on restart.
	h.revokeOnHub(t, bound.Credential.Provider.RequestID)
	h.allowGrant.Store(false)
	clock2 := newManualClock(time.Now())
	_, _, _, stop3 := h.startStack(t, clock2)
	waitSignal(t, h.requestCh, func(req federationprovider.Request) bool {
		return req.Operation == "authorize" && req.RequestID != bound.Credential.Provider.RequestID
	}, "did not attempt replacement authorize")
	waitForTimerCount(t, clock2, 1)
	stop3()

	deniedReplacement := h.saved(t)
	assert.NotEqual(t, bound.Credential.Provider.RequestID, deniedReplacement.Credential.Provider.RequestID)
	assert.Equal(t, federationprovider.StatusDenied, deniedReplacement.Credential.Provider.Status)
	require.NoError(t, (&federation.Runner{DB: h.spokeDB, Credentials: h.credentials}).RunOnce(ctx))
	h.mu.Lock()
	assert.Zero(t, h.seenTokens[deniedReplacement.Credential.Token], "unapproved candidate token must never reach hub")
	h.mu.Unlock()

	h.allowGrant.Store(true)
	hubIssue2, _, err := h.hubDB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: h.hubProject.ID, Title: "After rotation restart", Author: "hub-owner"})
	require.NoError(t, err)
	_, _, synced3, _ := h.startStack(t, nil)
	waitIssue(t, synced3, h.spokeDB, hubIssue2.UID, "did not recover ended replacement on restart")
	assert.Equal(t, deniedReplacement.Credential.Provider.RequestID, h.saved(t).Credential.Provider.RequestID)
	assert.Equal(t, federationprovider.StatusReady, h.saved(t).Credential.Provider.Status)
}

func TestProviderUnboundMetadataRefusalRecoversEndedRequest(t *testing.T) {
	h := newProviderRecoveryHarness(t)
	ctx := t.Context()
	_, err := h.spokeDB.CreateProject(ctx, h.mapping.SpokeProject)
	require.NoError(t, err)
	first, err := daemon.AuthorizeFederationProvider(ctx, h.spokeDB, h.credentials, h.catalog, h.mapping)
	require.NoError(t, err)
	h.revokeOnHub(t, first.Credential.Provider.RequestID)

	require.NoError(t, federation.ReconcileMapping(ctx, h.spokeDB, h.credentials, nil, h.catalog, h.mapping, nil))
	after := h.saved(t)
	assert.NotEqual(t, first.Credential.Provider.RequestID, after.Credential.Provider.RequestID)
	assert.NotEqual(t, first.Credential.Token, after.Credential.Token)
	assert.Equal(t, federationprovider.StatusReady, after.Credential.Provider.Status)
}
