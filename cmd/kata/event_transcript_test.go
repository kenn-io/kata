package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestEventTranscriptCLI(t *testing.T) {
	env, dir, _, ref := setupWorkspaceWithIssue(t, "Before")
	t.Setenv("KATA_HOME", t.TempDir())
	t.Setenv("KATA_CLOSE_TRANSCRIPT_ENABLED", "true")
	t.Setenv("KATA_TRANSCRIPT_AGENT", "worker")
	t.Setenv("KATA_TRANSCRIPT_SESSION_ID", "example-session")
	for _, args := range [][]string{{"edit", ref, "--title", "After"}, {"label", "add", ref, "example"}, {"meta", "set", ref, "work.example", "value"}} {
		out, stderr, err := runCLIWithErr(t, env, dir, append([]string{"--json"}, args...)...)
		require.NoError(t, err)
		require.Empty(t, stderr)
		require.NotContains(t, out, "example-session")
	}
	history := runCLI(t, env, dir, "--json", "events", "--after", "0", "--limit", "100")
	var stream struct {
		Events []struct {
			Type    string         `json:"type"`
			Payload map[string]any `json:"payload"`
		} `json:"events"`
	}
	require.NoError(t, json.Unmarshal([]byte(history), &stream))
	seen := map[string]bool{}
	for _, event := range stream.Events {
		switch event.Type {
		case "issue.updated", "issue.labeled", "issue.metadata_updated":
			require.Equal(t, map[string]any{"agent": "worker", "session_id": "example-session"}, event.Payload["transcript"])
			seen[event.Type] = true
		}
	}
	require.Len(t, seen, 3)
}

func TestEventTranscriptMoveDestination(t *testing.T) {
	for _, batch := range []bool{false, true} {
		t.Run(map[bool]string{false: "single", true: "batch"}[batch], func(t *testing.T) {
			env, dir, source, target, issue := setupMoveCLIProjects(t)
			home := t.TempDir()
			t.Setenv("KATA_HOME", home)
			t.Setenv("KATA_CLOSE_TRANSCRIPT_ENABLED", "")
			t.Setenv("KATA_TRANSCRIPT_AGENT", "worker")
			t.Setenv("KATA_TRANSCRIPT_SESSION_ID", "example-session")
			cfg := fmt.Sprintf("[close.transcript]\nenabled = false\n[close.transcript.project.%s]\nenabled = true\n", target.Name)
			require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(cfg), 0600))
			args := []string{"--project", source.Name, "move", issue.ShortID, target.Name}
			if batch { // Each batch row must name a distinct issue.
				other, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: source.ID, Title: "Other", Author: "worker"})
				require.NoError(t, err)
				args = []string{"--project", source.Name, "move", issue.ShortID, other.ShortID, target.Name}
			}
			out, stderr, err := runCLIWithErr(t, env, dir, args...)
			require.NoError(t, err, "%s %s", out, stderr)
			events, err := env.DB.EventsAfter(t.Context(), db.EventsAfterParams{IssueUID: issue.UID, Types: []string{"issue.moved"}, Limit: 10})
			require.NoError(t, err)
			require.Len(t, events, 1)
			require.Contains(t, events[0].Payload, `"session_id":"example-session"`)
		})
	}
}
