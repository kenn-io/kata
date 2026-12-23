package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testfix"
)

func TestWithRequestBudgetLogsWhenHandlerExceedsClientBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		cfg := ServerConfig{
			Logger: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})),
		}
		handler := withRequestBudget(cfg, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			setRequestProgress(r.Context(), "claimIssue", "hub_claim",
				"waiting on hub hub.example to confirm timed claim for project spoke-project",
				"spoke-project", "hub.example")
			timer := time.NewTimer(2500 * time.Millisecond)
			defer timer.Stop()
			<-timer.C
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/projects/1/issues/abc4/actions/claim", nil)
		req.Header.Set(api.RequestTimeoutHeader, "2000")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		output := logs.String()
		assert.Contains(t, output, "request exceeded client budget")
		assert.Contains(t, output, "handler=claimIssue")
		assert.Contains(t, output, "leg=hub_claim")
		assert.Contains(t, output, "project=spoke-project")
		assert.Contains(t, output, "hub=hub.example")
		assert.Contains(t, output, "client_budget=2s")
	})
}

func TestForwardClaimBudgetAccountsForElapsedHandlerTimeAndDefaults(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := ServerConfig{}

		// Without header or deadline, non-CLI callers keep the 15s combined ceiling.
		var noHeaderBudget time.Duration
		handler := withRequestBudget(cfg, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			noHeaderBudget = forwardClaimBudget(r.Context())
			w.WriteHeader(http.StatusOK)
		}))
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/projects/1/issues/abc4/actions/claim", nil)
		handler.ServeHTTP(httptest.NewRecorder(), req)
		assert.Equal(t, 15*time.Second, noHeaderBudget)

		// With a 5s client timeout header, 1.5s spent before forwarding leaves 2.5s
		// (5s client - 1s headroom - 1.5s elapsed).
		var afterElapsedBudget time.Duration
		handler = withRequestBudget(cfg, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			timer := time.NewTimer(1500 * time.Millisecond)
			defer timer.Stop()
			<-timer.C
			afterElapsedBudget = forwardClaimBudget(r.Context())
			w.WriteHeader(http.StatusOK)
		}))
		req = httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/projects/1/issues/abc4/actions/claim", nil)
		req.Header.Set(api.RequestTimeoutHeader, "5000")
		handler.ServeHTTP(httptest.NewRecorder(), req)
		assert.Equal(t, 2500*time.Millisecond, afterElapsedBudget)

		// With a shorter context deadline and no header, respect the deadline headroom.
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		assert.Equal(t, 1600*time.Millisecond, forwardClaimBudget(ctx))
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

func TestClaim_TimedAssignmentSingleBudgetSharedAcrossPushAndHubClaim(t *testing.T) {
	ctx := t.Context()
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	store, err := testfix.OpenSQLite(ctx, filepath.Join(home, "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	project, err := store.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	const hubURL = "https://hub.example"
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               hubURL,
		HubProjectID:         99,
		HubProjectUID:        project.UID,
		ReplayHorizonEventID: 1,
		Actor:                "tester",
		Enabled:              true,
		PushEnabled:          true,
	})
	require.NoError(t, err)
	require.NoError(t, config.WriteFederationCredential(project.UID, config.FederationCredential{
		HubURL:       hubURL,
		HubProjectID: 99,
		Token:        "test-claim-token",
		Capabilities: "claim,push",
	}))
	issue, createdEvt, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "Shared deadline task", Author: "tester",
	})
	require.NoError(t, err)

	var claimCalls atomic.Int32
	var forwardedBudgetMS atomic.Int64
	var pushBudget time.Duration
	var claimRemainingAtStart time.Duration

	prevTransport := claimHubTransportForTest
	claimHubTransportForTest = func(baseURL string) http.RoundTripper {
		if baseURL != hubURL {
			return nil
		}
		return roundTripFunc(func(req *http.Request) (*http.Response, error) {
			claimCalls.Add(1)
			if rawMS := req.Header.Get(api.RequestTimeoutHeader); rawMS != "" {
				if parsed, parseErr := strconv.ParseInt(rawMS, 10, 64); parseErr == nil {
					forwardedBudgetMS.Store(parsed)
				}
			}
			if dl, ok := req.Context().Deadline(); ok {
				claimRemainingAtStart = time.Until(dl)
			}
			if trace := httptrace.ContextClientTrace(req.Context()); trace != nil && trace.WroteHeaders != nil {
				trace.WroteHeaders()
			}
			<-req.Context().Done()
			return nil, req.Context().Err()
		})
	}
	t.Cleanup(func() { claimHubTransportForTest = prevTransport })

	cfg := ServerConfig{
		DB: store,
		FederationPushPending: func(pushCtx context.Context, _ db.FederationBinding, _ config.FederationCredential) error {
			if dl, ok := pushCtx.Deadline(); ok {
				pushBudget = time.Until(dl)
			}
			// Consume 2.5s of the 4s single budget (5s client budget minus 1s
			// headroom) in virtual time, then mark the event pushed so
			// forwardTimedAssignmentClaim proceeds to hub_claim.
			timer := time.NewTimer(2500 * time.Millisecond)
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-pushCtx.Done():
				return pushCtx.Err()
			}
			return store.AdvanceFederationPushCursor(pushCtx, project.ID, createdEvt.ID)
		},
	}
	spoke := NewServer(cfg)
	t.Cleanup(func() { _ = spoke.Close() })

	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		reqCtx := context.WithValue(t.Context(), http.LocalAddrContextKey, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 7777})
		path := fmt.Sprintf("/api/v1/projects/%d/issues/%s/actions/claim", project.ID, issue.ShortID)
		req := httptest.NewRequestWithContext(reqCtx, http.MethodPost, path, strings.NewReader(`{"actor":"tester","if_unowned":true,"ttl_seconds":7200}`))
		req.RemoteAddr = "127.0.0.1:1234"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(api.RequestTimeoutHeader, "5000")
		rec := httptest.NewRecorder()
		spoke.Handler().ServeHTTP(rec, req)
		elapsed := time.Since(start)

		// Push consumed 2.5s and hub_claim stalled for the remaining 1.5s,
		// returning 504 claim_pending at exact virtual 4s (not 2.5s + 4s = 6.5s).
		require.Equal(t, 4*time.Second, pushBudget)
		require.EqualValues(t, 1, claimCalls.Load())
		require.Equal(t, 1500*time.Millisecond, claimRemainingAtStart)
		require.Equal(t, int64(1500), forwardedBudgetMS.Load())
		require.Equal(t, 4*time.Second, elapsed, "push_pending and hub_claim must share one 4s deadline inside the 5s client budget")
		require.Equal(t, http.StatusGatewayTimeout, rec.Code, rec.Body.String())

		var env api.ErrorEnvelope
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env))
		assert.Equal(t, api.CodeClaimPending, env.Error.Code)
		assert.Equal(t, "hub_claim", env.Error.Data["leg"])
		assert.Equal(t, true, env.Error.Data["sent"])
		assert.Equal(t, true, env.Error.Data["pending"])
	})
}

func TestForwardedClaimTrackerCompletedAttemptCannotBeResurrected(t *testing.T) {
	tracker := newForwardedClaimTracker()
	now := time.Now().UTC()
	key := claimAttemptKey{issueUID: "01ARZ3NDEKTSV4RRFFQ69G5FAV", actor: "tester"}
	const hub = "https://hub.example"

	attempt1 := tracker.attemptFor(key, hub, now)
	tracker.recordPending(key, attempt1, hub, time.Hour, now)
	require.Equal(t, attempt1, tracker.attemptFor(key, hub, now))

	// Retry 2 delivers and completes attempt1; Retry 1 finishes late and tries
	// to restore attempt1 as pending. It must be ignored so a fresh claim gets
	// a new attempt ID.
	tracker.completeAttempt(key, attempt1, time.Hour, now)
	tracker.recordPending(key, attempt1, hub, time.Hour, now)
	attempt2 := tracker.attemptFor(key, hub, now)
	require.NotEqual(t, attempt1, attempt2)
}

func TestForwardedClaimTrackerUnpublishedPreservesMoreThanCapEventsPerIssue(t *testing.T) {
	tracker := newForwardedClaimTracker()
	tracker.maxEntries = 4
	const issueUID = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	const count = 10

	pending := tracker.takeUnpublishedIssue(issueUID)
	for i := range count {
		pending[fmt.Sprintf("evt-%04d", i)] = struct{}{}
	}
	tracker.setUnpublishedIssue(issueUID, pending)

	recovered := tracker.takeUnpublishedIssue(issueUID)
	require.Len(t, recovered, count, "all unpublished event UIDs for one issue must survive recovery without per-event eviction")
	require.Empty(t, tracker.takeUnpublishedIssue(issueUID), "taking unpublished issue state must hand ownership to one caller")
}

func TestForwardedClaimTrackerLockSerializesAndRespectsContext(t *testing.T) {
	tracker := newForwardedClaimTracker()
	key := committedClaimKey{issueUID: "01ARZ3NDEKTSV4RRFFQ69G5FAV", actor: "tester"}
	for range 2 {
		synctest.Test(t, func(t *testing.T) {
			unlock1, err := tracker.lockClaim(t.Context(), key)
			require.NoError(t, err)

			waiterCtx, cancelWaiter := context.WithCancel(t.Context())
			waiterErr := make(chan error, 1)
			go func() {
				_, err := tracker.lockClaim(waiterCtx, key)
				waiterErr <- err
			}()
			synctest.Wait()

			cancelWaiter()
			require.ErrorIs(t, <-waiterErr, context.Canceled)

			acquired2 := make(chan func(), 1)
			go func() {
				unlock2, err := tracker.lockClaim(t.Context(), key)
				require.NoError(t, err)
				acquired2 <- unlock2
			}()
			synctest.Wait()

			unlock1()
			unlock2 := <-acquired2
			unlock2()
		})
	}
}

type slowAuthTokenStore struct {
	db.Storage
	delay time.Duration
}

func (s *slowAuthTokenStore) ResolveAPIToken(ctx context.Context, plaintext string) (db.APIToken, error) {
	timer := time.NewTimer(s.delay)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
		return db.APIToken{}, ctx.Err()
	}
	return s.Storage.ResolveAPIToken(ctx, plaintext)
}

func TestRequestBudgetAccountsForTimeSpentInAuthMiddleware(t *testing.T) {
	ctx := t.Context()
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	baseStore, err := testfix.OpenSQLite(ctx, filepath.Join(home, "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = baseStore.Close() })

	project, err := baseStore.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	const hubURL = "https://hub.example"
	_, err = baseStore.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               hubURL,
		HubProjectID:         99,
		HubProjectUID:        project.UID,
		ReplayHorizonEventID: 1,
		Actor:                "tester",
		Enabled:              true,
		PushEnabled:          true,
	})
	require.NoError(t, err)
	require.NoError(t, config.WriteFederationCredential(project.UID, config.FederationCredential{
		HubURL:       hubURL,
		HubProjectID: 99,
		Token:        "test-claim-token",
		Capabilities: "claim,push",
	}))
	//nolint:gosec // G101: synthetic fixture credential for isolated auth-delay test.
	_, _, err = baseStore.CreateAPIToken(ctx, db.CreateAPITokenParams{
		PlaintextToken: "slow-auth-test-token",
		Actor:          "tester",
		AdminActor:     "operator",
	})
	require.NoError(t, err)
	issue, _, err := baseStore.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "Slow auth claim task", Author: "tester",
	})
	require.NoError(t, err)

	var observedPushBudget time.Duration
	store := &slowAuthTokenStore{Storage: baseStore, delay: 2 * time.Second}
	spoke := NewServer(ServerConfig{
		DB: store,
		Auth: config.AuthConfig{
			Token:                "admin-fallback-token",
			RequireTokenIdentity: true,
		},
		FederationPushPending: func(pushCtx context.Context, _ db.FederationBinding, _ config.FederationCredential) error {
			if dl, ok := pushCtx.Deadline(); ok {
				observedPushBudget = time.Until(dl)
			}
			<-pushCtx.Done()
			return pushCtx.Err()
		},
	})
	t.Cleanup(func() { _ = spoke.Close() })

	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		reqCtx := context.WithValue(t.Context(), http.LocalAddrContextKey, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 7777})
		path := fmt.Sprintf("/api/v1/projects/%d/issues/%s/actions/claim", project.ID, issue.ShortID)
		req := httptest.NewRequestWithContext(reqCtx, http.MethodPost, path, strings.NewReader(`{"actor":"tester","if_unowned":true,"ttl_seconds":7200}`))
		req.RemoteAddr = "127.0.0.1:1234"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer slow-auth-test-token")
		req.Header.Set(api.RequestTimeoutHeader, "5000")
		rec := httptest.NewRecorder()
		spoke.Handler().ServeHTTP(rec, req)
		elapsed := time.Since(start)

		// 2s spent in auth middleware leaves 2s for push_pending inside the 4s
		// daemon budget (5s client budget minus 1s headroom).
		require.Equal(t, 2*time.Second, observedPushBudget)
		require.Equal(t, 4*time.Second, elapsed)
		require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	})
}

type slowInstanceStore struct {
	db.Storage
	slowLeg string
	ready   <-chan time.Time
}

func (s slowInstanceStore) InstanceUID() string { return "01ARZ3NDEKTSV4RRFFQ69G5FAV" }

func (s slowInstanceStore) ResolveAPIToken(context.Context, string) (db.APIToken, error) {
	return db.APIToken{Actor: "tester"}, nil
}

func (s slowInstanceStore) SchemaVersion(context.Context) (int, error) {
	if s.slowLeg == "schema_version" {
		<-s.ready
	}
	return 1, nil
}

func (s slowInstanceStore) ListFederationBindings(context.Context) ([]db.FederationBinding, error) {
	if s.slowLeg == "federation_bindings" {
		<-s.ready
	}
	return nil, nil
}

func TestInstanceBudgetLogsSlowRead(t *testing.T) {
	for _, tc := range []struct {
		name, leg, budget string
		cancelEarly       bool
		beforeHandler     time.Duration
	}{
		{name: "token_identity", leg: "token_identity", budget: "500"},
		{name: "schema_version", leg: "schema_version", budget: "500"},
		{name: "federation_bindings", leg: "federation_bindings", budget: "500"},
		{name: "budget expires before slow read", leg: "schema_version", budget: "500", beforeHandler: 600 * time.Millisecond},
		{name: "early cancel", leg: "token_identity", budget: "500", cancelEarly: true},
		{name: "cancel without budget", leg: "token_identity", cancelEarly: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var logs bytes.Buffer
				var store db.Storage = slowInstanceStore{slowLeg: tc.leg, ready: time.After(time.Second)}
				if tc.leg == "token_identity" {
					store = &slowAuthTokenStore{Storage: store, delay: time.Second}
				}
				cfg := ServerConfig{DB: store, Logger: slog.New(slog.NewTextHandler(&logs, nil))}
				mux := http.NewServeMux()
				registerInstanceHandlers(humago.New(mux, huma.DefaultConfig("test", "1")), cfg)
				req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/instance", nil)
				req.Header.Set(api.RequestTimeoutHeader, tc.budget)
				rec := httptest.NewRecorder()
				req.Header.Set("Authorization", "Bearer test-token")
				if tc.cancelEarly {
					ctx, cancel := context.WithCancel(req.Context())
					defer cancel()
					time.AfterFunc(200*time.Millisecond, cancel)
					req = req.WithContext(ctx)
				}
				handler := requireBearer(authPolicy{RequireTokenIdentity: true}, cfg.DB)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					<-time.After(tc.beforeHandler)
					mux.ServeHTTP(w, r)
				}))
				withRequestBudget(cfg, handler).ServeHTTP(rec, req)
				if tc.cancelEarly {
					require.Equal(t, api.StatusClientClosedRequest, rec.Code)
					require.Contains(t, logs.String(), "request canceled before response")
				} else {
					require.Equal(t, http.StatusOK, rec.Code)
					require.Contains(t, logs.String(), "request exceeded client budget")
				}
				require.Contains(t, logs.String(), "leg="+tc.leg)
			})
		})
	}
}
