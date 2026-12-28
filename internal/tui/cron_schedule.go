package tui

import (
	"slices"
	"strings"

	"go.kenn.io/kata/internal/tui/schedtext"
)

var cronPresets = []string{"0 * * * *", "0 9 * * *", "0 9 * * 1-5", "0 9 * * 1", "0 17 * * 5"}

func cronPresetValue(raw string) string {
	if normalized := strings.Join(strings.Fields(raw), " "); slices.Contains(cronPresets, normalized) {
		return normalized
	}
	return raw
}

func (f *cronForm) presetChoices() []cronChoice {
	out := make([]cronChoice, 0, len(cronPresets)+1)
	for _, expr := range cronPresets {
		label, _ := schedtext.CronLabel(expr)
		out = append(out, cronChoice{expr, label})
	}
	for _, raw := range []string{f.val[cfCron], f.val[cfPreset], f.snapshot[cfCron]} {
		if strings.TrimSpace(raw) != "" && !slices.Contains(cronPresets, cronPresetValue(raw)) {
			return append(out, cronChoice{raw, "Custom"})
		}
	}
	return out
}
