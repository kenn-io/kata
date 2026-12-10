package daemon

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
)

func runtimeRegistryUID(index int) string {
	return fmt.Sprintf("%026d", index)
}

func TestCronRuntimeRegistryRetentionAndIsolation(t *testing.T) {
	now := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	reg := NewCronRuntimeRegistry(now, func() time.Time { return now })
	beat := cron.RuntimeBeat{Label: "worker", Adapter: "example", IntervalSeconds: 10}
	r, err := reg.Beat(1, runtimeRegistryUID(1), "first-actor", beat)
	require.NoError(t, err)
	require.Equal(t, "live", r.Status)
	require.Equal(t, now.Add(30*time.Second), r.ExpiresAt)

	// Stopping expires immediately; subsequent active beat preserves first_seen_at and updates actor.
	first := now
	now = now.Add(time.Second)
	stopped, err := reg.Beat(1, runtimeRegistryUID(1), "first-actor", cron.RuntimeBeat{Label: "worker", Adapter: "example", IntervalSeconds: 10, State: "stopping"})
	require.NoError(t, err)
	require.Equal(t, "expired", stopped.Status)
	require.Equal(t, now, stopped.ExpiresAt)

	now = now.Add(time.Second)
	active, err := reg.Beat(1, runtimeRegistryUID(1), "second-actor", beat)
	require.NoError(t, err)
	require.Equal(t, first, active.FirstSeenAt)
	require.Equal(t, now, active.LastSeenAt)
	require.Equal(t, "second-actor", active.Actor)
	require.Equal(t, "live", active.Status)

	// Same UID in another project stays isolated.
	_, err = reg.Beat(2, runtimeRegistryUID(1), "other-project", beat)
	require.NoError(t, err)
	require.Equal(t, "second-actor", reg.List(1).Runtimes[0].Actor)

	// Half-open expiry and 24-hour retention boundary.
	now = now.Add(30 * time.Second)
	require.Equal(t, "expired", reg.List(1).Runtimes[0].Status)
	now = now.Add(24*time.Hour - time.Nanosecond)
	require.Len(t, reg.List(1).Runtimes, 1)
	now = now.Add(time.Nanosecond)
	require.Empty(t, reg.List(1).Runtimes)
}

func TestCronRuntimeRegistryCapacity(t *testing.T) {
	now := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	reg := NewCronRuntimeRegistry(now, func() time.Time { return now })
	reg.MaxEntries = 3
	beat := cron.RuntimeBeat{Label: "worker", Adapter: "example", IntervalSeconds: 10}
	for i := range 3 {
		_, err := reg.Beat(1, runtimeRegistryUID(i), "operator", beat)
		require.NoError(t, err)
	}
	_, err := reg.Beat(2, runtimeRegistryUID(0), "operator", beat)
	require.ErrorIs(t, err, errCronRuntimeLimit)
	_, err = reg.Beat(1, runtimeRegistryUID(0), "operator", beat)
	require.NoError(t, err, "existing identities may refresh at capacity")
	now = now.Add(30 * time.Second)
	_, err = reg.Beat(2, runtimeRegistryUID(0), "operator", beat)
	require.NoError(t, err, "oldest expired observation is evicted at capacity")
	require.Len(t, reg.List(1).Runtimes, 2)
	require.Len(t, reg.List(2).Runtimes, 1)
}
