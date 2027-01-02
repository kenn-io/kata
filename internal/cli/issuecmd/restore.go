package issuecmd

import (
	"encoding/json/v2"
	"fmt"
	"io"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/cli"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

// NewRestoreCmd returns the cobra.Command for `kata restore`.
//
// Restore is the simplest of the destructive verbs (spec §3.5 step 4): no
// --force, no --confirm, no TTY prompt. POSTs to /actions/restore with just
// an actor; the daemon-side RestoreIssue is idempotent and returns
// changed=false when the issue isn't deleted.
func NewRestoreCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "restore <issue-ref>",
		Short:   "restore a soft-deleted issue",
		Long:    `Restore a soft-deleted issue. Permanently purged issues cannot be restored.`,
		Example: `  kata restore abc4 --agent`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, baseURL, pid, issue, err := cli.ResolveIssueRefForWrite(cmd, args[0], false)
			if err != nil {
				return err
			}
			actor, _ := cli.ResolveActor(ctx, cli.Flags.As, nil)
			client, err := cli.HTTPClientFor(ctx, baseURL)
			if err != nil {
				return err
			}
			apiClient, err := kataclient.NewWithHTTPClient(baseURL, client)
			if err != nil {
				return err
			}
			response, callErr := apiClient.RestoreIssueWithResponse(ctx, &generated.RestoreIssueRequestOptions{
				PathParams: &generated.RestoreIssuePath{ProjectID: pid, Ref: issue.RefForAPI},
				Body:       &generated.RestoreIssueBody{Actor: actor},
			})
			if err := cli.ExternalCLITransportError(response, callErr); err != nil {
				return err
			}
			if err := cli.ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
				return err
			}
			bs := response.Body
			if cli.CurrentOutputMode() == cli.OutputJSON {
				return cli.PrintMutationWithApplied(cmd, bs, nil, issue.ProjectName)
			}
			displayRef, err := cli.MutationIssueRefForOutput(cmd, bs, issue.ProjectName)
			if err != nil {
				return err
			}
			if cli.CurrentOutputMode() == cli.OutputAgent {
				var m cli.AgentIssueMutation
				if err := json.Unmarshal(bs, &m); err != nil {
					return err
				}
				m.Issue.ShortID = displayRef
				return cli.PrintAgentMutationDecoded(cmd.OutOrStdout(), "restore", m, true, func(w io.Writer, _ cli.AgentIssueMutation) error {
					return cli.WriteAgentField(w, "Deleted", "false")
				})
			}
			if !cli.Flags.Quiet && cli.CurrentOutputMode() == cli.OutputHuman {
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s restored\n", displayRef)
				return err
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), displayRef)
			return err
		},
	}
}
