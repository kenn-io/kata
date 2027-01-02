package claimapi

import (
	"context"
	"encoding/json"
	"fmt"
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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/testfix"
)

func TestForwardClaimBudgetAccountsForElapsedHandlerTimeAndDefaults(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := httpd.Config{}

		// Without header or deadline, non-CLI callers keep the 15s combined ceiling.
		var noHeaderBudget time.Duration
		handler := httpd.WithRequestBudget(cfg, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			noHeaderBudget = httpd.ForwardClaimBudget(r.Context())
			w.WriteHeader(http.StatusOK)
		}))
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/projects/1/issues/abc4/actions/claim", nil)
		handler.ServeHTTP(httptest.NewRecorder(), req)
		assert.Equal(t, 15*time.Second, noHeaderBudget)

		// With a 5s client timeout header, 1.5s spent before forwarding leaves 2.5s
		// (5s client - 1s headroom - 1.5s elapsed).
		var afterElapsedBudget time.Duration
		handler = httpd.WithRequestBudget(cfg, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			timer := time.NewTimer(1500 * time.Millisecond)
			defer timer.Stop()
			<-timer.C
			afterElapsedBudget = httpd.ForwardClaimBudget(r.Context())
			w.WriteHeader(http.StatusOK)
		}))
		req = httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/projects/1/issues/abc4/actions/claim", nil)
		req.Header.Set(api.RequestTimeoutHeader, "5000")
		handler.ServeHTTP(httptest.NewRecorder(), req)
		assert.Equal(t, 2500*time.Millisecond, afterElapsedBudget)

		// With a shorter context deadline and no header, respect the deadline headroom.
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		assert.Equal(t, 1600*time.Millisecond, httpd.ForwardClaimBudget(ctx))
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

	cfg := httpd.Config{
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
	spoke := testenv.NewServer(cfg)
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
	spoke := testenv.NewServer(httpd.Config{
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
