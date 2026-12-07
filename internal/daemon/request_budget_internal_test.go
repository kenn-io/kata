package daemon

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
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
