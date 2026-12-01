package daemon

import (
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
