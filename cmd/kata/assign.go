package main

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/kata/pkg/client/generated"
)

func newAssignCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "assign <issue-ref> <owner>",
		Short:   "set the owner of an issue",
		Long:    `Set another actor as owner. To take an issue yourself, use kata claim <ref> --ttl 2h.`,
		Example: `  kata assign abc4 alice --agent`,
		Args:    cobra.ExactArgs(2),
		RunE: oneShot(func(_ context.Context, c commentedIssueCall) error {
			return runAssign(c, c.args[1], false, nil)
		}),
	}
	addCommentFlag(cmd)
	return cmd
}

func newUnassignCmd() *cobra.Command {
	var expectedOwner string
	var expected *string
	cmd := &cobra.Command{
		Use:   "unassign <issue-ref>",
		Short: "clear the owner of an issue",
		Long: `Clear the owner. A bare unassign clears whoever owns it; pass
--expect-owner <you> to release only your own claim.`,
		Example: `  kata unassign abc4 --expect-owner alice --agent`,
		Args:    cobra.ExactArgs(1),
		PreRunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Flags().Changed("expect-owner") {
				trimmed := strings.TrimSpace(expectedOwner)
				if trimmed == "" {
					return &cliError{
						Message: "--expect-owner must not be empty", Kind: kindValidation, ExitCode: ExitValidation,
					}
				}
				expected = &trimmed
			}
			return nil
		},
		RunE: oneShot(func(_ context.Context, c commentedIssueCall) error {
			return runAssign(c, "", true, expected)
		}),
	}
	cmd.Flags().StringVar(&expectedOwner, "expect-owner", "", "clear ownership only if it matches this owner")
	addCommentFlag(cmd)
	return cmd
}

func runAssign(c commentedIssueCall, owner string, unassign bool, expectedOwner *string) error {
	ctx, pid, issue, actor := c.api.ctx, c.projectID, c.ref, c.actor
	var bs []byte
	if unassign {
		response, callErr := c.client.UnassignIssueWithResponse(ctx, &generated.UnassignIssueRequestOptions{
			PathParams: &generated.UnassignIssuePath{ProjectID: pid, Ref: issue.RefForAPI},
			Body:       &generated.UnassignIssueBody{Actor: &actor, ExpectedOwner: expectedOwner},
		})
		if response == nil {
			return externalCLITransportError(response, callErr)
		}
		if err := externalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
			return err
		}
		bs = response.Body
	} else {
		response, callErr := c.client.AssignIssueWithResponse(ctx, &generated.AssignIssueRequestOptions{
			PathParams: &generated.AssignIssuePath{ProjectID: pid, Ref: issue.RefForAPI},
			Body:       &generated.AssignIssueBody{Actor: &actor, Owner: owner},
		})
		if response == nil {
			return externalCLITransportError(response, callErr)
		}
		if err := externalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
			return err
		}
		bs = response.Body
	}
	if err := c.post(); err != nil {
		return err
	}
	return printAssignMutation(c.cmd, bs, unassign, issue.ProjectName)
}

// printAssignMutation formats the assign/unassign response. Quiet mode prints
// nothing; JSON mode emits the daemon body under the kata_api_version
// envelope; otherwise prints a single human-readable line.
func printAssignMutation(cmd *cobra.Command, bs []byte, unassign bool, requestedProject string) error {
	mode := currentOutputMode()
	if mode == outputJSON {
		var buf bytes.Buffer
		if err := emitJSON(&buf, jsontext.Value(bs)); err != nil {
			return err
		}
		_, err := fmt.Fprint(cmd.OutOrStdout(), buf.String())
		return err
	}
	displayRef, err := mutationIssueRefForOutput(cmd, bs, requestedProject)
	if err != nil {
		return err
	}
	if mode == outputAgent {
		verb := "assign"
		if unassign {
			verb = "unassign"
		}
		var m agentIssueMutation
		if err := json.Unmarshal(bs, &m); err != nil {
			return err
		}
		m.Issue.ShortID = displayRef
		return printAgentMutationDecoded(cmd.OutOrStdout(), verb, m, true, func(w io.Writer, m agentIssueMutation) error {
			if unassign {
				return writeAgentField(w, "Owner-Cleared", "true")
			}
			if m.Issue.Owner != nil {
				return writeAgentField(w, "Owner", agentValue(*m.Issue.Owner))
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
	if flags.Quiet {
		return nil
	}
	if !b.Changed {
		state := "unassigned"
		if b.Issue.Owner != nil {
			state = "assigned to " + *b.Issue.Owner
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
		owner = *b.Issue.Owner
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s assigned to %s\n", b.Issue.ShortID, owner)
	return err
}
