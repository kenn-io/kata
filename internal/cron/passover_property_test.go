//go:build (linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64) || (windows && (amd64 || arm64))

package cron

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"hegel.dev/go/hegel"
)

// Compare complete bounded planner drains to one fixed horizon, rather than
// comparing individual batches whose pagination can differ after clamping.
func TestApplyPassoverPlanningProperty(t *testing.T) {
	base := nativeJob(t)
	hegel.Test(t, func(ht *hegel.T) {
		p := RecurringProgress{Version: 1, Anchor: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
		p.Through = p.Anchor
		j := base
		j.Trigger.IntervalSeconds = int64(hegel.Draw(ht, hegel.Integers(60, 3600)))
		if hegel.Draw(ht, hegel.Booleans()) {
			j.Trigger = Trigger{Kind: "cron", Cron: "* * * * *"}
		}
		horizon := p.Anchor.Add(time.Duration(hegel.Draw(ht, hegel.Integers(1, 6000))) * time.Minute)
		cutoff := p.Anchor.Add(time.Duration(hegel.Draw(ht, hegel.Integers(-60, 6100))) * time.Minute)
		clamped, e := ApplyPassover(p, cutoff)
		require.NoError(ht, e)
		drain := func(job JobDefinition, progress RecurringProgress) []time.Time {
			var all []time.Time
			// Every supported trigger advances at least one minute, so this
			// bounds the drain by the generated horizon without a magic loop
			// count that the linter treats as a benchmark.
			maxBatches := int(horizon.Sub(p.Anchor)/time.Minute) + 1
			for range maxBatches {
				b, err := PlanRecurring(job, definitionUID, progress, horizon)
				require.NoError(ht, err)
				all = append(all, b.Due...)
				progress = b.Progress
				if !b.More {
					return all
				}
			}
			ht.Fatal("planner did not drain")
			return nil
		}
		full := drain(j, p)
		var expected []time.Time
		for _, at := range full {
			if at.After(cutoff) {
				expected = append(expected, at)
			}
		}
		require.Equal(ht, expected, drain(j, clamped))
		for _, mode := range []string{"latest", "skip"} {
			j.Catchup = mode
			j.GraceSeconds = 60
			for _, at := range drain(j, clamped) {
				require.True(ht, at.After(cutoff))
			}
		}
	}, hegel.WithTestCases(1000))
}
