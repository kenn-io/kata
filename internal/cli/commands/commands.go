// Package commands holds the kata commands and builds the complete CLI from them.
package commands

import (
	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/croncmd"
	"go.kenn.io/kata/internal/cli/daemoncmd"
	"go.kenn.io/kata/internal/cli/doctorcmd"
	"go.kenn.io/kata/internal/cli/fedcmd"
	"go.kenn.io/kata/internal/cli/guidecmd"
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
		issuecmd.NewChecklistCmd(),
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
		guidecmd.NewQuickstartCmd(),
		newWhoamiCmd(),
		daemoncmd.NewHealthCmd(),
		doctorcmd.NewDoctorCmd(),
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
func Main() { cli.Main(commands) }
