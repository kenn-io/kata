package tui

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/tui/tuiclient"
	"go.kenn.io/kata/pkg/client/generated"
)

type cronTestPage struct {
	runs []generated.CronRun
	next string
	err  error
}

func (a *cronReadTestAPI) ListCronJobRuns(_ context.Context, id int64, job, before string, limit int64) ([]generated.CronRun, string, error) {
	if id != 7 || limit != cronJobPageSize {
		return nil, "", fmt.Errorf("unexpected project %d or limit %d", id, limit)
	}
	key := job + "@" + before
	a.jobReads = append(a.jobReads, key)
	page := a.pages[key]
	return slices.Clone(page.runs), page.next, page.err
}

const historyJob = "01ARZ3NDEKTSV4RRFFQ69G5FAV"

func historyRun(uid, status, message string, age time.Duration) generated.CronRun {
	at := snapshotFixedNow.Add(-age)
	return generated.CronRun{UID: uid, ProjectID: 7, JobUID: new(historyJob), JobName: new("Daily summary"),
		Status: status, CreatedAt: at, UpdatedAt: at, Summary: generated.SummaryResponse{Version: 1, Message: new(message)}}
}

func historyFixture(t *testing.T, pages map[string]cronTestPage) (Model, *cronReadTestAPI) {
	t.Helper()
	m := cronFixture(t)
	m.width, m.height = 120, 80
	m.sseCh = nil
	a := &cronReadTestAPI{KataAPI: &inboxTestAPI{}, data: *m.cron.data, pages: pages}
	m.api = a
	return m, a
}

// historyView is the open detail's text and its run and page targets.
func historyView(m Model) (string, []cronRef) {
	_, _, lines := cronScreen(m)
	var refs []cronRef
	for _, l := range lines {
		if (l.target.kind == cronRuns || l.target.kind < 0) && (len(refs) == 0 || refs[len(refs)-1] != l.target) {
			refs = append(refs, l.target)
		}
	}
	return cronHistoryLinesText(lines), refs
}

// withJobHistory answers the open job's pending read with one final page.
func withJobHistory(m Model, runs []generated.CronRun) Model {
	h := m.cronTopHistory()
	m, _ = updateModel(m, cronHistoryMsg{conn: m.connGen, scope: m.scopeGen, seq: h.seq, runs: runs})
	return m
}

func pressEnter(m Model) (Model, tea.Cmd) { return updateModel(m, tea.KeyPressMsg{Code: tea.KeyEnter}) }

func TestCronJobDetailPagesOlderRuns(t *testing.T) {
	m, a := historyFixture(t, map[string]cronTestPage{
		historyJob + "@": {runs: []generated.CronRun{historyRun("r3", "failed", "Newest", time.Hour), historyRun("r2", "succeeded", "Middle", 2*time.Hour)}, next: "r2"},
		// Older than the project's newest 100 runs, so the broad sample lacks it.
		historyJob + "@r2": {runs: []generated.CronRun{historyRun("r1", "succeeded", "Oldest page", 900*time.Hour)}},
	})
	// The newest 100 project runs all belong to another job.
	sample := m.cron.data.runs[0]
	m.cron.data.runs = nil
	for i := range 100 {
		r := sample
		r.UID, r.JobUID = fmt.Sprintf("other-%03d", i), new("other-job")
		m.cron.data.runs = append(m.cron.data.runs, r)
	}
	m, cmd := pressEnter(m)
	text, _ := historyView(m)
	require.Contains(t, text, "Loading this job's runs…")
	require.Contains(t, stripANSI(renderCron(m)), "loading…")
	m = deliverCron(m, cmd)
	require.Equal(t, []string{historyJob + "@"}, a.jobReads)
	require.Zero(t, a.calls, "opening a job reads only that job")
	text, refs := historyView(m)
	// The server reports a cursor even after a full final page, so the
	// coverage line must not claim that older runs exist.
	require.Contains(t, text, "Loaded 2 runs · older runs may be available\n")
	require.NotContains(t, text, "older runs not loaded")
	require.Contains(t, text, "Sample: 2 observations")
	require.Contains(t, text, "Order: SF")
	require.Contains(t, text, "↵ Load older runs")
	require.Equal(t, []cronRef{{cronRuns, "r3"}, {cronRuns, "r2"}, {cronLoadOlder, historyJob}}, refs)

	m = cursorOn(t, m, cronRef{cronLoadOlder, historyJob})
	require.Contains(t, stripANSI(renderCron(m)), "▶ ↵ Load older runs")
	m, cmd = pressEnter(m)
	require.Contains(t, stripANSI(renderCron(m)), "▶ Loading older runs…")
	text, _ = historyView(m)
	require.Contains(t, text, "Loading older runs…")
	require.Contains(t, text, "Sample: 2 observations")
	m = deliverCron(m, cmd)
	require.Equal(t, []string{historyJob + "@", historyJob + "@r2"}, a.jobReads)
	text, refs = historyView(m)
	require.Contains(t, text, "no older runs reported · older pages are as read")
	require.Contains(t, text, "Sample: 3 observations")
	require.Contains(t, text, "Order: SSF")
	require.Contains(t, text, "End of run history")
	require.NotContains(t, text, "Load older")
	require.Equal(t, []cronRef{{cronRuns, "r3"}, {cronRuns, "r2"}, {cronRuns, "r1"}}, refs)
	require.Contains(t, stripANSI(renderCron(m)), "▶ succeeded · ")
	m, _ = pressEnter(m)
	require.Contains(t, stripANSI(m.viewBody()), "Oldest page")
}

type cronReloadReadAPI struct {
	*cronReadTestAPI
	projectRunReads int
}

func (a *cronReloadReadAPI) ListCronRuns(ctx context.Context, id int64) (tuiclient.CronRunPage, error) {
	a.projectRunReads++
	return a.cronReadTestAPI.ListCronRuns(ctx, id)
}

func TestCronJobDetailReloadReadsOnlySelectedJob(t *testing.T) {
	m, fixture := historyFixture(t, map[string]cronTestPage{
		historyJob + "@":   {runs: []generated.CronRun{historyRun("r2", "running", "Newest", time.Hour)}, next: "r2"},
		historyJob + "@r2": {runs: []generated.CronRun{historyRun("r1", "succeeded", "Older", 2*time.Hour)}},
	})
	a := &cronReloadReadAPI{cronReadTestAPI: fixture}
	m.api = a
	m, cmd := pressEnter(m)
	m = deliverCron(m, cmd)
	m = cursorOn(t, m, cronRef{cronLoadOlder, historyJob})
	m, cmd = pressEnter(m)
	m = deliverCron(m, cmd)
	m, cmd = updateModel(m, tea.KeyPressMsg{Code: 'r', Text: "r"})
	m = deliverCron(m, cmd)
	require.Equal(t, []string{historyJob + "@", historyJob + "@r2", historyJob + "@"}, a.jobReads)
	require.Zero(t, a.projectRunReads, "job reload must not read project-wide runs")
	text, refs := historyView(m)
	require.Contains(t, text, "Sample: 1 observation")
	require.Equal(t, []cronRef{{cronRuns, "r2"}, {cronLoadOlder, historyJob}}, refs)
}

func TestCronJobHistoryFailuresRetryTheSameCursor(t *testing.T) {
	t.Run("older page", func(t *testing.T) {
		m, a := historyFixture(t, map[string]cronTestPage{
			historyJob + "@":   {runs: []generated.CronRun{historyRun("r3", "failed", "Newest", time.Hour), historyRun("r2", "succeeded", "Middle", 2*time.Hour)}, next: "r2"},
			historyJob + "@r2": {err: errors.New("offline")},
		})
		m, cmd := pressEnter(m)
		m = deliverCron(m, cmd)
		m = cursorOn(t, m, cronRef{cronLoadOlder, historyJob})
		m, cmd = pressEnter(m)
		m = deliverCron(m, cmd)
		text, refs := historyView(m)
		require.Contains(t, text, "Older runs unavailable: offline · ↵ retries")
		require.Contains(t, text, "Loaded 2 runs · older runs may be available\n")

		require.Equal(t, []cronRef{{cronRuns, "r3"}, {cronRuns, "r2"}, {cronLoadOlder, historyJob}}, refs)
		a.pages[historyJob+"@r2"] = cronTestPage{runs: []generated.CronRun{historyRun("r1", "succeeded", "Oldest page", 900*time.Hour)}}
		m, cmd = pressEnter(m)
		require.Contains(t, func() string { s, _ := historyView(m); return s }(), "Loading older runs…")
		m = deliverCron(m, cmd)
		require.Equal(t, []string{historyJob + "@", historyJob + "@r2", historyJob + "@r2"}, a.jobReads)
		text, _ = historyView(m)

		require.NotContains(t, text, "unavailable")
	})
	t.Run("newest page", func(t *testing.T) {
		m, a := historyFixture(t, map[string]cronTestPage{historyJob + "@": {err: errors.New("offline")}})
		m, cmd := pressEnter(m)
		m = deliverCron(m, cmd)
		text, refs := historyView(m)
		require.Contains(t, text, "This job's runs · unavailable: offline · ↵ retries")
		require.NotContains(t, text, "Sample:")
		require.Equal(t, []cronRef{{cronReloadNewest, historyJob}}, refs)
		a.pages[historyJob+"@"] = cronTestPage{}
		m = cursorOn(t, m, cronRef{cronReloadNewest, historyJob})
		m, cmd = pressEnter(m)
		m = deliverCron(m, cmd)
		require.Equal(t, []string{historyJob + "@", historyJob + "@"}, a.jobReads)
		text, refs = historyView(m)
		require.Contains(t, text, "No runs recorded for this job")
		require.NotContains(t, text, "Sample:")
		require.Empty(t, refs)
	})
}

func TestCronJobHistoryStaleReplies(t *testing.T) {
	t.Run("stale and superseded replies", func(t *testing.T) {
		const other = "01ARZ3NDEKTSV4RRFFQ69G5FAX"
		m, a := historyFixture(t, map[string]cronTestPage{
			historyJob + "@": {runs: []generated.CronRun{historyRun("r3", "failed", "Selected newest", time.Hour)}, next: "r3"},
			other + "@":      {runs: []generated.CronRun{historyRun("o2", "succeeded", "Other newest", time.Hour)}, next: "o2"},
			other + "@o2":    {runs: []generated.CronRun{historyRun("o1", "succeeded", "Other older", 2*time.Hour)}},
		})
		second := m.cron.data.jobs[0]
		second.UID, second.Name = other, "Weekly digest"
		m.cron.data.jobs = append(slices.Clone(m.cron.data.jobs), second)
		a.data.jobs = m.cron.data.jobs

		m, first := pressEnter(m)
		m = sendRune(m, 'h')
		m = sendRune(m, 'j')
		m, cmd := pressEnter(m)
		require.Contains(t, stripANSI(m.viewBody()), "jobs / Weekly digest")
		m = deliverCron(m, first)
		text, _ := historyView(m)
		require.Contains(t, text, "Loading this job's runs…", "the first job's reply must not fill the second job")
		require.NotContains(t, text, "Selected newest")
		m = deliverCron(m, cmd)
		text, _ = historyView(m)
		require.Contains(t, text, "Other newest")

		// Refresh supersedes an older page that is still in flight.
		m = cursorOn(t, m, cronRef{cronLoadOlder, other})
		m, older := pressEnter(m)
		a.pages[other+"@"] = cronTestPage{runs: []generated.CronRun{historyRun("o3", "running", "Other refreshed", 0)}, next: "o3"}
		m, refresh := updateModel(m, keyRune('r'))
		m = deliverCron(m, older)
		text, _ = historyView(m)
		require.NotContains(t, text, "Other older")
		m = deliverCron(m, refresh)
		text, _ = historyView(m)
		require.Contains(t, text, "Other refreshed")
		require.NotContains(t, text, "Other newest")

		// A reply with a live sequence must still match both generations.
		m = cursorOn(t, m, cronRef{cronLoadOlder, other})
		m, older = pressEnter(m)
		msg := older().(cronHistoryMsg)
		for _, stale := range []cronHistoryMsg{
			{conn: msg.conn - 1, scope: msg.scope, seq: msg.seq, runs: msg.runs},
			{conn: msg.conn, scope: msg.scope - 1, seq: msg.seq, runs: msg.runs},
		} {
			before := *m.cronTopHistory()
			m, _ = updateModel(m, stale)
			require.Equal(t, before, *m.cronTopHistory())
		}
	})
	t.Run("newest refresh blocks older", func(t *testing.T) {
		useInstantTicks(t)
		m, a := historyFixture(t, map[string]cronTestPage{
			historyJob + "@": {runs: []generated.CronRun{historyRun("r2", "running", "Newest", time.Hour)}, next: "r2"},
		})
		m, cmd := pressEnter(m)
		m = deliverCron(m, cmd)
		a.pages[historyJob+"@"] = cronTestPage{runs: []generated.CronRun{historyRun("r3", "running", "Brand new", 0), historyRun("r2", "succeeded", "Newest", time.Hour)}, next: "r2"}
		m, refresh := updateModel(m, eventReceivedMsg{eventType: "cron.run.observed", projectID: 7})
		text, refs := historyView(m)
		require.Contains(t, text, "Refreshing this job's runs…")
		require.NotContains(t, refs, cronRef{cronLoadOlder, historyJob}, "loading older must wait for the newest page")
		m = deliverCron(m, refresh)
		text, refs = historyView(m)
		require.Contains(t, text, "Brand new")
		require.Contains(t, refs, cronRef{cronLoadOlder, historyJob})
		require.Len(t, a.jobReads, 2)
	})
}

func TestCronJobHistoryFreshness(t *testing.T) {
	t.Run("event refreshes newest", func(t *testing.T) {
		useInstantTicks(t)
		m, a := historyFixture(t, map[string]cronTestPage{
			historyJob + "@":   {runs: []generated.CronRun{historyRun("r2", "running", "Newest", time.Hour)}, next: "r2"},
			historyJob + "@r2": {runs: []generated.CronRun{historyRun("r1", "succeeded", "Older", 2*time.Hour)}},
		})
		event := eventReceivedMsg{eventType: "cron.run.observed", projectID: 7}
		m, cmd := pressEnter(m)
		m = deliverCron(m, cmd)
		a.pages[historyJob+"@"] = cronTestPage{runs: []generated.CronRun{historyRun("r2", "succeeded", "Newest", time.Hour)}, next: "r2"}
		m, cmd = updateModel(m, event)
		m = deliverCron(m, cmd)
		require.Equal(t, 1, a.calls, "the project sample still refreshes")
		require.Equal(t, []string{historyJob + "@", historyJob + "@"}, a.jobReads)
		text, _ := historyView(m)
		require.Contains(t, text, "succeeded 1 · failed 0 · cancelled 0 · running 0")
	})
	t.Run("event after older pages", func(t *testing.T) {
		useInstantTicks(t)
		m, a := historyFixture(t, map[string]cronTestPage{
			historyJob + "@":   {runs: []generated.CronRun{historyRun("r2", "running", "Newest", time.Hour)}, next: "r2"},
			historyJob + "@r2": {runs: []generated.CronRun{historyRun("r1", "succeeded", "Older", 2*time.Hour)}},
		})
		m, cmd := pressEnter(m)
		m = deliverCron(m, cmd)
		m = cursorOn(t, m, cronRef{cronLoadOlder, historyJob})
		m, cmd = pressEnter(m)
		m = deliverCron(m, cmd)
		text, _ := historyView(m)
		require.NotContains(t, text, "Complete:", "separately read pages are not an exhaustive snapshot")
		require.Contains(t, text, "no older runs reported · older pages are as read")
		require.NotContains(t, text, "Stale:")

		m, cmd = updateModel(m, eventReceivedMsg{eventType: "cron.run.observed", projectID: 7})
		m = deliverCron(m, cmd)
		require.Len(t, a.jobReads, 2)
		text, refs := historyView(m)
		require.Contains(t, text, "Runs may have changed since loading; r reloads")
		require.Equal(t, []cronRef{{cronRuns, "r2"}, {cronRuns, "r1"}}, refs)

		require.Contains(t, text, "Sample: 2 observations")
	})
	t.Run("initial event and failed refresh", func(t *testing.T) {
		useInstantTicks(t)
		m, a := historyFixture(t, map[string]cronTestPage{
			historyJob + "@":   {runs: []generated.CronRun{historyRun("r2", "running", "First", time.Hour)}, next: "r2"},
			historyJob + "@r2": {runs: []generated.CronRun{historyRun("r1", "failed", "Older", 2*time.Hour)}},
		})
		m, first := pressEnter(m)
		// A real event during the initial read must trigger another read after it finishes.
		m, eventCmd := updateModel(m, eventReceivedMsg{eventType: "cron.run.observed", projectID: 7})
		m = deliverCron(m, eventCmd)
		firstReplies := runCmdTree(first)
		var firstHistory cronHistoryMsg
		var found bool
		for _, msg := range firstReplies {
			if h, ok := msg.(cronHistoryMsg); ok {
				firstHistory, found = h, true
			}
		}
		require.True(t, found, "opening a job detail must start its history read")
		a.pages[historyJob+"@"] = cronTestPage{runs: []generated.CronRun{historyRun("r2", "succeeded", "Updated observation", time.Hour)}, next: "r2"}
		m, followup := updateModel(m, firstHistory)
		require.True(t, m.cronTopHistory().out)
		followupReplies := runCmdTree(followup)
		var followupHistory cronHistoryMsg
		found = false
		for _, msg := range followupReplies {
			if h, ok := msg.(cronHistoryMsg); ok {
				followupHistory, found = h, true
			}
		}
		require.True(t, found, "follow-up refresh must return a history reply")
		m, afterReply := updateModel(m, followupHistory)
		runCmdTree(afterReply)
		require.Equal(t, []string{historyJob + "@", historyJob + "@"}, a.jobReads)
		require.Contains(t, stripANSI(renderCron(m)), "Updated observation")
		require.Contains(t, stripANSI(renderCron(m)), "succeeded 1 · failed 0 · cancelled 0 · running 0")
		require.NotContains(t, stripANSI(renderCron(m)), "Refreshing this job's runs…")
		require.Equal(t, m.cron.runEvents, m.cronTopHistory().successful)
		// Failed automatic refresh is attempted once, preserves data and does not claim freshness.
		a.pages[historyJob+"@"] = cronTestPage{err: errors.New("offline")}
		m, cmd := updateModel(m, eventReceivedMsg{eventType: "cron.run.observed", projectID: 7})
		m = deliverCron(m, cmd)
		reads := len(a.jobReads)
		m, cmd = updateModel(m, tea.FocusMsg{})
		m = deliverCron(m, cmd)
		require.Len(t, a.jobReads, reads)
		require.Contains(t, func() string { s, _ := historyView(m); return s }(), "Refresh unavailable: offline")
		m = cursorOn(t, m, cronRef{cronLoadOlder, historyJob})
		m, cmd = pressEnter(m)
		m = deliverCron(m, cmd)
		text, _ := historyView(m)
		require.Contains(t, text, "Runs may have changed since loading")
	})
	t.Run("event during older read", func(t *testing.T) {
		useInstantTicks(t)
		m, a := historyFixture(t, map[string]cronTestPage{
			historyJob + "@":   {runs: []generated.CronRun{historyRun("r2", "running", "First", time.Hour)}, next: "r2"},
			historyJob + "@r2": {runs: []generated.CronRun{historyRun("r1", "failed", "Older", 2*time.Hour)}},
		})
		m, cmd := pressEnter(m)
		m = deliverCron(m, cmd)
		m = cursorOn(t, m, cronRef{cronLoadOlder, historyJob})
		m, older := pressEnter(m)
		m, cmd = updateModel(m, eventReceivedMsg{eventType: "cron.run.observed", projectID: 7})
		m = deliverCron(m, cmd)
		m = deliverCron(m, older)
		text, _ := historyView(m)
		require.Contains(t, text, "Runs may have changed since loading")
		require.Equal(t, []string{historyJob + "@", historyJob + "@r2"}, a.jobReads)
	})
}

// cursorOn places the open detail's cursor on the line that targets ref.
func cursorOn(t *testing.T, m Model, ref cronRef) Model {
	t.Helper()
	_, _, lines := cronScreen(m)
	i := slices.IndexFunc(lines, func(l cronLine) bool { return l.target == ref })
	require.GreaterOrEqual(t, i, 0, "no line targets %v", ref)
	*m.cronCursor() = i
	if m.cronOpenJob() != "" {
		m.cron.stack = slices.Clone(m.cron.stack)
		if ref.kind == cronRuns {
			m.cron.stack[len(m.cron.stack)-1].selectedRun = ref.uid
		} else {
			m.cron.stack[len(m.cron.stack)-1].selectedRun = ""
		}
	}
	return m
}

func TestCronJobHistoryPinning(t *testing.T) {
	t.Run("displayed observation", func(t *testing.T) {
		const uid = "01ARZ3NDEKTSV4RRFFQ69G5FAY" // the project sample's succeeded run
		shown := historyRun(uid, "failed", "Job page revision", time.Hour)
		m, a := historyFixture(t, map[string]cronTestPage{historyJob + "@": {runs: []generated.CronRun{shown}}})
		m, cmd := pressEnter(m)
		m = deliverCron(m, cmd)
		m = cursorOn(t, m, cronRef{cronRuns, uid})
		m, _ = pressEnter(m)
		body := stripANSI(m.viewBody())
		require.Contains(t, body, "Job page revision", "the job link opens the observation it displayed")
		require.Contains(t, body, "failed · loaded observation, kept on refresh")
		require.NotContains(t, body, "succeeded")

		// The Runs tab keeps opening its own sample's observation.
		m = sendRune(m, '3')
		m, _ = pressEnter(m)
		body = stripANSI(m.viewBody())
		require.Contains(t, body, "succeeded")
		require.NotContains(t, body, "Job page revision")
		require.Len(t, a.jobReads, 1)
	})
	t.Run("refresh and nested navigation", func(t *testing.T) {
		useInstantTicks(t)
		const other = "01ARZ3NDEKTSV4RRFFQ69G5FAX"
		const workflow = "01ARZ3NDEKTSV4RRFFQ69G5FAW"
		old := historyRun("r1", "failed", "Pinned old observation", 900*time.Hour)
		old.WorkflowUID = new(workflow)
		m, a := historyFixture(t, map[string]cronTestPage{
			historyJob + "@":   {runs: []generated.CronRun{historyRun("r2", "running", "Newest", time.Hour)}, next: "r2"},
			historyJob + "@r2": {runs: []generated.CronRun{old}, next: "r1"},
			other + "@":        {runs: []generated.CronRun{historyRun("other", "succeeded", "Other job", time.Hour)}},
		})
		second := m.cron.data.jobs[0]
		second.UID, second.Name = other, "Other job"
		m.cron.data.jobs = append(slices.Clone(m.cron.data.jobs), second)
		a.data.jobs = m.cron.data.jobs
		m, cmd := pressEnter(m)
		m = deliverCron(m, cmd)
		m = cursorOn(t, m, cronRef{cronLoadOlder, historyJob})
		m, cmd = pressEnter(m)
		m = deliverCron(m, cmd)
		m = cursorOn(t, m, cronRef{cronRuns, "r1"})
		m, _ = pressEnter(m)
		m, cmd = updateModel(m, keyRune('r'))
		m = deliverCron(m, cmd)
		require.Contains(t, stripANSI(m.viewBody()), "Pinned old observation")
		m = cursorOn(t, m, cronRef{cronWorkflows, workflow})
		m, _ = pressEnter(m)
		m = cursorOn(t, m, cronRef{cronJobs, other})
		m, cmd = pressEnter(m)
		m = deliverCron(m, cmd)
		m = sendRune(sendRune(m, 'h'), 'h')
		require.Contains(t, stripANSI(m.viewBody()), "Pinned old observation")
		m = sendRune(m, 'h')
		text, refs := historyView(m)
		require.NotContains(t, text, "Runs may have changed")
		require.Equal(t, []cronRef{{cronRuns, "r2"}, {cronRuns, "r1"}, {cronLoadOlder, historyJob}}, refs)
		require.Equal(t, []string{historyJob + "@", historyJob + "@r2", other + "@"}, a.jobReads)
	})
}

func TestCronJobHistoryFailedRefreshKeepsLoadedPages(t *testing.T) {
	useInstantTicks(t)
	pages := map[string]cronTestPage{
		historyJob + "@":   {runs: []generated.CronRun{historyRun("r3", "failed", "Newest", time.Hour), historyRun("r2", "succeeded", "Middle", 2*time.Hour)}, next: "r2"},
		historyJob + "@r2": {runs: []generated.CronRun{historyRun("r1", "succeeded", "Oldest page", 900*time.Hour)}, next: "r1"},
	}
	m, a := historyFixture(t, maps.Clone(pages))
	m, cmd := pressEnter(m)
	m = deliverCron(m, cmd)
	m = cursorOn(t, m, cronRef{cronLoadOlder, historyJob})
	m, cmd = pressEnter(m)
	m = deliverCron(m, cmd)
	a.pages[historyJob+"@"] = cronTestPage{err: errors.New("offline")}
	m, cmd = updateModel(m, keyRune('r'))
	m = deliverCron(m, cmd)
	text, refs := historyView(m)
	require.Contains(t, text, "Refresh unavailable: offline · ↵ retries")
	require.Equal(t, []cronRef{{cronReloadNewest, historyJob}, {cronRuns, "r3"}, {cronRuns, "r2"}, {cronRuns, "r1"}, {cronLoadOlder, historyJob}}, refs)

	a.pages[historyJob+"@"] = pages[historyJob+"@"]
	m = cursorOn(t, m, cronRef{cronReloadNewest, historyJob})
	m, cmd = pressEnter(m)
	m = deliverCron(m, cmd)
	require.Equal(t, historyJob+"@", a.jobReads[len(a.jobReads)-1], "the retry reads the newest page")
	text, refs = historyView(m)
	require.NotContains(t, text, "unavailable")
	require.Equal(t, []cronRef{{cronRuns, "r3"}, {cronRuns, "r2"}, {cronLoadOlder, historyJob}}, refs)
}

func TestCronJobHistoryReopenReadsTheNewestPage(t *testing.T) {
	pages := map[string]cronTestPage{
		historyJob + "@":   {runs: []generated.CronRun{historyRun("r2", "running", "Newest", time.Hour)}, next: "r2"},
		historyJob + "@r2": {runs: []generated.CronRun{historyRun("r1", "succeeded", "Older", 2*time.Hour)}},
	}
	for name, leave := range map[string]func(Model) Model{
		"back to the list": func(m Model) Model { return sendRune(m, 'h') },
		"another tab":      func(m Model) Model { return sendRune(sendRune(m, '3'), '2') },
		"leave the view":   func(m Model) Model { return sendRune(sendRune(m, '1'), '2') },
	} {
		t.Run(name, func(t *testing.T) {
			m, a := historyFixture(t, maps.Clone(pages))
			m, cmd := pressEnter(m)
			m = deliverCron(m, cmd)
			m = cursorOn(t, m, cronRef{cronLoadOlder, historyJob})
			m, cmd = pressEnter(m)
			m = deliverCron(m, cmd)
			m = leave(m)
			require.Nil(t, m.cronTopHistory())
			*m.cronCursor() = 0
			m, cmd = pressEnter(m)
			m = deliverCron(m, cmd)
			require.Equal(t, []string{historyJob + "@", historyJob + "@r2", historyJob + "@"}, a.jobReads)
			_, refs := historyView(m)
			require.Equal(t, []cronRef{{cronRuns, "r2"}, {cronLoadOlder, historyJob}}, refs)
		})
	}
}

func TestCronJobHistoryReplyUnderDescendantAndCopy(t *testing.T) {
	m, _ := historyFixture(t, map[string]cronTestPage{historyJob + "@": {runs: []generated.CronRun{historyRun("r2", "running", "First", time.Hour)}, next: "r2"}})
	m, first := pressEnter(m)
	// Preserve the actual shared stack while a descendant is open.
	m.cron.stack = append(m.cron.stack, cronFrame{ref: cronRef{cronWorkflows, "workflow"}})
	before := m
	m = deliverCron(m, first)
	require.True(t, before.cron.stack[0].hist.out, "updates must not mutate an earlier model")
	m = sendRune(m, 'h')
	text, _ := historyView(m)
	require.Contains(t, text, "First")
}

func TestCronJobHistorySelectionSurvivesUpdates(t *testing.T) {
	useInstantTicks(t)
	m, a := historyFixture(t, map[string]cronTestPage{
		historyJob + "@":   {runs: []generated.CronRun{historyRun("r2", "running", "Selected", time.Hour)}, next: "r2"},
		historyJob + "@r2": {runs: []generated.CronRun{historyRun("r1", "failed", "Older", 2*time.Hour)}},
	})
	m, cmd := pressEnter(m)
	m = deliverCron(m, cmd)
	selected := cronRef{cronRuns, "r2"}
	assertSelected := func(m Model) {
		t.Helper()
		_, _, lines := cronScreen(m)
		require.Equal(t, selected, lines[*m.cronCursor()].target)
	}
	m = cursorOn(t, m, selected)
	a.pages[historyJob+"@"] = cronTestPage{err: errors.New("offline")}
	m, cmd = updateModel(m, keyRune('r'))
	assertSelected(m) // refreshing notice appears
	m = deliverCron(m, cmd)
	assertSelected(m) // failure replaces notice
	a.pages[historyJob+"@"] = cronTestPage{runs: []generated.CronRun{historyRun("r3", "running", "New", 0), historyRun("r2", "running", "Selected", time.Hour)}, next: "r2"}
	m, cmd = updateModel(m, keyRune('r'))
	assertSelected(m)
	m = deliverCron(m, cmd)
	assertSelected(m) // notice disappears and a new run precedes it
	data := *m.cron.data
	data.jobs = slices.Clone(data.jobs)
	data.jobs[0].Definition = m.cron.data.jobs[0].Definition
	data.jobs[0].Name = "A renamed job"
	// A longer definition shifts the rendered history rows.
	data.jobs[0].Definition.Issue = nil
	beforeProjectCursor := *m.cronCursor()
	m, _ = updateModel(m, cronLoadedMsg(data))
	assertSelected(m)
	require.NotEqual(t, beforeProjectCursor, *m.cronCursor())
	m = cursorOn(t, m, cronRef{cronLoadOlder, historyJob})
	m, cmd = pressEnter(m)
	m = deliverCron(m, cmd)
	_, _, lines := cronScreen(m)
	require.Equal(t, cronRef{cronRuns, "r1"}, lines[*m.cronCursor()].target)
	m = cursorOn(t, m, selected)
	m, _ = updateModel(m, eventReceivedMsg{eventType: "cron.run.observed", projectID: 7})
	assertSelected(m) // freshness notice appears after older pages

	// If the selected run disappears, retain the prior positional fallback.
	a.pages[historyJob+"@"] = cronTestPage{runs: []generated.CronRun{historyRun("r3", "running", "New", 0)}}
	m, cmd = updateModel(m, keyRune('r'))
	beforeReply := *m.cronCursor()
	m = deliverCron(m, cmd)
	require.Equal(t, beforeReply, *m.cronCursor())
}

func TestCronJobHistoryBackKeepsRunAfterEvent(t *testing.T) {
	useInstantTicks(t)
	m, _ := historyFixture(t, map[string]cronTestPage{
		historyJob + "@":   {runs: []generated.CronRun{historyRun("r2", "succeeded", "Preceding run", time.Hour)}, next: "r2"},
		historyJob + "@r2": {runs: []generated.CronRun{historyRun("r1", "failed", "Selected older run", 2*time.Hour)}},
	})
	m, cmd := pressEnter(m)
	m = deliverCron(m, cmd)
	m = cursorOn(t, m, cronRef{cronLoadOlder, historyJob})
	m, cmd = pressEnter(m)
	m = deliverCron(m, cmd)
	m = cursorOn(t, m, cronRef{cronRuns, "r1"})
	m, _ = pressEnter(m)
	require.Contains(t, stripANSI(m.viewBody()), "Selected older run")
	m, cmd = updateModel(m, eventReceivedMsg{eventType: "cron.run.observed", projectID: 7})
	m = deliverCron(m, cmd)
	m = sendRune(m, 'h')
	view := stripANSI(renderCron(m))
	require.Contains(t, view, "Runs may have changed since loading")
	require.Contains(t, view, "▶ failed · ")
	_, _, lines := cronScreen(m)
	require.Equal(t, cronRef{cronRuns, "r1"}, lines[*m.cronCursor()].target)
	m, _ = pressEnter(m)
	require.Contains(t, stripANSI(m.viewBody()), "Selected older run")
}

func TestCronJobHistoryBackKeepsNewestRunDuringRefresh(t *testing.T) {
	useInstantTicks(t)
	m, a := historyFixture(t, map[string]cronTestPage{
		historyJob + "@": {runs: []generated.CronRun{historyRun("r2", "succeeded", "Preceding run", time.Hour), historyRun("r1", "failed", "Selected run", 2*time.Hour)}},
	})
	m, cmd := pressEnter(m)
	m = deliverCron(m, cmd)
	m = cursorOn(t, m, cronRef{cronRuns, "r1"})
	m, _ = pressEnter(m)
	require.Contains(t, stripANSI(m.viewBody()), "Selected run")
	m, cmd = updateModel(m, eventReceivedMsg{eventType: "cron.run.observed", projectID: 7})
	m = deliverCron(m, cmd)
	before := m
	m, cmd = updateModel(m, keyRune('h'))
	require.Contains(t, stripANSI(renderCron(m)), "Refreshing this job's runs…")
	require.Contains(t, stripANSI(renderCron(m)), "▶ failed · ")
	_, _, during := cronScreen(m)
	require.Equal(t, cronRef{cronRuns, "r1"}, during[*m.cronCursor()].target)
	require.Equal(t, before.cron.stack[0].cursor+1, *m.cronCursor())
	m = deliverCron(m, cmd)
	require.Equal(t, []string{historyJob + "@", historyJob + "@"}, a.jobReads)
	_, _, lines := cronScreen(m)
	require.Equal(t, cronRef{cronRuns, "r1"}, lines[*m.cronCursor()].target)
	require.Equal(t, cronRef{cronRuns, "r1"}, before.cron.stack[len(before.cron.stack)-1].ref)
	m, _ = pressEnter(m)
	require.Contains(t, stripANSI(m.viewBody()), "Selected run")
}

func TestCronJobHistoryBackFallsBackWhenRunDisappears(t *testing.T) {
	m, a := historyFixture(t, map[string]cronTestPage{
		historyJob + "@": {runs: []generated.CronRun{historyRun("r2", "succeeded", "First", time.Hour), historyRun("r1", "failed", "Selected", 2*time.Hour)}},
	})
	m, cmd := pressEnter(m)
	m = deliverCron(m, cmd)
	a.pages[historyJob+"@"] = cronTestPage{runs: []generated.CronRun{historyRun("r2", "succeeded", "First", time.Hour)}}
	m, refresh := updateModel(m, keyRune('r'))
	m = cursorOn(t, m, cronRef{cronRuns, "r1"})
	position := *m.cronCursor()
	m, _ = pressEnter(m)
	m = deliverCron(m, refresh)
	m = sendRune(m, 'h')
	require.Equal(t, position, *m.cronCursor())
	_, refs := historyView(m)
	require.NotContains(t, refs, cronRef{cronRuns, "r1"})
}

func TestCronJobHistoryRunCancelsOutsideProjectRuns(t *testing.T) {
	m, api := runtimeFixture(t, false)
	m, _ = pressEnter(m)
	require.Equal(t, cronJobs, m.cron.stack[0].ref.kind)
	// The project's newest runs lack this job's still-running older run.
	old := historyRun("old-run", "running", "Still going", 900*time.Hour)
	old.JobUID, old.Revision = new(api.shown.UID), 3
	m = withJobHistory(m, []generated.CronRun{old})
	require.False(t, slices.ContainsFunc(m.cron.data.runs, func(r generated.CronRun) bool { return r.UID == "old-run" }))
	m = cursorOn(t, m, cronRef{cronRuns, "old-run"})
	m, _ = pressEnter(m)
	api.run = db.CronRun{UID: "old-run", ProjectID: 7, Status: "running", Revision: 3}
	m = runtimeDialog(t, m, 'X')
	m, cmd := m.routeModalKey(keyRune('y'))
	runtimeDone(t, m, cmd)
	require.Len(t, api.calls, 1)
	require.Equal(t, runtimeRequestCall{7, api.calls[0].id, "cancel", "old-run", "operator"}, api.calls[0])
}

func TestCronJobDetailReloadRetriesProjectReads(t *testing.T) {
	m, fixture := historyFixture(t, map[string]cronTestPage{
		historyJob + "@": {runs: []generated.CronRun{historyRun("r1", "succeeded", "Newest", time.Hour)}},
	})
	a := &cronReloadReadAPI{cronReadTestAPI: fixture}
	m.api = a
	// The last project read failed; the daemon is reachable again.
	m.cron.data.jobsErr = errors.New("connection refused")
	m, cmd := pressEnter(m)
	m = deliverCron(m, cmd)
	require.Zero(t, a.calls)
	m, cmd = updateModel(m, tea.KeyPressMsg{Code: 'r', Text: "r"})
	m = deliverCron(m, cmd)
	require.Equal(t, 1, a.calls, "r rereads the job definitions")
	require.NoError(t, m.cron.data.jobsErr)
	require.Zero(t, a.projectRunReads, "job reload must not read project-wide runs")
	require.Equal(t, []string{historyJob + "@", historyJob + "@"}, a.jobReads)
}
