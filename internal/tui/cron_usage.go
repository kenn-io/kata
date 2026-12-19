package tui

import (
	"context"
	"errors"

	tea "charm.land/bubbletea/v2"
	"go.kenn.io/kata/internal/cronusage"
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
	uid, revision := m.cronUsageRun()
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
// in the loaded data.
func (m Model) cronUsageRun() (string, int64) {
	n := len(m.cron.stack)
	if m.view != viewCron || m.scope.allProjects || m.scope.projectID == 0 || n == 0 || m.cron.data == nil || m.cron.data.projectErr != nil {
		return "", 0
	}
	ref := m.cron.stack[n-1].ref
	source := m.cron.data.project.usage
	if ref.kind != cronRuns || source == nil || source.Source != generated.CronUsageSourceAgentsView {
		return "", 0
	}
	run, ok := m.cronShownRun(ref.uid)
	if !ok {
		return "", 0
	}
	return run.UID, run.Revision
}

// fetchCronUsage starts one bounded read for the open run, keeping an
// accepted amount on screen while a refresh is pending.
func (m Model) fetchCronUsage() (Model, tea.Cmd) {
	run, ok := m.cronShownRun(m.cron.usage.uid)
	if ok && len(run.Summary.Sessions) == 0 {
		incomplete := run.Summary.SessionsIncomplete != nil && *run.Summary.SessionsIncomplete
		state := generated.RunUsageStateNoSessions
		if incomplete {
			state = generated.RunUsageStateUnknown
		}
		m.cron.usage.loading, m.cron.usage.err = false, nil
		m.cron.usage.result = &generated.RunUsage{State: state, SessionsIncomplete: incomplete}
		return m, nil
	}
	m.cron.usage.loading, m.cron.usage.err = true, nil
	reader, id := m.api, m.scope.projectID
	msg := cronUsageMsg{conn: m.connGen, scope: m.scopeGen, seq: m.cron.usageSeq, uid: m.cron.usage.uid}
	return m, func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), max(cronUsageTimeout, requestTimeoutFor(reader)))
		defer cancel()
		msg.usage, msg.err = reader.CronRunUsage(ctx, id, msg.uid)
		return msg
	}
}

// cronUsageLoaded applies a read only while its daemon, project, run and
// sequence are still current, so a late answer cannot replace a newer one.
func (m Model) cronUsageLoaded(msg cronUsageMsg) Model {
	if uid, _ := m.cronUsageRun(); msg.conn != m.connGen || msg.scope != m.scopeGen || msg.seq != m.cron.usageSeq || msg.uid != m.cron.usage.uid || msg.uid != uid {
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
		if !ok || msg.usage.RunUID != msg.uid || !cronUsageMatchesSessions(run.Summary, msg.usage) {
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

// cronUsageMatchesSessions ensures the priced sessions describe the observation on screen.
func cronUsageMatchesSessions(summary generated.SummaryResponse, usage generated.RunUsage) bool {
	if (summary.SessionsIncomplete != nil && *summary.SessionsIncomplete) != usage.SessionsIncomplete || len(summary.Sessions) != len(usage.Sessions) {
		return false
	}
	for i, session := range summary.Sessions {
		if session.Agent != usage.Sessions[i].Agent || session.SessionID != usage.Sessions[i].SessionID {
			return false
		}
	}
	return true
}
