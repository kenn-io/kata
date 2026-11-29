package cron

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Inventory describes observed versions, not whether a job can run.
func TestRuntimeInventoryReportsOnlyObservedVersionSkew(t *testing.T) {
	now := time.Date(2030, 1, 1, 4, 0, 0, 0, time.UTC)
	entries := []Runtime{{RuntimeBeat: RuntimeBeat{Label: "worker", Adapter: "example", AdapterVersion: "1.0.0", KataVersion: "1.0.0"}, UID: "one", ExpiresAt: now.Add(time.Minute)}, {RuntimeBeat: RuntimeBeat{Label: "other", Adapter: "example", AdapterVersion: "2.0.0"}, UID: "two", ExpiresAt: now.Add(time.Minute)}}
	result := EvaluateRuntimes(entries, now, "2.0.0", now.Add(-4*time.Hour))
	require.Len(t, result.Warnings, 2)
	require.Equal(t, "adapter_version_skew", result.Warnings[0].Code)
	require.Equal(t, "kata_version_skew", result.Warnings[1].Code)
}
