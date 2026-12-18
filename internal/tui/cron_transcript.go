package tui

import (
	"context"
	"encoding/json/v2"
	"slices"

	tea "charm.land/bubbletea/v2"
	"go.kenn.io/kata/internal/transcript"
)

// cronOpenTranscript is the run detail row kind that opens the linked issue's
// recorded transcript URL, carried in the row's uid.
const cronOpenTranscript = -3

// cronTranscript is a run frame's read of its linked issue's transcript link.
type cronTranscript struct {
	issueUID string
	seq      uint64
	out      bool
	url      string
}

type cronTranscriptMsg struct {
	conn, scope, seq uint64
	url              string
	err              error
}

type cronTranscriptOpenedMsg struct{ err error }

// cronSyncTranscript reads the open run's issue transcript link once per
// issue, and only when the daemon has AgentsView configured and this TUI can
// open a browser. `r` clears the frame's read so the next sync repeats it.
func (m Model) cronSyncTranscript() (Model, tea.Cmd) {
	n := len(m.cron.stack)
	if n == 0 || m.cron.stack[n-1].ref.kind != cronRuns || m.cron.data == nil || !m.cron.data.project.agentsView || m.opts.OpenURL == nil {
		return m, nil
	}
	run, ok := m.cronShownRun(m.cron.stack[n-1].ref.uid)
	issueUID := deref(run.IssueUID)
	if !ok || issueUID == "" {
		return m, nil
	}
	if t := m.cron.stack[n-1].transcript; t != nil && t.issueUID == issueUID {
		return m, nil
	}
	reader, ok := cronOptionalReader[cronTranscriptAPI](m.api)
	if !ok {
		return m, nil
	}
	m.cron.transcriptSeq++
	m.cron.stack = slices.Clone(m.cron.stack)
	m.cron.stack[n-1].transcript = &cronTranscript{issueUID: issueUID, seq: m.cron.transcriptSeq, out: true}
	msg := cronTranscriptMsg{conn: m.connGen, scope: m.scopeGen, seq: m.cron.transcriptSeq}
	id := m.scope.projectID
	return m, func() tea.Msg {
		msg.url, msg.err = cronRead(reader, func(ctx context.Context, id int64) (string, error) {
			return reader.CronIssueTranscript(ctx, id, issueUID)
		}, id)
		return msg
	}
}

// cronTranscriptLoaded applies a reply to the frame that asked for it. A
// failed read shows no link; `r` retries.
func (m Model) cronTranscriptLoaded(msg cronTranscriptMsg) Model {
	if msg.conn != m.connGen || msg.scope != m.scopeGen {
		return m
	}
	for i, f := range m.cron.stack {
		if f.transcript == nil || !f.transcript.out || f.transcript.seq != msg.seq {
			continue
		}
		t := *f.transcript
		t.out = false
		if msg.err == nil {
			t.url = msg.url
		}
		m.cron.stack = slices.Clone(m.cron.stack)
		m.cron.stack[i].transcript = &t
		break
	}
	return m
}

// cronTranscriptSection offers the run's linked issue's recorded transcript.
// The session closed the issue; it is not evidence of what the run did.
func cronTranscriptSection(d *cronDoc, m Model, issueUID, issueLabel string) {
	n := len(m.cron.stack)
	if n == 0 || m.cron.data == nil || !m.cron.data.project.agentsView || m.opts.OpenURL == nil {
		return
	}
	t := m.cron.stack[n-1].transcript
	if t == nil || t.url == "" || t.issueUID != issueUID {
		return
	}
	d.section("Issue transcript")
	d.text("↵ Open in AgentsView", cronRef{cronOpenTranscript, t.url})
	d.text(t.url, cronRef{})
	d.text("Recorded when "+issueLabel+" closed; not proof of what this run did.", cronRef{})
}

func cronOpenURL(open func(context.Context, string) error, url string) tea.Cmd {
	if open == nil {
		return nil
	}
	return func() tea.Msg {
		// Bubble Tea commands carry no caller context.
		return cronTranscriptOpenedMsg{err: open(context.Background(), url)}
	}
}

// closingTranscriptURL returns the transcript URL recorded on the close event
// closeUID, or "" when that close recorded none or an invalid one.
func closingTranscriptURL(events []EventLogEntry, closeUID string) string {
	for _, e := range events {
		if e.UID != closeUID || e.Type != "issue.closed" {
			continue
		}
		raw, err := json.Marshal(e.Payload["transcript"])
		var t transcript.Transcript
		if err != nil || json.Unmarshal(raw, &t) != nil || t.URL == "" || t.Validate() != nil {
			return ""
		}
		return t.URL
	}
	return ""
}
