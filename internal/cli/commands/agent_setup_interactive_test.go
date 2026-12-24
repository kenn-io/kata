package commands

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli/clitest"
)

func TestAgentSetupCodexInteractiveSlowSnapshot(t *testing.T) {
	home := isolateAgentHookHomes(t)
	installCodexAgentFixture(t, "interactive-cold")
	t.Setenv("TEST_HOOK_TRUST", "untrusted")
	writeAgentHookConfig(t, filepath.Join(home, "codex", "hooks.json"), map[string]any{"hooks": map[string]any{}})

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
	clitest.ResetFlags(t)
	cmd := clitest.NewRootCmd()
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
	require.Contains(t, out.String(), "Done.")
	_, err = os.Stat(filepath.Join(home, "codex", "trust-written"))
	require.NoError(t, err)
}
