package main

import (
	"context"

	"github.com/spf13/cobra"
)

func newReopenCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "reopen <issue-ref>",
		Short:   "reopen a closed issue",
		Long:    `Reopen a closed issue when work remains or a regression appears. Add --comment to explain why.`,
		Example: `  kata reopen abc4 --comment "Regressed in 0.15; repro attached." --agent`,
		Args:    cobra.ExactArgs(1),
		RunE: oneShot(func(_ context.Context, c commentedIssueCall) error {
			return runAction(c, "reopen", nil, nil)
		}),
	}
	addCommentFlag(cmd)
	return cmd
}
