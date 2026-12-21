package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
)

func TestEventTranscriptCLI(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		t.Run(fmt.Sprint(enabled), func(t *testing.T) {
			env, dir, pid, ref := setupWorkspaceWithIssue(t, "Before")
			other := createIssue(t, env, pid, "Other")
			home := t.TempDir()
			t.Setenv("KATA_HOME", home)
			t.Setenv("KATA_CLOSE_TRANSCRIPT_ENABLED", "")
			require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(fmt.Sprintf("[close.transcript.project.kata]\nenabled = %t\n", enabled)), 0600))
			t.Setenv("KATA_TRANSCRIPT_AGENT", "worker")
			t.Setenv("KATA_TRANSCRIPT_SESSION_ID", "example-session")
			for _, args := range [][]string{{"edit", ref, "--title", "After", "--priority", "2", "--related", other}, {"label", "add", ref, "example"}, {"meta", "set", ref, "work.example", "value"}, {"comment", ref, "--body", "Example comment"}} {
				out, stderr, err := runCLIWithErr(t, env, dir, append([]string{"--json"}, args...)...)
				require.NoError(t, err, "%s %s", out, stderr)
				require.NotContains(t, out, "example-session")
			}
			runCLI(t, env, dir, "close", ref, "--reason", "wontfix", "--message", "Decided not to fix this because it does not match the current product direction.")
			for _, args := range [][]string{{"reopen", ref}, {"delete", ref, "--force", "--confirm", "DELETE kata#" + ref}, {"restore", ref}} {
				out, stderr, err := runCLIWithErr(t, env, dir, append([]string{"--json"}, args...)...)
				require.NoError(t, err, "%s %s", out, stderr)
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
				case "issue.updated", "issue.priority_set", "issue.linked", "issue.links_changed", "issue.labeled", "issue.metadata_updated", "issue.reopened", "issue.soft_deleted", "issue.restored":
					if enabled {
						require.Equal(t, map[string]any{"agent": "worker", "session_id": "example-session"}, event.Payload["transcript"], event.Type)
					} else {
						require.NotContains(t, event.Payload, "transcript", event.Type)
					}
					seen[event.Type] = true
				}
			}
			for _, kind := range []string{"issue.updated", "issue.priority_set", "issue.labeled", "issue.metadata_updated", "issue.reopened", "issue.soft_deleted", "issue.restored"} {
				require.True(t, seen[kind], kind)
			}
			require.True(t, seen["issue.linked"] || seen["issue.links_changed"], "link event")
		})
	}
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
			args := []string{"--json", "--project", source.Name, "move", issue.ShortID, target.Name}
			if batch { // Each batch row must name a distinct issue.
				other, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: source.ID, Title: "Other", Author: "worker"})
				require.NoError(t, err)
				args = []string{"--json", "--project", source.Name, "move", issue.ShortID, other.ShortID, target.Name}
			}
			out, stderr, err := runCLIWithErr(t, env, dir, args...)
			require.NoError(t, err, "%s %s", out, stderr)
			require.NotContains(t, out, "example-session")
			events, err := env.DB.EventsAfter(t.Context(), db.EventsAfterParams{IssueUID: issue.UID, Types: []string{"issue.moved"}, Limit: 10})
			require.NoError(t, err)
			require.Len(t, events, 1)
			require.Contains(t, events[0].Payload, `"session_id":"example-session"`)
		})
	}
}

func TestLazyEventTranscriptPolicy(t *testing.T) {
	t.Setenv("KATA_TRANSCRIPT_AGENT", "")
	t.Setenv("KATA_TRANSCRIPT_SESSION_ID", "")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	t.Setenv("CODEX_THREAD_ID", "")
	t.Setenv("CODEX_SESSION_ID", "")
	t.Setenv("EXAMPLE_CUSTOM_SESSION", "custom-session")
	calls := 0
	policy := lazyEventTranscriptPolicy(func() (config.CloseTranscriptConfig, error) {
		calls++
		return config.CloseTranscriptConfig{Mode: config.CloseTranscriptOn, SessionIDEnv: map[string]string{"worker": "EXAMPLE_CUSTOM_SESSION"}}, nil
	})
	require.Zero(t, calls)
	require.Contains(t, policy("kata"), "custom-session")
	require.Contains(t, policy("kata"), "custom-session")
	require.Equal(t, 1, calls)
}
