package tui

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/tui/tuiclient"
	"go.kenn.io/kata/pkg/client/generated"
)

type cronCommentTestAPI struct {
	*cronReadTestAPI
	body  tuiclient.ShowIssueBody
	err   error
	reads []string
	t     *testing.T
}

func (a *cronCommentTestAPI) ReadIssue(ctx context.Context, projectID int64, ref string) (*tuiclient.IssueDetail, error) {
	require.Equal(a.t, int64(7), projectID)
	a.reads = append(a.reads, ref)
	if a.err != nil {
		return nil, a.err
	}
	client := tuiclient.NewClient("http://daemon.example", &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return jsonResponse(a.t, a.body), nil
	})})
	return client.ReadIssue(ctx, projectID, ref)
}

const commentIssue = "01ARZ3NDEKTSV4RRFFQ69G5FAX"

func cronCommentFixture(t *testing.T) (Model, *cronCommentTestAPI) {
	t.Helper()
	m, reader := historyFixture(t, nil)
	a := &cronCommentTestAPI{cronReadTestAPI: reader, t: t}
	a.body.Issue = tuiclient.Issue{UID: commentIssue, ProjectID: 7}
	m.api = a
	r := &m.cron.data.runs[0]
	r.IssueUID, r.IssueShortID = new(commentIssue), new("a1b2")
	return sendRune(m, '3'), a
}

func TestCronRunLatestComment(t *testing.T) {
	defer snapshotInit(t)()
	m, a := cronCommentFixture(t)
	at := snapshotFixedNow.Add(-3 * time.Hour)
	a.body.Comments = []tuiclient.CommentEntry{
		{UID: "z", CreatedAt: at.Add(-time.Hour), Body: "Older"},
		{UID: "b", CreatedAt: at, Author: "alice", Body: "Token\x07 \x1b[31mrotated\x1b[0m"},
	}
	m, cmd := pressEnter(m)
	require.Contains(t, m.viewBody(), "Loading the issue's latest comment…")
	m = deliverCron(m, cmd)
	require.Equal(t, []string{commentIssue}, a.reads)
	text, _ := historyView(m)
	require.Contains(t, text, "Report ready")
	require.Contains(t, text, "Latest comment on #a1b2\nalice · 3h ago\nToken rotated")
	require.NotContains(t, text, "Older")
	require.Less(t, strings.Index(text, "Message"), strings.Index(text, "Latest comment"))
	require.Less(t, strings.Index(text, "Latest comment"), strings.Index(text, "Recorded with"))
}

func TestCronRunCommentRefresh(t *testing.T) {
	m, a := cronCommentFixture(t)
	a.body.Comments = []tuiclient.CommentEntry{{Body: "First reply"}}
	m, cmd := pressEnter(m)
	for _, key := range "jk" {
		var move tea.Cmd
		m, move = updateModel(m, keyRune(key))
		require.Nil(t, move)
	}
	m = deliverCron(m, cmd)
	m, move := updateModel(m, keyRune('j'))
	require.Nil(t, move)
	require.Equal(t, []string{commentIssue}, a.reads)
	a.body.Comments = []tuiclient.CommentEntry{{Body: "Refreshed reply"}}
	m, cmd = updateModel(m, keyRune('r'))
	require.Contains(t, m.viewBody(), "First reply")
	m = deliverCron(m, cmd)
	require.Contains(t, m.viewBody(), "Refreshed reply")
	require.Len(t, a.reads, 2)
	m, cmd = pressEnter(sendRune(m, 'h'))
	require.NotContains(t, m.viewBody(), "Refreshed reply")
	deliverCron(m, cmd)
	require.Len(t, a.reads, 3)
}

func TestCronRunCommentStaleReplies(t *testing.T) {
	m, a := cronCommentFixture(t)
	other := historyRun("other", "failed", "Other run", 2*time.Hour)
	other.IssueUID = new("other-issue")
	m.cron.data.runs = append(m.cron.data.runs, other)
	a.body.Comments = []tuiclient.CommentEntry{{Body: "Late reply"}}
	m, first := pressEnter(m)
	late := first()
	m, cmd := pressEnter(sendRune(sendRune(m, 'h'), 'j'))
	a.body.Issue.UID = "other-issue"
	a.body.Comments = []tuiclient.CommentEntry{{Body: "Current reply"}}
	reply := cmd().(cronRunCommentMsg)
	staleConn, staleScope := reply, reply
	staleConn.conn++
	staleScope.scope++
	for _, stale := range []tea.Msg{late, staleConn, staleScope} {
		m, _ = updateModel(m, stale)
		require.Contains(t, m.viewBody(), "Loading the issue's latest comment…")
	}
	m, _ = updateModel(m, reply)
	require.Contains(t, m.viewBody(), "Current reply")
	require.Equal(t, []string{commentIssue, "other-issue"}, a.reads)
}

func TestCronRunCommentStates(t *testing.T) {
	for _, tc := range []struct {
		name  string
		issue tuiclient.Issue
		err   error
		want  string
	}{
		{"moved", tuiclient.Issue{UID: commentIssue, ProjectID: 8}, nil, "Issue not found in this project"},
		{"different UID", tuiclient.Issue{UID: "other", ProjectID: 7}, nil, "Issue not found in this project"},
		{"deleted", tuiclient.Issue{}, &tuiclient.APIError{Status: http.StatusNotFound}, "Issue not found in this project"},
		{"forbidden", tuiclient.Issue{}, &tuiclient.APIError{Status: http.StatusForbidden, Code: "denied", Message: "no access"}, "Latest comment unavailable: denied: no access · r retries"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, a := cronCommentFixture(t)
			a.body.Comments = []tuiclient.CommentEntry{{Body: "Visible before refresh"}}
			m, cmd := pressEnter(m)
			m = deliverCron(m, cmd)
			require.Contains(t, m.viewBody(), "Visible before refresh")
			a.body.Issue, a.err = tc.issue, tc.err
			a.body.Comments = []tuiclient.CommentEntry{{Body: "Wrong issue"}}
			m, cmd = updateModel(m, keyRune('r'))
			m = deliverCron(m, cmd)
			text, _ := historyView(m)
			require.Contains(t, text, tc.want)
			require.NotContains(t, text, "Visible before refresh")
			require.NotContains(t, text, "Wrong issue")
			if tc.name == "forbidden" {
				a.body.Issue, a.body.Comments, a.err = tuiclient.Issue{UID: commentIssue, ProjectID: 7}, nil, nil
				m, cmd = updateModel(m, keyRune('r'))
				m = deliverCron(m, cmd)
				require.Contains(t, m.viewBody(), "No comments on this issue")
			}
		})
	}
	m, a := cronCommentFixture(t)
	m.cron.data.runs[0].IssueUID = nil
	m, cmd := pressEnter(m)
	m = deliverCron(m, cmd)
	require.Empty(t, a.reads)
	require.NotContains(t, m.viewBody(), "Latest comment")
}

func TestCronRunCommentPinnedHistory(t *testing.T) {
	m, a := cronCommentFixture(t)
	run := historyRun("older", "failed", "Older run", 48*time.Hour)
	run.IssueUID = new("pinned-issue")
	a.body.Issue.UID = "pinned-issue"
	a.body.Comments = []tuiclient.CommentEntry{{Body: "Pinned reply"}}
	a.pages = map[string]cronTestPage{
		historyJob + "@":       {runs: m.cron.data.runs, next: "cursor"},
		historyJob + "@cursor": {runs: []generated.CronRun{run}},
	}
	m, cmd := pressEnter(sendRune(m, '2'))
	m = deliverCron(m, cmd)
	m, cmd = pressEnter(cursorOn(t, m, cronRef{cronLoadOlder, historyJob}))
	m = deliverCron(m, cmd)
	m, pending := pressEnter(cursorOn(t, m, cronRef{cronRuns, "older"}))
	m, cmd = pressEnter(cursorOn(t, m, cronRef{cronJobs, historyJob}))
	m = deliverCron(m, cmd)
	m = deliverCron(m, pending)
	require.NotContains(t, m.viewBody(), "Pinned reply")
	m, cmd = updateModel(m, keyRune('h'))
	m = deliverCron(m, cmd)
	require.Contains(t, m.viewBody(), "Older run")
	require.Contains(t, m.viewBody(), "Pinned reply")
	require.Equal(t, []string{"pinned-issue"}, a.reads)
}

func TestCronRunCommentRetainedRun(t *testing.T) {
	m, a := cronCommentFixture(t)
	// A failed list refresh keeps the row visible, but cronShownRun cannot
	// supply a current link until the Runs read succeeds again.
	m.cron.data.runsErr = &tuiclient.APIError{Status: http.StatusServiceUnavailable}
	m, cmd := pressEnter(m)
	m = deliverCron(m, cmd)
	text, _ := historyView(m)
	require.Contains(t, text, "Latest comment unavailable")
	require.Empty(t, a.reads)

	m, cmd = updateModel(m, keyRune('r'))
	m, retry := deliverCronReads(m, runCmdTree(cmd))
	m = deliverCron(m, retry)
	require.Equal(t, []string{commentIssue}, a.reads)
	require.Contains(t, m.viewBody(), "No comments on this issue")

	// A retained preview for a different linked issue must not be shown.
	m.cron.stack[len(m.cron.stack)-1].comment.issueUID = "other-issue"
	require.Contains(t, m.viewBody(), "Latest comment unavailable")
	require.NotContains(t, m.viewBody(), "No comments on this issue")
}

func TestCronRunCommentIssueEvents(t *testing.T) {
	for _, kind := range []string{"issue.commented", "issue.comment_edited", "issue.moved", "issue.soft_deleted", "issue.restored", "issue.snapshot", "issue.restated"} {
		t.Run(kind, func(t *testing.T) {
			m, a := cronCommentFixture(t)
			a.body.Comments = []tuiclient.CommentEntry{{Body: "Before"}}
			m, cmd := pressEnter(m)
			m = deliverCron(m, cmd)
			a.body.Comments = []tuiclient.CommentEntry{{Body: "After"}}
			projectID := int64(7)
			if kind == "issue.moved" {
				projectID = 8
			}
			next, _ := m.handleEventReceived(eventReceivedMsg{eventType: kind, projectID: projectID, issueUID: commentIssue})
			m = next.(Model)
			m, cmd = m.cronSync()
			m = deliverCron(m, cmd)
			require.Contains(t, m.viewBody(), "After")
			require.Len(t, a.reads, 2)
		})
	}
}

func TestCronRunCommentEventDuringReadAndChild(t *testing.T) {
	m, a := cronCommentFixture(t)
	a.body.Comments = []tuiclient.CommentEntry{{Body: "Old"}}
	m, cmd := pressEnter(m)
	old := cmd()
	next, _ := m.handleEventReceived(eventReceivedMsg{eventType: "issue.commented", projectID: 7, issueUID: commentIssue})
	m = next.(Model)
	a.body.Comments = []tuiclient.CommentEntry{{Body: "New"}}
	m, cmd = m.cronSync()
	m = deliverCron(m, cmd)
	m, cmd = updateModel(m, old)
	m = deliverCron(m, cmd)
	require.Contains(t, m.viewBody(), "New")
	m, cmd = pressEnter(cursorOn(t, m, cronRef{cronJobs, historyJob}))
	m = deliverCron(m, cmd)
	a.body.Comments = []tuiclient.CommentEntry{{Body: "Child update"}}
	next, _ = m.handleEventReceived(eventReceivedMsg{eventType: "issue.comment_edited", projectID: 7, issueUID: commentIssue})
	m = next.(Model)
	m, cmd = updateModel(m, keyRune('h'))
	m = deliverCron(m, cmd)
	require.Contains(t, m.viewBody(), "Child update")
}

func TestCronRunCommentPlacementAndLink(t *testing.T) {
	m, a := cronCommentFixture(t)
	a.body.Comments = []tuiclient.CommentEntry{{Body: "A long comment\nwith multiple lines"}}
	m, cmd := pressEnter(m)
	text, _ := historyView(m)
	require.Less(t, strings.Index(text, "Message"), strings.Index(text, "Latest comment"))
	require.Less(t, strings.Index(text, "Latest comment"), strings.Index(text, "Recorded with"))
	m = cursorOn(t, m, cronRef{cronJobs, historyJob})
	m = deliverCron(m, cmd)
	m, cmd = pressEnter(m)
	m = deliverCron(m, cmd)
	require.Equal(t, cronJobs, m.cron.stack[len(m.cron.stack)-1].ref.kind)
}

func TestCronRunCommentIgnoresUnrelatedEvents(t *testing.T) {
	m, a := cronCommentFixture(t)
	m, cmd := pressEnter(m)
	m = deliverCron(m, cmd)
	for _, event := range []eventReceivedMsg{
		{eventType: "issue.commented", projectID: 7, issueUID: "another-issue"},
		{eventType: "issue.commented", projectID: 8, issueUID: commentIssue},
		{eventType: "issue.updated", projectID: 7, issueUID: commentIssue},
		{eventType: "issue.commented", projectID: 7, issueUID: ""},
	} {
		next, _ := m.handleEventReceived(event)
		m = next.(Model)
		m, cmd = m.cronSync()
		m = deliverCron(m, cmd)
	}
	require.Len(t, a.reads, 1)
}

func TestCronRunCommentResetRefresh(t *testing.T) {
	m, a := cronCommentFixture(t)
	a.body.Comments = []tuiclient.CommentEntry{{Body: "Before reset"}}
	m, cmd := pressEnter(m)
	m = deliverCron(m, cmd)
	a.body.Comments = []tuiclient.CommentEntry{{Body: "After reset"}}
	next, _ := m.handleResetRequired(resetRequiredMsg{})
	m = next.(Model)
	m, cmd = m.cronSync()
	m = deliverCron(m, cmd)
	require.Contains(t, m.viewBody(), "After reset")
	require.Len(t, a.reads, 2)
}
