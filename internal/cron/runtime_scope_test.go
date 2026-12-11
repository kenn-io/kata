package cron

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Inventory reports observed adapter version skew among live runtimes only.
func TestRuntimeInventoryReportsObservedAdapterVersionSkew(t *testing.T) {
	now := time.Date(2030, 1, 1, 4, 0, 0, 0, time.UTC)
	entries := []Runtime{
		{
			State: "active", IntervalSeconds: 60, Label: "worker",
			Adapter: "example", AdapterVersion: "1.0.0",
			UID: "01ARZ3NDEKTSV4RRFFQ69G5FAV", ExpiresAt: now.Add(time.Minute),
		},
		{
			State: "active", IntervalSeconds: 60, Label: "other",
			Adapter: "example", AdapterVersion: "2.0.0",
			UID: "01ARZ3NDEKTSV4RRFFQ69G5FAW", ExpiresAt: now.Add(time.Minute),
		},
		{
			State: "active", IntervalSeconds: 60, Label: "stale",
			Adapter: "example", AdapterVersion: "3.0.0",
			UID: "01ARZ3NDEKTSV4RRFFQ69G5FAX", ExpiresAt: now.Add(-time.Minute),
		},
	}
	result := EvaluateRuntimes(entries, now, now.Add(-time.Hour))
	require.Len(t, result.Warnings, 1)
	require.Equal(t, "adapter_version_skew", result.Warnings[0].Code)
	require.Equal(t, "example", result.Warnings[0].Adapter)
	require.Contains(t, result.Warnings[0].Message, "1.0.0, 2.0.0")
	require.NotContains(t, result.Warnings[0].Message, "3.0.0")
}
