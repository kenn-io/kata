package tui

import (
	"cmp"
	"context"
	"errors"

	tea "charm.land/bubbletea/v2"
	"go.kenn.io/kata/internal/cronusage"
	"go.kenn.io/kata/internal/tui/tuiclient"
	"go.kenn.io/kata/pkg/client/generated"
)

// cronUsage is the live cost of one revision of the open run detail. Each read
// carries the sequence it started under; leaving the run, a new revision of
// it, and each refresh advance the sequence, so only the latest read lands.
type cronUsage struct {
	uid           string
	revision      int64
	loading       bool
	refreshEvents uint64
	result        *generated.RunUsage
	err           error
}
type cronUsageMsg struct {
	conn, scope, seq uint64
	uid              string
	usage            generated.RunUsage
	err              error
}

var errCronPinnedSessionsChanged = errors.New("sessions changed · return to job, refresh history, reopen run")

func (m Model) cronSyncUsage() (Model, tea.Cmd) {
	var usageCmd tea.Cmd
	uid, revision, runsErr := m.cronUsageRun()
	if runsErr != nil {
		// Unless a refresh is still pending, mark the cost stale and read it
		// again once a runs list loads.
		if m.cron.data.events >= m.cron.usage.refreshEvents {
			m.cron.usageSeq++
			m.cron.usage.refreshEvents = m.cron.data.events
			m.cron.usage.loading, m.cron.usage.err = false, runsErr
		}
		return m, nil
	}
	switch {
	case uid != m.cron.usage.uid:
		m.cron.usageSeq++
		m.cron.usage = cronUsage{uid: uid, revision: revision}
		if uid != "" {
			m, usageCmd = m.fetchCronUsage()
		}
	case uid != "" && revision != m.cron.usage.revision:
		// A later observation of the same run may record other sessions, so
		// its earlier cost no longer applies, even if its read already finished.
		m.cron.usageSeq++
		pending := m.cron.usage.refreshEvents
		m.cron.usage = cronUsage{uid: uid, revision: revision, refreshEvents: pending}
		if pending == 0 {
			m, usageCmd = m.fetchCronUsage()
		}
	}
	if uid != "" && m.cron.usage.refreshEvents != 0 && m.cron.data.events >= m.cron.usage.refreshEvents {
		m.cron.usage.refreshEvents = 0
		if usageCmd == nil {
			m, usageCmd = m.fetchCronUsage()
		}
	}
	return m, usageCmd
}

// cronUsageRun names the run whose cost to show, with its loaded revision: the
// open run detail, when the daemon prices runs with AgentsView and the run is
// in the loaded data. When the runs list or the check for AgentsView failed, a
// run already priced here keeps its place, and the error says why.
func (m Model) cronUsageRun() (string, int64, error) {
	n := len(m.cron.stack)
	if m.view != viewCron || m.scope.allProjects || m.scope.projectID == 0 || n == 0 || m.cron.data == nil {
		return "", 0, nil
	}
	ref, data := m.cron.stack[n-1].ref, m.cron.data
	if ref.kind != cronRuns || !data.project.AgentsView {
		return "", 0, nil
	}
	run, ok := m.cronShownRun(ref.uid)
	switch {
	case ok && data.projectErr == nil:
		return run.UID, run.Revision, nil
	case ref.uid == m.cron.usage.uid && (data.projectErr != nil || data.runsErr != nil):
		return ref.uid, m.cron.usage.revision, cmp.Or(data.projectErr, data.runsErr)
	}
	return "", 0, nil
}

// fetchCronUsage starts one bounded read for the open run, keeping an
// accepted amount on screen while a refresh is pending.
func (m Model) fetchCronUsage() (Model, tea.Cmd) {
	m.cron.usage.loading, m.cron.usage.err = true, nil
	reader, id := m.api, m.scope.projectID
	msg := cronUsageMsg{conn: m.connGen, scope: m.scopeGen, seq: m.cron.usageSeq, uid: m.cron.usage.uid}
	return m, func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), max(tuiclient.CronUsageTimeout, tuiclient.RequestTimeoutFor(reader)))
		defer cancel()
		msg.usage, msg.err = reader.CronRunUsage(ctx, id, msg.uid)
		return msg
	}
}

// cronUsageLoaded applies a read only while its daemon, project, run and
// sequence are still current, so a late answer cannot replace a newer one.
func (m Model) cronUsageLoaded(msg cronUsageMsg) Model {
	if uid, _, runsErr := m.cronUsageRun(); runsErr != nil || msg.conn != m.connGen || msg.scope != m.scopeGen || msg.seq != m.cron.usageSeq || msg.uid != m.cron.usage.uid || msg.uid != uid {
		return m
	}
	invalid := false
	if msg.err == nil {
		msg.err = cronusage.Validate(msg.usage)
		invalid = msg.err != nil
	}
	mismatch := false
	if msg.err == nil {
		run, ok := m.cronShownRun(msg.uid)
		if !ok || msg.usage.RunUID != msg.uid || !cronusage.MatchesSessions(run.Summary, msg.usage) {
			mismatch = true
			msg.err = errors.New("sessions changed")
			if m.cron.stack[len(m.cron.stack)-1].run != nil {
				msg.err = errCronPinnedSessionsChanged
			}
		}
	}
	m.cron.usage.loading, m.cron.usage.err = false, msg.err
	if msg.err == nil {
		m.cron.usage.result = &msg.usage
	} else if mismatch || invalid {
		m.cron.usage.result = nil
	}
	return m
}

// cronKeepRunLink keeps an open run's cursor on its link when a refresh, a
// failed reload, a new cost, or a resize changes the text above it.
func (m Model) cronKeepRunLink(old Model) Model {
	i := len(m.cron.stack) - 1
	if i < 0 || m.view != viewCron || old.view != viewCron || m.connGen != old.connGen || m.scopeGen != old.scopeGen || len(old.cron.stack) != i+1 ||
		m.cron.stack[i].ref.kind != cronRuns || m.cron.stack[i].ref != old.cron.stack[i].ref || m.cron.stack[i].cursor != old.cron.stack[i].cursor {
		return m
	}
	was, now := old.cron.usage, m.cron.usage
	if m.cron.data == old.cron.data && m.width == old.width && now.uid == was.uid && now.loading == was.loading && now.result == was.result {
		return m
	}
	return m.cronKeepLink(old, i)
}
