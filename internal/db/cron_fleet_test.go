package db

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"hegel.dev/go/hegel"
)

func TestCronFleetSinceUTCYearBounds(t *testing.T) {
	for _, timestamp := range []string{"9999-12-31T23:59:59-01:00", "0000-01-01T00:00:00+01:00"} {
		at, err := time.Parse(time.RFC3339Nano, timestamp)
		require.NoError(t, err)
		_, err = NormalizeCronRunList(CronRunList{Since: &at})
		require.ErrorIs(t, err, cron.ErrInvalid)
	}
}

func drawCronFleetInput(ht *hegel.T) CronRunList {
	states := []string{"running", "succeeded", "failed", "cancelled", "unknown", "skipped"}
	draw := func(values ...string) []string {
		return []string{hegel.Draw(ht, hegel.SampledFrom(values)), hegel.Draw(ht, hegel.SampledFrom(values)), hegel.Draw(ht, hegel.SampledFrom(values))}
	}
	since := time.Unix(int64(hegel.Draw(ht, hegel.Integers(0, 2000000000))), 1).In(time.FixedZone("offset", 3600))
	return CronRunList{ProjectIDs: []int64{int64(hegel.Draw(ht, hegel.Integers(1, 1000))), int64(hegel.Draw(ht, hegel.Integers(1, 1000)))},
		Statuses:       draw(states...),
		Reason:         hegel.Draw(ht, hegel.SampledFrom([]string{"", "agent_quota", "timeout"})),
		IssueUIDs:      draw("01arz3ndektsv4rrffq69g5fa0", "01ARZ3NDEKTSV4RRFFQ69G5FA1"),
		ExecutorLabels: draw("runtime-b", "runtime-a", "runtime\x00suffix"),
		Teammates:      draw("runner-b", "runner-a"),
		Since:          &since,
	}
}

// Contract: normalization leaves its input untouched and returns a canonical
// fixed point.
func TestCronFleetNormalizationProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		in := drawCronFleetInput(ht)
		original := []any{slices.Clone(in.Statuses), slices.Clone(in.IssueUIDs), slices.Clone(in.ExecutorLabels), slices.Clone(in.Teammates), slices.Clone(in.ProjectIDs), *in.Since}
		one, err := NormalizeCronRunList(in)
		require.NoError(ht, err)
		require.Equal(ht, original, []any{in.Statuses, in.IssueUIDs, in.ExecutorLabels, in.Teammates, in.ProjectIDs, *in.Since})
		two, err := NormalizeCronRunList(one)
		require.NoError(ht, err)
		require.Equal(ht, one, two)
		for _, values := range [][]string{one.Statuses, one.IssueUIDs, one.ExecutorLabels, one.Teammates} {
			require.True(ht, slices.IsSorted(values))
			require.Equal(ht, len(values), len(slices.Compact(slices.Clone(values))))
		}
		for _, id := range one.IssueUIDs {
			require.Equal(ht, strings.ToUpper(id), id)
		}
		require.Equal(ht, time.UTC, one.Since.Location())
	}, hegel.WithTestCases(1000), hegel.WithDatabase(t.TempDir()))
}

// Contract: a run filter accepts the executor labels the observe path stores:
// nonblank valid UTF-8 of at most 256 bytes.
func TestCronFleetFilterLabelBounds(t *testing.T) {
	for _, tc := range []struct {
		label string
		valid bool
	}{
		{"x", true}, {strings.Repeat("x", 256), true}, {strings.Repeat("界", 85), true},
		{strings.Repeat("x", 257), false}, {strings.Repeat("界", 86), false}, {" \t", false}, {string([]byte{0xff}), false},
	} {
		_, err := NormalizeCronRunList(CronRunList{ExecutorLabels: []string{tc.label}})
		if tc.valid {
			require.NoError(t, err, "%q", tc.label)
		} else {
			require.ErrorIs(t, err, cron.ErrInvalid, "%q", tc.label)
		}
	}
}

// Contract: an explicitly supplied blank value is rejected, never dropped.
func TestCronFleetBlankFilterValueRejected(t *testing.T) {
	for _, filters := range []CronRunFilters{{Statuses: []string{""}}, {Reason: "INVALID"}, {IssueUIDs: []string{""}}, {ExecutorLabels: []string{"a", ""}}, {Teammates: []string{""}}} {
		_, err := NormalizeCronRunList(CronRunList{CronRunFilters: filters})
		require.ErrorIs(t, err, cron.ErrInvalid, "%+v", filters)
	}
}

func TestCronFleetProjectScopesExclusive(t *testing.T) {
	_, err := NormalizeCronRunList(CronRunList{ProjectID: 1, ProjectIDs: []int64{1}})
	require.ErrorIs(t, err, cron.ErrInvalid)
	_, err = NormalizeCronRunList(CronRunList{ProjectIDs: []int64{0}})
	require.ErrorIs(t, err, cron.ErrInvalid)
}
