package tui

import (
	"cmp"
	"context"
	"net/http"
	"slices"

	tea "charm.land/bubbletea/v2"
	"go.kenn.io/kata/pkg/client/generated"
)

type cronRunComment struct {
	issueUID           string
	seq, events        uint64
	out, loaded, dirty bool
	latest             *CommentEntry
	err                error
}

type cronRunCommentMsg struct {
	conn, scope, seq uint64
	comments         []CommentEntry
	err              error
}

func (m Model) cronSyncRunComment() (Model, tea.Cmd) {
	i := len(m.cron.stack) - 1
	if i < 0 || m.cron.stack[i].ref.kind != cronRuns || m.cron.data == nil {
		return m, nil
	}
	frame := m.cron.stack[i]
	run, ok := m.cronShownRun(frame.ref.uid)
	uid := deref(run.IssueUID)
	if !ok || uid == "" {
		return m, nil
	}
	c := cronRunComment{issueUID: uid}
	if old := frame.comment; old != nil && old.issueUID == uid {
		if old.out || (!old.dirty && old.events == m.cron.events) {
			return m, nil
		}
		c = *old
	}
	m.cron.historySeq++
	c.seq, c.events, c.out, c.dirty = m.cron.historySeq, m.cron.events, true, false
	m.cron.stack = slices.Clone(m.cron.stack)
	m.cron.stack[i].comment = &c

	reader, id := m.api, m.scope.projectID
	msg := cronRunCommentMsg{conn: m.connGen, scope: m.scopeGen, seq: c.seq}
	return m, func() tea.Msg {
		detail, err := cronRead(reader, func(ctx context.Context, id int64) (*IssueDetail, error) {
			return reader.readIssue(ctx, id, uid)
		}, id)
		// Historical references can resolve to an issue moved to another project.
		switch {
		case err != nil:
			msg.err = err
		case detail == nil || detail.Issue == nil || detail.Issue.ProjectID != id || detail.Issue.UID != uid:
			msg.err = &APIError{Status: http.StatusNotFound}
		default:
			msg.comments = detail.Comments
		}
		return msg
	}
}

func (m Model) cronRunCommentLoaded(msg cronRunCommentMsg) Model {
	if msg.conn != m.connGen || msg.scope != m.scopeGen {
		return m
	}
	i := slices.IndexFunc(m.cron.stack, func(f cronFrame) bool {
		return f.comment != nil && f.comment.seq == msg.seq
	})
	if i < 0 {
		return m
	}
	// Preserve a selected definition link when the comment changes height.
	view := m
	view.cron.stack = m.cron.stack[:i+1]
	_, _, before := cronScreen(view)
	cursor := m.cron.stack[i].cursor
	var target cronRef
	if cursor >= 0 && cursor < len(before) {
		target = before[cursor].target
	}
	c := *m.cron.stack[i].comment
	c.out, c.loaded, c.err, c.latest = false, true, msg.err, nil
	if msg.err == nil && len(msg.comments) > 0 {
		c.latest = new(slices.MaxFunc(msg.comments, func(a, b CommentEntry) int {
			return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.UID, b.UID))
		}))
	}
	m.cron.stack = slices.Clone(m.cron.stack)
	m.cron.stack[i].comment = &c
	if target.uid != "" {
		view = m
		view.cron.stack = m.cron.stack[:i+1]
		_, _, after := cronScreen(view)
		if n := slices.IndexFunc(after, func(line cronLine) bool { return line.target == target }); n >= 0 {
			m.cron.stack[i].cursor = n
		}
	}
	return m
}

func cronRunCommentSection(d *cronDoc, run generated.CronRun, c *cronRunComment) {
	d.section("Latest comment on " + cronRunIssue(run))
	switch {
	case c == nil || c.issueUID != deref(run.IssueUID):
		// A failed Runs read can leave a visible row without a current link.
		d.text("Latest comment unavailable · r retries", cronRef{})
	case !c.loaded:
		d.text("Loading the issue's latest comment…", cronRef{})
	case isHTTPNotFound(c.err):
		d.text("Issue not found in this project", cronRef{})
	case c.err != nil:
		d.text("Latest comment unavailable: "+c.err.Error()+" · r retries", cronRef{})
	case c.latest == nil:
		d.text("No comments on this issue", cronRef{})
	default:
		d.text(commentAttribution(*c.latest)+" · "+humanizeRelative(c.latest.CreatedAt), cronRef{})
		d.text(c.latest.Body, cronRef{})
	}
}

// Invalidate only comments belonging to a matching open run frame. A pending
// read retains the dirty flag so its reply is followed by another read.
func (m Model) invalidateCronRunComment(msg eventReceivedMsg) Model {
	switch msg.eventType {
	case "issue.commented", "issue.comment_edited", "issue.moved", "issue.soft_deleted", "issue.restored", "issue.snapshot", "issue.restated":
	default:
		return m
	}
	// Move events belong to the destination project, including when sent to
	// source-project subscribers. The issue UID identifies the affected frame.
	if msg.issueUID == "" || (msg.eventType != "issue.moved" && msg.projectID != m.scope.projectID) {
		return m
	}
	for i, frame := range m.cron.stack {
		if frame.comment == nil || frame.comment.issueUID != msg.issueUID {
			continue
		}
		m.cron.stack = slices.Clone(m.cron.stack)
		c := *frame.comment
		c.dirty = true
		m.cron.stack[i].comment = &c
	}
	return m
}
