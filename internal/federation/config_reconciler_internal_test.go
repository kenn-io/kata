package federation

import (
	"math"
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
			r := NewReconciler(ReconcilerConfig{Targets: make([]Target, 1)})
			r.clock = fixedRetryClock{now}
			r.recordAttempt(0, now, &HubError{Kind: ErrHubUnavailable, RetryAfter: tc.hint})
			next := r.states[0].nextAttempt
			if next.Before(now.Add(tc.min)) || !next.Before(now.Add(tc.max)) {
				t.Fatalf("retry outside range: %v", next.Sub(now))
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

type fixedRetryClock struct{ now time.Time }

func (c fixedRetryClock) Now() time.Time               { return c.now }
func (c fixedRetryClock) NewTimer(time.Duration) Timer { panic("unused") }
