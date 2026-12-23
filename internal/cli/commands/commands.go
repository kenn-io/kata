// Package commands holds the kata commands and builds the complete CLI from them.
package commands

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/croncmd"
	"go.kenn.io/kata/internal/cli/daemoncmd"
	"go.kenn.io/kata/internal/cli/fedcmd"
	"go.kenn.io/kata/internal/cli/issuecmd"
	"go.kenn.io/kata/internal/cli/mcpcmd"
	"go.kenn.io/kata/internal/cli/projectcmd"
	"go.kenn.io/kata/internal/cli/setupcmd"
	"go.kenn.io/kata/internal/cli/synccmd"
	"go.kenn.io/kata/internal/cli/transfercmd"
	"go.kenn.io/kata/internal/gctune"
)

// NewRootCmd builds the complete kata command.
func NewRootCmd() *cobra.Command { return cli.NewRootCmd(commands) }

func commands() []*cobra.Command {
	return []*cobra.Command{
		daemoncmd.NewDaemonCmd(),
		fedcmd.NewConnectorCmd(),
		fedcmd.NewBridgeCmd(),
		mcpcmd.NewMCPCmd(),
		transfercmd.NewStorageCmd(),
		setupcmd.NewInitCmd(),
		issuecmd.NewCreateCmd(),
		issuecmd.NewShowCmd(),
		issuecmd.NewBriefCmd(),
		issuecmd.NewStatusCmd(),
		issuecmd.NewListCmd(),
		issuecmd.NewEditCmd(),
		issuecmd.NewScheduleCmd(),
		issuecmd.NewDeadlineCmd(),
		issuecmd.NewMetaCmd(),
		issuecmd.NewNotifyCmd(),
		issuecmd.NewInboxCmd(),
		issuecmd.NewMoveCmd(),
		issuecmd.NewCommentCmd(),
		issuecmd.NewCloseCmd(),
		issuecmd.NewEvidenceCmd(),
		issuecmd.NewReopenCmd(),
		issuecmd.NewDeleteCmd(),
		issuecmd.NewRestoreCmd(),
		issuecmd.NewPurgeCmd(),
		issuecmd.NewSearchCmd(),
		issuecmd.NewLabelCmd(),
		issuecmd.NewLabelsCmd(),
		issuecmd.NewAssignCmd(),
		issuecmd.NewUnassignCmd(),
		issuecmd.NewClaimCmd(),
		setupcmd.NewAgentHooksCmd(),
		setupcmd.NewAgentCmd(),
		setupcmd.NewAttentionHookCmd(),
		setupcmd.NewAgentContractHookCmd(),
		issuecmd.NewReadyCmd(),
		issuecmd.NewNextCmd(),
		issuecmd.NewWaitCmd(),
		synccmd.NewSyncCmd(),
		fedcmd.NewFederationCmd(),
		croncmd.NewCronCmd(),
		issuecmd.NewAttachmentCmd(daemoncmd.NewDocbankSetupCmd()),
		issuecmd.NewEventsCmd(),
		transfercmd.NewExportCmd(),
		transfercmd.NewImportCmd(),
		issuecmd.NewDigestCmd(),
		issuecmd.NewAuditCmd(),
		setupcmd.NewQuickstartCmd(),
		newWhoamiCmd(),
		newHealthCmd(),
		setupcmd.NewDoctorCmd(),
		newOpenAPICmd(),
		projectcmd.NewProjectsCmd(),
		projectcmd.NewTokensCmd(),
		projectcmd.NewTeamsCmd(),
		newUICmd(),
		newTUICmd(),
		daemoncmd.NewUpdateCmd(),
		cli.NewVersionCmd(),
		newWebAssetsCheckCmd(),
	}
}

// init restores the collector that internal/gctune switched off for package
// initialisation. This package initialises after the packages that it imports,
// and its init also runs in its test binary, which would otherwise never
// collect garbage.
func init() { gctune.Restore() }

// Main runs kata with the process arguments and exits.
func Main() {
	var cmd *cobra.Command
	defer func() {
		if value := recover(); value != nil {
			if cli.DaemonProcessEntered {
				panic(value)
			}
			// Never format the panic value: it may contain credentials or
			// request bodies, or invoke an unsafe Error/String method.
			err := &cli.Error{
				Message:  "internal error: unexpected panic",
				Kind:     cli.KindInternal,
				Hint:     "report this bug at https://github.com/kenn-io/kata/issues",
				ExitCode: cli.ExitInternal,
			}
			mode, _ := cli.ResolvedOutputModeForError(cmd, os.Args[1:])
			cli.ErrorCommandName = cli.CommandNameForError(cmd, os.Args[1:], cli.RunEEntered)
			cli.EmitErrorForMode(os.Stderr, err, mode, cli.RunEEntered)
			os.Exit(cli.ExitInternal)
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
	cmd = NewRootCmd()
	if code := cli.ExecuteRootCmd(ctx, cmd, os.Args[1:], os.Stderr); code != 0 {
		os.Exit(code)
	}
}
