package tui

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/pkg/client/generated"
)

func TestCronRuntimeDetailRetainedCountAsOfLastRefresh(t *testing.T) {
	job := generated.CronJob{UID: "job", Author: "operator", Definition: generated.CronJobDefinitionResponse{Options: map[string]any{"adapter": "example", "executor": "worker"}}}
	data := cronData{jobs: []generated.CronJob{job}, runtimes: []generated.Runtime{{Label: "worker", Adapter: "example", Status: generated.CronRuntimeLive}, {Label: "worker", Adapter: "example", Status: generated.CronRuntimeExpired}, {Label: "other", Adapter: "example", Status: generated.CronRuntimeLive}}}
	require.Equal(t, 1, observedRuntimeCount(data.runtimes, job))
	job.Definition.Action.Kind = "execute"
	data.jobs[0] = job
	data.runtimesAvailable = true
	m := Model{width: 120, cron: cronState{data: &data}}
	_, _, lines := cronDetail(m, cronRef{cronJobs, "job"})
	var rendered strings.Builder
	for _, line := range lines {
		rendered.WriteString(line.text)
		rendered.WriteByte('\n')
	}
	require.Contains(t, rendered.String(), "Observed runtimes: 1 matching live runtime here as of last cron refresh")
}

func TestCronRuntimeDetailWhitespaceSelectorsAreAbsent(t *testing.T) {
	job := generated.CronJob{Definition: generated.CronJobDefinitionResponse{Options: map[string]any{"adapter": "  ", "executor": "\t"}}}
	runtimes := []generated.Runtime{{Label: "worker", Adapter: "example", Status: generated.CronRuntimeLive}}
	require.Equal(t, 1, observedRuntimeCount(runtimes, job))
}
