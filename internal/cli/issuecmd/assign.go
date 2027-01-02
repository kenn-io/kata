package issuecmd

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/textsafe"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

// NewAssignCmd builds the `kata assign` command.
func NewAssignCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "assign <issue-ref> <owner>",
		Short:   "set the owner of an issue",
		Long:    `Set another actor as owner. To take an issue yourself, use kata claim <ref> --ttl 2h.`,
		Example: `  kata assign abc4 alice --agent`,
		Args:    cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runAssign(cmd, args[0], args[1], false, nil)
		},
	}
	cli.AddCommentFlag(cmd)
	return cmd
}

// NewUnassignCmd builds the `kata unassign` command.
func NewUnassignCmd() *cobra.Command {
	var expectedOwner string
	cmd := &cobra.Command{
		Use:   "unassign <issue-ref>",
		Short: "clear the owner of an issue",
		Long: `Clear the owner. A bare unassign clears whoever owns it; pass
--expect-owner <you> to release only your own claim.`,
		Example: `  kata unassign abc4 --expect-owner alice --agent`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var expected *string
			if cmd.Flags().Changed("expect-owner") {
				trimmed := strings.TrimSpace(expectedOwner)
				if trimmed == "" {
					return &cli.Error{
						Message: "--expect-owner must not be empty", Kind: cli.KindValidation, ExitCode: cli.ExitValidation,
					}
				}
				expected = &trimmed
			}
			return runAssign(cmd, args[0], "", true, expected)
		},
	}
	cmd.Flags().StringVar(&expectedOwner, "expect-owner", "", "clear ownership only if it matches this owner")
	cli.AddCommentFlag(cmd)
	return cmd
}

func runAssign(cmd *cobra.Command, raw, owner string, unassign bool, expectedOwner *string) error {
	comment, handle, err := cli.PrepareFollowupComment(cmd)
	if err != nil {
		return err
	}
	ctx, baseURL, pid, issue, err := cli.ResolveIssueRefForWrite(cmd, raw, false)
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
	var bs []byte
	if unassign {
		response, callErr := apiClient.UnassignIssueWithResponse(ctx, &generated.UnassignIssueRequestOptions{
			PathParams: &generated.UnassignIssuePath{ProjectID: pid, Ref: issue.RefForAPI},
			Body:       &generated.UnassignIssueBody{Actor: &actor, ExpectedOwner: expectedOwner},
		})
		if response == nil {
			return cli.ExternalCLITransportError(response, callErr)
		}
		if err := cli.ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
			return err
		}
		bs = response.Body
	} else {
		response, callErr := apiClient.AssignIssueWithResponse(ctx, &generated.AssignIssueRequestOptions{
			PathParams: &generated.AssignIssuePath{ProjectID: pid, Ref: issue.RefForAPI},
			Body:       &generated.AssignIssueBody{Actor: &actor, Owner: owner},
		})
		if response == nil {
			return cli.ExternalCLITransportError(response, callErr)
		}
		if err := cli.ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
			return err
		}
		bs = response.Body
	}
	if err := cli.PostFollowupComment(ctx, client, baseURL, pid, issue.RefForAPI, actor, comment, handle, bs); err != nil {
		return err
	}
	return printAssignMutation(cmd, bs, unassign, issue.ProjectName)
}

// printAssignMutation formats the assign/unassign response. Quiet mode prints
// nothing; JSON mode emits the daemon body under the kata_api_version
// envelope; otherwise prints a single human-readable line.
func printAssignMutation(cmd *cobra.Command, bs []byte, unassign bool, requestedProject string) error {
	mode := cli.CurrentOutputMode()
	if mode == cli.OutputJSON {
		var buf bytes.Buffer
		if err := cli.EmitJSON(&buf, jsontext.Value(bs)); err != nil {
			return err
		}
		_, err := fmt.Fprint(cmd.OutOrStdout(), buf.String())
		return err
	}
	displayRef, err := cli.MutationIssueRefForOutput(cmd, bs, requestedProject)
	if err != nil {
		return err
	}
	if mode == cli.OutputAgent {
		verb := "assign"
		if unassign {
			verb = "unassign"
		}
		var m cli.AgentIssueMutation
		if err := json.Unmarshal(bs, &m); err != nil {
			return err
		}
		m.Issue.ShortID = displayRef
		return cli.PrintAgentMutationDecoded(cmd.OutOrStdout(), verb, m, true, func(w io.Writer, m cli.AgentIssueMutation) error {
			if unassign {
				return cli.WriteAgentField(w, "Owner-Cleared", "true")
			}
			if m.Issue.Owner != nil {
				return cli.WriteAgentField(w, "Owner", cli.AgentValue(*m.Issue.Owner))
			}
			return nil
		})
	}
	var b struct {
		Issue struct {
			ShortID string  `json:"short_id"`
			Owner   *string `json:"owner"`
		} `json:"issue"`
		Changed bool `json:"changed"`
	}
	if err := json.Unmarshal(bs, &b); err != nil {
		return err
	}
	b.Issue.ShortID = displayRef
	if cli.Flags.Quiet {
		return nil
	}
	if !b.Changed {
		state := "unassigned"
		if b.Issue.Owner != nil {
			state = "assigned to " + textsafe.Line(*b.Issue.Owner)
		}
		_, err := fmt.Fprintf(cmd.OutOrStdout(), "%s already %s (no-op)\n", b.Issue.ShortID, state)
		return err
	}
	if unassign {
		_, err := fmt.Fprintf(cmd.OutOrStdout(), "%s unassigned\n", b.Issue.ShortID)
		return err
	}
	owner := ""
	if b.Issue.Owner != nil {
		owner = textsafe.Line(*b.Issue.Owner)
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s assigned to %s\n", b.Issue.ShortID, owner)
	return err
}
