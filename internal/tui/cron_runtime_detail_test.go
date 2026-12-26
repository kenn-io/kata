package tui

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/tui/tuiclient"
	"go.kenn.io/kata/pkg/client/generated"
)

func TestCronRuntimeDetailText(t *testing.T) {
	live := generated.Runtime{Label: "worker", Adapter: "example", Status: generated.CronRuntimeLive}
	cases := []struct {
		name      string
		options   map[string]any
		inventory generated.RuntimeInventory
		want      string
	}{
		{"unknown", nil, generated.RuntimeInventory{}, "unknown (no retained observation history) as of last successful inventory read"},
		{"measured zero", nil, generated.RuntimeInventory{Runtimes: []generated.Runtime{{Status: generated.CronRuntimeExpired}}}, "0 live runtimes here as of last successful inventory read"},
		{"blank selector", map[string]any{"adapter": "  ", "executor": "\t"}, generated.RuntimeInventory{Runtimes: []generated.Runtime{live}}, "1 live runtime here as of last successful inventory read"},
		{"exact adapter", map[string]any{"adapter": "example", "executor": "different"}, generated.RuntimeInventory{Runtimes: []generated.Runtime{live, {Label: "worker", Adapter: "example", Status: generated.CronRuntimeExpired}, {Label: "different", Adapter: "other", Status: generated.CronRuntimeLive}, {Label: "different", Adapter: "Example", Status: generated.CronRuntimeLive}}}, "1 matching live runtime here as of last successful inventory read"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			job := generated.CronJob{Definition: generated.CronJobDefinitionResponse{Version: 1, Options: tc.options}}
			require.Equal(t, tc.want, observedRuntimesText(&tc.inventory, job))
		})
	}
}

type cronRuntimeReadTestAPI struct {
	*cronReadTestAPI
	inventory *generated.RuntimeInventory
	err       error
	calls     int
	projectID int64
}

func (a *cronRuntimeReadTestAPI) ListCronRuntimes(_ context.Context, projectID int64) (*generated.RuntimeInventory, error) {
	a.calls++
	a.projectID = projectID
	return a.inventory, a.err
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

func TestCronRuntimeDetailFetchOnDemandOnly(t *testing.T) {
	m := cronFixture(t)
	m.width = 120
	job := m.cron.data.jobs[0]
	reader := &cronRuntimeReadTestAPI{
		cronReadTestAPI: &cronReadTestAPI{KataAPI: &inboxTestAPI{}, data: *m.cron.data},
		inventory:       &generated.RuntimeInventory{Runtimes: []generated.Runtime{{Status: generated.CronRuntimeLive}}},
	}
	m.api = newUndoClient(reader)

	// No execute job detail open -> skip ListCronRuntimes.
	var cmd tea.Cmd
	m, cmd = m.cronSync()
	m = deliverCron(m, cmd)
	require.Zero(t, reader.calls)
	require.Nil(t, m.cron.runtimes)

	// Open execute job detail -> fetch ListCronRuntimes without triggering a full cron reload.
	m, cmd = updateModel(m, tea.KeyPressMsg{Code: tea.KeyEnter})
	require.False(t, m.cron.out)
	m = deliverCron(m, cmd)
	require.Equal(t, 1, reader.calls)
	require.Equal(t, m.scope.projectID, reader.projectID)
	require.Contains(t, cronRuntimeDetailText(m, job.UID), "Observed runtimes: 1 live runtime")

	// Move into a run detail and complete a background refresh -> no runtime poll while away.
	m.cron.stack = append(m.cron.stack, cronFrame{ref: cronRef{cronRuns, m.cron.data.runs[0].UID}})
	m.cron.events++
	m, cmd = m.cronSync()
	m = deliverCron(m, cmd)
	require.Equal(t, 1, reader.calls)

	// Return to the execute job detail with h -> cached inventory stays visible and refreshes.
	reader.inventory = &generated.RuntimeInventory{Runtimes: []generated.Runtime{{Status: generated.CronRuntimeLive}, {Status: generated.CronRuntimeLive}}}
	m, cmd = updateModel(m, tea.KeyPressMsg{Text: "h"})
	require.Contains(t, cronRuntimeDetailText(m, job.UID), "Observed runtimes: 1 live runtime")
	m = deliverCron(m, cmd)
	require.Equal(t, 2, reader.calls)
	require.Contains(t, cronRuntimeDetailText(m, job.UID), "Observed runtimes: 2 live runtimes")
}

func TestCronRuntimeDetailUnsupportedAndFailure(t *testing.T) {
	m := cronFixture(t)
	m.width = 120
	job := m.cron.data.jobs[0]
	m.cron.stack = []cronFrame{{ref: cronRef{cronJobs, job.UID}}}

	// 404 from an older daemon reads as unsupported rather than read failure.
	reader := &cronRuntimeReadTestAPI{
		cronReadTestAPI: &cronReadTestAPI{KataAPI: &inboxTestAPI{}, data: *m.cron.data},
		err:             &tuiclient.APIError{Status: http.StatusNotFound, Message: "404 page not found"},
	}
	m.api = newUndoClient(reader)
	var cmd tea.Cmd
	m, cmd = m.cronSyncRuntimes()
	m = deliverCron(m, cmd)
	require.Contains(t, cronRuntimeDetailText(m, job.UID), "Observed runtimes: unsupported (daemon does not report runtimes)")

	// Transport errors stay generic and omit raw host details.
	reader.err = errors.New("dial tcp 192.0.2.1: refused")
	m.cron.events++
	m, cmd = m.cronSyncRuntimes()
	m = deliverCron(m, cmd)
	rendered := cronRuntimeDetailText(m, job.UID)
	require.Contains(t, rendered, "Observed runtimes: unavailable (inventory read failed)")
	require.NotContains(t, rendered, "192.0.2.1")

	// No line before a read is attempted, nor for a notify job.
	m.cron.runtimesErr = nil
	require.NotContains(t, cronRuntimeDetailText(m, job.UID), "Observed runtimes")
	m.cron.runtimesErr = errors.New("unavailable")
	m.cron.data.jobs[0].Definition.Action.Kind = "notify"
	require.NotContains(t, cronRuntimeDetailText(m, job.UID), "Observed runtimes")
}

func TestCronRuntimeRefreshFailureRecovery(t *testing.T) {
	m := cronFixture(t)
	m.width = 120
	uid := m.cron.data.jobs[0].UID
	m.cron.stack = []cronFrame{{ref: cronRef{cronJobs, uid}}}
	old := &generated.RuntimeInventory{Runtimes: []generated.Runtime{{Status: generated.CronRuntimeLive}}}
	m.cron.runtimes = old
	reader := &cronRuntimeReadTestAPI{
		cronReadTestAPI: &cronReadTestAPI{KataAPI: &inboxTestAPI{}, data: *m.cron.data},
		err:             errors.New("unavailable"),
	}
	m.api = reader
	for range 2 {
		m.cron.events++
		var cmd tea.Cmd
		m, cmd = m.cronSyncRuntimes()
		m = deliverCron(m, cmd)
		require.Same(t, old, m.cron.runtimes)
		require.Contains(t, cronRuntimeDetailText(m, uid), "Observed runtimes: 1 live runtime here as of last successful inventory read · last refresh failed")
	}
	reader.err = nil
	reader.inventory = &generated.RuntimeInventory{}
	m.cron.events++
	var cmd tea.Cmd
	m, cmd = m.cronSyncRuntimes()
	m = deliverCron(m, cmd)
	require.Same(t, reader.inventory, m.cron.runtimes)
	rendered := cronRuntimeDetailText(m, uid)
	require.Contains(t, rendered, "Observed runtimes: unknown (no retained observation history) as of last successful inventory read")
	require.NotContains(t, rendered, "last refresh failed")
}

func TestCronRuntimeCoalescesEventsWhilePending(t *testing.T) {
	m := cronFixture(t)
	m.width = 120
	uid := m.cron.data.jobs[0].UID
	m.cron.stack = []cronFrame{{ref: cronRef{cronJobs, uid}}}
	first := &generated.RuntimeInventory{Runtimes: []generated.Runtime{{Status: generated.CronRuntimeLive}}}
	second := &generated.RuntimeInventory{Runtimes: []generated.Runtime{{Status: generated.CronRuntimeLive}, {Status: generated.CronRuntimeLive}}}
	reader := &cronRuntimeReadTestAPI{
		cronReadTestAPI: &cronReadTestAPI{KataAPI: &inboxTestAPI{}, data: *m.cron.data},
		inventory:       first,
	}
	m.api = newUndoClient(reader)

	// Start the first read; hold its response while cron events arrive.
	m, firstCmd := m.cronSyncRuntimes()
	require.NotNil(t, firstCmd)
	require.True(t, m.cron.runtimesOut)

	// Events while pending must not launch overlapping reads.
	m.cron.events++
	m, overlapCmd := m.cronSyncRuntimes()
	require.Nil(t, overlapCmd)
	m.cron.events++
	m, overlapCmd = m.cronSyncRuntimes()
	require.Nil(t, overlapCmd)

	// Completing the first read still updates the view and triggers one follow-up read.
	firstMsg := firstCmd()
	require.Equal(t, 1, reader.calls)
	reader.inventory = second
	m, followUpCmd := updateModel(m, firstMsg)
	require.Same(t, first, m.cron.runtimes)
	require.Contains(t, cronRuntimeDetailText(m, uid), "Observed runtimes: 1 live runtime")
	require.True(t, m.cron.runtimesOut)

	// Follow-up read lands with latest state and settles with no extra request.
	m = deliverCron(m, followUpCmd)
	require.Equal(t, 2, reader.calls)
	require.Same(t, second, m.cron.runtimes)
	require.Contains(t, cronRuntimeDetailText(m, uid), "Observed runtimes: 2 live runtimes")
	require.False(t, m.cron.runtimesOut)
}
