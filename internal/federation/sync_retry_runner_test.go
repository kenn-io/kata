package federation

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	clientpkg "go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/testfix"
)

// mapCredentialStore keeps federation credentials in memory.
type mapCredentialStore struct {
	mu          sync.Mutex
	credentials map[string]config.FederationCredential
}

func (s *mapCredentialStore) FederationCredential(_ context.Context, projectUID string) (config.FederationCredential, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	credential, ok := s.credentials[projectUID]
	return credential, ok, nil
}

func (s *mapCredentialStore) StoreFederationCredential(_ context.Context, projectUID string, credential config.FederationCredential) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.credentials[projectUID] = credential
	return nil
}

func (s *mapCredentialStore) DeleteFederationCredential(_ context.Context, projectUID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.credentials, projectUID)
	return nil
}

// spokeFleet is one spoke daemon bound to many projects on one hub.
type spokeFleet struct {
	store         *sqlitestore.Store
	credentials   *mapCredentialStore
	projects      []db.Project
	requests      atomic.Int64
	pushes        atomic.Int64
	claimRequests atomic.Int64
	missingClaims atomic.Bool
	// refuse makes the hub answer 403 for a project UID; otherwise it
	// accepts pushes and returns an empty poll.
	refuse sync.Map
	// throttleClaims makes the hub answer 503 to every claim request.
	throttleClaims  atomic.Bool
	claimRetryAfter string
	claimStatus     int
	missingClaimUID string
	pullUnavailable bool
	// beforeAnswer, when set, runs before the hub answers each request.
	beforeAnswer func()
	failureMode  atomic.Int32
	runner       *Runner
	now          time.Time
}

func newSpokeFleet(tb testing.TB, count int) *spokeFleet {
	tb.Helper()
	ctx := tb.Context()
	tb.Setenv("KATA_HOME", tb.TempDir())
	store, err := testfix.OpenSQLite(ctx, filepath.Join(tb.TempDir(), "spoke.db"))
	require.NoError(tb, err)
	tb.Cleanup(func() { _ = store.Close() })
	fleet := &spokeFleet{
		store:       store,
		credentials: &mapCredentialStore{credentials: map[string]config.FederationCredential{}},
		now:         time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
	}
	projectsByHubID := map[int64]string{}
	stopHub := make(chan struct{})
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fleet.requests.Add(1)
		if r.Method == http.MethodPost {
			fleet.pushes.Add(1)
		}
		var hubProjectID int64
		_, _ = fmt.Sscanf(r.URL.Path, "/api/v1/projects/%d/", &hubProjectID)
		if fleet.beforeAnswer != nil {
			fleet.beforeAnswer()
		}
		switch fleet.failureMode.Load() {
		case 1:
			http.Error(w, "hub failure", http.StatusInternalServerError)
			return
		case 2:
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
			return
		case 3:
			select {
			case <-r.Context().Done():
			case <-stopHub:
			}
			return
		}
		if strings.Contains(r.URL.Path, "/lease/") {
			fleet.claimRequests.Add(1)
			if fleet.missingClaims.Load() || (fleet.missingClaimUID != "" && strings.Contains(r.URL.Path, fleet.missingClaimUID)) {
				http.Error(w, "missing", http.StatusNotFound)
				return
			}
			if fleet.claimStatus != 0 {
				w.Header().Set("Retry-After", "120")
				w.WriteHeader(fleet.claimStatus)
				return
			}
		}
		if fleet.throttleClaims.Load() && strings.Contains(r.URL.Path, "/lease/") {
			retryAfter := fleet.claimRetryAfter
			if retryAfter == "" {
				retryAfter = "120"
			}
			w.Header().Set("Retry-After", retryAfter)
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if fleet.pullUnavailable && r.Method == http.MethodGet {
			w.Header().Set("Retry-After", "120")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if _, refused := fleet.refuse.Load(projectsByHubID[hubProjectID]); refused {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(authInvalidBody))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			var push api.FederationIngestEventsRequestBody
			if err := json.UnmarshalRead(r.Body, &push); err != nil || len(push.Events) == 0 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_ = json.MarshalWrite(w, api.FederationIngestEventsBody{
				Accepted: len(push.Events), PushCursorEventID: push.Events[len(push.Events)-1].EventID,
			})
			return
		}
		_, _ = w.Write([]byte(`{"events":[],"next_after_id":0}`))
	}))
	tb.Cleanup(hub.Close)
	tb.Cleanup(func() { close(stopHub) })
	for i := range count {
		project, err := store.CreateProject(ctx, fmt.Sprintf("spoke-project-%02d", i))
		require.NoError(tb, err)
		hubProjectID := int64(100 + i)
		projectsByHubID[hubProjectID] = project.UID
		// Half the bindings push: each holds one local issue the hub has
		// not accepted, so a refused turn is a refused push.
		push := i%2 == 0
		if push {
			_, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "local work", Author: "worker"})
			require.NoError(tb, err)
		}
		_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
			ProjectID: project.ID, Role: db.FederationRoleSpoke,
			HubURL: hub.URL, HubProjectID: hubProjectID, HubProjectUID: project.UID,
			ReplayHorizonEventID: 1, AllowInsecure: true, Enabled: true, PushEnabled: push, Actor: "worker",
		})
		require.NoError(tb, err)
		fleet.credentials.credentials[project.UID] = config.FederationCredential{
			HubURL: hub.URL, HubProjectID: hubProjectID, Token: "token", AllowInsecure: true,
		}
		fleet.projects = append(fleet.projects, project)
		fleet.refuse.Store(project.UID, true)
	}
	fleet.runner = &Runner{DB: store, Credentials: fleet.credentials, Interval: 30 * time.Second, refusalClock: func() time.Time { return fleet.now }}
	return fleet
}

func TestUnavailableFleetRetryAndRecovery(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mode   int32
		status int
	}{{"500", 1, http.StatusInternalServerError}, {"drop", 2, 0}, {"no response", 3, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			fleet := newSpokeFleet(t, 1)
			project := fleet.projects[0]
			fleet.refuse.Delete(project.UID)
			fleet.failureMode.Store(tc.mode)
			if tc.mode == 3 {
				fleet.runner.Opts = clientpkg.Opts{Timeout: 50 * time.Millisecond} //nolint:kennlint // deadlinetest: the stalled hub must exceed the client timeout.
			}
			retries := newSyncRetries(noJitter)
			fleet.pass(t.Context(), retries)
			status, ok := retries.FederationSyncRetry(project.ID)
			require.True(t, ok)
			require.Equal(t, api.FederationSyncRetry{Reason: syncRetryUnavailable, HTTPStatus: tc.status, Failures: 1, NextAttemptAt: fleet.now.Add(30 * time.Second)}, status)
			before := fleet.requests.Load()
			fleet.now = status.NextAttemptAt.Add(-time.Second)
			fleet.pass(t.Context(), retries)
			require.Equal(t, before, fleet.requests.Load())
			fleet.now = status.NextAttemptAt
			fleet.failureMode.Store(0)
			fleet.pass(t.Context(), retries)
			_, ok = retries.FederationSyncRetry(project.ID)
			require.False(t, ok)
		})
	}
}

func TestPendingClaimRunnerWaitsAfterPushAndCredentialChange(t *testing.T) {
	ctx := t.Context()
	fleet := newSpokeFleet(t, 1)
	project := fleet.projects[0]
	fleet.refuse.Delete(project.UID)
	fleet.missingClaims.Store(true)
	retries := NewSyncRetries()
	fleet.pass(ctx, retries)
	issue, _, err := fleet.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "offline issue", Author: "worker"})
	require.NoError(t, err)
	pending, err := fleet.store.EnqueuePendingClaim(ctx, pendingClaimParams(fleet.store, project.ID, issue.ShortID, "worker"))
	require.NoError(t, err)
	fleet.pass(ctx, retries)
	require.EqualValues(t, 1, fleet.claimRequests.Load())
	fleet.pass(ctx, retries)
	require.EqualValues(t, 1, fleet.claimRequests.Load())
	fleet.pass(ctx, retries)
	require.EqualValues(t, 1, fleet.claimRequests.Load())
	credential := fleet.credentials.credentials[project.UID]
	credential.Token = "replacement"
	require.NoError(t, fleet.credentials.StoreFederationCredential(ctx, project.UID, credential))
	fleet.pass(ctx, retries)
	require.EqualValues(t, 1, fleet.claimRequests.Load())
	require.NoError(t, fleet.store.MarkPendingClaimAttempt(ctx, pending.RequestUID, pendingClaimWaitingPrefix+"missing", time.Now().Add(-16*time.Minute)))
	fleet.pass(ctx, NewSyncRetries())
	require.EqualValues(t, 2, fleet.claimRequests.Load())
}

// pass runs one automatic runner pass at the fleet's current time.
func (f *spokeFleet) pass(ctx context.Context, retries *SyncRetries) {
	_, _, _, _ = f.runner.runOnce(ctx, nil, nil, retries)
}

// simulateHour runs the passes one hour of a runner makes: one per interval
// tick, plus one per wake from a local write every wakeEvery (zero: none).
func (f *spokeFleet) simulateHour(ctx context.Context, retries *SyncRetries, wakeEvery time.Duration) {
	start := f.now
	step := 30 * time.Second
	if wakeEvery > 0 {
		step = min(step, wakeEvery)
	}
	for elapsed := time.Duration(0); elapsed < time.Hour; elapsed += step {
		f.now = start.Add(elapsed)
		if elapsed%(30*time.Second) == 0 || (wakeEvery > 0 && elapsed%wakeEvery == 0) {
			f.pass(ctx, retries)
		}
	}
	f.now = start.Add(time.Hour)
}

// One spoke whose credential the hub refuses for all 50 bound projects. With
// no jitter the refused schedule is 1, 2, 4, 8 and then 15 minutes, so each
// binding is tried at 0, 1, 3, 7, 15, 30 and 45 minutes. Wakes from local
// writes do not bring a refused binding forward.
func TestRefusedSpokeRequestVolumeOverOneHour(t *testing.T) {
	for _, tc := range []struct {
		name      string
		wakeEvery time.Duration
	}{
		{"ticks only", 0},
		{"ticks and a local write every 10s", 10 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fleet := newSpokeFleet(t, 50)
			fleet.simulateHour(t.Context(), newSyncRetries(noJitter), tc.wakeEvery)
			require.Equal(t, int64(50*7), fleet.requests.Load())
			require.Equal(t, int64(25*7), fleet.pushes.Load(), "the push-enabled half is refused on push")
		})
	}
}

func TestRefusedSpokeRetriesAtOnceAfterCredentialChange(t *testing.T) {
	ctx := t.Context()
	fleet := newSpokeFleet(t, 2)
	retries := newSyncRetries(noJitter)
	fleet.pass(ctx, retries)
	require.Equal(t, int64(2), fleet.requests.Load())
	status, ok := retries.FederationSyncRetry(fleet.projects[0].ID)
	require.True(t, ok)
	require.Equal(t, syncRetryRefused, status.Reason)
	require.Equal(t, http.StatusForbidden, status.HTTPStatus)
	require.Equal(t, fleet.now.Add(time.Minute), status.NextAttemptAt)

	fleet.now = fleet.now.Add(30 * time.Second)
	fleet.pass(ctx, retries)
	require.Equal(t, int64(2), fleet.requests.Load(), "both bindings wait")

	// The operator rejoins the first project with a new token that the hub
	// accepts. The next pass tries it at once; the other binding keeps
	// waiting.
	credential := fleet.credentials.credentials[fleet.projects[0].UID]
	credential.Token = "replacement"
	require.NoError(t, fleet.credentials.StoreFederationCredential(ctx, fleet.projects[0].UID, credential))
	fleet.refuse.Delete(fleet.projects[0].UID)
	before := fleet.requests.Load()
	fleet.pass(ctx, retries)
	require.Positive(t, fleet.requests.Load()-before)
	_, ok = retries.FederationSyncRetry(fleet.projects[0].ID)
	require.False(t, ok, "the accepted binding has no retry schedule")
	_, ok = retries.FederationSyncRetry(fleet.projects[1].ID)
	require.True(t, ok)
}

// A wake for one project syncs only that project's binding. The other
// bindings keep their retry schedules, so the next full pass still holds them.
func TestRefusedSpokeKeepsWaitingAfterAnotherProjectsWake(t *testing.T) {
	ctx := t.Context()
	fleet := newSpokeFleet(t, 2)
	retries := newSyncRetries(noJitter)
	fleet.pass(ctx, retries)
	require.Equal(t, int64(2), fleet.requests.Load())

	fleet.now = fleet.now.Add(30 * time.Second)
	_, _, _, _ = fleet.runner.runOnce(ctx, nil, map[int64]bool{fleet.projects[0].ID: true}, retries)
	status, ok := retries.FederationSyncRetry(fleet.projects[1].ID)
	require.True(t, ok, "the binding the wake skipped keeps its schedule")
	require.Equal(t, syncRetryRefused, status.Reason)

	fleet.now = fleet.now.Add(10 * time.Second)
	fleet.pass(ctx, retries)
	require.Equal(t, int64(2), fleet.requests.Load(), "both bindings still wait")
}

func TestRefusedSpokeRetriesAtOnceAfterRebind(t *testing.T) {
	ctx := t.Context()
	fleet := newSpokeFleet(t, 1)
	retries := newSyncRetries(noJitter)
	fleet.pass(ctx, retries)
	require.Equal(t, int64(1), fleet.requests.Load())

	binding, err := fleet.store.FederationBindingByProject(ctx, fleet.projects[0].ID)
	require.NoError(t, err)
	binding.Enabled = false
	_, err = fleet.store.UpsertFederationBinding(ctx, binding)
	require.NoError(t, err)
	fleet.pass(ctx, retries)
	_, ok := retries.FederationSyncRetry(fleet.projects[0].ID)
	require.False(t, ok, "a disabled binding drops its schedule")

	binding.Enabled = true
	_, err = fleet.store.UpsertFederationBinding(ctx, binding)
	require.NoError(t, err)
	fleet.pass(ctx, retries)
	require.Equal(t, int64(2), fleet.requests.Load(), "the re-enabled binding is tried at once")
}

// Disabling and re-enabling a binding between two passes still counts as a
// change: the next pass tries it at once.
func TestRefusedSpokeRetriesAtOnceAfterDisableAndEnableBetweenPasses(t *testing.T) {
	ctx := t.Context()
	fleet := newSpokeFleet(t, 1)
	retries := newSyncRetries(noJitter)
	fleet.pass(ctx, retries)
	require.Equal(t, int64(1), fleet.requests.Load())

	binding, err := fleet.store.FederationBindingByProject(ctx, fleet.projects[0].ID)
	require.NoError(t, err)
	// The store keeps update times to the millisecond, so toggle until the
	// re-enabled binding's update time has moved.
	for enabled := binding; enabled.UpdatedAt.Equal(binding.UpdatedAt); {
		disabled := binding
		disabled.Enabled = false
		_, err = fleet.store.UpsertFederationBinding(ctx, disabled)
		require.NoError(t, err)
		enabled, err = fleet.store.UpsertFederationBinding(ctx, binding)
		require.NoError(t, err)
	}
	fleet.pass(ctx, retries)
	require.Equal(t, int64(2), fleet.requests.Load(), "the re-enabled binding is tried at once")
}

// A turn's schedule belongs to the binding and credential the turn used. A
// change that lands as the turn ends, here from the result hook while the
// turn still holds the project's sync lock, makes the next pass try at once.
func TestRefusedSpokeRetriesAtOnceAfterChangeAtTurnEnd(t *testing.T) {
	ctx := t.Context()
	fleet := newSpokeFleet(t, 1)
	project := fleet.projects[0]
	changed := false
	fleet.runner.OnSpokeResult = func(int64, error) {
		if changed {
			return
		}
		changed = true
		credential := fleet.credentials.credentials[project.UID]
		credential.Token = "replacement"
		fleet.credentials.credentials[project.UID] = credential
		fleet.refuse.Delete(project.UID)
	}
	retries := newSyncRetries(noJitter)
	fleet.pass(ctx, retries)
	require.Equal(t, int64(1), fleet.requests.Load())

	fleet.now = fleet.now.Add(30 * time.Second)
	fleet.pass(ctx, retries)
	require.Greater(t, fleet.requests.Load(), int64(1), "the replacement credential is tried at once")
	_, ok := retries.FederationSyncRetry(project.ID)
	require.False(t, ok)
}

// A token replaced while a request with the old token is in flight is not
// marked refused by that request's answer: the next pass tries it at once.
func TestRefusedSpokeRetriesAtOnceAfterTokenReplacedMidRequest(t *testing.T) {
	ctx := t.Context()
	fleet := newSpokeFleet(t, 1)
	project := fleet.projects[0]
	replaced := false
	fleet.beforeAnswer = func() {
		if replaced {
			return
		}
		replaced = true
		credential := fleet.credentials.credentials[project.UID]
		credential.Token = "replacement"
		require.NoError(t, fleet.credentials.StoreFederationCredential(ctx, project.UID, credential))
	}
	retries := newSyncRetries(noJitter)
	fleet.pass(ctx, retries)
	require.Equal(t, int64(1), fleet.requests.Load())
	fleet.refuse.Delete(project.UID)

	fleet.now = fleet.now.Add(30 * time.Second)
	fleet.pass(ctx, retries)
	require.Greater(t, fleet.requests.Load(), int64(1), "the replacement token is tried at once")
	_, ok := retries.FederationSyncRetry(project.ID)
	require.False(t, ok)
}

func TestUnavailableClaimStopsBatchButPulls(t *testing.T) {
	for _, tc := range []struct {
		name      string
		throttled bool
		requests  int64
	}{
		{"500", false, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			fleet := newSpokeFleet(t, 1)
			project := fleet.projects[0]
			fleet.refuse.Delete(project.UID)
			fleet.throttleClaims.Store(tc.throttled)
			if !tc.throttled {
				fleet.beforeAnswer = func() {
					if fleet.requests.Load() == 1 {
						fleet.failureMode.Store(1)
					} else {
						fleet.failureMode.Store(0)
					}
				}
			}
			for i := range 2 {
				issue, _, err := fleet.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: fmt.Sprintf("claimed %d", i), Author: "worker"})
				require.NoError(t, err)
				_, err = fleet.store.EnqueuePendingClaim(ctx, pendingClaimParams(fleet.store, project.ID, issue.ShortID, "worker"))
				require.NoError(t, err)
			}
			retries := newSyncRetries(noJitter)
			fleet.pass(ctx, retries)
			require.Equal(t, tc.requests, fleet.requests.Load())
			pending, err := fleet.store.ListPendingClaimRequests(ctx, project.ID, 10)
			require.NoError(t, err)
			require.Len(t, pending, 2)
			if tc.throttled {
				retry, ok := retries.FederationSyncRetry(project.ID)
				require.True(t, ok)
				require.Equal(t, syncRetryUnavailable, retry.Reason)
				require.Equal(t, fleet.now.Add(2*time.Minute), retry.NextAttemptAt)
			}
		})
	}
}

// A claim 503 leaves the remaining claims queued while the pull continues.
func TestThrottledClaimLeavesRemainingClaimsQueued(t *testing.T) {
	ctx := t.Context()
	fleet := newSpokeFleet(t, 1)
	project := fleet.projects[0]
	fleet.refuse.Delete(project.UID)
	fleet.throttleClaims.Store(true)
	for i := range 2 {
		issue, _, err := fleet.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: fmt.Sprintf("claimed %d", i), Author: "worker"})
		require.NoError(t, err)
		_, err = fleet.store.EnqueuePendingClaim(ctx, pendingClaimParams(fleet.store, project.ID, issue.ShortID, "worker"))
		require.NoError(t, err)
	}
	retries := newSyncRetries(noJitter)
	fleet.pass(ctx, retries)
	require.EqualValues(t, 1, fleet.claimRequests.Load())
	require.EqualValues(t, 2, fleet.requests.Load(), "the first claim and pull reach the hub")
	_, ok := retries.FederationSyncRetry(project.ID)
	require.False(t, ok)
	pending, err := fleet.store.ListPendingClaimRequests(ctx, project.ID, 10)
	require.NoError(t, err)
	require.Len(t, pending, 2, "both claims stay queued")
}

func TestAcceptedClaim503StillPullsAndPacesRetry(t *testing.T) {
	ctx := t.Context()
	fleet := newSpokeFleet(t, 1)
	project := fleet.projects[0]
	fleet.refuse.Delete(project.UID)
	fleet.throttleClaims.Store(true)
	issue, _, err := fleet.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "claimed", Author: "worker"})
	require.NoError(t, err)
	pending, err := fleet.store.EnqueuePendingClaim(ctx, pendingClaimParams(fleet.store, project.ID, issue.ShortID, "worker"))
	require.NoError(t, err)
	require.NoError(t, fleet.store.MarkPendingClaimAttempt(ctx, pending.RequestUID, pendingClaimAcceptedPrefix, time.Now().Add(-16*time.Minute)))
	require.NoError(t, fleet.store.RecordFederationSyncError(ctx, project.ID, errors.New("earlier sync failure"), time.Now().Add(-time.Hour)))
	retries := newSyncRetries(noJitter)
	fleet.pass(ctx, retries)
	require.EqualValues(t, 1, fleet.claimRequests.Load())
	require.EqualValues(t, 2, fleet.requests.Load(), "claim and independent pull reach the hub")
	require.EqualValues(t, 1, fleet.pushes.Load(), "no event push follows the claim's 503")
	status, err := fleet.store.FederationSyncStatusByProject(ctx, project.ID)
	require.NoError(t, err)
	require.NotNil(t, status.LastPullSuccessAt)
	require.Nil(t, status.LastErrorAt)
	_, ok := retries.FederationSyncRetry(project.ID)
	require.False(t, ok)
	fleet.now = fleet.now.Add(time.Minute)
	fleet.pass(ctx, retries)
	require.EqualValues(t, 4, fleet.requests.Load())
	require.EqualValues(t, 1, fleet.claimRequests.Load(), "a successful pull does not bring the claim forward")
}

func TestClaim503DoesNotHoldIndependentPulls(t *testing.T) {
	for _, accepted := range []bool{false, true} {
		t.Run(fmt.Sprintf("accepted=%t", accepted), func(t *testing.T) {
			ctx := t.Context()
			fleet := newSpokeFleet(t, 1)
			project := fleet.projects[0]
			fleet.refuse.Delete(project.UID)
			fleet.throttleClaims.Store(true)
			issue, _, err := fleet.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "claimed", Author: "worker"})
			require.NoError(t, err)
			pending, err := fleet.store.EnqueuePendingClaim(ctx, pendingClaimParams(fleet.store, project.ID, issue.ShortID, "worker"))
			require.NoError(t, err)
			if accepted {
				require.NoError(t, fleet.store.MarkPendingClaimAttempt(ctx, pending.RequestUID, pendingClaimAcceptedPrefix, time.Now().Add(-16*time.Minute)))
			}
			retries := newSyncRetries(noJitter)
			fleet.pass(ctx, retries)
			require.EqualValues(t, 2, fleet.requests.Load(), "the first turn asks for a claim and pulls")
			status, err := fleet.store.FederationSyncStatusByProject(ctx, project.ID)
			require.NoError(t, err)
			require.Nil(t, status.LastErrorAt)
			fleet.now = fleet.now.Add(30 * time.Second)
			fleet.pass(ctx, retries)
			require.EqualValues(t, 4, fleet.requests.Load(), "the next turn pushes and pulls while the claim waits")
			require.EqualValues(t, 1, fleet.claimRequests.Load())
			status, err = fleet.store.FederationSyncStatusByProject(ctx, project.ID)
			require.NoError(t, err)
			require.NotNil(t, status.LastPullSuccessAt)
		})
	}
}

func TestClaimFailureDoesNotFailSuccessfulPullOrObserver(t *testing.T) {
	for _, code := range []int{http.StatusTooManyRequests, http.StatusInternalServerError} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			ctx := t.Context()
			fleet := newSpokeFleet(t, 1)
			project := fleet.projects[0]
			fleet.refuse.Delete(project.UID)
			fleet.claimStatus = code
			issue, _, err := fleet.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "claimed", Author: "worker"})
			require.NoError(t, err)
			_, err = fleet.store.EnqueuePendingClaim(ctx, pendingClaimParams(fleet.store, project.ID, issue.ShortID, "worker"))
			require.NoError(t, err)
			var observed bool
			var observedErr error
			fleet.runner.OnSpokeResult = func(_ int64, err error) { observed, observedErr = true, err }
			fleet.pass(ctx, newSyncRetries(noJitter))
			require.True(t, observed)
			require.NoError(t, observedErr)
			status, err := fleet.store.FederationSyncStatusByProject(ctx, project.ID)
			require.NoError(t, err)
			require.NotNil(t, status.LastPullSuccessAt)
			require.Nil(t, status.LastErrorAt)
		})
	}
}

func TestClaim503RetryAfterDoesNotHoldPulls(t *testing.T) {
	for _, accepted := range []bool{false, true} {
		t.Run(fmt.Sprintf("accepted=%t", accepted), func(t *testing.T) {
			ctx := t.Context()
			fleet := newSpokeFleet(t, 1)
			project := fleet.projects[0]
			fleet.refuse.Delete(project.UID)
			fleet.claimRetryAfter = "1800"
			fleet.throttleClaims.Store(true)
			issue, _, err := fleet.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "claimed", Author: "worker"})
			require.NoError(t, err)
			pending, err := fleet.store.EnqueuePendingClaim(ctx, pendingClaimParams(fleet.store, project.ID, issue.ShortID, "worker"))
			require.NoError(t, err)
			if accepted {
				require.NoError(t, fleet.store.MarkPendingClaimAttempt(ctx, pending.RequestUID, pendingClaimAcceptedPrefix, time.Now().Add(-16*time.Minute)))
			}
			retries := newSyncRetries(noJitter)
			fleet.pass(ctx, retries)
			queued, err := fleet.store.ListPendingClaimRequests(ctx, project.ID, 0)
			require.NoError(t, err)
			require.Len(t, queued, 1)
			require.NotNil(t, queued[0].LastError)
			message := *queued[0].LastError
			require.NoError(t, fleet.store.MarkPendingClaimAttempt(ctx, pending.RequestUID, message, time.Now().Add(-16*time.Minute)))
			fleet.pass(ctx, newSyncRetries(noJitter))
			require.EqualValues(t, 1, fleet.claimRequests.Load(), "the claim honors its 30-minute Retry-After")
			require.EqualValues(t, 4, fleet.requests.Load(), "the other endpoints remain available")
			require.NoError(t, fleet.store.MarkPendingClaimAttempt(ctx, pending.RequestUID, message, time.Now().Add(-31*time.Minute)))
			fleet.pass(ctx, retries)
			require.EqualValues(t, 2, fleet.claimRequests.Load())
		})
	}
}

func TestClaimAndPull503UseTheirOwnRetryAfter(t *testing.T) {
	ctx := t.Context()
	fleet := newSpokeFleet(t, 1)
	project := fleet.projects[0]
	fleet.refuse.Delete(project.UID)
	fleet.claimRetryAfter = "1800"
	fleet.throttleClaims.Store(true)
	fleet.pullUnavailable = true
	issue, _, err := fleet.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "claimed", Author: "worker"})
	require.NoError(t, err)
	_, err = fleet.store.EnqueuePendingClaim(ctx, pendingClaimParams(fleet.store, project.ID, issue.ShortID, "worker"))
	require.NoError(t, err)
	retries := newSyncRetries(noJitter)
	fleet.pass(ctx, retries)
	retry, ok := retries.FederationSyncRetry(project.ID)
	require.True(t, ok)
	require.Equal(t, syncRetryUnavailable, retry.Reason)
	require.Equal(t, fleet.now.Add(2*time.Minute), retry.NextAttemptAt)
	queued, err := fleet.store.ListPendingClaimRequests(ctx, project.ID, 0)
	require.NoError(t, err)
	require.Len(t, queued, 1)
	require.NotNil(t, queued[0].LastError)
	require.NoError(t, fleet.store.MarkPendingClaimAttempt(ctx, queued[0].RequestUID, *queued[0].LastError, time.Now().Add(-16*time.Minute)))
	fleet.now = fleet.now.Add(3 * time.Minute)
	fleet.pullUnavailable = false
	fleet.pass(ctx, retries)
	require.EqualValues(t, 1, fleet.claimRequests.Load(), "the claim still honors its 30-minute wait")
	status, err := fleet.store.FederationSyncStatusByProject(ctx, project.ID)
	require.NoError(t, err)
	require.NotNil(t, status.LastPullSuccessAt)
}

func TestAcceptedClaim503KeepsPullFailure(t *testing.T) {
	ctx := t.Context()
	fleet := newSpokeFleet(t, 1)
	project := fleet.projects[0]
	fleet.throttleClaims.Store(true)
	issue, _, err := fleet.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "claimed", Author: "worker"})
	require.NoError(t, err)
	pending, err := fleet.store.EnqueuePendingClaim(ctx, pendingClaimParams(fleet.store, project.ID, issue.ShortID, "worker"))
	require.NoError(t, err)
	require.NoError(t, fleet.store.MarkPendingClaimAttempt(ctx, pending.RequestUID, pendingClaimAcceptedPrefix, time.Now().Add(-16*time.Minute)))
	retries := newSyncRetries(noJitter)
	var observed error
	fleet.runner.OnSpokeResult = func(_ int64, err error) { observed = err }
	_, _, _, err = fleet.runner.runOnce(ctx, nil, nil, retries)
	require.Error(t, err)
	require.ErrorContains(t, err, "503")
	require.ErrorContains(t, err, "403")
	require.ErrorContains(t, observed, "403")
	require.NotContains(t, observed.Error(), "503")
	status, err := fleet.store.FederationSyncStatusByProject(ctx, project.ID)
	require.NoError(t, err)
	require.Nil(t, status.LastPullSuccessAt)
	require.NotNil(t, status.LastError)
	require.Contains(t, *status.LastError, "403")
	retry, ok := retries.FederationSyncRetry(project.ID)
	require.True(t, ok)
	require.Equal(t, syncRetryRefused, retry.Reason)
	require.Equal(t, fleet.now.Add(time.Minute), retry.NextAttemptAt)
}

// failingClaimAttemptStore cannot record a pending claim attempt.
type failingClaimAttemptStore struct{ *sqlitestore.Store }

func (failingClaimAttemptStore) MarkPendingClaimAttempt(context.Context, string, string, time.Time) error {
	return errors.New("disk full")
}

// A throttled claim still ends the claim loop when the spoke cannot record
// the attempt, and the error keeps both the hub's answer and the local
// failure.
func TestThrottledClaimSurvivesAFailedAttemptWrite(t *testing.T) {
	ctx := t.Context()
	fleet := newSpokeFleet(t, 1)
	project := fleet.projects[0]
	fleet.refuse.Delete(project.UID)
	fleet.throttleClaims.Store(true)
	for i := range 2 {
		issue, _, err := fleet.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: fmt.Sprintf("claimed %d", i), Author: "worker"})
		require.NoError(t, err)
		_, err = fleet.store.EnqueuePendingClaim(ctx, pendingClaimParams(fleet.store, project.ID, issue.ShortID, "worker"))
		require.NoError(t, err)
	}
	binding, err := fleet.store.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	err = retryPendingClaimsOnceWithFence(ctx, failingClaimAttemptStore{fleet.store}, binding, fleet.credentials.credentials[project.UID], fleet.runner.clientOpts(), nil, false)
	require.Equal(t, int64(1), fleet.requests.Load(), "only the first claim reaches the hub")
	require.True(t, hubAskedToWait(err), "the hub's 503 survives: %v", err)
	require.ErrorContains(t, err, "disk full")
	_, _, retryAfter := classifySyncRetry(err)
	require.Equal(t, 2*time.Minute, retryAfter)
}

type failingClaimRejectionStore struct{ *sqlitestore.Store }

func (failingClaimRejectionStore) RejectPendingClaim(context.Context, string, string, time.Time) error {
	return errors.New("claim rejection write failed")
}

func TestClaim503DoesNotHideAnotherClaimWriteFailure(t *testing.T) {
	ctx := t.Context()
	fleet := newSpokeFleet(t, 1)
	project := fleet.projects[0]
	fleet.refuse.Delete(project.UID)
	first, _, err := fleet.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "old claim", Author: "worker"})
	require.NoError(t, err)
	fleet.pass(ctx, newSyncRetries(noJitter))
	second, _, err := fleet.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "other claim", Author: "worker"})
	require.NoError(t, err)
	params := pendingClaimParams(fleet.store, project.ID, first.ShortID, "worker")
	params.Now = time.Now().Add(-8 * 24 * time.Hour)
	_, err = fleet.store.EnqueuePendingClaim(ctx, params)
	require.NoError(t, err)
	_, err = fleet.store.EnqueuePendingClaim(ctx, pendingClaimParams(fleet.store, project.ID, second.ShortID, "worker"))
	require.NoError(t, err)
	fleet.missingClaimUID = first.UID
	fleet.throttleClaims.Store(true)
	fleet.runner.DB = failingClaimRejectionStore{fleet.store}
	var observed error
	fleet.runner.OnSpokeResult = func(_ int64, err error) { observed = err }
	fleet.pass(ctx, newSyncRetries(noJitter))
	require.ErrorContains(t, observed, "claim rejection write failed")
	status, err := fleet.store.FederationSyncStatusByProject(ctx, project.ID)
	require.NoError(t, err)
	require.NotNil(t, status.LastError)
	require.Contains(t, *status.LastError, "claim rejection write failed")
}

func TestClaim503AttemptWriteFailureKeepsBindingRetry(t *testing.T) {
	ctx := t.Context()
	fleet := newSpokeFleet(t, 1)
	project := fleet.projects[0]
	fleet.refuse.Delete(project.UID)
	fleet.throttleClaims.Store(true)
	issue, _, err := fleet.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "claimed", Author: "worker"})
	require.NoError(t, err)
	_, err = fleet.store.EnqueuePendingClaim(ctx, pendingClaimParams(fleet.store, project.ID, issue.ShortID, "worker"))
	require.NoError(t, err)
	fleet.runner.DB = failingClaimAttemptStore{fleet.store}
	retries := newSyncRetries(noJitter)
	fleet.pass(ctx, retries)
	retry, ok := retries.FederationSyncRetry(project.ID)
	require.True(t, ok)
	require.Equal(t, fleet.now.Add(2*time.Minute), retry.NextAttemptAt)
	fleet.now = fleet.now.Add(30 * time.Second)
	fleet.pass(ctx, retries)
	require.EqualValues(t, 1, fleet.claimRequests.Load())
}

// failingCredentialStore cannot read any credential.
type failingCredentialStore struct{ *mapCredentialStore }

func (failingCredentialStore) FederationCredential(context.Context, string) (config.FederationCredential, bool, error) {
	return config.FederationCredential{}, false, errors.New("credential store unavailable")
}

// The relay cross-project-links deadline does not depend on the credential,
// so a failed credential read does not let the runner contact the relay early.
func TestRelayRetryHoldsWhenCredentialReadFails(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	runner := &Runner{refusalClock: func() time.Time { return now }}
	retries := newSyncRetries(noJitter)
	retries.record(1, [32]byte{}, &HubStatusError{StatusCode: http.StatusConflict, relayCrossProjectLinks: true}, 30*time.Second, now)
	spoke := activeSpokeBinding{binding: db.FederationBinding{ProjectID: 1}}
	require.True(t, runner.retryBlocked(t.Context(), retries, spoke, failingCredentialStore{&mapCredentialStore{}}))
}

// A runner that stops, such as a PostgreSQL leader that loses its lease, stops
// reporting schedules.
func TestRunnerReportsSchedulesOnlyWhileRunning(t *testing.T) {
	fleet := newSpokeFleet(t, 1)
	project := fleet.projects[0]
	retries := newSyncRetries(noJitter)
	fleet.runner.Retries = retries
	// The runner reports a pass's errors after it records the schedules.
	passed := make(chan struct{}, 1)
	fleet.runner.OnError = func(error) {
		select {
		case passed <- struct{}{}:
		default:
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- fleet.runner.run(ctx, nil) }()
	<-passed
	_, ok := retries.FederationSyncRetry(project.ID)
	require.True(t, ok, "the refused binding waits")
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	_, ok = retries.FederationSyncRetry(project.ID)
	require.False(t, ok, "a stopped runner reports no schedule")
}

// When a hub answers 429 or 503 on one binding's pull, the runner stops
// pulling the remaining bindings on that hub until the hub cooldown expires,
// while bindings on another hub still sync normally and scoped ingest 429s do
// not pause unrelated pulls.
func TestThrottledHubSkipsRemainingBindingsOnSameHub(t *testing.T) {
	ctx := t.Context()
	fleet := newSpokeFleet(t, 10)
	for _, project := range fleet.projects {
		fleet.refuse.Delete(project.UID)
	}
	// Replace the fleet's hub URL with a throttled hub for the first 9 idle
	// pull bindings and a healthy second hub for the 10th project.
	var busyHits, healthyHits atomic.Int64
	busyHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		busyHits.Add(1)
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(busyHub.Close)
	healthyHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		healthyHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			var push api.FederationIngestEventsRequestBody
			if err := json.UnmarshalRead(r.Body, &push); err != nil || len(push.Events) == 0 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_ = json.MarshalWrite(w, api.FederationIngestEventsBody{
				Accepted: len(push.Events), PushCursorEventID: push.Events[len(push.Events)-1].EventID,
			})
			return
		}
		_, _ = w.Write([]byte(`{"events":[],"next_after_id":0}`))
	}))
	t.Cleanup(healthyHub.Close)
	for i, project := range fleet.projects {
		targetURL := busyHub.URL
		if i == len(fleet.projects)-1 {
			targetURL = healthyHub.URL
		}
		binding, err := fleet.store.FederationBindingByProject(ctx, project.ID)
		require.NoError(t, err)
		binding.HubURL = targetURL
		binding.PushEnabled = false
		_, err = fleet.store.UpsertFederationBinding(ctx, binding)
		require.NoError(t, err)
		cred := fleet.credentials.credentials[project.UID]
		cred.HubURL = targetURL
		require.NoError(t, fleet.credentials.StoreFederationCredential(ctx, project.UID, cred))
	}

	retries := newSyncRetries(func(limit time.Duration) time.Duration { return limit / 2 })
	fleet.pass(ctx, retries)
	require.Equal(t, int64(1), busyHits.Load(), "a 429 on one pull must stop the remaining pulls on the same hub")
	require.Positive(t, healthyHits.Load(), "a throttled hub must not block bindings on another hub")

	// Inside the Retry-After + jitter window, a second pass sends zero requests to the busy hub.
	fleet.now = fleet.now.Add(65 * time.Second)
	fleet.pass(ctx, retries)
	require.Equal(t, int64(1), busyHits.Load(), "jittered hub cooldown must hold past the base Retry-After")

	// Past Retry-After + jitter (60s + 7.5s = 67.5s), the runner probes the hub again.
	fleet.now = fleet.now.Add(10 * time.Second)
	fleet.pass(ctx, retries)
	require.Equal(t, int64(2), busyHits.Load(), "the hub should be probed once after its cooldown expires")
}

// A per-credential ingest 429 backs off only that binding without pausing
// pulls or pushes for other projects on the same hub, and a pull 429 does not
// block pushes on the same hub.
func TestScopedIngestThrottleDoesNotPauseOtherBindingsOnSameHub(t *testing.T) {
	ctx := t.Context()
	fleet := newSpokeFleet(t, 3)
	for _, project := range fleet.projects {
		fleet.refuse.Delete(project.UID)
	}
	var throttledIngestProject atomic.Int64
	var throttledPullProject atomic.Int64
	var pulls, pushes, project2Pushes atomic.Int64
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var hubProjectID int64
		_, _ = fmt.Sscanf(r.URL.Path, "/api/v1/projects/%d/", &hubProjectID)
		if r.Method == http.MethodPost {
			pushes.Add(1)
			if hubProjectID == 102 {
				project2Pushes.Add(1)
			}
			if hubProjectID == throttledIngestProject.Load() {
				w.Header().Set("Retry-After", "60")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			var push api.FederationIngestEventsRequestBody
			require.NoError(t, json.UnmarshalRead(r.Body, &push))
			w.Header().Set("Content-Type", "application/json")
			_ = json.MarshalWrite(w, api.FederationIngestEventsBody{
				Accepted: len(push.Events), PushCursorEventID: push.Events[len(push.Events)-1].EventID,
			})
			return
		}
		pulls.Add(1)
		if hubProjectID == throttledPullProject.Load() {
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"events":[],"next_after_id":0}`))
	}))
	t.Cleanup(hub.Close)
	for _, project := range fleet.projects {
		b, err := fleet.store.FederationBindingByProject(ctx, project.ID)
		require.NoError(t, err)
		b.HubURL = hub.URL
		_, err = fleet.store.UpsertFederationBinding(ctx, b)
		require.NoError(t, err)
		c := fleet.credentials.credentials[project.UID]
		c.HubURL = hub.URL
		require.NoError(t, fleet.credentials.StoreFederationCredential(ctx, project.UID, c))
	}

	// Project 0 (hubProjectID 100) has a local issue and PushEnabled=true;
	// throttling its ingest must not block pulls or pushes for projects 1 and 2.
	throttledIngestProject.Store(100)
	retries := newSyncRetries(noJitter)
	fleet.pass(ctx, retries)
	require.False(t, retries.hubBlocked(hub.URL, fleet.now.Add(time.Second)), "ingest 429 must not trigger a hub-wide pull cooldown")
	require.Equal(t, int64(2), pulls.Load(), "projects 1 and 2 must still pull")
	require.Equal(t, int64(2), pushes.Load(), "project 2 must still push")

	// Now throttle project 1's pull (hubProjectID 101) and create a new local
	// issue on project 2 (PushEnabled=true): project 2's push must still run
	// even though pulls on the hub are cooled down.
	throttledIngestProject.Store(0)
	throttledPullProject.Store(101)
	_, _, err := fleet.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: fleet.projects[2].ID, Title: "push during pull cooldown", Author: "worker"})
	require.NoError(t, err)
	pullsBefore, project2PushesBefore := pulls.Load(), project2Pushes.Load()
	fleet.now = fleet.now.Add(2 * time.Minute)
	fleet.pass(ctx, retries)
	require.True(t, retries.hubBlocked(hub.URL, fleet.now.Add(time.Second)), "pull 429 must trigger hub pull cooldown")
	require.Equal(t, int64(2), pulls.Load()-pullsBefore, "project 0 and 1 pulled; project 2 pull must be skipped by hub cooldown")
	require.Equal(t, int64(1), project2Pushes.Load()-project2PushesBefore, "project 2 push must still succeed during pull cooldown")
}

// A turn that skips HTTP polling because a held poll already covers the binding
// does not clear a hub cooldown, and a binding rebound mid-pass records a 429
// against its reloaded hub URL rather than the stale listing snapshot.
func TestThrottledHubSkippedPullAndMidPassRebind(t *testing.T) {
	t.Run("skipped pull does not clear hub cooldown", func(t *testing.T) {
		ctx := t.Context()
		fleet := newSpokeFleet(t, 2)
		for _, project := range fleet.projects {
			fleet.refuse.Delete(project.UID)
		}
		// Make project 1 pull-only so a quiet held poll makes its turn perform zero HTTP requests.
		binding1, err := fleet.store.FederationBindingByProject(ctx, fleet.projects[1].ID)
		require.NoError(t, err)
		binding1.PushEnabled = false
		_, err = fleet.store.UpsertFederationBinding(ctx, binding1)
		require.NoError(t, err)

		retries := newSyncRetries(noJitter)
		retries.recordHubUnavailable(binding1.HubURL, 0, time.Minute, 30*time.Second, fleet.now)

		// Attach a long-poll entry marking project 1 quiet well past the cooldown.
		polls := &hubLongPolls{
			ctx:      ctx,
			interval: 30 * time.Second,
			now:      func() time.Time { return fleet.now },
			polls:    map[int64]*hubLongPoll{},
		}
		cred1 := fleet.credentials.credentials[fleet.projects[1].UID]
		client1, err := NewClient(ctx, cred1.HubURL, cred1.Token, clientOptsForCredential(fleet.runner.clientOpts(), cred1))
		require.NoError(t, err)
		polls.polls[fleet.projects[1].ID] = &hubLongPoll{
			held:        -1,
			quietCursor: 0,
			quietTarget: client1.heldPollTarget(binding1.HubProjectID),
			quietUntil:  fleet.now.Add(10 * time.Minute),
		}
		fleet.runner.longPolls = polls

		// Advance past cooldown and run only project 1: it makes 0 hub requests,
		// so it must NOT clear the hub cooldown (a subsequent probe check still sees it).
		fleet.now = fleet.now.Add(time.Minute)
		_, _, _, err = fleet.runner.runOnce(ctx, nil, map[int64]bool{fleet.projects[1].ID: true}, retries)
		require.NoError(t, err)
		require.Zero(t, fleet.requests.Load(), "quiet held project should make no HTTP request")
		release, allowed, _, probeAfterSkip := retries.acquireHubProbe(binding1.HubURL, fleet.now, time.Minute)
		require.True(t, allowed)
		require.NotZero(t, probeAfterSkip.version, "a skipped pull with no hub response must not clear hub cooldown")
		release()
	})

	t.Run("throttled follow-up reset read pauses subsequent pulls and skips success telemetry", func(t *testing.T) {
		ctx := t.Context()
		fleet := newSpokeFleet(t, 3)
		for _, project := range fleet.projects {
			fleet.refuse.Delete(project.UID)
		}
		var pollHits, metaHits atomic.Int64
		hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/federation/metadata") {
				metaHits.Add(1)
				w.Header().Set("Retry-After", "60")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			pollHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"events":[],"next_after_id":0,"reset_required":true}`))
		}))
		t.Cleanup(hub.Close)
		for _, project := range fleet.projects {
			b, err := fleet.store.FederationBindingByProject(ctx, project.ID)
			require.NoError(t, err)
			b.HubURL = hub.URL
			b.PushEnabled = false
			_, err = fleet.store.UpsertFederationBinding(ctx, b)
			require.NoError(t, err)
			c := fleet.credentials.credentials[project.UID]
			c.HubURL = hub.URL
			require.NoError(t, fleet.credentials.StoreFederationCredential(ctx, project.UID, c))
		}

		var okResults, errResults atomic.Int64
		fleet.runner.OnSpokeResult = func(_ int64, err error) {
			if err == nil {
				okResults.Add(1)
			} else {
				errResults.Add(1)
			}
		}
		retries := newSyncRetries(noJitter)
		fleet.pass(ctx, retries)
		require.Equal(t, int64(1), pollHits.Load(), "only the first project should poll before its reset read trips the hub cooldown")
		require.Equal(t, int64(1), metaHits.Load(), "follow-up metadata read hit 429")
		require.True(t, retries.hubBlocked(hub.URL, fleet.now.Add(10*time.Second)), "throttled reset read must trigger hub cooldown")
		require.Equal(t, int64(1), errResults.Load())
		require.Zero(t, okResults.Load(), "pulls skipped by hub cooldown must not report success telemetry")
	})

	t.Run("503 signature_invalid backs off only the failing enrollment", func(t *testing.T) {
		ctx := t.Context()
		fleet := newSpokeFleet(t, 3)
		for _, project := range fleet.projects {
			fleet.refuse.Delete(project.UID)
		}
		var polls atomic.Int64
		hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			polls.Add(1)
			var hubProjectID int64
			_, _ = fmt.Sscanf(r.URL.Path, "/api/v1/projects/%d/", &hubProjectID)
			w.Header().Set("Content-Type", "application/json")
			if hubProjectID == 100 {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":{"code":"signature_invalid","message":"federation signature rejected"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"events":[],"next_after_id":0}`))
		}))
		t.Cleanup(hub.Close)
		for _, project := range fleet.projects {
			b, err := fleet.store.FederationBindingByProject(ctx, project.ID)
			require.NoError(t, err)
			b.HubURL = hub.URL
			b.PushEnabled = false
			_, err = fleet.store.UpsertFederationBinding(ctx, b)
			require.NoError(t, err)
			c := fleet.credentials.credentials[project.UID]
			c.HubURL = hub.URL
			require.NoError(t, fleet.credentials.StoreFederationCredential(ctx, project.UID, c))
		}

		retries := newSyncRetries(noJitter)
		fleet.pass(ctx, retries)
		require.Equal(t, int64(3), polls.Load(), "healthy sibling projects must still pull after 503 signature_invalid")
		require.False(t, retries.hubBlocked(hub.URL, fleet.now.Add(time.Second)), "503 signature_invalid must not trigger hub-wide cooldown")
		_, failingBackedOff := retries.FederationSyncRetry(fleet.projects[0].ID)
		require.True(t, failingBackedOff, "the misconfigured enrollment must still back off per binding")
	})

	t.Run("rebind mid-pass records cooldown against reloaded hub URL", func(t *testing.T) {
		ctx := t.Context()
		fleet := newSpokeFleet(t, 2)
		for _, project := range fleet.projects {
			fleet.refuse.Delete(project.UID)
		}
		var busyHits atomic.Int64
		busyHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			busyHits.Add(1)
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
		}))
		t.Cleanup(busyHub.Close)

		binding0, err := fleet.store.FederationBindingByProject(ctx, fleet.projects[0].ID)
		require.NoError(t, err)
		origHubURL := binding0.HubURL

		// When project 0 finishes its turn on origHubURL, rebind project 1 to busyHub
		// before runOnce reaches project 1 in the same pass.
		rebound := false
		fleet.runner.OnSpokeResult = func(projectID int64, _ error) {
			if rebound || projectID != fleet.projects[0].ID {
				return
			}
			rebound = true
			b1, err := fleet.store.FederationBindingByProject(ctx, fleet.projects[1].ID)
			require.NoError(t, err)
			b1.HubURL = busyHub.URL
			b1.PushEnabled = false
			_, err = fleet.store.UpsertFederationBinding(ctx, b1)
			require.NoError(t, err)
			c1 := fleet.credentials.credentials[fleet.projects[1].UID]
			c1.HubURL = busyHub.URL
			require.NoError(t, fleet.credentials.StoreFederationCredential(ctx, fleet.projects[1].UID, c1))
		}

		retries := newSyncRetries(noJitter)
		fleet.pass(ctx, retries)
		require.Equal(t, int64(1), busyHits.Load(), "project 1 should contact its rebound hub")
		require.True(t, retries.hubBlocked(busyHub.URL, fleet.now.Add(10*time.Second)), "429 must cool down the reloaded hub URL")
		require.False(t, retries.hubBlocked(origHubURL, fleet.now.Add(10*time.Second)), "stale hub URL from pass start must remain unblocked")
	})
}

// BenchmarkRunnerPass times one automatic runner pass over 50 bound projects.
// In "refused" the hub refuses every credential and the pass runs while each
// binding is already waiting on its schedule; "accepted" is the ordinary pass
// with empty polls.
func BenchmarkRunnerPass(b *testing.B) {
	for _, refused := range []bool{true, false} {
		name := "accepted"
		if refused {
			name = "refused"
		}
		b.Run(name, func(b *testing.B) {
			ctx := b.Context()
			fleet := newSpokeFleet(b, 50)
			if !refused {
				for _, project := range fleet.projects {
					fleet.refuse.Delete(project.UID)
				}
			}
			retries := newSyncRetries(noJitter)
			fleet.pass(ctx, retries)
			start := fleet.requests.Load()
			b.ResetTimer()
			for b.Loop() {
				fleet.pass(ctx, retries)
			}
			b.ReportMetric(float64(fleet.requests.Load()-start)/float64(b.N), "requests/op")
		})
	}
}
