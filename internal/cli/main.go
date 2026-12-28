package cli

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"
)

// Main runs the subcommands that build returns with the process arguments, and
// exits.
func Main(build func() []*cobra.Command) {
	var cmd *cobra.Command
	defer func() {
		if value := recover(); value != nil {
			if DaemonProcessEntered {
				panic(value)
			}
			// Never format the panic value: it may contain credentials or
			// request bodies, or invoke an unsafe Error/String method.
			err := &Error{
				Message:  "internal error: unexpected panic",
				Kind:     KindInternal,
				Hint:     "report this bug at https://github.com/kenn-io/kata/issues",
				ExitCode: ExitInternal,
			}
			mode, _ := ResolvedOutputModeForError(cmd, os.Args[1:])
			ErrorCommandName = CommandNameForError(cmd, os.Args[1:], RunEEntered)
			EmitErrorForMode(os.Stderr, err, mode, RunEEntered)
			os.Exit(ExitInternal)
		}
	}()
	// Wire SIGINT/SIGTERM into cobra's command context so long-running
	// subcommands (notably `kata daemon start`) can shut down gracefully via
	// their deferred cleanups instead of being torn down mid-syscall. Once the
	// first signal arrives, restore default handling so a second ctrl-C
	// escalates to a hard kill (e.g. if a deferred cleanup hangs).
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		stop()
	}()
	cmd = NewRootCmd(build)
	if code := ExecuteRootCmd(ctx, cmd, os.Args[1:], os.Stderr); code != 0 {
		os.Exit(code)
	}
}
