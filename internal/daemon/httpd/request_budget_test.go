package httpd

import (
	"bytes"
	"context"
	"fmt"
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
		cfg := Config{
			Logger: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})),
		}
		handler := WithRequestBudget(cfg, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			SetRequestProgress(r.Context(), "claimIssue", "hub_claim",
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

func TestForwardedClaimTrackerCompletedAttemptCannotBeResurrected(t *testing.T) {
	tracker := newForwardedClaimTracker()
	now := time.Now().UTC()
	key := ClaimAttemptKey{IssueUID: "01ARZ3NDEKTSV4RRFFQ69G5FAV", Actor: "tester"}
	const hub = "https://hub.example"

	attempt1 := tracker.AttemptFor(key, hub, now)
	tracker.RecordPending(key, attempt1, hub, time.Hour, now)
	require.Equal(t, attempt1, tracker.AttemptFor(key, hub, now))

	// Retry 2 delivers and completes attempt1; Retry 1 finishes late and tries
	// to restore attempt1 as pending. It must be ignored so a fresh claim gets
	// a new attempt ID.
	tracker.CompleteAttempt(key, attempt1, time.Hour, now)
	tracker.RecordPending(key, attempt1, hub, time.Hour, now)
	attempt2 := tracker.AttemptFor(key, hub, now)
	require.NotEqual(t, attempt1, attempt2)
}

func TestForwardedClaimTrackerUnpublishedPreservesMoreThanCapEventsPerIssue(t *testing.T) {
	tracker := newForwardedClaimTracker()
	tracker.maxEntries = 4
	const issueUID = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	const count = 10

	pending := tracker.TakeUnpublishedIssue(issueUID)
	for i := range count {
		pending[fmt.Sprintf("evt-%04d", i)] = struct{}{}
	}
	tracker.SetUnpublishedIssue(issueUID, pending)

	recovered := tracker.TakeUnpublishedIssue(issueUID)
	require.Len(t, recovered, count, "all unpublished event UIDs for one issue must survive recovery without per-event eviction")
	require.Empty(t, tracker.TakeUnpublishedIssue(issueUID), "taking unpublished issue state must hand ownership to one caller")
}

func TestForwardedClaimTrackerLockSerializesAndRespectsContext(t *testing.T) {
	tracker := newForwardedClaimTracker()
	key := CommittedClaimKey{IssueUID: "01ARZ3NDEKTSV4RRFFQ69G5FAV", Actor: "tester"}
	for range 2 {
		synctest.Test(t, func(t *testing.T) {
			unlock1, err := tracker.LockClaim(t.Context(), key)
			require.NoError(t, err)

			waiterCtx, cancelWaiter := context.WithCancel(t.Context())
			waiterErr := make(chan error, 1)
			go func() {
				_, err := tracker.LockClaim(waiterCtx, key)
				waiterErr <- err
			}()
			synctest.Wait()

			cancelWaiter()
			require.ErrorIs(t, <-waiterErr, context.Canceled)

			acquired2 := make(chan func(), 1)
			go func() {
				unlock2, err := tracker.LockClaim(t.Context(), key)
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
