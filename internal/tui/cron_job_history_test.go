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

// drainCron delivers the cron replies a command produces, ignoring the rest.
func drainCron(m Model, cmd tea.Cmd) Model {
	for _, msg := range runCmdTree(cmd) {
		switch msg.(type) {
		case cronHistoryMsg, cronLoadedMsg:
			m, _ = updateModel(m, msg)
		}
	}
	return m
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
	m = drainCron(m, cmd)
	require.Equal(t, []string{historyJob + "@"}, a.jobReads)
	require.Zero(t, a.calls, "opening a job reads only that job")
	text, refs := historyView(m)
	require.Contains(t, text, "older runs not loaded")
	require.Contains(t, text, "Sample: 2 observations")
	require.Contains(t, text, "Order: SF")
	require.Contains(t, text, "↵ Load older runs")
	require.Equal(t, []cronRef{{cronRuns, "r3"}, {cronRuns, "r2"}, {cronLoadOlder, historyJob}}, refs)

	m = sendRune(m, 'G')
	m, cmd = pressEnter(m)
	text, _ = historyView(m)
	require.Contains(t, text, "Loading older runs…")
	require.Contains(t, text, "Sample: 2 observations")
	m = drainCron(m, cmd)
	require.Equal(t, []string{historyJob + "@", historyJob + "@r2"}, a.jobReads)
	text, refs = historyView(m)
	require.Contains(t, text, "no older runs reported · older pages are as read")
	require.Contains(t, text, "Sample: 3 observations")
	require.Contains(t, text, "Order: SSF")
	require.Contains(t, text, "End of run history")
	require.NotContains(t, text, "Load older")
	require.Equal(t, []cronRef{{cronRuns, "r3"}, {cronRuns, "r2"}, {cronRuns, "r1"}}, refs)

	// The cursor rests on the first older run; its detail opens from the page.
	m, cmd = pressEnter(m)
	require.Nil(t, cmd)
	require.Contains(t, stripANSI(m.viewBody()), "runs / r1")
	require.Contains(t, stripANSI(m.viewBody()), "Oldest page")
	m = sendRune(m, 'h')
	text, _ = historyView(m)
	require.Contains(t, text, "Sample: 3 observations")
	require.Len(t, a.jobReads, 2, "returning keeps the loaded pages")
}

func TestCronJobHistoryFailuresRetryTheSameCursor(t *testing.T) {
	t.Run("older page", func(t *testing.T) {
		m, a := historyFixture(t, map[string]cronTestPage{
			historyJob + "@":   {runs: []generated.CronRun{historyRun("r3", "failed", "Newest", time.Hour), historyRun("r2", "succeeded", "Middle", 2*time.Hour)}, next: "r2"},
			historyJob + "@r2": {err: errors.New("offline")},
		})
		m, cmd := pressEnter(m)
		m = drainCron(m, cmd)
		m = sendRune(m, 'G')
		m, cmd = pressEnter(m)
		m = drainCron(m, cmd)
		text, refs := historyView(m)
		require.Contains(t, text, "Older runs unavailable: offline · ↵ retries")
		require.Contains(t, text, "older runs not loaded")
		require.Contains(t, text, "Sample: 2 observations")
		require.Equal(t, []cronRef{{cronRuns, "r3"}, {cronRuns, "r2"}, {cronLoadOlder, historyJob}}, refs)
		a.pages[historyJob+"@r2"] = cronTestPage{runs: []generated.CronRun{historyRun("r1", "succeeded", "Oldest page", 900*time.Hour)}}
		m, cmd = pressEnter(m)
		require.Contains(t, func() string { s, _ := historyView(m); return s }(), "Loading older runs…")
		m = drainCron(m, cmd)
		require.Equal(t, []string{historyJob + "@", historyJob + "@r2", historyJob + "@r2"}, a.jobReads)
		text, _ = historyView(m)
		require.Contains(t, text, "Sample: 3 observations")
		require.NotContains(t, text, "unavailable")
	})
	t.Run("newest page", func(t *testing.T) {
		m, a := historyFixture(t, map[string]cronTestPage{historyJob + "@": {err: errors.New("offline")}})
		m, cmd := pressEnter(m)
		m = drainCron(m, cmd)
		text, refs := historyView(m)
		require.Contains(t, text, "This job's runs · unavailable: offline · ↵ retries")
		require.NotContains(t, text, "Sample:")
		require.Equal(t, []cronRef{{cronReloadNewest, historyJob}}, refs)
		a.pages[historyJob+"@"] = cronTestPage{}
		m = sendRune(m, 'G')
		m, cmd = pressEnter(m)
		m = drainCron(m, cmd)
		require.Equal(t, []string{historyJob + "@", historyJob + "@"}, a.jobReads)
		text, refs = historyView(m)
		require.Contains(t, text, "No runs recorded for this job")
		require.NotContains(t, text, "Sample:")
		require.Empty(t, refs)
	})
}

func TestCronJobHistoryIgnoresStaleReplies(t *testing.T) {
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
	m = drainCron(m, first)
	text, _ := historyView(m)
	require.Contains(t, text, "Loading this job's runs…", "the first job's reply must not fill the second job")
	require.NotContains(t, text, "Selected newest")
	m = drainCron(m, cmd)
	text, _ = historyView(m)
	require.Contains(t, text, "Other newest")

	// Refresh supersedes an older page that is still in flight.
	m = sendRune(m, 'G')
	m, older := pressEnter(m)
	a.pages[other+"@"] = cronTestPage{runs: []generated.CronRun{historyRun("o3", "running", "Other refreshed", 0)}, next: "o3"}
	m, refresh := updateModel(m, keyRune('r'))
	m = drainCron(m, older)
	text, _ = historyView(m)
	require.NotContains(t, text, "Other older")
	m = drainCron(m, refresh)
	text, _ = historyView(m)
	require.Contains(t, text, "Other refreshed")
	require.NotContains(t, text, "Other newest")

	// A reply from before a scope change never reaches the new scope.
	m = sendRune(m, 'G')
	m, older = pressEnter(m)
	m.scopeGen++
	m.scope.projectID = 9
	m, _ = updateModel(m, tea.FocusMsg{})
	m = drainCron(m, older)
	require.Nil(t, m.cronTopHistory())
}

func TestCronJobHistoryEventsRefreshOnlyTheNewestPage(t *testing.T) {
	useInstantTicks(t)
	m, a := historyFixture(t, map[string]cronTestPage{
		historyJob + "@":   {runs: []generated.CronRun{historyRun("r2", "running", "Newest", time.Hour)}, next: "r2"},
		historyJob + "@r2": {runs: []generated.CronRun{historyRun("r1", "succeeded", "Older", 2*time.Hour)}},
	})
	event := eventReceivedMsg{eventType: "cron.run.observed", projectID: 7}
	m, cmd := pressEnter(m)
	m = drainCron(m, cmd)
	a.pages[historyJob+"@"] = cronTestPage{runs: []generated.CronRun{historyRun("r2", "succeeded", "Newest", time.Hour)}, next: "r2"}
	m, cmd = updateModel(m, event)
	m = drainCron(m, cmd)
	require.Equal(t, 1, a.calls, "the project sample still refreshes")
	require.Equal(t, []string{historyJob + "@", historyJob + "@"}, a.jobReads)
	text, _ := historyView(m)
	require.Contains(t, text, "succeeded 1 · failed 0 · cancelled 0 · running 0")

	m = sendRune(m, 'G')
	m, cmd = pressEnter(m)
	m = drainCron(m, cmd)
	m, cmd = updateModel(m, event)
	m = drainCron(m, cmd)
	require.Equal(t, 2, a.calls)
	require.Len(t, a.jobReads, 3, "events keep loaded older pages")
	text, _ = historyView(m)
	require.Contains(t, text, "Sample: 2 observations")

	m, cmd = updateModel(m, keyRune('r'))
	m = drainCron(m, cmd)
	require.Equal(t, historyJob+"@", a.jobReads[len(a.jobReads)-1])
	text, refs := historyView(m)
	require.Contains(t, text, "Sample: 1 observation")
	require.Equal(t, []cronRef{{cronRuns, "r2"}, {cronLoadOlder, historyJob}}, refs)
}

// cursorOn places the open detail's cursor on the line that targets ref.
func cursorOn(t *testing.T, m Model, ref cronRef) Model {
	t.Helper()
	_, _, lines := cronScreen(m)
	i := slices.IndexFunc(lines, func(l cronLine) bool { return l.target == ref })
	require.GreaterOrEqual(t, i, 0, "no line targets %v", ref)
	*m.cronCursor() = i
	return m
}

func TestCronJobRunLinkOpensTheDisplayedObservation(t *testing.T) {
	const uid = "01ARZ3NDEKTSV4RRFFQ69G5FAY" // the project sample's succeeded run
	shown := historyRun(uid, "failed", "Job page revision", time.Hour)
	m, a := historyFixture(t, map[string]cronTestPage{historyJob + "@": {runs: []generated.CronRun{shown}}})
	m, cmd := pressEnter(m)
	m = drainCron(m, cmd)
	m = cursorOn(t, m, cronRef{cronRuns, uid})
	m, _ = pressEnter(m)
	body := stripANSI(m.viewBody())
	require.Contains(t, body, "Job page revision", "the job link opens the observation it displayed")
	require.Contains(t, body, "failed")
	require.NotContains(t, body, "succeeded")

	// The Runs tab keeps opening its own sample's observation.
	m = sendRune(m, '3')
	m, _ = pressEnter(m)
	body = stripANSI(m.viewBody())
	require.Contains(t, body, "succeeded")
	require.NotContains(t, body, "Job page revision")
	require.Len(t, a.jobReads, 1)
}

func TestCronJobHistoryFailedRefreshKeepsLoadedPages(t *testing.T) {
	useInstantTicks(t)
	pages := map[string]cronTestPage{
		historyJob + "@":   {runs: []generated.CronRun{historyRun("r3", "failed", "Newest", time.Hour), historyRun("r2", "succeeded", "Middle", 2*time.Hour)}, next: "r2"},
		historyJob + "@r2": {runs: []generated.CronRun{historyRun("r1", "succeeded", "Oldest page", 900*time.Hour)}, next: "r1"},
	}
	t.Run("explicit refresh after older pages", func(t *testing.T) {
		m, a := historyFixture(t, maps.Clone(pages))
		m, cmd := pressEnter(m)
		m = drainCron(m, cmd)
		m = cursorOn(t, m, cronRef{cronLoadOlder, historyJob})
		m, cmd = pressEnter(m)
		m = drainCron(m, cmd)
		a.pages[historyJob+"@"] = cronTestPage{err: errors.New("offline")}
		m, cmd = updateModel(m, keyRune('r'))
		m = drainCron(m, cmd)
		text, refs := historyView(m)
		require.Contains(t, text, "Refresh unavailable: offline · ↵ retries")
		require.Contains(t, text, "Sample: 3 observations")
		require.Equal(t, []cronRef{{cronReloadNewest, historyJob}, {cronRuns, "r3"}, {cronRuns, "r2"}, {cronRuns, "r1"}, {cronLoadOlder, historyJob}}, refs)

		a.pages[historyJob+"@"] = pages[historyJob+"@"]
		m = cursorOn(t, m, cronRef{cronReloadNewest, historyJob})
		m, cmd = pressEnter(m)
		m = drainCron(m, cmd)
		require.Equal(t, historyJob+"@", a.jobReads[len(a.jobReads)-1], "the retry reads the newest page")
		text, _ = historyView(m)
		require.NotContains(t, text, "unavailable")
		require.Contains(t, text, "Sample: 2 observations")
	})
	t.Run("event refresh of the newest page", func(t *testing.T) {
		m, a := historyFixture(t, maps.Clone(pages))
		m, cmd := pressEnter(m)
		m = drainCron(m, cmd)
		a.pages[historyJob+"@"] = cronTestPage{err: errors.New("blip")}
		m, cmd = updateModel(m, eventReceivedMsg{eventType: "cron.run.observed", projectID: 7})
		m = drainCron(m, cmd)
		text, refs := historyView(m)
		require.Contains(t, text, "Refresh unavailable: blip · ↵ retries")
		require.Contains(t, text, "Sample: 2 observations")
		require.Equal(t, []cronRef{{cronReloadNewest, historyJob}, {cronRuns, "r3"}, {cronRuns, "r2"}, {cronLoadOlder, historyJob}}, refs)
	})
}

func TestCronJobHistoryNewestRefreshIsNotSupersededByOlder(t *testing.T) {
	useInstantTicks(t)
	m, a := historyFixture(t, map[string]cronTestPage{
		historyJob + "@": {runs: []generated.CronRun{historyRun("r2", "running", "Newest", time.Hour)}, next: "r2"},
	})
	m, cmd := pressEnter(m)
	m = drainCron(m, cmd)
	a.pages[historyJob+"@"] = cronTestPage{runs: []generated.CronRun{historyRun("r3", "running", "Brand new", 0), historyRun("r2", "succeeded", "Newest", time.Hour)}, next: "r2"}
	m, refresh := updateModel(m, eventReceivedMsg{eventType: "cron.run.observed", projectID: 7})
	text, refs := historyView(m)
	require.Contains(t, text, "Refreshing this job's runs…")
	require.NotContains(t, refs, cronRef{cronLoadOlder, historyJob}, "loading older must wait for the newest page")
	m = drainCron(m, refresh)
	text, refs = historyView(m)
	require.Contains(t, text, "Brand new")
	require.Contains(t, refs, cronRef{cronLoadOlder, historyJob})
	require.Len(t, a.jobReads, 2)
}

func TestCronJobHistoryOlderPagesAreASnapshot(t *testing.T) {
	useInstantTicks(t)
	m, a := historyFixture(t, map[string]cronTestPage{
		historyJob + "@":   {runs: []generated.CronRun{historyRun("r2", "running", "Newest", time.Hour)}, next: "r2"},
		historyJob + "@r2": {runs: []generated.CronRun{historyRun("r1", "succeeded", "Older", 2*time.Hour)}},
	})
	m, cmd := pressEnter(m)
	m = drainCron(m, cmd)
	m = cursorOn(t, m, cronRef{cronLoadOlder, historyJob})
	m, cmd = pressEnter(m)
	m = drainCron(m, cmd)
	text, _ := historyView(m)
	require.NotContains(t, text, "Complete:", "separately read pages are not an exhaustive snapshot")
	require.Contains(t, text, "no older runs reported · older pages are as read")
	require.NotContains(t, text, "Stale:")

	m, cmd = updateModel(m, eventReceivedMsg{eventType: "cron.run.observed", projectID: 7})
	m = drainCron(m, cmd)
	require.Len(t, a.jobReads, 2)
	text, refs := historyView(m)
	require.Contains(t, text, "Runs may have changed since loading; r reloads")
	require.Equal(t, []cronRef{{cronRuns, "r2"}, {cronRuns, "r1"}}, refs)

	// Its run and back keeps the snapshot.
	m = cursorOn(t, m, cronRef{cronRuns, "r1"})
	m, _ = pressEnter(m)
	m = sendRune(m, 'h')
	text, _ = historyView(m)
	require.Contains(t, text, "Runs may have changed")
	require.Len(t, a.jobReads, 2)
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
			m = drainCron(m, cmd)
			m = cursorOn(t, m, cronRef{cronLoadOlder, historyJob})
			m, cmd = pressEnter(m)
			m = drainCron(m, cmd)
			m = leave(m)
			require.Nil(t, m.cronTopHistory())
			*m.cronCursor() = 0
			m, cmd = pressEnter(m)
			m = drainCron(m, cmd)
			require.Equal(t, []string{historyJob + "@", historyJob + "@r2", historyJob + "@"}, a.jobReads)
			text, refs := historyView(m)
			require.Contains(t, text, "Sample: 1 observation")
			require.Equal(t, []cronRef{{cronRuns, "r2"}, {cronLoadOlder, historyJob}}, refs)
		})
	}
}

func TestCronJobHistoryNestedNavigationAndRunReload(t *testing.T) {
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
	m = drainCron(m, cmd)
	m = cursorOn(t, m, cronRef{cronLoadOlder, historyJob})
	m, cmd = pressEnter(m)
	m = drainCron(m, cmd)
	m = cursorOn(t, m, cronRef{cronRuns, "r1"})
	m, _ = pressEnter(m)
	m, cmd = updateModel(m, keyRune('r'))
	m = drainCron(m, cmd)
	require.Contains(t, stripANSI(m.viewBody()), "Pinned old observation")
	m = cursorOn(t, m, cronRef{cronWorkflows, workflow})
	m, _ = pressEnter(m)
	m = cursorOn(t, m, cronRef{cronJobs, other})
	m, cmd = pressEnter(m)
	m = drainCron(m, cmd)
	m = sendRune(sendRune(m, 'h'), 'h')
	require.Contains(t, stripANSI(m.viewBody()), "Pinned old observation")
	m = sendRune(m, 'h')
	text, refs := historyView(m)
	require.Contains(t, text, "Sample: 2 observations")
	require.NotContains(t, text, "Runs may have changed")
	require.Equal(t, []cronRef{{cronRuns, "r2"}, {cronRuns, "r1"}, {cronLoadOlder, historyJob}}, refs)
	require.Equal(t, []string{historyJob + "@", historyJob + "@r2", other + "@"}, a.jobReads)
}

func TestCronJobHistoryAsyncFreshness(t *testing.T) {
	useInstantTicks(t)
	m, a := historyFixture(t, map[string]cronTestPage{
		historyJob + "@":   {runs: []generated.CronRun{historyRun("r2", "running", "First", time.Hour)}, next: "r2"},
		historyJob + "@r2": {runs: []generated.CronRun{historyRun("r1", "failed", "Older", 2*time.Hour)}},
	})
	m, first := pressEnter(m)
	// A real event during the initial read must trigger another read after it finishes.
	m, eventCmd := updateModel(m, eventReceivedMsg{eventType: "cron.run.observed", projectID: 7})
	m = drainCron(m, eventCmd)
	m = drainCron(m, first)
	// drainCron discards follow-up commands; synchronization issues the refresh explicitly.
	m, refresh := m.cronSyncHistory()
	if refresh == nil && m.cronTopHistory().out {
		// updateModel already issued it as a follow-up; respond to that request.
		h := m.cronTopHistory()
		m, _ = updateModel(m, cronHistoryMsg{conn: m.connGen, scope: m.scopeGen, seq: h.seq, runs: a.pages[historyJob+"@"].runs, next: "r2"})
	} else {
		m = drainCron(m, refresh)
	}
	require.Equal(t, m.cron.runEvents, m.cronTopHistory().successful)
	// Failed automatic refresh is attempted once, preserves data and does not claim freshness.
	a.pages[historyJob+"@"] = cronTestPage{err: errors.New("offline")}
	m, cmd := updateModel(m, eventReceivedMsg{eventType: "cron.run.observed", projectID: 7})
	m = drainCron(m, cmd)
	reads := len(a.jobReads)
	m, cmd = updateModel(m, tea.FocusMsg{})
	m = drainCron(m, cmd)
	require.Len(t, a.jobReads, reads)
	require.Contains(t, func() string { s, _ := historyView(m); return s }(), "Refresh unavailable: offline")
	m = cursorOn(t, m, cronRef{cronLoadOlder, historyJob})
	m, cmd = pressEnter(m)
	m = drainCron(m, cmd)
	text, _ := historyView(m)
	require.Contains(t, text, "Runs may have changed since loading")
	require.Contains(t, text, "Sample: 2 observations")
}

func TestCronJobHistoryReplyUnderDescendantAndCopy(t *testing.T) {
	m, _ := historyFixture(t, map[string]cronTestPage{historyJob + "@": {runs: []generated.CronRun{historyRun("r2", "running", "First", time.Hour)}, next: "r2"}})
	m, first := pressEnter(m)
	before := m
	// A reply can finish while a descendant is open and must update only its own frame.
	m.cron.stack = append(slices.Clone(m.cron.stack), cronFrame{ref: cronRef{cronWorkflows, "workflow"}})
	m = drainCron(m, first)
	require.True(t, before.cronTopHistory().out, "updates must not mutate an earlier model")
	m = sendRune(m, 'h')
	text, _ := historyView(m)
	require.Contains(t, text, "First")
}

func TestCronJobHistoryEventDuringOlderReadKeepsSnapshot(t *testing.T) {
	useInstantTicks(t)
	m, a := historyFixture(t, map[string]cronTestPage{
		historyJob + "@":   {runs: []generated.CronRun{historyRun("r2", "running", "First", time.Hour)}, next: "r2"},
		historyJob + "@r2": {runs: []generated.CronRun{historyRun("r1", "failed", "Older", 2*time.Hour)}},
	})
	m, cmd := pressEnter(m)
	m = drainCron(m, cmd)
	m = cursorOn(t, m, cronRef{cronLoadOlder, historyJob})
	m, older := pressEnter(m)
	m, cmd = updateModel(m, eventReceivedMsg{eventType: "cron.run.observed", projectID: 7})
	m = drainCron(m, cmd)
	m = drainCron(m, older)
	text, _ := historyView(m)
	require.Contains(t, text, "Runs may have changed since loading")
	require.Contains(t, text, "Sample: 2 observations")
	require.Equal(t, []string{historyJob + "@", historyJob + "@r2"}, a.jobReads)
}
