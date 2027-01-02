package tui

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/tui/tuiclient"
)

const (
	transcriptIssueUID = "01ARZ3NDEKTSV4RRFFQ69G5FC1"
	transcriptURL      = "https://agentsview.example/sessions/0f3c1d2e-1111-4222-8333-444455556666"
)

type cronTranscriptTestAPI struct {
	*cronReadTestAPI
	url   string
	err   error
	reads []string
}

func (a *cronTranscriptTestAPI) ReadIssue(_ context.Context, projectID int64, ref string) (*tuiclient.IssueDetail, error) {
	return &tuiclient.IssueDetail{
		Issue:    &tuiclient.Issue{UID: ref, ProjectID: projectID},
		Comments: []tuiclient.CommentEntry{{Body: "Run investigated", CreatedAt: snapshotFixedNow}},
	}, nil
}

func (a *cronTranscriptTestAPI) CronIssueTranscript(_ context.Context, projectID int64, issueUID string) (string, error) {
	if projectID != 7 {
		return "", errors.New("unexpected project")
	}
	a.reads = append(a.reads, issueUID)
	return a.url, a.err
}

// transcriptFixture is the runs tab with one run linked to an issue, the
// AgentsView capability on and a recording browser opener.
func transcriptFixture(t *testing.T) (Model, *cronTranscriptTestAPI, *[]string) {
	t.Helper()
	m := cronFixture(t)
	m.cron.data.project.AgentsView = true
	m.cron.data.runs[0].IssueUID, m.cron.data.runs[0].IssueShortID = new(transcriptIssueUID), new("a1b2")
	api := &cronTranscriptTestAPI{cronReadTestAPI: &cronReadTestAPI{KataAPI: &inboxTestAPI{}, data: *m.cron.data}, url: transcriptURL}
	m.api = newUndoClient(api)
	var opened []string
	m.opts.OpenURL = func(_ context.Context, url string) error {
		opened = append(opened, url)
		return nil
	}
	return sendRune(m, '3'), api, &opened
}

func openRunDetail(m Model) Model {
	m, cmd := updateModel(m, tea.KeyPressMsg{Code: tea.KeyEnter})
	return deliverCron(m, cmd)
}

func TestCronTranscriptOpensRecordedSession(t *testing.T) {
	m, api, opened := transcriptFixture(t)
	m = openRunDetail(m)
	require.Equal(t, []string{transcriptIssueUID}, api.reads)
	text := cronDetailText(m)
	require.Contains(t, text, "Run investigated")
	require.Less(t, strings.Index(text, "Message"), strings.Index(text, "Latest comment on #a1b2"))
	require.Less(t, strings.Index(text, "Latest comment on #a1b2"), strings.Index(text, "Issue transcript"))
	require.Less(t, strings.Index(text, "Issue transcript"), strings.Index(text, "Recorded with"))

	_, _, lines := cronScreen(m)
	row := slices.IndexFunc(lines, func(l cronLine) bool { return l.target.kind == cronOpenTranscript })
	for range row {
		m = sendRune(m, 'j')
	}
	m, cmd := updateModel(m, tea.KeyPressMsg{Code: tea.KeyEnter})
	require.Len(t, m.cron.stack, 1, "the row opens the browser instead of following a link")
	msgs := runCmdTree(cmd)
	require.Equal(t, []string{transcriptURL}, *opened)
	require.Contains(t, msgs, tea.Msg(cronTranscriptOpenedMsg{}))

	m, _ = updateModel(m, cronTranscriptOpenedMsg{err: errors.New("no browser")})
	require.NotNil(t, m.toast)
	require.Equal(t, "Could not open AgentsView: no browser", m.toast.text)
}

func TestCronTranscriptHidden(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*Model, *cronTranscriptTestAPI)
		reads int
	}{
		{"agentsview off", func(m *Model, a *cronTranscriptTestAPI) {
			m.cron.data.project.AgentsView, a.data.project.AgentsView = false, false
		}, 0},
		{"run without issue", func(m *Model, a *cronTranscriptTestAPI) {
			m.cron.data.runs = slices.Clone(m.cron.data.runs)
			m.cron.data.runs[0].IssueUID = nil
			a.data.runs = slices.Clone(m.cron.data.runs)
		}, 0},
		{"no recorded link", func(_ *Model, a *cronTranscriptTestAPI) { a.url = "" }, 1},
		{"issue not found", func(_ *Model, a *cronTranscriptTestAPI) {
			a.err = &tuiclient.APIError{Status: 404, Code: "issue_not_found"}
		}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, api, _ := transcriptFixture(t)
			tc.setup(&m, api)
			m = openRunDetail(m)
			require.Len(t, api.reads, tc.reads)
			require.NotContains(t, cronDetailText(m), "Issue transcript")
		})
	}
}

func TestCronTranscriptReadFailure(t *testing.T) {
	m, api, _ := transcriptFixture(t)
	api.err = errors.New("daemon unavailable")
	m = openRunDetail(m)
	require.Contains(t, cronDetailText(m), "Issue transcript\nLink unavailable: daemon unavailable · r retries")
	require.NotContains(t, cronDetailText(m), "Open in AgentsView")
}

func TestCronTranscriptRereadFailure(t *testing.T) {
	m, api, _ := transcriptFixture(t)
	m.sseCh = nil
	m = openRunDetail(m)
	api.err = errors.New("daemon unavailable")
	m, cmd := updateModel(m, eventReceivedMsg{eventType: "issue.reopened", projectID: 7, issueUID: transcriptIssueUID})
	m = deliverCron(m, cmd)
	require.Contains(t, cronDetailText(m), "closed; not proof of what this run did.\nRefresh failed: daemon unavailable · r retries")
}

func TestCronTranscriptIgnoresOtherIssues(t *testing.T) {
	m, api, _ := transcriptFixture(t)
	m.sseCh = nil
	m = openRunDetail(m)
	m, cmd := updateModel(m, eventReceivedMsg{eventType: "issue.closed", projectID: 7, issueUID: "01ARZ3NDEKTSV4RRFFQ69G5FC9"})
	m = deliverCron(m, cmd)
	require.Len(t, api.reads, 1)
}

func TestCronTranscriptRereads(t *testing.T) {
	for _, tc := range []struct {
		name    string
		trigger tea.Msg
	}{
		{"refresh key", keyRune('r')},
		{"issue closed", eventReceivedMsg{eventType: "issue.closed", projectID: 7, issueUID: transcriptIssueUID}},
		{"issue restored", eventReceivedMsg{eventType: "issue.restored", projectID: 7, issueUID: transcriptIssueUID}},
		{"stream reset", resetRequiredMsg{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, api, _ := transcriptFixture(t)
			m.sseCh = nil // the event path re-arms the SSE wait
			api.url = ""
			m = openRunDetail(m)
			require.NotContains(t, cronDetailText(m), "Issue transcript")

			// The issue closes later and the trigger reads again; the first
			// read's reply, arriving after the second's, is dropped.
			stale := cronTranscriptMsg{conn: m.connGen, scope: m.scopeGen, seq: m.cron.stack[0].transcript.seq}
			api.url = transcriptURL
			m, cmd := updateModel(m, tc.trigger)
			for _, msg := range runCmdTree(cmd) {
				if reply, ok := msg.(cronTranscriptMsg); ok {
					m, _ = updateModel(m, reply)
				}
			}
			m, _ = updateModel(m, stale)
			require.Len(t, api.reads, 2)
			require.Contains(t, cronDetailText(m), transcriptURL)
		})
	}
}

// The issue closes while the user looks at the run's job; back on the run,
// the section follows the close.
func TestCronTranscriptCloseWhileChildOpen(t *testing.T) {
	m, api, _ := transcriptFixture(t)
	m.sseCh = nil
	api.url = ""
	m = openRunDetail(m)
	_, _, lines := cronScreen(m)
	row := slices.IndexFunc(lines, func(l cronLine) bool { return l.target.kind == cronJobs })
	for range row {
		m = sendRune(m, 'j')
	}
	m = openRunDetail(m)
	require.Len(t, m.cron.stack, 2)
	api.url = transcriptURL
	m, cmd := updateModel(m, eventReceivedMsg{eventType: "issue.closed", projectID: 7, issueUID: transcriptIssueUID})
	m = deliverCron(m, cmd)
	m, cmd = updateModel(m, keyRune('h'))
	m = deliverCron(m, cmd)
	require.Contains(t, cronDetailText(m), transcriptURL)
}
