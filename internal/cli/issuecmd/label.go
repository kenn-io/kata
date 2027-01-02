package issuecmd

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"strings"
	"unicode"

	"go.kenn.io/kata/internal/db"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/textsafe"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

func normalizeLabelFilters(filters ...[]string) error {
	invalid := &cli.Error{Message: db.InvalidLabelMessage, Code: "validation", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
	for _, labels := range filters {
		for i, value := range labels {
			label := strings.TrimSpace(value)
			if strings.ContainsFunc(label, func(r rune) bool { return r > unicode.MaxASCII }) {
				return invalid
			}
			label = strings.ToLower(label)
			if !db.ValidLabel(label) {
				return invalid
			}
			labels[i] = label
		}
	}
	return nil
}

// NewLabelCmd builds the `kata label` command.
func NewLabelCmd() *cobra.Command {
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
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			label := args[1]
			if strings.TrimSpace(label) == "" {
				return &cli.Error{Message: "label must not be empty", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
			}
			comment, handle, err := cli.PrepareFollowupComment(cmd)
			if err != nil {
				return err
			}
			project, issue, err := cli.PrepareIssueMutation(cmd, args[0], false)
			if err != nil {
				return err
			}
			actor, _ := cli.ResolveActor(project.API.Ctx, cli.Flags.As, nil)
			apiClient, err := project.GeneratedClient()
			if err != nil {
				return err
			}
			bs, err := project.Send(func() (*http.Response, []byte, error) {
				response, callErr := apiClient.AddLabelWithResponse(project.API.Ctx, &generated.AddLabelRequestOptions{
					PathParams: &generated.AddLabelPath{ProjectID: project.Selector, Ref: issue.RefForAPI},
					Body:       &generated.AddLabelBody{Actor: &actor, Label: label},
				})
				if response == nil {
					return nil, nil, callErr
				}
				return response.HTTPResponse, response.Body, callErr
			})
			if err != nil {
				return err
			}
			if err := project.Comment(bs, actor, comment, handle); err != nil {
				return err
			}
			return printLabelMutation(cmd, bs, project.Name)
		},
	}
	cli.AddCommentFlag(cmd)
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
		RunE: func(cmd *cobra.Command, args []string) error {
			label := args[1]
			// Empty label here used to URL-encode to "" and hit
			// /labels/?actor=... which the daemon answered with a
			// raw 404 page. Reject client-side so the user gets a
			// meaningful message — hammer-test finding #8.
			if strings.TrimSpace(label) == "" {
				return &cli.Error{Message: "label must not be empty", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
			}
			comment, handle, err := cli.PrepareFollowupComment(cmd)
			if err != nil {
				return err
			}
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
			response, callErr := apiClient.RemoveLabelWithResponse(ctx, &generated.RemoveLabelRequestOptions{
				PathParams: &generated.RemoveLabelPath{ProjectID: pid, Ref: issue.RefForAPI, Label: label},
				Query:      &generated.RemoveLabelQuery{Actor: &actor},
			})
			if err := cli.ExternalCLITransportError(response, callErr); err != nil {
				return err
			}
			if err := cli.ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
				return err
			}
			bs := response.Body
			if err := cli.PostFollowupComment(ctx, client, baseURL, pid, issue.RefForAPI, actor, comment, handle, bs); err != nil {
				return err
			}
			return printLabelRemoved(cmd, bs, issue.ProjectName, label)
		},
	}
	cli.AddCommentFlag(cmd)
	return cmd
}

// NewLabelsCmd builds the `kata labels` command.
func NewLabelsCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "labels",
		Short:   "list label counts in this project",
		Long:    `List label counts in the bound project (or --project). Use kata label add or kata label rm to change a label.`,
		Example: `  kata labels --agent`,
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			start, err := cli.ResolveStartPath(cli.Flags.Workspace)
			if err != nil {
				return err
			}
			ctx, baseURL, err := cli.EnsureDaemonContext(ctx)
			if err != nil {
				return err
			}
			pid, err := cli.ResolveProjectID(ctx, baseURL, start)
			if err != nil {
				return err
			}
			client, err := cli.HTTPClientFor(ctx, baseURL)
			if err != nil {
				return err
			}
			apiClient, err := kataclient.NewWithHTTPClient(baseURL, client)
			if err != nil {
				return err
			}
			response, callErr := apiClient.ListLabelsWithResponse(ctx, &generated.ListLabelsRequestOptions{
				PathParams: &generated.ListLabelsPath{ProjectID: pid},
			})
			if err := cli.ExternalCLITransportError(response, callErr); err != nil {
				return err
			}
			if err := cli.ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
				return err
			}
			bs := response.Body
			mode := cli.CurrentOutputMode()
			if mode == cli.OutputJSON {
				var buf bytes.Buffer
				if err := cli.EmitJSON(&buf, jsontext.Value(bs)); err != nil {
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
			if mode == cli.OutputAgent {
				out := cmd.OutOrStdout()
				if _, err := fmt.Fprintf(out, "OK labels count=%d\n", len(b.Labels)); err != nil {
					return err
				}
				for _, c := range b.Labels {
					count := fmt.Sprint(c.Count)
					if err := cli.WriteAgentKVRow(out,
						cli.AgentRowField("label", c.Label),
						cli.AgentRowField("count", count),
					); err != nil {
						return err
					}
				}
				return nil
			}
			for _, c := range b.Labels {
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%-32s  %d\n", textsafe.Line(c.Label), c.Count); err != nil {
					return err
				}
			}
			return nil
		},
	}
}

// printLabelMutation formats AddLabelResponse for the three output modes.
func printLabelMutation(cmd *cobra.Command, bs []byte, requestedProject string) error {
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
		var m cli.AgentIssueMutation
		if err := json.Unmarshal(bs, &m); err != nil {
			return err
		}
		m.Issue.ShortID = displayRef
		return cli.PrintAgentMutationDecoded(cmd.OutOrStdout(), "label", m, true, func(w io.Writer, m cli.AgentIssueMutation) error {
			if err := cli.WriteAgentField(w, "Label", cli.AgentValue(m.Label.Label)); err != nil {
				return err
			}
			return cli.WriteAgentField(w, "Action", "added")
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
	if cli.Flags.Quiet {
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
	mode := cli.CurrentOutputMode()
	if mode == cli.OutputJSON {
		var buf bytes.Buffer
		if err := cli.EmitJSON(&buf, jsontext.Value(bs)); err != nil {
			return err
		}
		_, err := fmt.Fprint(cmd.OutOrStdout(), buf.String())
		return err
	}
	ref, err := cli.MutationIssueRefForOutput(cmd, bs, requestedProject)
	if err != nil {
		return err
	}
	if mode == cli.OutputAgent {
		var m cli.AgentIssueMutation
		if err := json.Unmarshal(bs, &m); err != nil {
			return err
		}
		m.Issue.ShortID = ref
		return cli.PrintAgentMutationDecoded(cmd.OutOrStdout(), "label", m, true, func(w io.Writer, _ cli.AgentIssueMutation) error {
			if err := cli.WriteAgentField(w, "Label", cli.AgentValue(label)); err != nil {
				return err
			}
			return cli.WriteAgentField(w, "Action", "removed")
		})
	}
	var b struct {
		Changed bool `json:"changed"`
	}
	if err := json.Unmarshal(bs, &b); err != nil {
		return err
	}
	if cli.Flags.Quiet {
		return nil
	}
	if !b.Changed {
		_, err := fmt.Fprintf(cmd.OutOrStdout(), "%s label %q already removed (no-op)\n", ref, label)
		return err
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s unlabeled %q\n", ref, label)
	return err
}
