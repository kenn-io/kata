package tuiclient

import (
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/pkg/client/generated"
)

const cronStatsJobUID = "01ARZ3NDEKTSV4RRFFQ69G5FAV"

// cronStatsFixture is the spec's synthetic 30-day response.
func cronStatsFixture(scanned int64) *generated.CronRunStatsResponseBody {
	return &generated.CronRunStatsResponseBody{
		ProjectUID: "01J00000000000000000000001", JobUID: new(cronStatsJobUID),
		Window:              generated.CronRunStatsWindow{Since: snapshotFixedNow.AddDate(0, 0, -30), Until: snapshotFixedNow},
		Scanned:             scanned,
		ByStatus:            map[string]int64{"running": 1, "succeeded": 36, "failed": 3, "cancelled": 2, "unknown": 0},
		SuccessRate:         new(0.9231),
		DurationSeconds:     &generated.DurationStats{Count: 39, Min: 41, Median: 192, P95: 520, Max: 611},
		ConsecutiveFailures: 3,
	}
}

func TestCronClientRunStats(t *testing.T) {
	t.Run("daemon replacement with older API", func(t *testing.T) {
		version, probes, reads := "0.89.0", 0, 0
		c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v1/health" {
				probes++
				respondJSON(t, w, map[string]any{"api_schema_version": version})
				return
			}
			reads++
			require.Equal(t, "/api/v1/projects/7/cron/runs/stats", r.URL.Path)
			respondJSON(t, w, cronStatsFixture(42))
		})
		stats, err := c.CronRunStats(t.Context(), 7, cronStatsJobUID)
		require.NoError(t, err)
		require.Equal(t, int64(42), stats.Scanned)
		version = "0.46.0"
		_, err = c.CronRunStats(t.Context(), 7, cronStatsJobUID)
		var tooOld APIVersionError
		require.ErrorAs(t, err, &tooOld)
		require.Equal(t, 2, probes)
		require.Equal(t, 1, reads, "the older daemon must not receive the statistics request")
	})
	for _, version := range []string{"0.88.0", "0.89.0"} {
		t.Run(version, func(t *testing.T) {
			probes, reads := 0, 0
			c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/health" {
					probes++
					respondJSON(t, w, map[string]any{"api_schema_version": version})
					return
				}
				reads++
				require.Equal(t, "/api/v1/projects/7/cron/runs/stats", r.URL.Path)
				require.Equal(t, map[string][]string{"job_uid": {cronStatsJobUID}}, map[string][]string(r.URL.Query()))
				respondJSON(t, w, cronStatsFixture(42))
			})
			for range 2 {
				stats, err := c.CronRunStats(t.Context(), 7, cronStatsJobUID)
				if version == "0.88.0" {
					var tooOld APIVersionError
					require.ErrorAs(t, err, &tooOld)
					continue
				}
				require.NoError(t, err)
				require.Equal(t, int64(42), stats.Scanned)
				require.Equal(t, int64(3), stats.ConsecutiveFailures)
			}
			if version == "0.88.0" {
				require.Zero(t, reads)
				require.Equal(t, 2, probes, "an older daemon is probed again, since it may be upgraded")
				return
			}
			require.Equal(t, 2, reads)
			require.Equal(t, 2, probes, "a supported daemon is probed for each read")
		})
	}
	t.Run("missing API version treated as too old", func(t *testing.T) {
		reads := 0
		c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v1/health" {
				respondJSON(t, w, map[string]any{})
				return
			}
			reads++
		})
		_, err := c.CronRunStats(t.Context(), 7, cronStatsJobUID)
		var tooOld APIVersionError
		require.ErrorAs(t, err, &tooOld)
		require.NotContains(t, err.Error(), "%!w")
		require.Zero(t, reads)
	})
	t.Run("failed version check", func(t *testing.T) {
		c := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		})
		_, err := c.CronRunStats(t.Context(), 7, cronStatsJobUID)
		require.Error(t, err)
		var tooOld APIVersionError
		require.False(t, errors.As(err, &tooOld))
		require.NotContains(t, err.Error(), "require daemon API", "a failed check does not blame the daemon version")
		require.Contains(t, err.Error(), "check daemon API version")
	})
	t.Run("other features keep their failed check text", func(t *testing.T) {
		c := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		})
		err := c.CheckDateFilter(t.Context())
		require.ErrorContains(t, err, "date filters require daemon API 0.36.0 or newer: ")
	})
}
