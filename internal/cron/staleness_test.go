package cron

import (
	"encoding/json/v2"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// The reviewed contract uses the latest evidence time, a timeout plus 15m,
// or 24h without a timeout. Equality with the deadline is already stale.
func TestStalenessDeadline(t *testing.T) {
	updated := time.Date(2026, 11, 3, 12, 0, 0, 123, time.UTC)
	last := time.Date(9999, 12, 31, 23, 59, 59, 999999999, time.UTC)
	for _, tc := range []struct {
		name    string
		updated time.Time
		timeout int64
		want    time.Time
		basis   string
	}{
		{"timeout", updated, 3600, updated.Add(75 * time.Minute), "timeout_seconds"},
		{"zero", updated, 0, updated.Add(24 * time.Hour), "default"},
		{"negative", updated, -1, updated.Add(24 * time.Hour), "default"},
		{"maximum timeout", updated, maxDurationSeconds, time.Date(2319, 2, 13, 12, 2, 16, 123, time.UTC), "timeout_seconds"},
		{"default upper bound", time.Date(9999, 12, 31, 23, 0, 0, 0, time.UTC), 0, last, "default"},
		{"timeout upper bound", time.Date(9999, 12, 31, 23, 0, 0, 0, time.UTC), 3600, last, "timeout_seconds"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := Staleness("running", tc.updated, tc.timeout, tc.want.Add(-time.Nanosecond))
			require.Equal(t, tc.want, got.StaleAt)
			require.Equal(t, tc.basis, got.Basis)
			require.False(t, got.Stale)
			require.True(t, Staleness("running", tc.updated, tc.timeout, tc.want).Stale)
			_, err := json.Marshal(got)
			require.NoError(t, err)
		})
	}
}

func TestStalenessNonRunning(t *testing.T) {
	for _, status := range []string{"succeeded", "failed", "cancelled", "skipped", "unknown"} {
		t.Run(status, func(t *testing.T) {
			require.Nil(t, Staleness(status, time.Time{}, math.MaxInt64, time.Time{}))
		})
	}
}
