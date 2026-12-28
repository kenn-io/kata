package tui

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	kataapi "go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/tui/tuiclient"
	"go.kenn.io/kata/pkg/client/generated"
)

// cronStatsField adds the job detail 30-day statistics line. Loading, failure,
// and an older daemon each show a notice in place of the numbers.
func cronStatsField(d *cronDoc, h *cronJobHistory) {
	label, value := "30d", "loading…"
	if h != nil {
		_, tooOld := errors.AsType[tuiclient.APIVersionError](h.statsErr)
		switch {
		case h.statsBody != nil:
			label, value = cronStatsText(*h.statsBody)
		case tooOld:
			value = "needs daemon API " + kataapi.CronRunStatsAPIVersion + " or newer"
		case h.statsErr != nil:
			value = "unavailable"
		}
	}
	d.field(label, value)
}

// cronStatsText renders counts, success rate, duration percentiles, and the
// failing streak, omitting whatever the window has no data for. A truncated
// scan covers only the span since its oldest run, so its label names that
// start instead of 30 days.
func cronStatsText(s generated.CronRunStatsResponseBody) (label, value string) {
	label, parts := "30d", []string{cronCount(int(s.Scanned), "run")}
	if s.Truncated {
		label, parts = "Since", []string{cronTime(&s.Window.Since), fmt.Sprintf("%d+ runs", s.Scanned)}
	}
	if s.SuccessRate != nil {
		// The rate has four places; whole percent rounds down so a failure never reads 100%.
		parts = append(parts, fmt.Sprintf("%d%% ok", int64(math.Round(*s.SuccessRate*10000))/100))
	}
	if d := s.DurationSeconds; d != nil {
		parts = append(parts, "median "+cronStatsDuration(d.Median), "p95 "+cronStatsDuration(d.P95))
	}
	if s.ConsecutiveFailures > 0 {
		parts = append(parts, fmt.Sprintf("failing ×%d", s.ConsecutiveFailures))
	}
	return label, strings.Join(parts, " · ")
}

// cronStatsDuration uses the cron views' Duration form in whole seconds.
func cronStatsDuration(seconds float64) string {
	return (time.Duration(math.Round(seconds)) * time.Second).String()
}
