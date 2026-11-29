package tui

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/pkg/client/generated"
)

func TestCronRuntimeDetailRetainedCountAsOfLastRefresh(t *testing.T) {
	job := generated.CronJob{UID: "job", Author: "operator", Definition: generated.CronJobDefinitionResponse{Version: 1, Options: map[string]any{"adapter": "example", "executor": "different"}}}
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
	require.Contains(t, rendered.String(), "Observed runtimes: 1 matching live runtime here as of last successful inventory read")
}

func TestCronRuntimeDetailWhitespaceSelectorsAreAbsent(t *testing.T) {
	job := generated.CronJob{Definition: generated.CronJobDefinitionResponse{Options: map[string]any{"adapter": "  ", "executor": "\t"}}}
	runtimes := []generated.Runtime{{Label: "worker", Adapter: "example", Status: generated.CronRuntimeLive}}
	require.Equal(t, 1, observedRuntimeCount(runtimes, job))
}

func TestCronRuntimeDetailUnknownInventory(t *testing.T) {
	job := generated.CronJob{UID: "job", Definition: generated.CronJobDefinitionResponse{Version: 1}}
	job.Definition.Action.Kind = "execute"
	data := cronData{jobs: []generated.CronJob{job}, runtimes: &generated.RuntimeInventory{Inventory: generated.RuntimeInventoryState{State: generated.CronRuntimeInventoryUnknown}}}
	m := Model{width: 120, cron: cronState{data: &data}}
	_, _, lines := cronDetail(m, cronRef{cronJobs, "job"})
	var rendered strings.Builder
	for _, line := range lines {
		rendered.WriteString(line.text)
		rendered.WriteByte('\n')
	}
	require.Contains(t, rendered.String(), "Observed runtimes: unknown (no retained observation history) as of last successful inventory read")
}

func TestCronRuntimeDetailMeasuredZero(t *testing.T) {
	job := generated.CronJob{UID: "job"}
	job.Definition.Version = 1
	job.Definition.Action.Kind = "execute"
	data := cronData{jobs: []generated.CronJob{job}, runtimes: &generated.RuntimeInventory{Inventory: generated.RuntimeInventoryState{State: generated.CronRuntimeInventoryReady}, Runtimes: []generated.Runtime{{Adapter: "example", Status: generated.CronRuntimeExpired}}}}
	m := Model{width: 120, cron: cronState{data: &data}}
	_, _, lines := cronDetail(m, cronRef{cronJobs, "job"})
	var rendered strings.Builder
	for _, line := range lines {
		rendered.WriteString(line.text)
		rendered.WriteByte('\n')
	}
	require.Contains(t, rendered.String(), "Observed runtimes: 0 live runtimes here as of last successful inventory read")
}

type cronRuntimeReadTestAPI struct {
	*cronReadTestAPI
	inventory *generated.RuntimeInventory
	err       error
}

func (a *cronRuntimeReadTestAPI) ListCronRuntimes(_ context.Context, _ int64) (*generated.RuntimeInventory, error) {
	return a.inventory, a.err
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
	require.Contains(t, rendered.String(), "Observed runtimes: unknown (no retained observation history) as of last successful inventory read")
}

func TestCronRuntimeRefreshFailureRecoveryAndFences(t *testing.T) {
	m := cronFixture(t)
	old := &generated.RuntimeInventory{Inventory: generated.RuntimeInventoryState{State: generated.CronRuntimeInventoryReady}}
	m.cron.data.runtimes = old
	reader := &cronRuntimeReadTestAPI{cronReadTestAPI: &cronReadTestAPI{KataAPI: &inboxTestAPI{}}, err: errors.New("unavailable")}
	m.api = reader
	failed := m.fetchCron()().(cronLoadedMsg)
	m = m.cronLoaded(failed)
	require.Same(t, old, m.cron.data.runtimes)
	reader.err = nil
	reader.inventory = &generated.RuntimeInventory{Inventory: generated.RuntimeInventoryState{State: generated.CronRuntimeInventoryUnknown}}
	recovered := m.fetchCron()().(cronLoadedMsg)
	m = m.cronLoaded(recovered)
	require.Same(t, reader.inventory, m.cron.data.runtimes)
	failed.conn++
	m = m.cronLoaded(failed)
	require.Same(t, reader.inventory, m.cron.data.runtimes)
	failed.conn--
	failed.scope++
	m = m.cronLoaded(failed)
	require.Same(t, reader.inventory, m.cron.data.runtimes)
}

func TestCronRuntimeDetailUnsupportedStatesUnavailable(t *testing.T) {
	job := generated.CronJob{UID: "job"}
	job.Definition.Version = 1
	job.Definition.Action.Kind = "execute"
	for _, inventory := range []*generated.RuntimeInventory{
		{Inventory: generated.RuntimeInventoryState{State: "future"}, Runtimes: []generated.Runtime{{Status: generated.CronRuntimeLive}}},
		{Inventory: generated.RuntimeInventoryState{State: generated.CronRuntimeInventoryReady}, Runtimes: []generated.Runtime{{Status: generated.CronRuntimeLive}, {Status: "future"}}},
	} {
		m := Model{width: 120, cron: cronState{data: &cronData{jobs: []generated.CronJob{job}, runtimes: inventory}}}
		_, _, lines := cronDetail(m, cronRef{cronJobs, "job"})
		var rendered strings.Builder
		for _, line := range lines {
			rendered.WriteString(line.text)
			rendered.WriteByte('\n')
		}
		require.Contains(t, rendered.String(), "Observed runtimes: unavailable")
		require.NotContains(t, rendered.String(), "1 matching live")
	}
}

func TestCronRuntimeDetailNewerDefinitionUnavailable(t *testing.T) {
	inventory := &generated.RuntimeInventory{Inventory: generated.RuntimeInventoryState{State: generated.CronRuntimeInventoryReady}, Runtimes: []generated.Runtime{{Adapter: "example", Status: generated.CronRuntimeLive}}}
	for version, want := range map[int64]string{1: "Observed runtimes: 1 matching live runtime here", 2: "Observed runtimes: unavailable"} {
		job := generated.CronJob{UID: "job", Definition: generated.CronJobDefinitionResponse{Version: version, Options: map[string]any{"adapter": "example"}}}
		job.Definition.Action.Kind = "execute"
		m := Model{width: 120, cron: cronState{data: &cronData{jobs: []generated.CronJob{job}, runtimes: inventory}}}
		_, _, lines := cronDetail(m, cronRef{cronJobs, "job"})
		var rendered strings.Builder
		for _, line := range lines {
			rendered.WriteString(line.text)
			rendered.WriteByte('\n')
		}
		require.Contains(t, rendered.String(), want, "version %d", version)
		if version > 1 {
			require.NotContains(t, rendered.String(), "matching live")
		}
	}
}
