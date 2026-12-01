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
	waits.record("https://hub.example/", now.Add(2*time.Hour))
	waits.record("https://hub.example", now.Add(time.Hour))
	assert.True(t, waits.waiting("https://hub.example", now.Add(90*time.Minute)))
	assert.False(t, waits.waiting("https://other.example", now))
	assert.False(t, waits.waiting("https://hub.example", now.Add(2*time.Hour)))
}

func TestClaimHubRetryAfterHeader(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		value string
		want  time.Duration
	}{
		{"-9223372037", 0}, {"0", 0}, {"", 0}, {"garbage", 0},
		{now.Add(-time.Hour).Format(http.TimeFormat), 0}, {"3600", time.Hour},
		{now.Add(2 * time.Hour).Format(http.TimeFormat), 2 * time.Hour},
	} {
		t.Run(tc.value, func(t *testing.T) { assert.Equal(t, tc.want, claimHubRetryAfterHeader(tc.value, now)) })
	}
}
