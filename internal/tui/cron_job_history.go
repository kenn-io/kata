package tui

import (
	"context"
	"slices"
	"time"

	tea "charm.land/bubbletea/v2"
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

// cronJobHistory holds the open job's own run pages, read by job UID so they
// reach runs older than the project's newest 100. The detail summary counts
// exactly these displayed pages.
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
}

type cronHistoryMsg struct {
	conn, scope, seq uint64
	cursor, next     string
	runs             []generated.CronRun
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

// cronSyncHistory reads the newest page when a job detail opens, and again
// after project events only while no older page is shown. Loaded older pages
// stay a navigable snapshot until an explicit refresh.
func (m Model) cronSyncHistory() (Model, tea.Cmd) {
	h := m.cronTopHistory()
	if m.cronOpenJob() == "" || (h != nil && (h.out || h.older || h.events == m.cron.runEvents)) {
		return m, nil
	}
	return m.cronReadHistory("")
}

// cronReadHistory requests one page of the open job's runs. A newer request
// supersedes any reply still in flight. Callers have a job detail on top.
func (m Model) cronReadHistory(cursor string) (Model, tea.Cmd) {
	job, h := m.cronOpenJob(), cronJobHistory{}
	if old := m.cronTopHistory(); old != nil {
		h = *old
	}
	m.cron.historySeq++
	h.seq, h.cursor, h.out = m.cron.historySeq, cursor, true
	if cursor == "" {
		h.events = m.cron.runEvents
	}
	m.cron.stack = slices.Clone(m.cron.stack)
	m.cron.stack[len(m.cron.stack)-1].hist = &h
	reader, id := m.api, m.scope.projectID
	msg := cronHistoryMsg{conn: m.connGen, scope: m.scopeGen, seq: h.seq, cursor: cursor}
	return m, func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), defaultHTTPTimeout)
		defer cancel()
		msg.runs, msg.next, msg.err = reader.ListCronJobRuns(ctx, id, job, cursor, cronJobPageSize)
		return msg
	}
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

// cronKeepJobRunSelection follows a selected run through updates and Back.
// Other rows retain their ordinary positional behavior.
func (m Model) cronKeepJobRunSelection(old Model) Model {
	if old.view != viewCron || m.view != viewCron || old.connGen != m.connGen || old.scopeGen != m.scopeGen || m.cronOpenJob() == "" {
		return m
	}
	i := len(m.cron.stack) - 1
	cursor := m.cron.stack[i].cursor
	var selected cronRef
	switch {
	case len(old.cron.stack) == len(m.cron.stack)+1 && old.cron.stack[i].ref == m.cron.stack[i].ref && old.cron.stack[i+1].run != nil:
		selected = old.cron.stack[i+1].ref
	case len(old.cron.stack) == len(m.cron.stack) && old.cronOpenJob() == m.cronOpenJob():
		if old.cronTopHistory() == m.cronTopHistory() && old.cron.data == m.cron.data && old.cron.runEvents == m.cron.runEvents && old.width == m.width || old.cron.stack[i].cursor != cursor {
			return m
		}
		_, _, before := cronScreen(old)
		if cursor >= 0 && cursor < len(before) {
			selected = before[cursor].target
		}
	}
	if selected.kind != cronRuns || selected.uid == "" {
		return m
	}
	_, _, after := cronScreen(m)
	if index := slices.IndexFunc(after, func(line cronLine) bool { return line.target == selected }); index >= 0 && index != cursor {
		m.cron.stack = slices.Clone(m.cron.stack)
		m.cron.stack[i].cursor = index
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
	d.text(cronObservationSummary(h.runs, false), cronRef{})
	d.section("Run links · " + cronCount(len(h.runs), "loaded run"))
	for _, r := range h.runs {
		d.text(cronRunStatus(r)+" · "+r.CreatedAt.Format(time.RFC3339)+" · "+deref(r.Summary.Message), cronRef{cronRuns, r.UID})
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
