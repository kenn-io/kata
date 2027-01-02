package cron

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"go.kenn.io/kata/pkg/client/generated"
)

// FormatRunStats renders counts, success rate, duration percentiles, and the
// failing streak, omitting whatever the window has no data for. A truncated
// scan covers only the span since its oldest run, so its label names that
// start instead of 30 days.
func FormatRunStats(s generated.CronRunStatsResponseBody) (label, value string) {
	label, parts := "30d", []string{countNoun(int(s.Scanned), "run")}
	if s.Truncated {
		label, parts = "Since", []string{s.Window.Since.Format("01-02 15:04"), fmt.Sprintf("%d+ runs", s.Scanned)}
	}
	if s.SuccessRate != nil {
		// The rate has four places; whole percent rounds down so a failure never reads 100%.
		parts = append(parts, fmt.Sprintf("%d%% ok", int64(math.Round(*s.SuccessRate*10000))/100))
	}
	if d := s.DurationSeconds; d != nil {
		parts = append(parts, "median "+statsDuration(d.Median), "p95 "+statsDuration(d.P95))
	}
	if s.ConsecutiveFailures > 0 {
		parts = append(parts, fmt.Sprintf("failing ×%d", s.ConsecutiveFailures))
	}
	return label, strings.Join(parts, " · ")
}

// statsDuration words a duration in whole seconds.
func statsDuration(seconds float64) string {
	return (time.Duration(math.Round(seconds)) * time.Second).String()
}

// FormatRunSample describes observations, not occurrences or a complete
// time window. Sort a copy for the strip so navigation keeps its existing order.
func FormatRunSample(runs []generated.CronRun, skippedLeftOut bool) string {
	if len(runs) == 0 {
		if skippedLeftOut {
			return "no matching runs in the latest project runs\n" + SkippedRunsHint
		}
		return "no matching runs in the latest project runs"
	}
	sample := "Sample: " + countNoun(len(runs), "observation")
	ordered := slices.Clone(runs)
	slices.SortFunc(ordered, func(a, b generated.CronRun) int {
		if n := a.CreatedAt.Compare(b.CreatedAt); n != 0 {
			return n
		}
		return cmp.Compare(a.UID, b.UID)
	})
	var counts [6]int
	var strip strings.Builder
	for _, r := range ordered {
		i := 5
		switch r.Status {
		case "succeeded":
			i = 0
		case "failed":
			i = 1
		case "cancelled":
			i = 2
		case "running":
			i = 3
		case "skipped":
			i = 4
		}
		counts[i]++
		strip.WriteByte("SFCRK?"[i])
	}
	if skippedLeftOut {
		return fmt.Sprintf("%s\nsucceeded %d · failed %d · cancelled %d · running %d · unknown %d\nOrder: %s\nOldest left, newest right; S succeeded, F failed, C cancelled, R running, ? unknown\n%s",
			sample, counts[0], counts[1], counts[2], counts[3], counts[5], strip.String(), SkippedRunsHint)
	}
	return fmt.Sprintf("%s\nsucceeded %d · failed %d · cancelled %d · running %d · skipped %d · unknown %d\nOrder: %s\nOldest left, newest right; S succeeded, F failed, C cancelled, R running, K skipped, ? unknown",
		sample, counts[0], counts[1], counts[2], counts[3], counts[4], counts[5], strip.String())
}

// SkippedRunsHint tells the reader of a run list loaded without skipped runs
// where to find them.
const SkippedRunsHint = "Skipped runs are not loaded here; list them with kata cron run list --status skipped for this project and daemon."

func countNoun(n int, noun string) string {
	if n != 1 {
		noun += "s"
	}
	return fmt.Sprintf("%d %s", n, noun)
}
