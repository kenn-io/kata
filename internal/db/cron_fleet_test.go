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
		_, err = NormalizeCronRunList(CronRunList{CronRunFilters: CronRunFilters{Since: &at}})
		require.ErrorIs(t, err, cron.ErrInvalid)
	}
}

func drawCronFleetInput(ht *hegel.T) CronRunList {
	states := []string{"running", "succeeded", "failed", "cancelled", "unknown"}
	draw := func(values ...string) []string {
		return []string{hegel.Draw(ht, hegel.SampledFrom(values)), hegel.Draw(ht, hegel.SampledFrom(values)), hegel.Draw(ht, hegel.SampledFrom(values))}
	}
	since := time.Unix(int64(hegel.Draw(ht, hegel.Integers(0, 2000000000))), 1).In(time.FixedZone("offset", 3600))
	return CronRunList{ProjectIDs: []int64{int64(hegel.Draw(ht, hegel.Integers(1, 1000))), int64(hegel.Draw(ht, hegel.Integers(1, 1000)))}, CronRunFilters: CronRunFilters{
		Statuses:       draw(states...),
		IssueUIDs:      draw("01arz3ndektsv4rrffq69g5fa0", "01ARZ3NDEKTSV4RRFFQ69G5FA1"),
		ExecutorLabels: draw("runtime-b", "runtime-a", "runtime\x00suffix"),
		Teammates:      draw("runner-b", "runner-a"),
		Since:          &since,
	}}
}

func TestCronFleetNormalizationIdempotenceProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		one, err := NormalizeCronRunList(drawCronFleetInput(ht))
		require.NoError(ht, err)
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

func TestCronFleetNormalizationPreservesInputsProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		in := drawCronFleetInput(ht)
		original := []any{slices.Clone(in.Statuses), slices.Clone(in.IssueUIDs), slices.Clone(in.ExecutorLabels), slices.Clone(in.Teammates), slices.Clone(in.ProjectIDs), *in.Since}
		_, err := NormalizeCronRunList(in)
		require.NoError(ht, err)
		require.Equal(ht, original, []any{in.Statuses, in.IssueUIDs, in.ExecutorLabels, in.Teammates, in.ProjectIDs, *in.Since})
	}, hegel.WithTestCases(1000), hegel.WithDatabase(t.TempDir()))
}

// Contract: a run filter accepts exactly the executor labels the observe
// path accepts, so every stored label stays selectable.
func TestCronFleetFilterLabelMatchesObservePath(t *testing.T) {
	for _, label := range []string{"x", strings.Repeat("x", 256), strings.Repeat("界", 85), "runtime\x00suffix", strings.Repeat("x", 257), strings.Repeat("界", 86), " \t", string([]byte{0xff})} {
		observed := validateCronRunLabel(label)
		_, err := NormalizeCronRunList(CronRunList{CronRunFilters: CronRunFilters{ExecutorLabels: []string{label}}})
		if observed == nil {
			require.NoError(t, err, "%q", label)
		} else {
			require.ErrorIs(t, err, cron.ErrInvalid, "%q", label)
		}
	}
}

// Contract: an explicitly supplied blank value is rejected, never dropped.
func TestCronFleetBlankFilterValueRejected(t *testing.T) {
	for _, filters := range []CronRunFilters{{Statuses: []string{""}}, {IssueUIDs: []string{""}}, {ExecutorLabels: []string{"a", ""}}, {Teammates: []string{""}}} {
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
