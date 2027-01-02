//go:build (linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64) || (windows && (amd64 || arm64))

package cron

import (
	"encoding/json/v2"
	"fmt"
	"math"
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/stretchr/testify/require"
	"hegel.dev/go/hegel"
)

// All representable prompt strings survive the native definition round trip;
// invalid UTF-8 is rejected by JSON before reaching the domain.
func TestJobPromptRoundTripProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		prompt := hegel.Draw(ht, hegel.Text())
		job, err := ParseJob([]byte(executeJSON))
		require.NoError(ht, err)
		job.Action.Prompt = "Review: " + prompt
		encoded, err := json.Marshal(job)
		require.NoError(ht, err)
		restored, err := ParseJob(encoded)
		require.NoError(ht, err)
		require.Equal(ht, job, restored)
	})
}

func TestUnsupportedVersionsRejectedProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		version := hegel.Draw(ht, hegel.Integers(math.MinInt, math.MaxInt))
		if version == 1 {
			return
		}
		job, err := ParseJob([]byte(executeJSON))
		require.NoError(ht, err)
		job.Version = version
		encoded, err := json.Marshal(job)
		require.NoError(ht, err)
		_, err = ParseJob(encoded)
		require.Error(ht, err)
	})
}

// Command and prompt variants obey the same exact document round-trip law,
// including non-default retries and dependency lists.
func TestWorkflowRoundTripProperty(t *testing.T) {
	steps := hegel.Composite(func(tc hegel.TestCase) WorkflowStep {
		step := WorkflowStep{Retries: hegel.Draw(tc, hegel.Integers(0, 100))}
		text := hegel.Draw(tc, hegel.Text())
		if hegel.Draw(tc, hegel.Booleans()) {
			step.Kind = "command"
			step.Command = "echo " + text
		} else {
			step.Kind = "prompt"
			step.Prompt = "Review: " + text
		}
		return step
	})
	hegel.Test(t, func(ht *hegel.T) {
		workflow := WorkflowDefinition{Version: 1}
		for i, step := range hegel.Draw(ht, hegel.Lists(steps).MinSize(1)) {
			step.Key = fmt.Sprintf("step-%d", i)
			if i > 0 && hegel.Draw(ht, hegel.Booleans()) {
				step.After = []string{workflow.Steps[i-1].Key}
			}
			workflow.Steps = append(workflow.Steps, step)
		}
		raw, err := json.Marshal(workflow)
		require.NoError(ht, err)
		restored, err := ParseWorkflow(raw)
		require.NoError(ht, err)
		require.Equal(ht, workflow, restored)
	})
}

func TestCronCalendarDateProperty(t *testing.T) {
	baseNative := nativeJob(t)
	hegel.Test(t, func(ht *hegel.T) {
		month := hegel.Draw(ht, hegel.Integers(1, 12))
		day := hegel.Draw(ht, hegel.Integers(1, 31))
		minute := hegel.Draw(ht, hegel.Integers(0, 59))
		hour := hegel.Draw(ht, hegel.Integers(0, 23))
		weekday := hegel.Draw(ht, hegel.SampledFrom([]string{"*", "?", "*/1", "0-6"}))
		zone := hegel.Draw(ht, hegel.SampledFrom([]string{"", "UTC", "Asia/Tokyo", "America/New_York", "Asia/Damascus"}))
		prefix := hegel.Draw(ht, hegel.SampledFrom([]string{"", "TZ=", "CRON_TZ="}))
		native := hegel.Draw(ht, hegel.Booleans())
		enabled := hegel.Draw(ht, hegel.Booleans())
		expression := fmt.Sprintf("%d %d %d %d %s", minute, hour, day, month, weekday)
		if prefix != "" && zone != "" {
			expression = prefix + zone + " " + expression
		}
		date := time.Date(2000, time.Month(month), day, 0, 0, 0, 0, time.UTC)
		checkCronCalendarDate(ht, baseNative, Trigger{Kind: "cron", Cron: expression, Timezone: zone}, native, enabled, date.Month() == time.Month(month) || weekday == "0-6")
	})
}
