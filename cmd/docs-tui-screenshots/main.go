// Command docs-tui-screenshots captures normalized ANSI frames from the real
// Kata TUI model for documentation SVG generation.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"go.kenn.io/kata/internal/tui"
)

func main() {
	if err := run(context.Background(), os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("docs-tui-screenshots", flag.ContinueOnError)
	flags.SetOutput(stderr)
	outDir := flags.String("out", "", "directory to write captured .ansi frame files")
	workspace := flags.String("workspace", "", "spoke workspace directory")
	project := flags.String("project", "demo-spoke-project", "spoke project name")
	initialIssue := flags.String("initial-issue", "", "initial issue ref to open before returning to list view")
	hubDaemon := flags.String("hub-daemon", "demo-hub", "catalog hub daemon name to enroll against")
	hubAuthority := flags.String("hub-authority", "", "ephemeral hub host:port to normalize in captured frames")
	width := flags.Int("width", 120, "terminal viewport width in columns")
	height := flags.Int("height", 30, "terminal viewport height in rows")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *outDir == "" {
		return errors.New("--out is required")
	}
	if *workspace == "" {
		return errors.New("--workspace is required")
	}

	frames, err := tui.CaptureDocsScreenshots(ctx, tui.DocsCaptureOptions{
		Workspace:       *workspace,
		ProjectName:     *project,
		InitialIssueRef: *initialIssue,
		HubDaemonName:   *hubDaemon,
		HubAuthority:    *hubAuthority,
		Width:           *width,
		Height:          *height,
	})
	if err != nil {
		return err
	}

	for _, frame := range frames {
		dest := filepath.Join(*outDir, filepath.FromSlash(frame.Name)+".ansi")
		if err := os.MkdirAll(filepath.Dir(dest), 0o750); err != nil {
			return fmt.Errorf("create frame directory for %s: %w", frame.Name, err)
		}
		if err := os.WriteFile(dest, []byte(frame.ANSI), 0o600); err != nil {
			return fmt.Errorf("write frame %s: %w", frame.Name, err)
		}
		if _, err := fmt.Fprintf(stdout, "captured %s.ansi\n", frame.Name); err != nil {
			return err
		}
	}
	return nil
}
