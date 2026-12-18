package tui

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/agentsview"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/pkg/client/generated"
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
	m.cron.data.project.agentsView = true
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
	require.Contains(t, text, "Issue transcript\n↵ Open in AgentsView\n"+transcriptURL+"\nRecorded when #a1b2 closed; not proof of what this run did.")
	require.Less(t, strings.Index(text, "Message"), strings.Index(text, "Issue transcript"))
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
		{"agentsview off", func(m *Model, _ *cronTranscriptTestAPI) { m.cron.data.project.agentsView = false }, 0},
		{"run without issue", func(m *Model, _ *cronTranscriptTestAPI) { m.cron.data.runs[0].IssueUID = nil }, 0},
		{"no recorded link", func(_ *Model, a *cronTranscriptTestAPI) { a.url = "" }, 1},
		{"issue not found", func(_ *Model, a *cronTranscriptTestAPI) { a.err = &APIError{Status: 404, Code: "issue_not_found"} }, 1},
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
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, api, _ := transcriptFixture(t)
			m.sseCh = nil // the event path re-arms the SSE wait
			api.url = ""
			m = openRunDetail(m)
			require.NotContains(t, cronDetailText(m), "Issue transcript")

			// The issue closes later and the trigger reads again; a reply to
			// the first read that arrives late is dropped.
			stale := cronTranscriptMsg{conn: m.connGen, scope: m.scopeGen, seq: m.cron.stack[0].transcript.seq}
			api.url = transcriptURL
			m, cmd := updateModel(m, tc.trigger)
			msgs := runCmdTree(cmd)
			m, _ = updateModel(m, stale)
			require.NotContains(t, cronDetailText(m), "Issue transcript")
			for _, msg := range msgs {
				if reply, ok := msg.(cronTranscriptMsg); ok {
					m, _ = updateModel(m, reply)
				}
			}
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

// Events missed across a stream reset may include the issue's close.
func TestCronTranscriptAfterStreamReset(t *testing.T) {
	m, api, _ := transcriptFixture(t)
	m.sseCh = nil
	api.url = ""
	m = openRunDetail(m)
	api.url = transcriptURL
	m, cmd := updateModel(m, resetRequiredMsg{})
	m = deliverCron(m, cmd)
	require.Contains(t, cronDetailText(m), transcriptURL)
}

func TestClosingTranscriptURL(t *testing.T) {
	closed := func(uid string, transcript any) EventLogEntry {
		return EventLogEntry{UID: uid, Type: "issue.closed", Payload: map[string]any{"transcript": transcript}}
	}
	session := func(url string) map[string]any {
		return map[string]any{"agent": "claude", "session_id": "0f3c1d2e-1111-4222-8333-444455556666", "url": url}
	}
	for _, tc := range []struct {
		name   string
		events []EventLogEntry
		want   string
	}{
		{"effective close", []EventLogEntry{closed("E1", session("https://old.example/s")), closed("E2", session(transcriptURL))}, transcriptURL},
		{"earlier close only", []EventLogEntry{closed("E1", session(transcriptURL))}, ""},
		{"not a close", []EventLogEntry{{UID: "E2", Type: "issue.commented", Payload: map[string]any{"transcript": session(transcriptURL)}}}, ""},
		{"no transcript", []EventLogEntry{closed("E2", nil)}, ""},
		{"no url", []EventLogEntry{closed("E2", session(""))}, ""},
		{"url with query", []EventLogEntry{closed("E2", session(transcriptURL+"?token=secret"))}, ""},
		{"url with credentials", []EventLogEntry{closed("E2", session("https://user:secret@agentsview.example/s"))}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, closingTranscriptURL(tc.events, "E2"))
		})
	}
}

// TestCronIssueTranscriptFromDaemon reads the gate and the link from a real
// daemon: the capability follows [agentsview] url, and the link follows the
// issue's effective close through a reopen and a second close.
func TestCronIssueTranscriptFromDaemon(t *testing.T) {
	service, err := agentsview.NewService(config.ResolvedAgentsView{URL: "https://agentsview.example", BrowserURL: "https://agentsview.example"}, false)
	require.NoError(t, err)
	env := testenv.New(t, func(cfg *daemon.ServerConfig) { cfg.AgentsView = service })
	c := NewClient(env.URL, env.HTTP)
	ctx := t.Context()
	project, err := c.EnsureProject(ctx, "transcript-example", "worker")
	require.NoError(t, err)
	state, err := c.readCronProjectState(ctx, project.ID)
	require.NoError(t, err)
	require.True(t, state.agentsView)

	created, err := c.CreateIssue(ctx, project.ID, CreateIssueBody{Title: "Nightly report failed", Actor: "worker"})
	require.NoError(t, err)
	issueUID := created.Issue.UID
	client, err := c.generatedClient()
	require.NoError(t, err)
	closeWith := func(session, url string) {
		t.Helper()
		wire, err := client.CloseIssueWithResponse(ctx, &generated.CloseIssueRequestOptions{
			PathParams: &generated.CloseIssuePath{ProjectID: project.ID, Ref: issueUID},
			Body: &generated.CloseIssueBody{
				Actor: new("worker"), Source: new(generated.CloseActionRequestBodySource("tui")), Reason: new(generated.CloseActionRequestBodyReason("done")),
				Transcript: &generated.Transcript{Agent: "claude", SessionID: session, URL: &url},
			},
		})
		require.NoError(t, err)
		require.Equal(t, 200, wire.HTTPResponse.StatusCode, string(wire.Body))
	}
	first := "https://agentsview.example/sessions/0f3c1d2e-1111-4222-8333-444455556666"
	second := "https://agentsview.example/sessions/7a8b9c0d-1111-4222-8333-444455556666"

	closeWith("0f3c1d2e-1111-4222-8333-444455556666", first)
	got, err := c.CronIssueTranscript(ctx, project.ID, issueUID)
	require.NoError(t, err)
	require.Equal(t, first, got)

	_, err = c.Reopen(ctx, project.ID, issueUID, "worker")
	require.NoError(t, err)
	got, err = c.CronIssueTranscript(ctx, project.ID, issueUID)
	require.NoError(t, err)
	require.Empty(t, got, "an open issue has no closing session")

	closeWith("7a8b9c0d-1111-4222-8333-444455556666", second)
	got, err = c.CronIssueTranscript(ctx, project.ID, issueUID)
	require.NoError(t, err)
	require.Equal(t, second, got)

	plain := testenv.New(t)
	pc := NewClient(plain.URL, plain.HTTP)
	other, err := pc.EnsureProject(ctx, "transcript-example", "worker")
	require.NoError(t, err)
	state, err = pc.readCronProjectState(ctx, other.ID)
	require.NoError(t, err)
	require.False(t, state.agentsView)
}
