package tui

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/pkg/client/generated"
)

func TestCronRuntimeDetailText(t *testing.T) {
	live := generated.Runtime{Label: "worker", Adapter: "example", Status: generated.CronRuntimeLive}
	cases := []struct {
		name      string
		version   int64
		options   map[string]any
		inventory generated.RuntimeInventory
		want      string
	}{
		{"unknown", 1, nil, generated.RuntimeInventory{Inventory: generated.RuntimeInventoryState{State: generated.CronRuntimeInventoryUnknown}}, "unknown (no retained observation history) as of last successful inventory read"},
		{"measured zero", 1, nil, generated.RuntimeInventory{Inventory: generated.RuntimeInventoryState{State: generated.CronRuntimeInventoryReady}, Runtimes: []generated.Runtime{{Status: generated.CronRuntimeExpired}}}, "0 live runtimes here as of last successful inventory read"},
		{"future inventory", 1, nil, generated.RuntimeInventory{Inventory: generated.RuntimeInventoryState{State: "future"}, Runtimes: []generated.Runtime{live}}, "unavailable (unsupported inventory or runtime state)"},
		{"future runtime", 1, nil, generated.RuntimeInventory{Inventory: generated.RuntimeInventoryState{State: generated.CronRuntimeInventoryReady}, Runtimes: []generated.Runtime{live, {Status: "future"}}}, "unavailable (unsupported inventory or runtime state)"},
		{"supported version", 1, map[string]any{"adapter": "example"}, generated.RuntimeInventory{Inventory: generated.RuntimeInventoryState{State: generated.CronRuntimeInventoryReady}, Runtimes: []generated.Runtime{live}}, "1 matching live runtime here as of last successful inventory read"},
		{"future version", 2, map[string]any{"adapter": "example"}, generated.RuntimeInventory{Inventory: generated.RuntimeInventoryState{State: generated.CronRuntimeInventoryReady}, Runtimes: []generated.Runtime{live}}, "unavailable (unsupported job definition version)"},
		{"blank selector", 1, map[string]any{"adapter": "  ", "executor": "\t"}, generated.RuntimeInventory{Inventory: generated.RuntimeInventoryState{State: generated.CronRuntimeInventoryReady}, Runtimes: []generated.Runtime{live}}, "1 live runtime here as of last successful inventory read"},
		{"exact adapter and string executor", 1, map[string]any{"adapter": "example", "executor": "different"}, generated.RuntimeInventory{Inventory: generated.RuntimeInventoryState{State: generated.CronRuntimeInventoryWarming}, Runtimes: []generated.Runtime{live, {Label: "worker", Adapter: "example", Status: generated.CronRuntimeExpired}, {Label: "different", Adapter: "other", Status: generated.CronRuntimeLive}, {Label: "different", Adapter: "Example", Status: generated.CronRuntimeLive}}}, "1 matching live runtime here as of last successful inventory read"},
		{"exact adapter and opaque executor", 1, map[string]any{"adapter": "example", "executor": map[string]any{"opaque": true}}, generated.RuntimeInventory{Inventory: generated.RuntimeInventoryState{State: generated.CronRuntimeInventoryWarming}, Runtimes: []generated.Runtime{live, {Label: "worker", Adapter: "example", Status: generated.CronRuntimeExpired}, {Label: "different", Adapter: "other", Status: generated.CronRuntimeLive}, {Label: "different", Adapter: "Example", Status: generated.CronRuntimeLive}}}, "1 matching live runtime here as of last successful inventory read"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			job := generated.CronJob{Definition: generated.CronJobDefinitionResponse{Version: tc.version, Options: tc.options}}
			require.Equal(t, tc.want, observedRuntimesText(&tc.inventory, job))
		})
	}
}

type cronRuntimeReadTestAPI struct {
	*cronReadTestAPI
	inventory *generated.RuntimeInventory
	err       error
	projectID int64
}

func (a *cronRuntimeReadTestAPI) ListCronRuntimes(_ context.Context, projectID int64) (*generated.RuntimeInventory, error) {
	a.projectID = projectID
	return a.inventory, a.err
}

func TestCronRuntimeDetailFetchInventoryWiring(t *testing.T) {
	m := cronFixture(t)
	m.width = 120
	job := m.cron.data.jobs[0]
	job.Definition.Action.Kind = "execute"
	reader := &cronRuntimeReadTestAPI{cronReadTestAPI: &cronReadTestAPI{KataAPI: &inboxTestAPI{}, data: cronData{jobs: []generated.CronJob{job}}}, inventory: &generated.RuntimeInventory{Inventory: generated.RuntimeInventoryState{State: generated.CronRuntimeInventoryReady}, Runtimes: []generated.Runtime{{Status: generated.CronRuntimeLive}}}}
	m.api = newUndoClient(reader)
	data := cronData(m.fetchCron()().(cronLoadedMsg))
	require.NotZero(t, m.scope.projectID)
	require.Equal(t, m.scope.projectID, reader.projectID)
	m.cron.data = &data
	_, _, lines := cronDetail(m, cronRef{cronJobs, job.UID})
	var rendered strings.Builder
	for _, line := range lines {
		rendered.WriteString(line.text)
		rendered.WriteByte('\n')
	}
	require.Contains(t, rendered.String(), "Observed runtimes: 1 live runtime here as of last successful inventory read")
}

func cronRuntimeDetailText(m Model, uid string) string {
	_, _, lines := cronDetail(m, cronRef{cronJobs, uid})
	var rendered strings.Builder
	for _, line := range lines {
		rendered.WriteString(line.text)
		rendered.WriteByte('\n')
	}
	return rendered.String()
}

func TestCronRuntimeDetailInventoryUnavailable(t *testing.T) {
	m := cronFixture(t)
	m.width = 120
	job := m.cron.data.jobs[0]
	job.Definition.Action.Kind = "execute"
	reader := &cronRuntimeReadTestAPI{cronReadTestAPI: &cronReadTestAPI{KataAPI: &inboxTestAPI{}, data: cronData{jobs: []generated.CronJob{job}}}, err: errors.New("dial tcp 192.0.2.1: refused")}
	m.api = reader
	m = m.cronLoaded(m.fetchCron()().(cronLoadedMsg))
	require.Nil(t, m.cron.data.runtimes)
	require.Error(t, m.cron.data.runtimesErr)
	rendered := cronRuntimeDetailText(m, job.UID)
	require.Contains(t, rendered, "Observed runtimes: unavailable (inventory read failed)")
	require.NotContains(t, rendered, "192.0.2.1")
	m = m.cronLoaded(m.fetchCron()().(cronLoadedMsg))
	require.Contains(t, cronRuntimeDetailText(m, job.UID), "Observed runtimes: unavailable (inventory read failed)")

	// No line before a read is attempted, nor for a job that does not execute.
	m.cron.data.runtimesErr = nil
	require.NotContains(t, cronRuntimeDetailText(m, job.UID), "Observed runtimes")
	m.cron.data.runtimesErr = errors.New("unavailable")
	m.cron.data.jobs[0].Definition.Action.Kind = "issue"
	require.NotContains(t, cronRuntimeDetailText(m, job.UID), "Observed runtimes")
}

func TestCronRuntimeRefreshFailureRecovery(t *testing.T) {
	m := cronFixture(t)
	m.width = 120
	uid := m.cron.data.jobs[0].UID
	old := &generated.RuntimeInventory{Inventory: generated.RuntimeInventoryState{State: generated.CronRuntimeInventoryReady}, Runtimes: []generated.Runtime{{Status: generated.CronRuntimeLive}}}
	m.cron.data.runtimes = old
	reader := &cronRuntimeReadTestAPI{cronReadTestAPI: &cronReadTestAPI{KataAPI: &inboxTestAPI{}, data: cronData{jobs: m.cron.data.jobs}}, err: errors.New("unavailable")}
	m.api = reader
	for range 2 {
		m = m.cronLoaded(m.fetchCron()().(cronLoadedMsg))
		require.Same(t, old, m.cron.data.runtimes)
		require.Contains(t, cronRuntimeDetailText(m, uid), "Observed runtimes: 1 live runtime here as of last successful inventory read; last refresh failed")
	}
	reader.err = nil
	reader.inventory = &generated.RuntimeInventory{Inventory: generated.RuntimeInventoryState{State: generated.CronRuntimeInventoryUnknown}}
	m = m.cronLoaded(m.fetchCron()().(cronLoadedMsg))
	require.Same(t, reader.inventory, m.cron.data.runtimes)
	rendered := cronRuntimeDetailText(m, uid)
	require.Contains(t, rendered, "Observed runtimes: unknown (no retained observation history) as of last successful inventory read")
	require.NotContains(t, rendered, "last refresh failed")
}
