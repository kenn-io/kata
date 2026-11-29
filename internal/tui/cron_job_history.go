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
	job string
	// seq fences replies; events is m.cron.events at the last newest-page read.
	seq, events uint64
	runs        []generated.CronRun // newest first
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
	conn, scope, seq  uint64
	job, cursor, next string
	runs              []generated.CronRun
	err               error
}

// cronOpenJob is the job whose detail is on top of the stack, if any.
func (m Model) cronOpenJob() string {
	if n := len(m.cron.stack); n > 0 && m.cron.stack[n-1].ref.kind == cronJobs {
		return m.cron.stack[n-1].ref.uid
	}
	return ""
}

// cronDropHistory forgets the pages once their job detail leaves the Cron
// view's stack, so reopening it reads the newest page anew. Going into one of
// its runs keeps them.
func (m Model) cronDropHistory() Model {
	if h := m.cron.history; h != nil && (m.view != viewCron ||
		!slices.ContainsFunc(m.cron.stack, func(f cronFrame) bool { return f.ref == cronRef{cronJobs, h.job} })) {
		m.cron.history = nil
	}
	return m
}

// cronSyncHistory reads the newest page when a job detail opens, and again
// after project events only while no older page is shown. Loaded older pages
// stay a navigable snapshot until an explicit refresh.
func (m Model) cronSyncHistory() (Model, tea.Cmd) {
	job := m.cronOpenJob()
	h := m.cron.history
	if job == "" || (h != nil && h.job == job && (h.out || h.older || h.events == m.cron.events)) {
		return m, nil
	}
	return m.cronReadHistory(job, "")
}

// cronReadHistory requests one page of the job's runs. A newer request
// supersedes any reply still in flight.
func (m Model) cronReadHistory(job, cursor string) (Model, tea.Cmd) {
	h := cronJobHistory{job: job}
	if m.cron.history != nil && m.cron.history.job == job {
		h = *m.cron.history
	}
	m.cron.historySeq++
	h.seq, h.cursor, h.out = m.cron.historySeq, cursor, true
	if cursor == "" {
		h.events = m.cron.events
	}
	m.cron.history = &h
	reader, id := m.api, m.scope.projectID
	msg := cronHistoryMsg{conn: m.connGen, scope: m.scopeGen, seq: h.seq, job: job, cursor: cursor}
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
	old := m.cron.history
	if msg.conn != m.connGen || msg.scope != m.scopeGen || old == nil || !old.out || msg.seq != old.seq {
		return m
	}
	h := *old
	h.out, h.err = false, msg.err
	switch {
	case msg.err != nil:
	case msg.cursor == "":
		h.runs, h.next, h.loaded, h.older = msg.runs, msg.next, true, false
	default:
		h.runs, h.next, h.older = append(slices.Clone(h.runs), msg.runs...), msg.next, true
	}
	if msg.err == nil && len(msg.runs) == 0 {
		h.next = ""
	}
	m.cron.history = &h
	return m
}

// cronRunSource is where the top run frame's observation comes from: the
// loaded pages of the job detail that linked it, or else the project sample.
func (m Model) cronRunSource(sample []generated.CronRun) []generated.CronRun {
	n, h := len(m.cron.stack), m.cron.history
	if n > 1 && h != nil && m.cron.stack[n-2].ref == (cronRef{cronJobs, h.job}) {
		return h.runs
	}
	return sample
}

// cronJobRuns renders the job's loaded pages. events is m.cron.events, which
// marks pages read before the latest project event as stale.
func cronJobRuns(d *cronDoc, h *cronJobHistory, job string, events uint64) {
	d.section("Run history of this job")
	refreshing := h != nil && h.out && h.cursor == ""
	switch {
	case h == nil || h.job != job || (!h.loaded && h.out):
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
	switch {
	case len(h.runs) == 0:
		d.text("No runs recorded for this job", cronRef{})
		return
	case h.next != "":
		d.text("Incomplete: older runs are not loaded", cronRef{})
	case h.older:
		d.text("Oldest run reached · pages read separately; r reloads", cronRef{})
	default:
		d.text("Complete: every recorded run is loaded", cronRef{})
	}
	if h.older && h.events != events {
		d.text("Stale: runs changed since loading; r reloads", cronRef{})
	}
	d.text(cronObservationSummary(h.runs), cronRef{})
	d.section("Run links · " + cronCount(len(h.runs), "loaded run"))
	for _, r := range h.runs {
		d.text(r.Status+" · "+r.CreatedAt.Format(time.RFC3339)+" · "+deref(r.Summary.Message), cronRef{cronRuns, r.UID})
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
