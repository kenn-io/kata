//go:build (linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64) || (windows && (amd64 || arm64))

package cron

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"hegel.dev/go/hegel"
)

// Across interval size and backlog, all-catchup must deliver the exact prefix once.
func TestRecurringIntervalPrefixProperty(t *testing.T) {
	base := nativeJob(t)
	hegel.Test(t, func(ht *hegel.T) {
		seconds := hegel.Draw(ht, hegel.OneOf(
			hegel.Integers[int64](60, maxDurationSeconds),
			hegel.Integers[int64](60, 3659),
			hegel.SampledFrom([]int64{60, maxDurationSeconds}),
		))
		// Materialize a bounded timeline; generation still spans the duration domain.
		n := hegel.Draw(ht, hegel.Integers(1, int(min(200, maxDurationSeconds/seconds))))
		a := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		j := base
		j.Trigger.IntervalSeconds = seconds
		p := RecurringProgress{Version: 1, Anchor: a, Through: a}
		now := a.Add(time.Duration(seconds*int64(n)) * time.Second)
		var got []time.Time
		for {
			b, e := PlanRecurring(j, definitionUID, p, now)
			require.NoError(ht, e)
			require.LessOrEqual(ht, len(b.Due), 50)
			got = append(got, b.Due...)
			p = b.Progress
			if !b.More {
				break
			}
		}
		var want []time.Time
		for i := 1; i <= n; i++ {
			want = append(want, a.Add(time.Duration(seconds*int64(i))*time.Second))
		}
		require.Equal(ht, want, got)
	})
}

// Stored validation must still reject impossible calendars before disabled and
// already-processed fast paths, regardless of the sweep cursor.
func TestStoredImpossibleCalendarProperty(t *testing.T) {
	base := nativeJob(t)
	anchor := at(t, "2026-01-01T00:00:00Z")
	hegel.Test(t, func(ht *hegel.T) {
		job := base
		job.Enabled = hegel.Draw(ht, hegel.Booleans())
		job.Trigger = Trigger{Kind: "cron", Cron: "0 0 30 2 *"}
		seconds := hegel.Draw(ht, hegel.Integers[int64](-86400, 86400))
		_, err := PlanRecurring(job, definitionUID, RecurringProgress{Version: 1, Anchor: anchor, Through: anchor}, anchor.Add(time.Duration(seconds)*time.Second))
		require.ErrorIs(ht, err, ErrInvalid)
		require.ErrorContains(ht, err, "never fires")
	})
}
