package tui

import (
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/tui/tuiclient"
	"go.kenn.io/kata/pkg/client/generated"
)

const cronStatsJobUID = "01ARZ3NDEKTSV4RRFFQ69G5FAV"

// cronStatsFixture is the spec's synthetic 30-day response.
func cronStatsFixture(scanned int64) *generated.CronRunStatsResponseBody {
	return &generated.CronRunStatsResponseBody{
		ProjectUID: "01J00000000000000000000001", JobUID: new(cronStatsJobUID),
		Window:              generated.CronRunStatsWindow{Since: snapshotFixedNow.AddDate(0, 0, -30), Until: snapshotFixedNow},
		Scanned:             scanned,
		ByStatus:            map[string]int64{"running": 1, "succeeded": 36, "failed": 3, "cancelled": 2, "unknown": 0},
		SuccessRate:         new(0.9231),
		DurationSeconds:     &generated.DurationStats{Count: 39, Min: 41, Median: 192, P95: 520, Max: 611},
		ConsecutiveFailures: 3,
	}
}

// cronStatsModel is the job fixture with a read double that answers
// statistics and job history per job UID.
func cronStatsModel(t *testing.T) (Model, *cronReadTestAPI) {
	t.Helper()
	m := cronFixture(t)
	m.sseCh = nil
	a := &cronReadTestAPI{
		KataAPI: &inboxTestAPI{},
		data:    *m.cron.data,
		pages:   map[string]cronTestPage{cronStatsJobUID + "@": {runs: m.cron.data.runs}},
		stats:   map[string]*generated.CronRunStatsResponseBody{cronStatsJobUID: cronStatsFixture(42)},
	}
	m.api = a
	return m, a
}

// runCmdTreeConcurrently runs each command of a tree in its own goroutine,
// as Bubble Tea does, and sends every result to out.
func runCmdTreeConcurrently(cmd tea.Cmd, out chan<- tea.Msg) {
	if cmd == nil {
		return
	}
	go func() {
		msg := cmd()
		if batch, ok := msg.(tea.BatchMsg); ok {
			for _, inner := range batch {
				runCmdTreeConcurrently(inner, out)
			}
			return
		}
		out <- msg
	}()
}

func cronDetailText(m Model) string {
	_, _, lines := cronScreen(m)
	return cronHistoryLinesText(lines)
}

func cronStatsLine(t *testing.T, m Model) string {
	t.Helper()
	for line := range strings.SplitSeq(cronDetailText(m), "\n") {
		if strings.HasPrefix(line, "30d:") || strings.HasPrefix(line, "Since:") {
			return line
		}
	}
	t.Fatalf("no statistics line in job detail:\n%s", cronDetailText(m))
	return ""
}

func requireCronJobDetailIntact(t *testing.T, m Model) {
	t.Helper()
	text := cronDetailText(m)
	for _, want := range []string{"State:    enabled", "Schedule: Daily 07:00 · 0 7 * * *", "Workflow: Summary flow", "Definition", "Run history of this job", "Sample: 1 observation"} {
		require.Contains(t, text, want)
	}
}

func TestCronJobStatsLine(t *testing.T) {
	t.Run("loads when the detail opens", func(t *testing.T) {
		m, a := cronStatsModel(t)
		m, cmd := updateModel(m, tea.KeyPressMsg{Code: tea.KeyEnter})
		require.Equal(t, "30d:      loading…", cronStatsLine(t, m))
		m = deliverCron(m, cmd)
		require.True(t, strings.HasPrefix(cronStatsLine(t, m), "30d:      42 runs"), cronStatsLine(t, m))
		require.Equal(t, []string{cronStatsJobUID}, a.statsUIDs)
		requireCronJobDetailIntact(t, m)
		_, cmd = m.cronSync()
		require.Nil(t, cmd, "a loaded line is not re-read")
	})
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"unsupported daemon", tuiclient.APIVersionError{Requirement: "run statistics require daemon API 0.89.0 or newer"}, "30d:      needs daemon API 0.89.0 or newer"},
		{"failed read", errors.New("stats read failed"), "30d:      unavailable"},
		{"transport failure", errors.New("Get http://daemon.example:7777/api/v1/projects/7/cron/runs/stats: connection refused"), "30d:      unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, a := cronStatsModel(t)
			a.statsErr = tc.err
			m, cmd := updateModel(m, tea.KeyPressMsg{Code: tea.KeyEnter})
			m = deliverCron(m, cmd)
			require.Equal(t, tc.want, cronStatsLine(t, m))
			requireCronJobDetailIntact(t, m)
		})
	}
	t.Run("ignores a result for a job no longer open", func(t *testing.T) {
		m, a := cronStatsModel(t)
		other := m.cron.data.jobs[0]
		other.UID, other.Name, other.ID = "01ARZ3NDEKTSV4RRFFQ69G5FBA", "Weekly summary", 9
		data := *m.cron.data
		data.jobs = append(slices.Clone(data.jobs), other)
		m, _ = updateModel(m, cronLoadedMsg(data))
		a.data = data
		a.stats[other.UID] = cronStatsFixture(7)
		m, first := updateModel(m, tea.KeyPressMsg{Code: tea.KeyEnter})
		m = sendRune(m, 'h')
		m = sendRune(m, 'j')
		m, second := updateModel(m, tea.KeyPressMsg{Code: tea.KeyEnter})
		require.Equal(t, other.UID, m.cron.stack[0].ref.uid)
		m = deliverCron(m, second)
		m = deliverCron(m, first)
		require.True(t, strings.HasPrefix(cronStatsLine(t, m), "30d:      7 runs"), cronStatsLine(t, m))
	})
	t.Run("rereads when the same job is reopened", func(t *testing.T) {
		m, a := cronStatsModel(t)
		a.statsErr = errors.New("offline")
		m, cmd := updateModel(m, tea.KeyPressMsg{Code: tea.KeyEnter})
		m = deliverCron(m, cmd)
		require.Equal(t, "30d:      unavailable", cronStatsLine(t, m))
		// The service recovers: reopening reads again instead of keeping the notice.
		a.statsErr = nil
		m = sendRune(m, 'h')
		m, cmd = updateModel(m, tea.KeyPressMsg{Code: tea.KeyEnter})
		require.Equal(t, "30d:      loading…", cronStatsLine(t, m))
		m = deliverCron(m, cmd)
		require.True(t, strings.HasPrefix(cronStatsLine(t, m), "30d:      42 runs"), cronStatsLine(t, m))
		// A reply that arrives after leaving is not shown on return.
		a.stats[cronStatsJobUID] = cronStatsFixture(43)
		m = sendRune(m, 'h')
		m, late := updateModel(m, tea.KeyPressMsg{Code: tea.KeyEnter})
		m = sendRune(m, 'h')
		m = deliverCron(m, late)
		m, cmd = updateModel(m, tea.KeyPressMsg{Code: tea.KeyEnter})
		require.Equal(t, "30d:      loading…", cronStatsLine(t, m))
		m = deliverCron(m, cmd)
		require.True(t, strings.HasPrefix(cronStatsLine(t, m), "30d:      43 runs"), cronStatsLine(t, m))
		require.Len(t, a.statsUIDs, 4)
	})
	t.Run("refreshes with the run refresh", func(t *testing.T) {
		m, a := cronStatsModel(t)
		m, cmd := updateModel(m, tea.KeyPressMsg{Code: tea.KeyEnter})
		m = deliverCron(m, cmd)
		a.stats[cronStatsJobUID] = cronStatsFixture(43)
		m, cmd = updateModel(m, keyRune('r'))
		require.NotNil(t, cmd)
		require.True(t, strings.HasPrefix(cronStatsLine(t, m), "30d:      42 runs"), "the old line stays during the refresh")
		m = deliverCron(m, cmd)
		require.True(t, strings.HasPrefix(cronStatsLine(t, m), "30d:      43 runs"), cronStatsLine(t, m))
		require.Equal(t, []string{cronStatsJobUID, cronStatsJobUID}, a.statsUIDs)
		a.statsErr = errors.New("offline")
		m, cmd = updateModel(m, keyRune('r'))
		m = deliverCron(m, cmd)
		require.Equal(t, "30d:      unavailable", cronStatsLine(t, m), "a failed refresh replaces the line")
	})
	t.Run("opens during a stalled list read", func(t *testing.T) {
		m, a := cronStatsModel(t)
		m, stalled := updateModel(m, keyRune('r'))
		require.NotNil(t, stalled)
		m, cmd := updateModel(m, tea.KeyPressMsg{Code: tea.KeyEnter})
		require.NotNil(t, cmd, "opening the detail reads statistics without waiting for the list read")
		m = deliverCron(m, cmd)
		require.Zero(t, a.calls, "only the statistics and job history were read")
		require.True(t, strings.HasPrefix(cronStatsLine(t, m), "30d:      42 runs"), cronStatsLine(t, m))
		_, cmd = updateModel(m, runCmdTree(stalled)[0])
		require.Nil(t, cmd, "the list answer does not read the statistics again")
		require.Len(t, a.statsUIDs, 1)
	})
	t.Run("a newer refresh supersedes the older reply", func(t *testing.T) {
		m, a := cronStatsModel(t)
		m, cmd := updateModel(m, tea.KeyPressMsg{Code: tea.KeyEnter})
		m = deliverCron(m, cmd)
		a.stats[cronStatsJobUID] = cronStatsFixture(43)
		m, older := updateModel(m, keyRune('r'))
		var stats tea.Msg
		for _, msg := range runCmdTree(older) {
			if _, ok := msg.(cronStatsMsg); ok {
				stats = msg
			}
		}
		require.NotNil(t, stats)
		a.stats[cronStatsJobUID] = cronStatsFixture(44)
		// A second refresh starts a newer read and fences off the first reply.
		m, newer := updateModel(m, keyRune('r'))
		require.NotNil(t, newer)
		m, _ = updateModel(m, stats)
		require.True(t, strings.HasPrefix(cronStatsLine(t, m), "30d:      42 runs"), "the superseded reply is not shown: %s", cronStatsLine(t, m))
		m = deliverCron(m, newer)
		require.True(t, strings.HasPrefix(cronStatsLine(t, m), "30d:      44 runs"), cronStatsLine(t, m))
	})
	t.Run("reads only a job the detail can show", func(t *testing.T) {
		m, a := cronStatsModel(t)
		m, cmd := updateModel(m, tea.KeyPressMsg{Code: tea.KeyEnter})
		m = deliverCron(m, cmd)
		a.data.jobs = nil
		m, cmd = updateModel(m, keyRune('r'))
		m = deliverCron(m, cmd)
		require.Contains(t, stripANSI(m.viewBody()), "no longer in the loaded data")
		reads := len(a.statsUIDs)
		m, cmd = updateModel(m, keyRune('r'))
		deliverCron(m, cmd)
		require.Len(t, a.statsUIDs, reads, "no read for a job absent from the loaded data")
	})
	t.Run("a stalled read does not hold the run refresh", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			m, a := cronStatsModel(t)
			m, cmd := updateModel(m, tea.KeyPressMsg{Code: tea.KeyEnter})
			m = deliverCron(m, cmd)
			a.data.jobs = slices.Clone(a.data.jobs)
			a.data.jobs[0].Name = "New title"
			a.stats[cronStatsJobUID] = cronStatsFixture(43)
			gate := make(chan struct{})
			release := sync.OnceFunc(func() { close(gate) })
			t.Cleanup(release)
			a.statsGate = gate
			m, cmd = updateModel(m, keyRune('r'))
			out := make(chan tea.Msg, 8)
			runCmdTreeConcurrently(cmd, out)
			// Wait until the stats read blocks on the gate and the others finish.
			synctest.Wait()
			// Both the project refresh and job history answer while stats is gated.
			var sawLoaded, sawHistory bool
			for range 2 {
				select {
				case msg := <-out:
					switch msg.(type) {
					case cronLoadedMsg:
						sawLoaded = true
					case cronHistoryMsg:
						sawHistory = true
					default:
						t.Fatalf("expected project or history refresh first, got %T", msg)
					}
					m, _ = updateModel(m, msg)
				default:
					t.Fatal("refresh stalled behind statistics")
				}
			}
			require.True(t, sawLoaded && sawHistory)
			require.Contains(t, stripANSI(m.viewBody()), "New title")
			require.True(t, strings.HasPrefix(cronStatsLine(t, m), "30d:      42 runs"), cronStatsLine(t, m))
			release()
			m, _ = updateModel(m, <-out)
			require.True(t, strings.HasPrefix(cronStatsLine(t, m), "30d:      43 runs"), cronStatsLine(t, m))
		})
	})
	t.Run("wrapping statistics keeps the selected run", func(t *testing.T) {
		m, _ := cronStatsModel(t)
		m.width = 40
		m, cmd := updateModel(m, tea.KeyPressMsg{Code: tea.KeyEnter})
		var histMsg, statsMsg tea.Msg
		for _, msg := range runCmdTree(cmd) {
			switch msg.(type) {
			case cronHistoryMsg:
				histMsg = msg
			case cronStatsMsg:
				statsMsg = msg
			}
		}
		require.NotNil(t, histMsg)
		require.NotNil(t, statsMsg)
		m, _ = updateModel(m, histMsg)
		selected := cronRef{cronRuns, m.cron.data.runs[0].UID}
		m = cursorOn(t, m, selected)
		beforeCursor := *m.cronCursor()
		m, _ = updateModel(m, statsMsg)
		_, _, lines := cronScreen(m)
		require.Equal(t, selected, lines[*m.cronCursor()].target)
		require.Greater(t, *m.cronCursor(), beforeCursor, "wrapped 30d line shifted the run down and cursor followed it")
	})
	t.Run("workflow detail has no line", func(t *testing.T) {
		m, a := cronStatsModel(t)
		m = sendRune(m, '4')
		m, cmd := updateModel(m, tea.KeyPressMsg{Code: tea.KeyEnter})
		m = deliverCron(m, cmd)
		require.NotContains(t, cronDetailText(m), "30d:")
		require.Empty(t, a.statsUIDs)
	})
}
