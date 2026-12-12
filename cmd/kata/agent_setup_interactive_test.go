package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/stretchr/testify/require"
)

func TestAgentSetupCodexInteractiveSlowSnapshot(t *testing.T) {
	home := isolateAgentHookHomes(t)
	installCodexAgentFixture(t, "interactive-cold")
	t.Setenv("TEST_HOOK_TRUST", "untrusted")
	path := filepath.Join(home, "codex", "hooks.json")
	writeAgentHookConfig(t, path, map[string]any{"hooks": map[string]any{
		"PostToolUse": []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": "existing-post-hook"}}}},
		"Stop":        []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": "existing-stop-hook"}}}},
	}})

	terminal, tty, err := pty.Open()
	if errors.Is(err, pty.ErrUnsupported) {
		t.Skip("PTYs are unsupported on this platform")
	}
	require.NoError(t, err)
	defer func() { _ = terminal.Close() }()
	readOutput := make(chan string, 1)
	go func() {
		var output bytes.Buffer
		buf := make([]byte, 1024)
		answered := false
		for {
			n, err := terminal.Read(buf)
			output.Write(buf[:n])
			if !answered && strings.Contains(output.String(), "Trust these 3 kata hooks in Codex?") {
				_, _ = io.WriteString(terminal, "y\n")
				answered = true
			}
			if err != nil {
				readOutput <- output.String()
				return
			}
		}
	}()

	oldIn, oldErr := os.Stdin, os.Stderr
	os.Stdin, os.Stderr = tty, tty
	defer func() { os.Stdin, os.Stderr = oldIn, oldErr }()
	resetFlags(t)
	cmd := newRootCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"agent", "setup", "codex"})
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	err = cmd.ExecuteContext(ctx)
	cancel()
	os.Stdin, os.Stderr = oldIn, oldErr
	_ = tty.Close()
	prompt := <-readOutput

	require.NoError(t, err, "prompt: %s\nreport: %s", prompt, out.String())
	require.Contains(t, prompt, "Trust these 3 kata hooks in Codex?")
	require.NotContains(t, prompt, "existing-post-hook")
	require.NotContains(t, prompt, "existing-stop-hook")
	require.Contains(t, out.String(), "Done.")

	data, err := os.ReadFile(filepath.Join(home, "codex", "trust-edits.json")) //nolint:gosec // The fixture writes under the isolated home.
	require.NoError(t, err)
	var edits []struct {
		KeyPath string `json:"keyPath"`
		Value   string `json:"value"`
	}
	require.NoError(t, json.Unmarshal(data, &edits))
	require.Len(t, edits, 3)
	seen := make(map[string]bool)
	for _, edit := range edits {
		require.NotEmpty(t, edit.Value)
		require.False(t, seen[edit.KeyPath], "duplicate trust write for %s", edit.KeyPath)
		seen[edit.KeyPath] = true
		require.NotContains(t, edit.KeyPath, "posttooluse")
		require.NotContains(t, edit.KeyPath, ":stop:")
	}
}
