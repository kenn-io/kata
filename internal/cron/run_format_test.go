package cron

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/pkg/client/generated"
)

func TestFormatRunStats(t *testing.T) {
	full := generated.CronRunStatsResponseBody{
		Scanned: 42, SuccessRate: new(0.9231), ConsecutiveFailures: 3,
		DurationSeconds: &generated.DurationStats{Count: 39, Min: 41, Median: 192, P95: 520, Max: 611},
	}
	for _, tc := range []struct {
		name         string
		edit         func(*generated.CronRunStatsResponseBody)
		label, value string
	}{
		{"spec example", func(*generated.CronRunStatsResponseBody) {}, "30d", "42 runs · 92% ok · median 3m12s · p95 8m40s · failing ×3"},
		{"no streak", func(s *generated.CronRunStatsResponseBody) { s.ConsecutiveFailures = 0 }, "30d", "42 runs · 92% ok · median 3m12s · p95 8m40s"},
		{"no runs", func(s *generated.CronRunStatsResponseBody) {
			s.Scanned, s.SuccessRate, s.DurationSeconds, s.ConsecutiveFailures = 0, nil, nil, 0
			s.ByStatus = map[string]int64{"running": 0, "succeeded": 0, "failed": 0, "cancelled": 0, "unknown": 0}
		}, "30d", "0 runs"},
		{"one run", func(s *generated.CronRunStatsResponseBody) {
			s.Scanned, s.SuccessRate, s.ConsecutiveFailures = 1, new(1.0), 0
			s.ByStatus = map[string]int64{"running": 0, "succeeded": 1, "failed": 0, "cancelled": 0, "unknown": 0}
			s.DurationSeconds = &generated.DurationStats{Count: 1, Min: 192, Median: 192, P95: 192, Max: 192}
		}, "30d", "1 run · 100% ok · median 3m12s · p95 3m12s"},
		// A truncated scan covers only the span since its oldest run, so the
		// label names that start instead of claiming 30 days.
		{"truncated", func(s *generated.CronRunStatsResponseBody) {
			s.Scanned, s.Truncated, s.SuccessRate, s.ConsecutiveFailures = 10000, true, new(0.995), 0
			s.Window.Since = time.Date(2026, 4, 24, 12, 0, 0, 0, time.UTC)
			s.ByStatus = map[string]int64{"running": 0, "succeeded": 9950, "failed": 50, "cancelled": 0, "unknown": 0}
			s.DurationSeconds = &generated.DurationStats{Count: 10000, Min: 41, Median: 192, P95: 520, Max: 611}
		}, "Since", "04-24 12:00 · 10000+ runs · 99% ok · median 3m12s · p95 8m40s"},
		{"rate floors", func(s *generated.CronRunStatsResponseBody) { s.SuccessRate = new(0.9999) }, "30d", "42 runs · 99% ok · median 3m12s · p95 8m40s · failing ×3"},
		{"rate exact", func(s *generated.CronRunStatsResponseBody) { s.SuccessRate = new(0.29) }, "30d", "42 runs · 29% ok · median 3m12s · p95 8m40s · failing ×3"},
		{"long durations", func(s *generated.CronRunStatsResponseBody) {
			s.DurationSeconds = &generated.DurationStats{Count: 2, Min: 0.4, Median: 41, P95: 3725.6, Max: 3725.6}
		}, "30d", "42 runs · 92% ok · median 41s · p95 1h2m6s · failing ×3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := full
			tc.edit(&s)
			label, value := FormatRunStats(s)
			require.Equal(t, tc.label, label)
			require.Equal(t, tc.value, value)
		})
	}
}

func TestFormatRunSampleOrdersAFullPage(t *testing.T) {
	statuses := []string{"succeeded", "failed", "cancelled", "running", "skipped", "unknown"}
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var runs []generated.CronRun
	for i := 99; i >= 0; i-- {
		runs = append(runs, generated.CronRun{UID: fmt.Sprintf("run-%03d", i), Status: statuses[i%len(statuses)], CreatedAt: at})
	}
	before := slices.Clone(runs)
	summary := strings.Split(FormatRunSample(runs, false), "\n")
	require.Equal(t, "Sample: 100 observations", summary[0])
	require.Equal(t, "succeeded 17 · failed 17 · cancelled 17 · running 17 · skipped 16 · unknown 16", summary[1])
	require.Equal(t, "Order: "+strings.Repeat("SFCRK?", 16)+"SFCR", summary[2])
	require.Equal(t, before, runs)
}

func TestFormatRunSampleCountsSkippedRunsSeparately(t *testing.T) {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	runs := []generated.CronRun{
		{UID: "new", Status: "skipped", CreatedAt: at.Add(time.Hour)},
		{UID: "old", Status: "failed", CreatedAt: at},
	}
	summary := FormatRunSample(runs[:2], false)
	require.Contains(t, summary, "failed 1 · cancelled 0 · running 0 · skipped 1 · unknown 0")
	require.Contains(t, summary, "Order: FK")
	require.Contains(t, summary, "K skipped")
	filtered := FormatRunSample(runs[1:2], true)
	require.Contains(t, filtered, "failed 1 · cancelled 0 · running 0 · unknown 0")
	require.NotContains(t, filtered, "K skipped")
	require.Contains(t, filtered, "Skipped runs are not loaded here; list them with kata cron run list --status skipped for this project and daemon.")
	require.NotContains(t, FormatRunSample(runs[1:2], false), "kata cron run list --status skipped")
	empty := FormatRunSample(nil, true)
	require.Contains(t, empty, "no matching runs")
	require.Contains(t, empty, "list them with kata cron run list --status skipped for this project and daemon.")
	require.NotContains(t, FormatRunSample(nil, false), "kata cron run list --status skipped")
}
