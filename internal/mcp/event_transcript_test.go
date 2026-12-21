package mcpserver

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/transcript"
)

func TestMCPEventTranscriptSelection(t *testing.T) {
	f := newCronFixture(t)
	issue, _, err := f.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: f.project.ID, Title: "Example", Author: "worker"})
	require.NoError(t, err)
	session := connectTestServerWithOptions(t, Options{Client: f.client, ProjectID: f.project.ID, ProjectName: f.project.Name, Actor: "worker", Version: "test", TranscriptConfig: config.CloseTranscriptConfig{Mode: config.CloseTranscriptOn}, TranscriptDefault: &transcript.Transcript{Agent: "worker", SessionID: "fallback"}})
	cronOK(t, session, "set_label", map[string]any{"ref": issue.ShortID, "label": "first", "present": true, "transcript": map[string]any{"agent": "worker", "session_id": "explicit"}})
	cronOK(t, session, "set_label", map[string]any{"ref": issue.ShortID, "label": "second", "present": true})
	events, err := f.store.EventsAfter(t.Context(), db.EventsAfterParams{IssueUID: issue.UID, Types: []string{"issue.labeled"}, Limit: 10})
	require.NoError(t, err)
	require.Len(t, events, 2)
	require.Contains(t, events[0].Payload, `"session_id":"explicit"`)
	require.Contains(t, events[1].Payload, `"session_id":"fallback"`)
}
