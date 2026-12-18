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
	// events is m.cron.closeEvents when the read started.
	events uint64
	url    string
	// err is the last read's failure; a not-found issue is no link, not an error.
	err error
}

type cronTranscriptMsg struct {
	conn, scope, seq uint64
	url              string
	err              error
}

type cronTranscriptOpenedMsg struct{ err error }

// cronSyncTranscript reads the open run's issue transcript link when the run
// opens and again after any issue closes or reopens, a stream reset, or `r`,
// only when the daemon has AgentsView configured. A reread keeps the shown
// link until its reply lands.
func (m Model) cronSyncTranscript() (Model, tea.Cmd) {
	n := len(m.cron.stack)
	if n == 0 || m.cron.stack[n-1].ref.kind != cronRuns || m.cron.data == nil || !m.cron.data.project.agentsView {
		return m, nil
	}
	run, ok := m.cronShownRun(m.cron.stack[n-1].ref.uid)
	issueUID := deref(run.IssueUID)
	if !ok || issueUID == "" {
		return m, nil
	}
	shown := cronTranscript{issueUID: issueUID}
	if t := m.cron.stack[n-1].transcript; t != nil && t.issueUID == issueUID {
		if t.events == m.cron.closeEvents {
			return m, nil
		}
		shown = *t
	}
	reader, ok := cronOptionalReader[cronTranscriptAPI](m.api)
	if !ok {
		return m, nil
	}
	m.cron.transcriptSeq++
	shown.seq, shown.events = m.cron.transcriptSeq, m.cron.closeEvents
	m.cron.stack = slices.Clone(m.cron.stack)
	m.cron.stack[n-1].transcript = &shown
	msg := cronTranscriptMsg{conn: m.connGen, scope: m.scopeGen, seq: shown.seq}
	id := m.scope.projectID
	return m, func() tea.Msg {
		msg.url, msg.err = cronRead(reader, func(ctx context.Context, id int64) (string, error) {
			return reader.CronIssueTranscript(ctx, id, issueUID)
		}, id)
		return msg
	}
}

// cronTranscriptLoaded applies a reply to the frame whose latest read it
// answers. A failed read keeps what was shown and reports the failure.
func (m Model) cronTranscriptLoaded(msg cronTranscriptMsg) Model {
	if msg.conn != m.connGen || msg.scope != m.scopeGen {
		return m
	}
	i := slices.IndexFunc(m.cron.stack, func(f cronFrame) bool { return f.transcript != nil && f.transcript.seq == msg.seq })
	if i < 0 {
		return m
	}
	t := *m.cron.stack[i].transcript
	t.err = nil
	switch {
	case msg.err == nil:
		t.url = msg.url
	case isHTTPNotFound(msg.err):
		t.url = ""
	default:
		t.err = msg.err
	}
	m.cron.stack = slices.Clone(m.cron.stack)
	m.cron.stack[i].transcript = &t
	return m
}

// cronIssueCloseChanged makes a run detail on the stack reread its link when
// its issue closed or reopened, or when the event names no issue.
func (m Model) cronIssueCloseChanged(issueUID string) Model {
	if issueUID == "" || slices.ContainsFunc(m.cron.stack, func(f cronFrame) bool {
		return f.transcript != nil && f.transcript.issueUID == issueUID
	}) {
		m.cron.closeEvents++
	}
	return m
}

// cronTranscriptSection offers the run's linked issue's recorded transcript.
// The session closed the issue; it is not evidence of what the run did.
func cronTranscriptSection(d *cronDoc, m Model, issueUID, issueLabel string) {
	n := len(m.cron.stack)
	if n == 0 || m.cron.data == nil || !m.cron.data.project.agentsView {
		return
	}
	t := m.cron.stack[n-1].transcript
	if t == nil || t.issueUID != issueUID || (t.url == "" && t.err == nil) {
		return
	}
	d.section("Issue transcript")
	if t.url != "" {
		d.text("↵ Open in AgentsView", cronRef{cronOpenTranscript, t.url})
		d.text(t.url, cronRef{})
		d.text("Recorded when "+issueLabel+" closed; not proof of what this run did.", cronRef{})
	}
	if t.err != nil {
		label := "Link unavailable: "
		if t.url != "" {
			label = "Refresh failed: "
		}
		d.text(label+t.err.Error()+" · r retries", cronRef{})
	}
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
