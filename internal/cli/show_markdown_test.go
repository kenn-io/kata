package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/charmbracelet/colorprofile"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/tui/markdownrender"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/processtree"
	"go.kenn.io/kata/internal/textsafe"
)

// fakeRenderer runs program in place of the configured one. The command that it
// gets is the one that would run.
func fakeRenderer(program func(cmd *exec.Cmd) error) *ExternalShowMarkdownRenderer {
	renderer := NewExternalShowMarkdownRenderer([]string{"renderer", "argument with spaces"}).(*ExternalShowMarkdownRenderer)
	renderer.start = func(cmd *exec.Cmd, _ *processtree.Tree) (func() error, error) {
		return func() error { return program(cmd) }, nil
	}
	return renderer
}

func TestExternalShowMarkdownRendererPreparesTheProgram(t *testing.T) {
	renderer := fakeRenderer(func(cmd *exec.Cmd) error {
		assert.Equal(t, []string{"renderer", "argument with spaces"}, cmd.Args)
		assert.Nil(t, cmd.Env, "the program inherits the environment")
		input, err := io.ReadAll(cmd.Stdin)
		assert.NoError(t, err)
		assert.Equal(t, "beforeafterlinkspoofvisible\tok\nnext", string(input), "control sequences must not reach the program")
		// A program that outlives the kill, or keeps the pipe open, must not
		// block kata for longer than the grace period.
		assert.Equal(t, rendererGrace, cmd.WaitDelay)
		// Cancel stops the process tree, which is still empty here. The default
		// Cancel stops one process, and panics without one.
		assert.NotPanics(t, func() { assert.NoError(t, cmd.Cancel()) })
		_, err = io.WriteString(cmd.Stderr, "a warning that must not reach the output")
		assert.NoError(t, err)
		_, err = io.WriteString(cmd.Stdout, "rendered")
		return err
	})
	assert.Equal(t, rendererTimeout, renderer.Timeout)

	got, err := renderer.Render(
		t.Context(), MarkdownComment,
		"before\x1b[2Jafter\x1b]8;;https://evil.example/\x1b\\link\x1b]8;;\x1b\\\u202espoof&#27;[8mvisible\tok\nnext", 80,
	)
	require.NoError(t, err)
	assert.Equal(t, "rendered", got)
}

func TestExternalShowMarkdownRendererNormalizesFinalNewlineAtReinsertion(t *testing.T) {
	var got [][]string
	for _, output := range []string{"body", "body\n"} {
		rendered, err := fakeRenderer(func(cmd *exec.Cmd) error {
			_, err := io.WriteString(cmd.Stdout, output)
			return err
		}).Render(t.Context(), MarkdownComment, "body", 80)
		require.NoError(t, err)
		got = append(got, markdownrender.ANSIWrappedLines(rendered, 80))
	}
	assert.Equal(t, got[0], got[1])
}

func TestExternalShowMarkdownRendererDiscardsStderr(t *testing.T) {
	failure := errors.New("exit status 9")
	got, err := fakeRenderer(func(cmd *exec.Cmd) error {
		_, writeErr := io.WriteString(cmd.Stdout, "partial output")
		assert.NoError(t, writeErr)
		_, writeErr = io.WriteString(cmd.Stderr, "renderer rejected private body")
		assert.NoError(t, writeErr)
		return failure
	}).Render(t.Context(), MarkdownComment, "private body", 80)
	require.ErrorIs(t, err, failure)
	assert.Equal(t, `markdown renderer "renderer" failed for comment: exit status 9`, err.Error())
	assert.Empty(t, got)
}

// The real start runs here, but a missing program never becomes a process.
func TestExternalShowMarkdownRendererNamesMissingExecutable(t *testing.T) {
	executable := filepath.Join(t.TempDir(), "missing-renderer.exe")
	renderer := NewExternalShowMarkdownRenderer([]string{executable})

	_, err := renderer.Render(t.Context(), MarkdownDescription, "private body", 80)
	require.Error(t, err)
	assert.Contains(t, err.Error(), strconv.Quote(executable))
	assert.Contains(t, err.Error(), "description")
	assert.NotContains(t, err.Error(), "private body")
}

// Each run has its own time limit. The kill that follows it is reported as the
// timeout, not as the exit status of the killed program.
func TestExternalShowMarkdownRendererTimesOutPerInvocation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
		defer cancel()
		_, err := fakeRenderer(func(*exec.Cmd) error {
			time.Sleep(rendererTimeout + time.Second)
			return errors.New("signal: killed")
		}).Render(ctx, MarkdownDescription, "body", 80)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.NotContains(t, err.Error(), "killed")
		require.NoError(t, ctx.Err(), "renderer timeout must expire before the caller deadline")
	})
}

// The time limit must stop the program itself, not only change the error. A
// command whose limit has passed refuses to start, so this needs no process.
func TestExternalShowMarkdownRendererLimitsTheProgram(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		renderer := NewExternalShowMarkdownRenderer([]string{filepath.Join(t.TempDir(), "missing-renderer.exe")}).(*ExternalShowMarkdownRenderer)
		renderer.start = func(cmd *exec.Cmd, tree *processtree.Tree) (func() error, error) {
			time.Sleep(rendererTimeout + time.Second)
			return startRenderer(cmd, tree)
		}
		_, err := renderer.Render(t.Context(), MarkdownDescription, "body", 80)
		require.ErrorIs(t, err, context.DeadlineExceeded)
	})
}

func TestExternalShowMarkdownRendererPreservesParentCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	_, err := fakeRenderer(func(*exec.Cmd) error {
		cancel()
		return errors.New("signal: killed")
	}).Render(ctx, MarkdownDescription, "body", 80)
	require.ErrorIs(t, err, context.Canceled)
	assert.NotContains(t, err.Error(), "killed")
}

func TestBuiltinShowMarkdownRendererUsesSharedStyle(t *testing.T) {
	rows := NewRowRendererFor(colorprofile.ANSI256)
	got, err := rows.MarkdownRenderer().Render(
		t.Context(), MarkdownDescription, "## Steps", 80,
	)
	require.NoError(t, err)
	assert.Contains(t, textsafe.StripANSI(got), "Steps")
	assert.NotContains(t, got, "## Steps")

	var styled bytes.Buffer
	_, err = fmt.Fprint(rows.Downsample(&styled), got)
	require.NoError(t, err)
	assert.Contains(t, styled.String(), "\x1b[")

	noColorRows := NewRowRendererFor(colorprofile.NoTTY)
	plain, err := noColorRows.MarkdownRenderer().Render(
		t.Context(), MarkdownDescription, "## Steps", 80,
	)
	require.NoError(t, err)
	var noColor bytes.Buffer
	_, err = fmt.Fprint(noColorRows.Downsample(&noColor), plain)
	require.NoError(t, err)
	assert.NotContains(t, noColor.String(), "\x1b[")
	assert.Equal(t, textsafe.StripANSI(styled.String()), noColor.String())
}

func TestBuiltinShowMarkdownRendererCodeBlockBackgroundFollowsColorMode(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	tests := []struct {
		name           string
		mode           string
		wantBackground string
	}{
		{name: "light", mode: "light", wantBackground: "252"},
		{name: "dark", mode: "dark", wantBackground: "236"},
		{name: "unknown", mode: "auto"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("KATA_COLOR_MODE", tt.mode)
			rows := NewRowRendererFor(colorprofile.ANSI256)
			rendered, err := rows.MarkdownRenderer().Render(
				t.Context(), MarkdownDescription, "```text\ncode\n```", 80,
			)
			require.NoError(t, err)

			var out bytes.Buffer
			_, err = fmt.Fprint(rows.Downsample(&out), rendered)
			require.NoError(t, err)
			if tt.wantBackground == "" {
				assert.NotContains(t, out.String(), "\x1b[48;5;")
				return
			}
			assert.Contains(t, out.String(), "\x1b[48;5;"+tt.wantBackground+"m")
		})
	}
}

func TestConfiguredShowMarkdownRendererSelectsOverride(t *testing.T) {
	rows := NewRowRendererFor(colorprofile.ANSI256)
	got := ConfiguredShowMarkdownRenderer(config.DisplayConfig{
		MarkdownRenderer: []string{"renderer", "--flag"},
	}, rows)
	external, ok := got.(*ExternalShowMarkdownRenderer)
	require.True(t, ok)
	assert.Equal(t, []string{"renderer", "--flag"}, external.Argv)
}
