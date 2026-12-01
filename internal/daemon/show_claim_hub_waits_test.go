package daemon

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestShowClaimHubWaits(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	waits := &showClaimHubWaits{}
	waits.RecordHubWait("https://hub.example/", now.Add(2*time.Hour))
	waits.RecordHubWait("https://hub.example", now.Add(time.Hour))
	assert.True(t, waits.HubWaiting("https://hub.example", now.Add(90*time.Minute)))
	assert.False(t, waits.HubWaiting("https://other.example", now))
	assert.False(t, waits.HubWaiting("https://hub.example", now.Add(2*time.Hour)))
}

func TestClaimHubRetryAfterRespectsStatusAndLimit(t *testing.T) {
	now := time.Now()
	assert.Zero(t, claimHubRetryAfter(&claimHubStatusError{StatusCode: http.StatusNotFound, RetryAfter: time.Hour}, now))
	assert.Equal(t, time.Hour, claimHubRetryAfter(&claimHubStatusError{StatusCode: http.StatusTooManyRequests, RetryAfter: 48 * time.Hour}, now))
}
