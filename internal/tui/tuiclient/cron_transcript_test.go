package tuiclient

import (
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/agentsview"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/pkg/client/generated"
)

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
		{"no transcript", []EventLogEntry{closed("E2", nil)}, ""},
		{"no url", []EventLogEntry{closed("E2", session(""))}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, closingTranscriptURL(tc.events, "E2"))
		})
	}
}

// TestCronIssueTranscriptFromDaemon reads the link from a real daemon: it
// follows the issue's effective close, and an open issue has none.
func TestCronIssueTranscriptFromDaemon(t *testing.T) {
	service, err := agentsview.NewService(config.ResolvedAgentsView{URL: "https://agentsview.example", BrowserURL: "https://agentsview.example"}, false)
	require.NoError(t, err)
	env := testenv.New(t, func(cfg *httpd.Config) { cfg.AgentsView = service })
	c := NewClient(env.URL, env.HTTP)
	ctx := t.Context()
	project, err := c.EnsureProject(ctx, "transcript-example", "worker")
	require.NoError(t, err)

	created, err := c.CreateIssue(ctx, project.ID, CreateIssueBody{Title: "Nightly report failed", Actor: "worker"})
	require.NoError(t, err)
	issueUID := created.Issue.UID
	client, err := c.GeneratedClient()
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

	closeWith("0f3c1d2e-1111-4222-8333-444455556666", first)
	got, err := c.CronIssueTranscript(ctx, project.ID, issueUID)
	require.NoError(t, err)
	require.Equal(t, first, got)

	_, err = c.Reopen(ctx, project.ID, issueUID, "worker")
	require.NoError(t, err)
	got, err = c.CronIssueTranscript(ctx, project.ID, issueUID)
	require.NoError(t, err)
	require.Empty(t, got, "an open issue has no closing session")
}
