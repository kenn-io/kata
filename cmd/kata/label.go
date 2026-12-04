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
	"go.kenn.io/kata/internal/textsafe"
	"go.kenn.io/kata/pkg/client/generated"
)

func newLabelCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "label",
		Short: "add or remove a label on an issue",
		Long:  `Attach or detach one label. kata labels lists counts.`,
	}
	cmd.AddCommand(labelAddCmd(), labelRmCmd())
	return cmd
}

func labelAddCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "add <issue-ref> <label>",
		Short: "attach a label to an issue",
		Long:  `Attach one label to an issue. To hand off unfinished work, leave it open, update work.attention and work.attention_msg with what remains, and add needs-review.`,
		Example: `  kata label add abc4 bug --agent
  kata label add abc4 needs-review --agent`,
		Args:    cobra.ExactArgs(2),
		PreRunE: requireLabelArg,
		RunE: oneShot(func(_ context.Context, c mutationCall) error {
			apiClient, err := c.project.generatedClient()
			if err != nil {
				return err
			}
			response, callErr := apiClient.AddLabelWithResponse(c.api.ctx, &generated.AddLabelRequestOptions{
				PathParams: &generated.AddLabelPath{ProjectID: c.project.selector, Ref: c.ref.RefForAPI},
				Body:       &generated.AddLabelBody{Actor: &c.actor, Label: c.args[1]},
			})
			if err := externalCLITransportError(response, callErr); err != nil {
				return err
			}
			bs, err := c.project.finishMutation(response.HTTPResponse, response.Body, callErr)
			if err != nil {
				return err
			}
			if err := c.project.comment(bs, c.actor, c.comment.body, c.comment.teammate); err != nil {
				return err
			}
			return printLabelMutation(c.cmd, bs, c.project.name)
		}),
	}
	addCommentFlag(cmd)
	return cmd
}

func labelRmCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "rm <issue-ref> <label>",
		Aliases: []string{"remove"},
		Short:   "detach a label from an issue",
		Long:    `Detach one label from an issue. kata label remove is an alias.`,
		Example: `  kata label rm abc4 needs-review --agent`,
		Args:    cobra.ExactArgs(2),
		PreRunE: requireLabelArg,
		RunE: oneShot(func(_ context.Context, c commentedIssueCall) error {
			label := c.args[1]
			response, callErr := c.client.RemoveLabelWithResponse(c.api.ctx, &generated.RemoveLabelRequestOptions{
				PathParams: &generated.RemoveLabelPath{ProjectID: c.projectID, Ref: c.ref.RefForAPI, Label: label},
				Query:      &generated.RemoveLabelQuery{Actor: &c.actor},
			})
			if err := externalCLITransportError(response, callErr); err != nil {
				return err
			}
			if err := externalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
				return err
			}
			if err := c.post(); err != nil {
				return err
			}
			return printLabelRemoved(c.cmd, response.Body, c.ref.ProjectName, label)
		}),
	}
	addCommentFlag(cmd)
	return cmd
}

// requireLabelArg rejects an empty label before anything dials the daemon.
// An empty label used to URL-encode to "" and hit /labels/?actor=..., which
// the daemon answered with a raw 404 page (hammer-test finding #8).
func requireLabelArg(_ *cobra.Command, args []string) error {
	if strings.TrimSpace(args[1]) == "" {
		return &cliError{Message: "label must not be empty", Kind: kindValidation, ExitCode: ExitValidation}
	}
	return nil
}

func newLabelsCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "labels",
		Short:   "list label counts in this project",
		Long:    `List label counts in the bound project (or --project). Use kata label add or kata label rm to change a label.`,
		Example: `  kata labels --agent`,
		Args:    cobra.NoArgs,
		RunE: oneShot(func(_ context.Context, p projectCall) error {
			cmd := p.cmd
			response, callErr := p.client.ListLabelsWithResponse(p.api.ctx, &generated.ListLabelsRequestOptions{
				PathParams: &generated.ListLabelsPath{ProjectID: p.projectID},
			})
			if err := externalCLITransportError(response, callErr); err != nil {
				return err
			}
			if err := externalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
				return err
			}
			bs := response.Body
			mode := p.mode
			if mode == outputJSON {
				var buf bytes.Buffer
				if err := emitJSON(&buf, jsontext.Value(bs)); err != nil {
					return err
				}
				_, err := fmt.Fprint(cmd.OutOrStdout(), buf.String())
				return err
			}
			var b struct {
				Labels []struct {
					Label string `json:"label"`
					Count int64  `json:"count"`
				} `json:"labels"`
			}
			if err := json.Unmarshal(bs, &b); err != nil {
				return err
			}
			if mode == outputAgent {
				out := cmd.OutOrStdout()
				if _, err := fmt.Fprintf(out, "OK labels count=%d\n", len(b.Labels)); err != nil {
					return err
				}
				for _, c := range b.Labels {
					count := fmt.Sprint(c.Count)
					if err := writeAgentKVRow(out,
						agentRowField("label", c.Label),
						agentRowField("count", count),
					); err != nil {
						return err
					}
				}
				return nil
			}
			for _, c := range b.Labels {
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%-32s  %d\n", c.Label, c.Count); err != nil {
					return err
				}
			}
			return nil
		}),
	}
}

// printLabelMutation formats AddLabelResponse for the three output modes.
func printLabelMutation(cmd *cobra.Command, bs []byte, requestedProject string) error {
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
		var m agentIssueMutation
		if err := json.Unmarshal(bs, &m); err != nil {
			return err
		}
		m.Issue.ShortID = displayRef
		return printAgentMutationDecoded(cmd.OutOrStdout(), "label", m, true, func(w io.Writer, m agentIssueMutation) error {
			if err := writeAgentField(w, "Label", agentValue(m.Label.Label)); err != nil {
				return err
			}
			return writeAgentField(w, "Action", "added")
		})
	}
	var b struct {
		Label struct {
			Label string `json:"label"`
		} `json:"label"`
		Changed bool `json:"changed"`
	}
	if err := json.Unmarshal(bs, &b); err != nil {
		return err
	}
	if flags.Quiet {
		return nil
	}
	if !b.Changed {
		_, err := fmt.Fprintf(cmd.OutOrStdout(), "%s already labeled %q (no-op)\n",
			displayRef, textsafe.Line(b.Label.Label))
		return err
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s labeled %q\n",
		displayRef, textsafe.Line(b.Label.Label))
	return err
}

// printLabelRemoved formats the DELETE-label response. The MutationResponse
// body carries {issue, event, changed}; the label comes from the CLI argument.
func printLabelRemoved(cmd *cobra.Command, bs []byte, requestedProject, label string) error {
	mode := currentOutputMode()
	if mode == outputJSON {
		var buf bytes.Buffer
		if err := emitJSON(&buf, jsontext.Value(bs)); err != nil {
			return err
		}
		_, err := fmt.Fprint(cmd.OutOrStdout(), buf.String())
		return err
	}
	ref, err := mutationIssueRefForOutput(cmd, bs, requestedProject)
	if err != nil {
		return err
	}
	if mode == outputAgent {
		var m agentIssueMutation
		if err := json.Unmarshal(bs, &m); err != nil {
			return err
		}
		m.Issue.ShortID = ref
		return printAgentMutationDecoded(cmd.OutOrStdout(), "label", m, true, func(w io.Writer, _ agentIssueMutation) error {
			if err := writeAgentField(w, "Label", agentValue(label)); err != nil {
				return err
			}
			return writeAgentField(w, "Action", "removed")
		})
	}
	var b struct {
		Changed bool `json:"changed"`
	}
	if err := json.Unmarshal(bs, &b); err != nil {
		return err
	}
	if flags.Quiet {
		return nil
	}
	if !b.Changed {
		_, err := fmt.Fprintf(cmd.OutOrStdout(), "%s label %q already removed (no-op)\n", ref, label)
		return err
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s unlabeled %q\n", ref, label)
	return err
}
