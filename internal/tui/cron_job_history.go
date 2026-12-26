package tui

import (
	"context"
	"slices"
	"time"

	tea "charm.land/bubbletea/v2"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/tui/tuiclient"
	"go.kenn.io/kata/pkg/client/generated"
)

// cronJobPageSize is how many of a job's runs one page request reads.
const cronJobPageSize = 20

// cronLoadOlder is the job detail row kind that reads the next older page, or
// repeats the request that failed.
const cronLoadOlder = -1

// cronReloadNewest is the job detail row kind that rereads the newest page
// after it failed.
const cronReloadNewest = -2

// cronJobHistory holds the open job's own run pages and 30-day statistics, read
// by job UID so they reach runs older than the project's newest 100. The detail
// summary counts exactly these displayed pages.
type cronJobHistory struct {
	// events records the last attempted newest read; successful records the last success.
	seq, events, successful uint64
	runs                    []generated.CronRun // newest first
	// next is the before_uid of the next older page, "" after the oldest page.
	// A failed request leaves it unchanged, so a retry repeats the same cursor.
	next string
	// cursor is the before_uid of the latest request, "" for the newest page.
	cursor string
	// loaded is set once the newest page arrived; older once a later page did.
	loaded, older, out bool
	err                error
	// statsSeq fences the job's 30-day statistics read independently of older-page reads.
	statsSeq  uint64
	statsBody *generated.CronRunStatsResponseBody
	statsErr  error
}

type cronHistoryMsg struct {
	conn, scope, seq uint64
	cursor, next     string
	runs             []generated.CronRun
	err              error
}

// cronStatsMsg answers one statistics read; seq names the read it answers.
type cronStatsMsg struct {
	conn, scope, seq uint64
	body             *generated.CronRunStatsResponseBody
	err              error
}

// cronOpenJob is the job whose detail is on top of the stack, if any.
func (m Model) cronOpenJob() string {
	if n := len(m.cron.stack); n > 0 && m.cron.stack[n-1].ref.kind == cronJobs {
		return m.cron.stack[n-1].ref.uid
	}
	return ""
}

// cronTopHistory returns the top job frame's pages.
func (m Model) cronTopHistory() *cronJobHistory {
	if m.cronOpenJob() == "" {
		return nil
	}
	return m.cron.stack[len(m.cron.stack)-1].hist
}

// cronSyncHistory reads the newest page (and 30-day statistics) when a job
// detail opens, and again after project events only while no older page is
// shown. Loaded older pages stay a navigable snapshot until an explicit refresh.
func (m Model) cronSyncHistory() (Model, tea.Cmd) {
	h := m.cronTopHistory()
	if m.cronOpenJob() == "" || (h != nil && (h.out || h.older || h.events == m.cron.runEvents)) {
		return m, nil
	}
	return m.cronReadHistory("")
}

// cronReadHistory requests one page of the open job's runs. For newest-page
// reads (cursor == "") on a visible job, it also reads 30-day statistics in a
// separate command so a slow stats read never blocks run history or lists.
// A newer request supersedes any reply still in flight. Callers have a job detail on top.
func (m Model) cronReadHistory(cursor string) (Model, tea.Cmd) {
	job, h := m.cronOpenJob(), cronJobHistory{}
	if old := m.cronTopHistory(); old != nil {
		h = *old
	}
	m.cron.historySeq++
	h.seq, h.cursor, h.out = m.cron.historySeq, cursor, true
	var statsCmd tea.Cmd
	reader, id := m.api, m.scope.projectID
	if cursor == "" {
		h.events = m.cron.runEvents
		if m.cron.data != nil && m.cron.data.job(job) != nil {
			m.cron.historySeq++
			h.statsSeq = m.cron.historySeq
			statsMsg := cronStatsMsg{conn: m.connGen, scope: m.scopeGen, seq: h.statsSeq}
			statsCmd = func() tea.Msg {
				statsMsg.body, statsMsg.err = cronRead(reader, func(ctx context.Context, id int64) (*generated.CronRunStatsResponseBody, error) {
					return reader.CronRunStats(ctx, id, job)
				}, id)
				return statsMsg
			}
		}
	}
	m.cron.stack = slices.Clone(m.cron.stack)
	m.cron.stack[len(m.cron.stack)-1].hist = &h
	msg := cronHistoryMsg{conn: m.connGen, scope: m.scopeGen, seq: h.seq, cursor: cursor}
	histCmd := func() tea.Msg {
		ctx, cancel := tuiclient.RequestContext(reader)
		defer cancel()
		msg.runs, msg.next, msg.err = reader.ListCronJobRuns(ctx, id, job, cursor, cronJobPageSize)
		return msg
	}
	return m, combineCmds(histCmd, statsCmd)
}

// cronHistoryLoaded applies only the latest request's reply. A failed request
// keeps the loaded pages; a failed first read shows none.
func (m Model) cronHistoryLoaded(msg cronHistoryMsg) Model {
	if msg.conn != m.connGen || msg.scope != m.scopeGen {
		return m
	}
	i := slices.IndexFunc(m.cron.stack, func(f cronFrame) bool { return f.hist != nil && f.hist.out && f.hist.seq == msg.seq })
	if i < 0 {
		return m
	}
	h := *m.cron.stack[i].hist
	h.out, h.err = false, msg.err
	switch {
	case msg.err != nil:
	case msg.cursor == "":
		h.runs, h.next, h.loaded, h.older = msg.runs, msg.next, true, false
		h.successful = h.events
	default:
		h.runs, h.next, h.older = append(slices.Clone(h.runs), msg.runs...), msg.next, true
	}
	m.cron.stack = slices.Clone(m.cron.stack)
	m.cron.stack[i].hist = &h
	return m
}

// cronStatsLoaded keeps only the answer to the latest statistics read for an
// open job frame on this daemon and project.
func (m Model) cronStatsLoaded(msg cronStatsMsg) Model {
	if msg.conn != m.connGen || msg.scope != m.scopeGen {
		return m
	}
	i := slices.IndexFunc(m.cron.stack, func(f cronFrame) bool { return f.hist != nil && f.hist.statsSeq == msg.seq })
	if i < 0 {
		return m
	}
	h := *m.cron.stack[i].hist
	h.statsBody, h.statsErr = msg.body, msg.err
	m.cron.stack = slices.Clone(m.cron.stack)
	m.cron.stack[i].hist = &h
	return m
}

// cronKeepJobRunSelection follows a selected run through updates and Back using
// the recorded run UID so only the updated screen is rendered. Other rows
// retain their ordinary positional behavior.
func (m Model) cronKeepJobRunSelection(old Model) Model {
	if old.view != viewCron || m.view != viewCron || old.connGen != m.connGen || old.scopeGen != m.scopeGen || m.cronOpenJob() == "" {
		return m
	}
	i := len(m.cron.stack) - 1
	cursor := m.cron.stack[i].cursor
	var selectedUID string
	switch {
	case len(old.cron.stack) == len(m.cron.stack)+1 && old.cron.stack[i].ref == m.cron.stack[i].ref && old.cron.stack[i+1].run != nil:
		selectedUID = old.cron.stack[i+1].ref.uid
	case len(old.cron.stack) == len(m.cron.stack) && old.cronOpenJob() == m.cronOpenJob():
		if old.cronTopHistory() == m.cronTopHistory() && old.cron.data == m.cron.data && old.cron.runEvents == m.cron.runEvents && old.width == m.width || old.cron.stack[i].cursor != cursor {
			return m
		}
		selectedUID = m.cron.stack[i].selectedRun
	}
	if selectedUID == "" {
		return m
	}
	selected := cronRef{cronRuns, selectedUID}
	_, _, after := cronScreen(m)
	index := slices.IndexFunc(after, func(line cronLine) bool { return line.target == selected })
	if index >= 0 {
		if index != cursor || m.cron.stack[i].selectedRun != selectedUID {
			m.cron.stack = slices.Clone(m.cron.stack)
			m.cron.stack[i].cursor = index
			m.cron.stack[i].selectedRun = selectedUID
		}
		return m
	}
	if m.cron.stack[i].selectedRun != "" {
		m.cron.stack = slices.Clone(m.cron.stack)
		m.cron.stack[i].selectedRun = ""
	}
	return m
}

// cronShownRun is the run a run detail shows: the observation opened from a
// job's pages, else the project's loaded run.
func (m Model) cronShownRun(uid string) (generated.CronRun, bool) {
	if n := len(m.cron.stack); n > 0 && m.cron.stack[n-1].run != nil && m.cron.stack[n-1].ref == (cronRef{cronRuns, uid}) {
		return *m.cron.stack[n-1].run, true
	}
	i := slices.IndexFunc(m.cron.data.runs, func(r generated.CronRun) bool { return r.UID == uid })
	if i < 0 || m.cron.data.runsErr != nil {
		return generated.CronRun{}, false
	}
	return m.cron.data.runs[i], true
}

// cronJobRuns renders the loaded pages and marks possible changes since their read.
func cronJobRuns(d *cronDoc, h *cronJobHistory, job string, events uint64) {
	d.section("Run history of this job")
	refreshing := h != nil && h.out && h.cursor == ""
	switch {
	case h == nil || (!h.loaded && h.out):
		d.text("Loading this job's runs…", cronRef{})
		return
	case !h.loaded:
		d.text("This job's runs · unavailable: "+h.err.Error()+" · ↵ retries", cronRef{cronReloadNewest, job})
		return
	case refreshing:
		d.text("Refreshing this job's runs…", cronRef{})
	case h.err != nil && h.cursor == "":
		d.text("Refresh unavailable: "+h.err.Error()+" · ↵ retries", cronRef{cronReloadNewest, job})
	}
	if len(h.runs) == 0 {
		d.text("No runs recorded for this job", cronRef{})
		return
	}
	coverage := " · no older runs reported"
	if h.next != "" {
		coverage = " · older runs may be available"
	}
	if h.older {
		coverage += " · older pages are as read"
	}
	d.text("Loaded "+cronCount(len(h.runs), "run")+coverage, cronRef{})
	if h.older && h.successful != events {
		d.text("Runs may have changed since loading; r reloads", cronRef{})
	}
	d.text(cron.FormatRunSample(h.runs, false), cronRef{})
	d.section("Run links · " + cronCount(len(h.runs), "loaded run"))
	for _, r := range h.runs {
		d.text(cronRunStatus(r)+" · "+r.CreatedAt.Format(time.RFC3339)+" · "+cronRunAttribution(r)+" · "+cronSummaryPreview(r.Summary), cronRef{cronRuns, r.UID})
	}
	switch {
	case refreshing:
	case h.out:
		d.text("Loading older runs…", cronRef{})
	case h.err != nil && h.cursor != "":
		d.text("Older runs unavailable: "+h.err.Error()+" · ↵ retries", cronRef{cronLoadOlder, job})
	case h.next != "":
		d.text("↵ Load older runs", cronRef{cronLoadOlder, job})
	default:
		d.text("End of run history", cronRef{})
	}
}
