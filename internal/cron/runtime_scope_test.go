package cron

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Inventory describes observed versions, not whether a job can run.
func TestRuntimeInventoryReportsOnlyObservedVersionSkew(t *testing.T) {
	now := time.Date(2030, 1, 1, 4, 0, 0, 0, time.UTC)
	entries := []Runtime{
		{
			State: "active", IntervalSeconds: 60, Features: []string{}, Label: "worker",
			Adapter: "example", AdapterVersion: "1.0.0", KataVersion: "1.0.0",
			UID: "01ARZ3NDEKTSV4RRFFQ69G5FAV", Status: "live", ExpiresAt: now.Add(time.Minute),
		},
		{
			State: "active", IntervalSeconds: 60, Features: []string{}, Label: "other",
			Adapter: "example", AdapterVersion: "2.0.0",
			UID: "01ARZ3NDEKTSV4RRFFQ69G5FAW", Status: "live", ExpiresAt: now.Add(time.Minute),
		},
	}
	result := EvaluateRuntimes(entries, now, "2.0.0", now.Add(-4*time.Hour))
	require.Len(t, result.Warnings, 2)
	require.Equal(t, "adapter_version_skew", result.Warnings[0].Code)
	require.Equal(t, "kata_version_skew", result.Warnings[1].Code)
}
