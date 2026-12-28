package cli

import (
	"io"
	"os"

	"github.com/spf13/cobra"
	"golang.org/x/term"
)

// CronEditTerminal reports whether a person can edit in this terminal. Tests
// replace it.
var CronEditTerminal = func(cmd *cobra.Command) bool {
	in, inputFile := cmd.InOrStdin().(*os.File)
	out, outputFile := cmd.OutOrStdout().(*os.File)
	return inputFile && outputFile && IsTTY(in) && IsTTY(out)
}

const fallbackTerminalWidth = 80

// OutputTerminal returns w as a terminal, when it is one.
func OutputTerminal(w io.Writer) (*os.File, bool) {
	f, ok := w.(*os.File)
	if !ok || !IsTTY(f) {
		return nil, false
	}
	return f, true
}

// TerminalWidth returns the width of the terminal in columns.
func TerminalWidth(f *os.File) int {
	//nolint:gosec // G115: file descriptors fit in int on every platform Go targets;
	// this is the canonical term.GetSize call shape.
	width, _, err := term.GetSize(int(f.Fd()))
	if err != nil || width < 1 {
		return fallbackTerminalWidth
	}
	return width
}

// IsTTY reports whether f is a terminal device. Used to gate interactive
// prompts in delete/purge. Defaults to term.IsTerminal so non-terminal
// character devices (e.g. /dev/null, named pipes) are correctly classified
// as noninteractive — a plain os.ModeCharDevice check would treat /dev/null
// as a TTY and silently prompt under `kata delete --force < /dev/null`.
//
// Exposed as a package-level var so tests can swap a deterministic stub;
// running `go test` from a developer terminal otherwise sees the real
// stdin as a TTY, which would make non-TTY assertions flaky.
var IsTTY = func(f *os.File) bool {
	//nolint:gosec // G115: file descriptors fit in int on every platform Go targets;
	// this is the canonical term.IsTerminal call shape.
	return term.IsTerminal(int(f.Fd()))
}
