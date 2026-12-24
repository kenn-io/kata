package issuecmd

import (
	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/cli"
)

// NewReopenCmd builds the `kata reopen` command.
func NewReopenCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "reopen <issue-ref>",
		Short:   "reopen a closed issue",
		Long:    `Reopen a closed issue when work remains or a regression appears. Add --comment to explain why.`,
		Example: `  kata reopen abc4 --comment "Regressed in 0.15; repro attached." --agent`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runAction(cmd, args[0], "reopen", nil)
		},
	}
	cli.AddCommentFlag(cmd)
	return cmd
}
