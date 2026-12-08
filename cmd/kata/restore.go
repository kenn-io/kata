package main

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"

	"github.com/spf13/cobra"
	"go.kenn.io/kata/pkg/client/generated"
)

// newRestoreCmd returns the cobra.Command for `kata restore`.
//
// Restore is the simplest of the destructive verbs (spec §3.5 step 4): no
// --force, no --confirm, no TTY prompt. POSTs to /actions/restore with just
// an actor; the daemon-side RestoreIssue is idempotent and returns
// changed=false when the issue isn't deleted.
func newRestoreCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "restore <issue-ref>",
		Short:   "restore a soft-deleted issue",
		Long:    `Restore a soft-deleted issue. Permanently purged issues cannot be restored.`,
		Example: `  kata restore abc4 --agent`,
		Args:    cobra.ExactArgs(1),
		RunE: oneShot(func(_ context.Context, c issueCall) error {
			cmd, issue := c.cmd, c.ref
			response, callErr := c.client.RestoreIssueWithResponse(c.api.ctx, &generated.RestoreIssueRequestOptions{
				PathParams: &generated.RestoreIssuePath{ProjectID: c.projectID, Ref: issue.RefForAPI},
				Body:       &generated.RestoreIssueBody{Actor: c.actor},
			})
			if err := externalCLITransportError(response, callErr); err != nil {
				return err
			}
			if err := externalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
				return err
			}
			bs := response.Body
			if c.mode == outputJSON {
				return printMutationWithApplied(cmd, bs, nil, issue.ProjectName)
			}
			displayRef, err := mutationIssueRefForOutput(cmd, bs, issue.ProjectName)
			if err != nil {
				return err
			}
			if c.mode == outputAgent {
				var m agentIssueMutation
				if err := json.Unmarshal(bs, &m); err != nil {
					return err
				}
				m.Issue.ShortID = displayRef
				return printAgentMutationDecoded(cmd.OutOrStdout(), "restore", m, true, func(w io.Writer, _ agentIssueMutation) error {
					return writeAgentField(w, "Deleted", "false")
				})
			}
			if !c.flags.Quiet && c.mode == outputHuman {
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s restored\n", displayRef)
				return err
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), displayRef)
			return err
		}),
	}
}
