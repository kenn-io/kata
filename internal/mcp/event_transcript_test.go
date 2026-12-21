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

func TestMCPEventTranscriptProjectPolicy(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		t.Run(map[bool]string{true: "enabled", false: "disabled"}[enabled], func(t *testing.T) {
			f := newCronFixture(t)
			issue, _, err := f.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: f.project.ID, Title: "Example", Author: "worker"})
			require.NoError(t, err)
			mode := config.CloseTranscriptOff
			if enabled {
				mode = config.CloseTranscriptOn
			}
			cfg := config.CloseTranscriptConfig{Project: map[string]config.CloseTranscriptTarget{f.project.Name: {Mode: &mode}}}
			session := connectTestServerWithOptions(t, Options{Client: f.client, ProjectID: f.project.ID, ProjectName: f.project.Name, Actor: "worker", Version: "test", TranscriptConfig: cfg, TranscriptDefault: &transcript.Transcript{Agent: "worker", SessionID: "fallback"}})
			cronOK(t, session, "set_label", map[string]any{"ref": issue.ShortID, "label": "example", "present": true})
			events, err := f.store.EventsAfter(t.Context(), db.EventsAfterParams{IssueUID: issue.UID, Types: []string{"issue.labeled"}, Limit: 10})
			require.NoError(t, err)
			require.Len(t, events, 1)
			if enabled {
				require.Contains(t, events[0].Payload, `"session_id":"fallback"`)
			} else {
				require.NotContains(t, events[0].Payload, "transcript")
			}
		})
	}
}

func TestMCPNotifyEventTranscript(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		t.Run(map[bool]string{true: "enabled", false: "disabled"}[enabled], func(t *testing.T) {
			f := newCronFixture(t)
			first, _, err := f.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: f.project.ID, Title: "First", Author: "worker"})
			require.NoError(t, err)
			second, _, err := f.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: f.project.ID, Title: "Second", Author: "worker"})
			require.NoError(t, err)
			mode := config.CloseTranscriptOff
			if enabled {
				mode = config.CloseTranscriptOn
			}
			cfg := config.CloseTranscriptConfig{Project: map[string]config.CloseTranscriptTarget{f.project.Name: {Mode: &mode}}}
			session := connectTestServerWithOptions(t, Options{Client: f.client, ProjectID: f.project.ID, ProjectName: f.project.Name, Actor: "worker", Version: "test", TranscriptConfig: cfg, TranscriptDefault: &transcript.Transcript{Agent: "worker", SessionID: "fallback"}})
			callAdministrationTool(t, session, "kata_notify", map[string]any{"ref": first.ShortID, "to": "reviewer", "message": "Review", "transcript": map[string]any{"agent": "worker", "session_id": "explicit"}})
			callAdministrationTool(t, session, "kata_notify", map[string]any{"ref": first.ShortID, "to": "reviewer", "clear": true})
			callAdministrationTool(t, session, "kata_notify", map[string]any{"ref": second.ShortID, "to": "reviewer", "message": "Review"})
			callAdministrationTool(t, session, "kata_notify", map[string]any{"ref": second.ShortID, "to": "reviewer", "clear": true, "if_from": "worker", "transcript": map[string]any{"agent": "worker", "session_id": "guarded"}})
			for _, tc := range []struct {
				issue db.Issue
				want  []string
			}{{first, []string{"explicit", "fallback"}}, {second, []string{"fallback", "guarded"}}} {
				events, err := f.store.EventsAfter(t.Context(), db.EventsAfterParams{IssueUID: tc.issue.UID, Types: []string{"issue.metadata_updated"}, Limit: 10})
				require.NoError(t, err)
				require.Len(t, events, len(tc.want))
				for i, event := range events {
					if enabled {
						require.Contains(t, event.Payload, `"session_id":"`+tc.want[i]+`"`)
					} else {
						require.NotContains(t, event.Payload, "transcript")
					}
				}
			}
		})
	}
}
