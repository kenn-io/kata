package federation

import (
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestReconciliationRetryHintsAndJitter(t *testing.T) {
	for _, tc := range []struct {
		name           string
		hint, min, max time.Duration
	}{
		{"hint", 2 * time.Minute, 2 * time.Minute, 150 * time.Second},
		{"no hint", 0, time.Second, 6 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			r := NewReconciler(ReconcilerConfig{Targets: make([]Target, 52)})
			r.clock = fixedRetryClock{now}
			seen := make(map[time.Time]bool)
			var first, last time.Time
			for i := range 52 {
				r.recordAttempt(i, now, &HubError{Kind: ErrHubUnavailable, RetryAfter: tc.hint})
				next := r.states[i].nextAttempt
				if next.Before(now.Add(tc.min)) || !next.Before(now.Add(tc.max)) {
					t.Fatalf("retry outside range: %v", next.Sub(now))
				}
				seen[next] = true
				if first.IsZero() || next.Before(first) {
					first = next
				}
				if last.IsZero() || next.After(last) {
					last = next
				}
			}
			if tc.hint != 0 && len(seen) < 50 {
				t.Fatalf("only %d distinct retries", len(seen))
			}
			if tc.hint == 0 && last.Sub(first) < time.Second {
				t.Fatalf("retries span only %v", last.Sub(first))
			}
			if r.states[0].nextDelay != 2*time.Second {
				t.Fatalf("hint changed backoff: %v", r.states[0].nextDelay)
			}
		})
	}
	now := time.Now()
	r := NewReconciler(ReconcilerConfig{Targets: make([]Target, 1)})
	r.jitter = func(limit time.Duration) time.Duration { return limit - 1 }
	hint := time.Duration(math.MaxInt64)
	r.recordAttempt(0, now, &HubError{Kind: ErrHubUnavailable, RetryAfter: hint})
	if r.states[0].nextAttempt.Before(now.Add(hint)) {
		t.Fatal("retry preceded hint")
	}
}

func TestReconciliationHTTPRetryAfter(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "7200")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = (hubDoer{client: server.Client(), operation: "test"}).Do(t.Context(), request)
	if retryAfterOf(err) != 2*time.Hour {
		t.Fatalf("catalog hint: %v", err)
	}
	_, err = (replicationDoer{client: server.Client()}).Do(t.Context(), request)
	status, ok := errors.AsType[*HubStatusError](err)
	if !ok || status.HTTPRetryAfter() != time.Hour || retryAfterOf(err) != 2*time.Hour {
		t.Fatalf("replication hint: %v", err)
	}
}

type fixedRetryClock struct{ now time.Time }

func (c fixedRetryClock) Now() time.Time               { return c.now }
func (c fixedRetryClock) NewTimer(time.Duration) Timer { panic("unused") }

func TestUncappedRetryAfter(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		value string
		want  time.Duration
	}{
		{"-9223372037", 0}, {"-1", 0}, {"0", 0}, {"soon", 0}, {"120", 2 * time.Minute}, {"7200", 2 * time.Hour}, {"9223372037", time.Duration(math.MaxInt64)},
	} {
		if got := uncappedRetryAfter(tc.value, now); got != tc.want {
			t.Errorf("%q: got %v, want %v", tc.value, got, tc.want)
		}
	}
}
