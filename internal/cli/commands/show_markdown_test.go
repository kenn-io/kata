package commands

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/charmbracelet/colorprofile"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/tui/markdownrender"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/textsafe"
)

func helperRenderer(t *testing.T, mode string, extra ...string) *cli.ExternalShowMarkdownRenderer {
	t.Helper()
	argv := []string{clitest.ExternalFixtureBinary(t, "show-markdown-renderer"), "--", mode}
	argv = append(argv, extra...)
	// The default timeout only guards against hangs; it must leave the
	// spawn-descendant helper room to signal readiness under parallel test
	// load. Timeout-behavior tests override it explicitly.
	return &cli.ExternalShowMarkdownRenderer{
		Argv: argv, Timeout: 5 * time.Second, Grace: 50 * time.Millisecond,
	}
}

func TestExternalShowMarkdownRendererPassesArgvEnvAndStdin(t *testing.T) {
	t.Setenv("GO_WANT_SHOW_MARKDOWN_HELPER", "1")
	t.Setenv("SHOW_RENDER_ENV", "inherited")
	renderer := helperRenderer(t, "echo", "argument with spaces")

	got, err := renderer.Render(t.Context(), cli.MarkdownComment, "**hello**", 80)
	require.NoError(t, err)
	assert.Equal(t, "arg=argument with spaces env=inherited input=**hello**", got)
}

func TestExternalShowMarkdownRendererSanitizesStdin(t *testing.T) {
	t.Setenv("GO_WANT_SHOW_MARKDOWN_HELPER", "1")
	renderer := helperRenderer(t, "echo", "argument")

	got, err := renderer.Render(
		t.Context(), cli.MarkdownComment,
		"before\x1b[2Jafter\x1b]8;;https://evil.example/\x1b\\link\x1b]8;;\x1b\\\u202espoof&#27;[8mvisible\tok\nnext", 80,
	)
	require.NoError(t, err)
	assert.Equal(t, "arg=argument env= input=beforeafterlinkspoofvisible\tok\nnext", got)
}

func TestExternalShowMarkdownRendererNormalizesFinalNewlineAtReinsertion(t *testing.T) {
	t.Setenv("GO_WANT_SHOW_MARKDOWN_HELPER", "1")
	var got [][]string
	for _, mode := range []string{"echo", "echo-newline"} {
		renderer := helperRenderer(t, mode, "argument")
		rendered, err := renderer.Render(t.Context(), cli.MarkdownComment, "body", 80)
		require.NoError(t, err)
		got = append(got, markdownrender.ANSIWrappedLines(rendered, 80))
	}
	assert.Equal(t, got[0], got[1])
}

func TestExternalShowMarkdownRendererDiscardsStderr(t *testing.T) {
	t.Setenv("GO_WANT_SHOW_MARKDOWN_HELPER", "1")
	renderer := helperRenderer(t, "fail")

	_, err := renderer.Render(t.Context(), cli.MarkdownComment, "private body", 80)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "renderer")
	assert.Contains(t, err.Error(), "comment")
	assert.NotContains(t, err.Error(), "private body")
	assert.NotContains(t, err.Error(), "renderer rejected")
}

func TestExternalShowMarkdownRendererNamesMissingExecutable(t *testing.T) {
	executable := filepath.Join(t.TempDir(), "missing-renderer")
	renderer := cli.NewExternalShowMarkdownRenderer([]string{executable})

	_, err := renderer.Render(t.Context(), cli.MarkdownDescription, "private body", 80)
	require.Error(t, err)
	assert.Contains(t, err.Error(), strconv.Quote(executable))
	assert.Contains(t, err.Error(), "description")
	assert.NotContains(t, err.Error(), "private body")
}

func TestExternalShowMarkdownRendererTimesOutPerInvocation(t *testing.T) {
	t.Setenv("GO_WANT_SHOW_MARKDOWN_HELPER", "1")
	renderer := helperRenderer(t, "wait")
	renderer.Timeout = 50 * time.Millisecond //nolint:kennlint // deadlinetest: the helper waits indefinitely; per-invocation deadline expiry is the asserted result

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, err := renderer.Render(ctx, cli.MarkdownDescription, "body", 80)
	require.Error(t, err)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	require.NoError(t, ctx.Err(), "renderer timeout must expire before the caller deadline")
}

func TestExternalShowMarkdownRendererPreservesParentCancellation(t *testing.T) {
	t.Setenv("GO_WANT_SHOW_MARKDOWN_HELPER", "1")
	renderer := helperRenderer(t, "wait")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := renderer.Render(ctx, cli.MarkdownDescription, "body", 80)
	require.Error(t, err)
	assert.ErrorIs(t, err, context.Canceled)
}

func TestBuiltinShowMarkdownRendererUsesSharedStyle(t *testing.T) {
	rows := cli.NewRowRendererFor(colorprofile.ANSI256)
	got, err := rows.MarkdownRenderer().Render(
		t.Context(), cli.MarkdownDescription, "## Steps", 80,
	)
	require.NoError(t, err)
	assert.Contains(t, textsafe.StripANSI(got), "Steps")
	assert.NotContains(t, got, "## Steps")

	var styled bytes.Buffer
	_, err = fmt.Fprint(rows.Downsample(&styled), got)
	require.NoError(t, err)
	assert.Contains(t, styled.String(), "\x1b[")

	noColorRows := cli.NewRowRendererFor(colorprofile.NoTTY)
	plain, err := noColorRows.MarkdownRenderer().Render(
		t.Context(), cli.MarkdownDescription, "## Steps", 80,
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
			rows := cli.NewRowRendererFor(colorprofile.ANSI256)
			rendered, err := rows.MarkdownRenderer().Render(
				t.Context(), cli.MarkdownDescription, "```text\ncode\n```", 80,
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
	rows := cli.NewRowRendererFor(colorprofile.ANSI256)
	got := cli.ConfiguredShowMarkdownRenderer(config.DisplayConfig{
		MarkdownRenderer: []string{"renderer", "--flag"},
	}, rows)
	external, ok := got.(*cli.ExternalShowMarkdownRenderer)
	require.True(t, ok)
	assert.Equal(t, []string{"renderer", "--flag"}, external.Argv)
}
