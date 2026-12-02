package federation

import (
	"math"
	"testing"
	"time"
)

func TestReconciliationRetryHintsAndJitter(t *testing.T) {
	now := time.Now()
	r := NewReconciler(ReconcilerConfig{Targets: make([]Target, 1)})
	var jitterLimit time.Duration
	r.jitter = func(limit time.Duration) time.Duration {
		jitterLimit = limit
		return 0
	}
	r.recordAttempt(0, now, &HubError{Kind: ErrHubUnavailable})
	if jitterLimit != 5*time.Second {
		t.Errorf("jitter limit = %v, want 5s", jitterLimit)
	}

	r = NewReconciler(ReconcilerConfig{Targets: make([]Target, 1)})
	r.jitter = func(limit time.Duration) time.Duration { return limit - 1 }
	hint := time.Duration(math.MaxInt64)
	r.recordAttempt(0, now, &HubError{Kind: ErrHubUnavailable, RetryAfter: hint})
	if r.states[0].nextAttempt.Before(now.Add(hint)) {
		t.Fatal("retry preceded hint")
	}
}
