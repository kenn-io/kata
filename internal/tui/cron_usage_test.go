package tui

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/pkg/client/generated"
)

// cronUsageSettle delivers each command's messages back through Update until
// no command remains.
func cronUsageSettle(t *testing.T, m Model, cmd tea.Cmd) Model {
	t.Helper()
	for range 8 {
		if cmd == nil {
			return m
		}
		m, cmd = deliverCronReads(m, runCmdTree(cmd))
	}
	t.Fatal("cron commands did not settle")
	return m
}

// With AgentsView off, a run shows no cost and none is read. When the setting
// was never read, the page says why instead of guessing.
func TestCronRunUsageOff(t *testing.T) {
	for _, failed := range []error{nil, errors.New("daemon busy")} {
		m, a := historyFixture(t, nil)
		a.data.projectErr = failed
		m, cmd := updateModel(m, keyRune('r'))
		m = cronUsageSettle(t, m, cmd)
		m = sendRune(m, '3')
		m, cmd = pressEnter(m)
		m = cronUsageSettle(t, m, cmd)
		body := stripANSI(m.viewBody())
		require.Contains(t, body, "runs / "+a.data.runs[0].UID)
		require.NotContains(t, body, "Live cost:")
		require.Equal(t, failed != nil, strings.Contains(body, "project policy: daemon busy"))
		require.Empty(t, a.usageReads)
	}
}

// cronUsageModel opens run A's detail on a daemon that prices runs with
// AgentsView. The loaded runs are A, with two recorded sessions, then B.
func cronUsageModel(t *testing.T, usage generated.RunUsage) (Model, *cronReadTestAPI, tea.Cmd) {
	t.Helper()
	m := cronFixture(t)
	m.sseCh = nil
	data := *m.cron.data
	data.project.AgentsView = true
	run := data.runs[0]
	run.Summary.Sessions = []generated.SessionResponse{
		{Agent: "claude", SessionID: "00000000-0000-4000-8000-000000000001", Step: new("main")},
		{Agent: "codex", SessionID: "00000000-0000-4000-8000-000000000002", Step: new("review")},
	}
	other := run
	other.UID, other.ID = "01ARZ3NDEKTSV4RRFFQ69G5FAZ", 2
	data.runs = []generated.CronRun{run, other}
	a := &cronReadTestAPI{data: data, usage: usage}
	m.api = a
	m, _ = updateModel(m, cronLoadedMsg(data))
	m = sendRune(m, '3')
	m, cmd := updateModel(m, tea.KeyPressMsg{Code: tea.KeyEnter})
	return m, a, cmd
}

// cronUsageRead runs a command and returns the usage reads it made.
func cronUsageRead(cmd tea.Cmd) []tea.Msg {
	var reads []tea.Msg
	for _, msg := range runCmdTree(cmd) {
		if _, ok := msg.(cronUsageMsg); ok {
			reads = append(reads, msg)
		}
	}
	return reads
}

// cronUsageSessions builds the run's two sessions as the daemon reports them;
// each priced session costs cost microdollars from source.
func cronUsageSessions(source string, cost int64, states ...generated.RunSessionState) []generated.RunSession {
	sessions := []generated.RunSession{}
	for i, state := range states {
		session := generated.RunSession{Agent: []string{"claude", "codex"}[i], SessionID: fmt.Sprintf("00000000-0000-4000-8000-00000000000%d", i+1), State: state}
		if state == generated.RunSessionStatePriced {
			session.CostMicrodollars, session.CostSource = new(cost), new(source)
		}
		sessions = append(sessions, session)
	}
	return sessions
}

// The open run's cost through refresh and a newer daemon's state, then the
// stale-result fence: a late answer never replaces a newer one, including an
// answer for an earlier revision of the same run.
func TestCronRunUsageStates(t *testing.T) {
	complete := generated.RunUsage{State: generated.RunUsageStateComplete, CostMicrodollars: new(int64(2410000)), Sessions: cronUsageSessions("reported", 1205000, generated.RunSessionStatePriced, generated.RunSessionStatePriced)}
	for _, name := range []string{"refresh", "newer state", "sessions changed", "incomplete list", "revised after answer", "revised while pending", "leave and reopen", "project", "daemon", "row removed"} {
		t.Run(name, func(t *testing.T) {
			m, a, cmd := cronUsageModel(t, complete)
			switch name {
			case "newer state":
				a.usage.State = "future_state"
			case "sessions changed":
				a.usage.Sessions = a.usage.Sessions[:1]
			case "incomplete list":
				a.usage.State, a.usage.SessionsIncomplete = generated.RunUsageStatePartial, true
				m.cron.data.runs[0].Summary.SessionsIncomplete = new(true)
			}
			first := cronUsageRead(cmd)
			require.Len(t, first, 1)
			body := func() string { return stripANSI(m.viewBody()) }
			// revise loads a later observation of the open run that records a
			// third session, as a reporting executor would, and makes the daemon
			// price all three. It returns the reload's commands.
			revise := func() tea.Cmd {
				data := *m.cron.data
				data.runs = slices.Clone(data.runs)
				run := &data.runs[0]
				run.Revision++
				run.UpdatedAt = run.UpdatedAt.Add(time.Minute)
				run.Summary.Sessions = append(slices.Clone(run.Summary.Sessions), generated.SessionResponse{Agent: "claude", SessionID: "00000000-0000-4000-8000-000000000003", Step: new("fix")})
				third := generated.RunSession{Agent: "claude", SessionID: "00000000-0000-4000-8000-000000000003", State: generated.RunSessionStatePriced, CostMicrodollars: new(int64(1205000)), CostSource: new("reported")}
				a.usage = generated.RunUsage{State: generated.RunUsageStateComplete, CostMicrodollars: new(int64(3615000)), Sessions: append(cronUsageSessions("reported", 1205000, generated.RunSessionStatePriced, generated.RunSessionStatePriced), third)}
				var reload tea.Cmd
				m, reload = updateModel(m, cronLoadedMsg(data))
				return reload
			}
			switch name {
			case "refresh":
				m, _ = updateModel(m, first[0])
				m, cmd = updateModel(m, keyRune('r'))
				require.Contains(t, body(), "$2.41 · refreshing…")
				a.usageErr = errors.New("daemon busy")
				m = cronUsageSettle(t, m, cmd)
				require.Contains(t, body(), "$2.41 · last known (stale) · unavailable: daemon busy · r: refresh")
				a.usageErr = nil
				m, cmd = updateModel(m, keyRune('r'))
				m = cronUsageSettle(t, m, cmd)
				require.Contains(t, body(), "Live cost:  $2.41")
				require.Len(t, a.usageReads, 3)
			case "newer state":
				m, _ = updateModel(m, first[0])
				require.Contains(t, body(), "Live cost:  unavailable: unsupported cron usage state · r: refresh")
			case "sessions changed":
				m, _ = updateModel(m, first[0])
				require.Contains(t, body(), "Live cost:  unavailable: sessions changed · r: refresh")
			case "incomplete list":
				m, _ = updateModel(m, first[0])
				require.Contains(t, body(), "Live cost:  $2.41+ (session list incomplete)")
			case "revised after answer", "revised while pending":
				if name == "revised after answer" {
					m, _ = updateModel(m, first[0])
					require.Contains(t, body(), "Live cost:  $2.41")

				}
				reload := cronUsageRead(revise())
				require.Len(t, reload, 1)
				m, _ = updateModel(m, first[0])
				require.NotContains(t, body(), "$2.41")
				m, _ = updateModel(m, reload[0])
				require.Contains(t, body(), "Live cost:  $3.62")
				require.Len(t, a.usageReads, 2)
			case "leave and reopen":
				// Switch to run B while A's read is pending; A's late answer
				// must not land on B.
				m = sendRune(m, 'h')
				m = sendRune(m, 'j')
				m, cmd = updateModel(m, tea.KeyPressMsg{Code: tea.KeyEnter})
				other := cronUsageRead(cmd)
				require.Len(t, other, 1)
				m, _ = updateModel(m, first[0])
				require.Contains(t, body(), "runs / 01ARZ3NDEKTSV4RRFFQ69G5FAZ")
				require.Contains(t, body(), "Live cost:  loading…")
				m, _ = updateModel(m, other[0])
				require.Contains(t, body(), "Live cost:  $2.41")
				m = sendRune(m, 'h')
				m = sendRune(m, 'k')
				m, cmd = updateModel(m, tea.KeyPressMsg{Code: tea.KeyEnter})
				m, _ = updateModel(m, first[0])
				require.Contains(t, body(), "runs / 01ARZ3NDEKTSV4RRFFQ69G5FAY")
				require.Contains(t, body(), "Live cost:  loading…")
				require.NotContains(t, body(), "press r after it loads")
				latest := cronUsageRead(cmd)
				require.Len(t, latest, 1)
				m, cmd = updateModel(m, keyRune('r'))
				m, _ = updateModel(m, latest[0])
				require.NotContains(t, body(), "$2.41")
				m = cronUsageSettle(t, m, cmd)
				require.Contains(t, body(), "Live cost:  $2.41")
				require.Len(t, a.usageReads, 4)

			case "project", "daemon":
				data := *m.cron.data
				if name == "daemon" {
					m.connGen++
				} else {
					m.scopeGen++
				}
				m, _ = updateModel(m, tea.FocusMsg{})
				m, _ = updateModel(m, first[0])
				require.Equal(t, cronUsage{}, m.cron.usage)
				// Reopening the same run after the reset starts its sequence
				// again, so the old answer differs only by daemon or project.
				data.conn, data.scope = m.connGen, m.scopeGen
				m, _ = updateModel(m, cronLoadedMsg(data))
				m, cmd = updateModel(m, tea.KeyPressMsg{Code: tea.KeyEnter})
				reopened := cronUsageRead(cmd)
				require.Len(t, reopened, 1)
				m, _ = updateModel(m, first[0])
				require.Contains(t, body(), "Live cost:  loading…")
				m, _ = updateModel(m, reopened[0])
				require.Contains(t, body(), "Live cost:  $2.41")
			case "row removed":
				data := *m.cron.data
				data.runs = data.runs[1:]
				m, _ = updateModel(m, cronLoadedMsg(data))
				m, _ = updateModel(m, first[0])
				require.Equal(t, cronUsage{}, m.cron.usage)
			}
		})
	}
}

// Cost text above the links grows and shrinks as it loads, refreshes, and goes
// stale. The selection must stay on its link at any width.
func TestCronRunUsageKeepsSelectedLink(t *testing.T) {
	for _, width := range []int{50, 80} {
		for _, failed := range []string{"", "runs", "project"} {
			t.Run(fmt.Sprint(width, failed), func(t *testing.T) {
				m, a, cmd := cronUsageModel(t, generated.RunUsage{State: generated.RunUsageStatePartial, CostMicrodollars: new(int64(1205000)), Sessions: cronUsageSessions("reported", 1205000, generated.RunSessionStatePriced, generated.RunSessionStateUnpriced)})
				m, _ = updateModel(m, tea.WindowSizeMsg{Width: width, Height: 60})
				workflow := cronRef{cronWorkflows, m.cron.data.workflows[0].UID}
				m = cursorOn(t, m, workflow)
				before := m.cron.stack[0].cursor
				m = cronUsageSettle(t, m, cmd)
				require.Contains(t, stripANSI(m.viewBody()), "codex 00000000: unpriced")
				require.NotEqual(t, before, m.cron.stack[0].cursor)
				switch failed {
				case "runs":
					a.data.runsErr = errors.New("runs read failed")
				case "project":
					a.data.projectErr = errors.New("daemon offline")
				}
				m, cmd = updateModel(m, keyRune('r'))
				m = cronUsageSettle(t, m, cmd)
				require.Equal(t, failed != "", strings.Contains(stripANSI(m.viewBody()), "(stale)"))
				m, _ = pressEnter(m)
				require.Equal(t, workflow, m.cron.stack[len(m.cron.stack)-1].ref)
			})
		}
	}
}

func TestCronRunUsageFromJobHistory(t *testing.T) {
	const uid = "01ARZ3NDEKTSV4RRFFQ69G5FAX"
	shown := historyRun(uid, "succeeded", "Older run", time.Hour)
	m, a := historyFixture(t, map[string]cronTestPage{historyJob + "@": {runs: []generated.CronRun{shown}}})
	m.cron.data.project.AgentsView = true
	a.usage = generated.RunUsage{State: generated.RunUsageStateNoSessions}
	m, cmd := pressEnter(m)
	m = deliverCron(m, cmd)
	m = cursorOn(t, m, cronRef{cronRuns, uid})
	m, cmd = pressEnter(m)
	m = deliverCron(m, cmd)
	require.Equal(t, []string{uid}, a.usageReads)
	require.Contains(t, stripANSI(m.viewBody()), "Live cost:  no sessions")
}

func TestCronRunUsagePinnedHistoryMismatch(t *testing.T) {
	const uid = "01ARZ3NDEKTSV4RRFFQ69G5FAX"
	shown := historyRun(uid, "succeeded", "Older run", time.Hour)
	shown.Summary.Sessions = []generated.SessionResponse{{Agent: "claude", SessionID: "00000000-0000-4000-8000-000000000001"}}
	m, a := historyFixture(t, map[string]cronTestPage{historyJob + "@": {runs: []generated.CronRun{shown}}})
	m.cron.data.project.AgentsView = true
	a.data.project.AgentsView = true
	a.usage = generated.RunUsage{State: generated.RunUsageStateComplete, CostMicrodollars: new(int64(2410000)), Sessions: cronUsageSessions("reported", 1205000, generated.RunSessionStatePriced, generated.RunSessionStatePriced)}
	m, cmd := pressEnter(m)
	m = deliverCron(m, cmd)
	m = cursorOn(t, m, cronRef{cronRuns, uid})
	m, cmd = pressEnter(m)
	// A newer project observation must not replace the history frame while
	// the usage read is pending.
	data := *m.cron.data
	newer := shown
	newer.Revision++
	newer.Summary.Sessions = append(slices.Clone(shown.Summary.Sessions), generated.SessionResponse{Agent: "codex", SessionID: "00000000-0000-4000-8000-000000000002"})
	data.runs = []generated.CronRun{newer}
	m, _ = updateModel(m, cronLoadedMsg(data))
	m = deliverCron(m, cmd)
	body := stripANSI(m.viewBody())
	require.Contains(t, body, "loaded observation, kept on refresh")
	require.Contains(t, body, "unavailable: sessions changed · return to job, refresh history, reopen run")
	require.NotContains(t, body, "r: refresh")
	require.NotContains(t, body, "$2.41")
	require.Equal(t, []string{uid}, a.usageReads)
	// Follow the guidance: refresh the job's history, then reopen the run.
	a.pages[historyJob+"@"] = cronTestPage{runs: []generated.CronRun{newer}}
	m = sendRune(m, 'h')
	m, cmd = updateModel(m, keyRune('r'))
	m = deliverCron(m, cmd)
	m = cursorOn(t, m, cronRef{cronRuns, uid})
	m, cmd = pressEnter(m)
	m = deliverCron(m, cmd)
	require.Contains(t, stripANSI(m.viewBody()), "Live cost:  $2.41")
}

func TestSnapshot_CronRunCost(t *testing.T) {
	defer snapshotInit(t)()
	cost := new(int64(2410000))
	for _, tc := range []struct {
		name  string
		usage generated.RunUsage
	}{
		{"complete", generated.RunUsage{State: generated.RunUsageStateComplete, CostMicrodollars: cost, Sessions: cronUsageSessions("reported", 1205000, generated.RunSessionStatePriced, generated.RunSessionStatePriced)}},
		{"partial", generated.RunUsage{State: generated.RunUsageStatePartial, CostMicrodollars: cost, Estimated: true, Sessions: cronUsageSessions("computed", 2410000, generated.RunSessionStatePriced, generated.RunSessionStateNotFound)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, _, cmd := cronUsageModel(t, tc.usage)
			reads := cronUsageRead(cmd)
			require.Len(t, reads, 1)
			m, _ = updateModel(m, reads[0])
			assertGolden(t, "cron-run-cost-"+tc.name, m.viewBody())
		})
	}
}

func TestCronRunUsageRefreshCoalescesRevision(t *testing.T) {
	for _, late := range []bool{false, true} {
		t.Run(fmt.Sprint(late), func(t *testing.T) {
			usage := generated.RunUsage{State: generated.RunUsageStateComplete, CostMicrodollars: new(int64(2410000)), Sessions: cronUsageSessions("reported", 1205000, generated.RunSessionStatePriced, generated.RunSessionStatePriced)}
			m, a, cmd := cronUsageModel(t, usage)
			first := cronUsageRead(cmd)[0]
			if !late {
				m, _ = updateModel(m, first)
			}
			a.data.runs = slices.Clone(a.data.runs)
			a.data.runs[0].Revision++
			m, cmd = updateModel(m, keyRune('r'))
			m, cmd = deliverCronReads(m, runCmdTree(cmd))
			if late {
				m, _ = updateModel(m, first)
			}
			m = cronUsageSettle(t, m, cmd)
			require.Equal(t, a.data.runs[0].Revision, m.cron.usage.revision)
			require.Contains(t, stripANSI(m.viewBody()), "Live cost:  $2.41")
			require.Len(t, a.usageReads, 2)
		})
	}
}

// A failed read of the runs or of the AgentsView setting keeps the last cost on
// screen as stale. The next read that works prices the run again, with or
// without r.
func TestCronRunUsageRefreshReloadError(t *testing.T) {
	t.Run("runs", func(t *testing.T) { testCronUsageReloadError(t, func(data *cronData) *error { return &data.runsErr }) })
	t.Run("project", func(t *testing.T) {
		testCronUsageReloadError(t, func(data *cronData) *error { return &data.projectErr })
	})
}

func testCronUsageReloadError(t *testing.T, failure func(*cronData) *error) {
	t.Helper()
	usage := generated.RunUsage{State: generated.RunUsageStateComplete, CostMicrodollars: new(int64(2410000)), Sessions: cronUsageSessions("reported", 1205000, generated.RunSessionStatePriced, generated.RunSessionStatePriced)}
	m, a, cmd := cronUsageModel(t, usage)
	m.width = 120
	m = cronUsageSettle(t, m, cmd)
	refresh := func() {
		m, cmd = updateModel(m, keyRune('r'))
		require.Contains(t, stripANSI(m.viewBody()), "Live cost:  $2.41 · refreshing…")
		m = cronUsageSettle(t, m, cmd)
	}
	*failure(&a.data) = errors.New("read failed")
	for range 2 {
		refresh()
		require.False(t, m.cron.usage.loading)
		require.Contains(t, stripANSI(m.viewBody()), "Live cost:  $2.41 · last known (stale) · unavailable: read failed · r: refresh")
		require.Len(t, a.usageReads, 1)
	}
	*failure(&a.data) = nil
	m.cron.events++
	m, cmd = updateModel(m, tea.FocusMsg{})
	m = cronUsageSettle(t, m, cmd)
	require.NotContains(t, stripANSI(m.viewBody()), "stale")
	require.Contains(t, stripANSI(m.viewBody()), "Live cost:  $2.41")
	require.Len(t, a.usageReads, 2)
}
