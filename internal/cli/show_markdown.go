package cli

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os/exec"
	"time"

	"github.com/charmbracelet/colorprofile"
	"go.kenn.io/kit/tui/markdownrender"

	"go.kenn.io/kata/internal/colormode"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/processtree"
)

const (
	rendererTimeout = 10 * time.Second
	rendererGrace   = 2 * time.Second
)

// MarkdownFieldKind says which part of an issue a renderer formats.
type MarkdownFieldKind string

const (
	// MarkdownDescription is an issue body.
	MarkdownDescription MarkdownFieldKind = "description"
	// MarkdownComment is a comment body.
	MarkdownComment MarkdownFieldKind = "comment"
)

// ShowMarkdownRenderer formats Markdown for a terminal of the given width.
type ShowMarkdownRenderer interface {
	Render(context.Context, MarkdownFieldKind, string, int) (string, error)
}

type builtinShowMarkdownRenderer struct {
	codeBlockBackground *string
}

func newBuiltinShowMarkdownRenderer(
	profile colorprofile.Profile,
	mode colormode.Mode,
) ShowMarkdownRenderer {
	var background *string
	switch profile {
	case colorprofile.ANSI, colorprofile.ANSI256, colorprofile.TrueColor:
		var value string
		switch mode {
		case colormode.Light:
			value = markdownrender.CodeBlockBackground(false)
		case colormode.Dark:
			value = markdownrender.CodeBlockBackground(true)
		}
		if value != "" {
			background = &value
		}
	}
	return &builtinShowMarkdownRenderer{codeBlockBackground: background}
}

func (r *builtinShowMarkdownRenderer) Render(
	_ context.Context,
	_ MarkdownFieldKind,
	markdown string,
	width int,
) (string, error) {
	return markdownrender.Render(markdown, markdownrender.Options{
		ShowRawHTML:         true,
		Width:               width,
		CodeBlockBackground: r.codeBlockBackground,
	})
}

// ExternalShowMarkdownRenderer formats Markdown with a program that the user
// configured.
type ExternalShowMarkdownRenderer struct {
	Argv    []string
	Timeout time.Duration
	Grace   time.Duration

	// start runs the prepared program and returns a function that waits for it.
	// Tests replace it, so that they need no other program.
	start func(*exec.Cmd, *processtree.Tree) (wait func() error, err error)
}

// NewExternalShowMarkdownRenderer returns a renderer that runs argv.
func NewExternalShowMarkdownRenderer(argv []string) ShowMarkdownRenderer {
	return &ExternalShowMarkdownRenderer{
		Argv:    append([]string(nil), argv...),
		Timeout: rendererTimeout,
		Grace:   rendererGrace,
		start:   startRenderer,
	}
}

func startRenderer(_ *exec.Cmd, tree *processtree.Tree) (func() error, error) {
	return tree.Wait, tree.Start()
}

// Render sends markdown to the program and returns its output.
func (r *ExternalShowMarkdownRenderer) Render(
	ctx context.Context,
	kind MarkdownFieldKind,
	markdown string,
	_ int,
) (string, error) {
	renderCtx, cancel := context.WithTimeout(ctx, r.Timeout)
	defer cancel()

	//nolint:gosec // G204: argv is the explicit local user-configured Markdown renderer command.
	cmd := exec.CommandContext(renderCtx, r.Argv[0], r.Argv[1:]...)
	cmd.Stdin = bytes.NewBufferString(markdownrender.SanitizeInput(markdown))
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = io.Discard
	tree, err := processtree.New(cmd)
	if err != nil {
		return "", rendererError(r.Argv[0], kind, err)
	}
	defer func() { _ = tree.Close() }()
	cmd.WaitDelay = r.Grace
	cmd.Cancel = func() error {
		return tree.TerminateWithGrace(r.Grace)
	}

	wait, err := r.start(cmd, tree)
	if err != nil {
		return "", rendererError(r.Argv[0], kind, err)
	}
	if err := wait(); err != nil {
		// Prefer the context cause: a killed renderer reports the timeout or
		// cancellation rather than its incidental exit status.
		if cause := renderCtx.Err(); cause != nil {
			return "", rendererError(r.Argv[0], kind, cause)
		}
		return "", rendererError(r.Argv[0], kind, err)
	}
	return stdout.String(), nil
}

func rendererError(executable string, kind MarkdownFieldKind, cause error) error {
	return fmt.Errorf("markdown renderer %q failed for %s: %w", executable, kind, cause)
}

// ConfiguredShowMarkdownRenderer returns the renderer that display selects.
func ConfiguredShowMarkdownRenderer(
	display config.DisplayConfig,
	rows *RowRenderer,
) ShowMarkdownRenderer {
	if len(display.MarkdownRenderer) == 0 {
		return rows.MarkdownRenderer()
	}
	return NewExternalShowMarkdownRenderer(display.MarkdownRenderer)
}
