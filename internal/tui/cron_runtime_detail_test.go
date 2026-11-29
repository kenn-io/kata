package tui

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/pkg/client/generated"
)

func TestCronRuntimeDetailRetainedCountAsOfLastRefresh(t *testing.T) {
	job := generated.CronJob{UID: "job", Author: "operator", Definition: generated.CronJobDefinitionResponse{Options: map[string]any{"adapter": "example", "executor": "different"}}}
	data := cronData{jobs: []generated.CronJob{job}, runtimes: &generated.RuntimeInventory{Inventory: generated.RuntimeInventoryState{State: generated.CronRuntimeInventoryWarming}, Runtimes: []generated.Runtime{
		{Label: "worker", Adapter: "example", Status: generated.CronRuntimeLive},
		{Label: "worker", Adapter: "example", Status: generated.CronRuntimeExpired},
		{Label: "different", Adapter: "other", Status: generated.CronRuntimeLive},
		{Label: "different", Adapter: "Example", Status: generated.CronRuntimeLive},
	}}}
	require.Equal(t, 1, observedRuntimeCount(data.runtimes.Runtimes, job))
	job.Definition.Options["executor"] = map[string]any{"opaque": true}
	require.Equal(t, 1, observedRuntimeCount(data.runtimes.Runtimes, job))
	job.Definition.Action.Kind = "execute"
	data.jobs[0] = job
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

func TestCronRuntimeDetailUnknownInventory(t *testing.T) {
	job := generated.CronJob{UID: "job", Definition: generated.CronJobDefinitionResponse{}}
	job.Definition.Action.Kind = "execute"
	data := cronData{jobs: []generated.CronJob{job}, runtimes: &generated.RuntimeInventory{Inventory: generated.RuntimeInventoryState{State: generated.CronRuntimeInventoryUnknown}}}
	m := Model{width: 120, cron: cronState{data: &data}}
	_, _, lines := cronDetail(m, cronRef{cronJobs, "job"})
	var rendered strings.Builder
	for _, line := range lines {
		rendered.WriteString(line.text)
		rendered.WriteByte('\n')
	}
	require.Contains(t, rendered.String(), "Observed runtimes: unknown (no retained observation history) as of last cron refresh")
}

func TestCronRuntimeDetailMeasuredZero(t *testing.T) {
	job := generated.CronJob{UID: "job"}
	job.Definition.Action.Kind = "execute"
	data := cronData{jobs: []generated.CronJob{job}, runtimes: &generated.RuntimeInventory{Inventory: generated.RuntimeInventoryState{State: generated.CronRuntimeInventoryReady}, Runtimes: []generated.Runtime{{Adapter: "example", Status: generated.CronRuntimeExpired}}}}
	m := Model{width: 120, cron: cronState{data: &data}}
	_, _, lines := cronDetail(m, cronRef{cronJobs, "job"})
	var rendered strings.Builder
	for _, line := range lines {
		rendered.WriteString(line.text)
		rendered.WriteByte('\n')
	}
	require.Contains(t, rendered.String(), "Observed runtimes: 0 matching live runtimes here as of last cron refresh")
}

type cronRuntimeReadTestAPI struct {
	*cronReadTestAPI
	inventory *generated.RuntimeInventory
}

func (a *cronRuntimeReadTestAPI) ListCronRuntimes(_ context.Context, _ int64) (*generated.RuntimeInventory, error) {
	return a.inventory, nil
}

func TestCronRuntimeDetailRefreshRetainsInventoryState(t *testing.T) {
	m := cronFixture(t)
	m.width = 120
	job := m.cron.data.jobs[0]
	job.Definition.Action.Kind = "execute"
	reader := &cronRuntimeReadTestAPI{cronReadTestAPI: &cronReadTestAPI{KataAPI: &inboxTestAPI{}, data: cronData{jobs: []generated.CronJob{job}}}, inventory: &generated.RuntimeInventory{Inventory: generated.RuntimeInventoryState{State: generated.CronRuntimeInventoryUnknown}}}
	m.api = reader
	data := cronData(m.fetchCron()().(cronLoadedMsg))
	m.cron.data = &data
	_, _, lines := cronDetail(m, cronRef{cronJobs, job.UID})
	var rendered strings.Builder
	for _, line := range lines {
		rendered.WriteString(line.text)
		rendered.WriteByte('\n')
	}
	require.Contains(t, rendered.String(), "Observed runtimes: unknown (no retained observation history) as of last cron refresh")
}
