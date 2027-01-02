package tui

import (
	"errors"

	kataapi "go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/tui/tuiclient"
)

// cronStatsField adds the job detail 30-day statistics line. Loading, failure,
// and an older daemon each show a notice in place of the numbers.
func cronStatsField(d *cronDoc, h *cronJobHistory) {
	label, value := "30d", "loading…"
	if h != nil {
		_, tooOld := errors.AsType[tuiclient.APIVersionError](h.statsErr)
		switch {
		case h.statsBody != nil:
			label, value = cron.FormatRunStats(*h.statsBody)
		case tooOld:
			value = "needs daemon API " + kataapi.CronRunStatsAPIVersion + " or newer"
		case h.statsErr != nil:
			value = "unavailable"
		}
	}
	d.field(label, value)
}
