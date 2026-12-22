package issuecmd

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/cli"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

// NewDeleteCmd returns the cobra.Command for `kata delete`.
//
// Spec §3.5 / §4.4: deletion is gated by --force and an X-Kata-Confirm header
// whose value is the exact string "DELETE <qualified>". The CLI accepts the
// header value via --confirm (noninteractive) or builds it from a TTY prompt
// where the user types the short_id.
func NewDeleteCmd() *cobra.Command {
	var force bool
	var confirm, reason string
	cmd := &cobra.Command{
		Use:   "delete <issue-ref>",
		Short: "soft-delete an issue (reversible via kata restore)",
		Long: `Soft-delete an issue; kata restore undoes it. Requires --force and, for
non-interactive calls, --confirm "DELETE <qualified-id>". Agents: only when
the user asked for this exact issue.`,
		Example: `  kata delete example-project#abc4 --force --confirm "DELETE example-project#abc4" --agent`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !force {
				return &cli.Error{
					Message: "deletion requires --force; use `kata restore` to undo if you change your mind",
					Code:    "validation",
					Kind:    cli.KindValidation, ExitCode: cli.ExitValidation,
				}
			}
			ctx, baseURL, pid, issue, err := cli.ResolveIssueRefForWrite(cmd, args[0], false)
			if err != nil {
				return err
			}
			// Resolve the issue's display short_id so the X-Kata-Confirm
			// header carries the daemon-expected "<project>#<short_id>"
			// form even when the user passed a ULID.
			requestedProject := issue.ProjectName
			issue, err = cli.HydrateRefWithQualified(ctx, baseURL, pid, issue, false)
			if err != nil {
				return err
			}
			var extra map[string]any
			if reason != "" {
				client, err := cli.HTTPClientFor(ctx, baseURL)
				if err != nil {
					return err
				}
				if err := cli.RequireDaemonAPIVersion(ctx, client, baseURL, cli.APIVersionDeleteReason, "delete --reason"); err != nil {
					return err
				}
				extra = map[string]any{"reason": reason}
			}
			expected := fmt.Sprintf("DELETE %s", issue.QualifiedID)
			confirm, err = cli.ResolveConfirm(cmd, confirm, expected,
				fmt.Sprintf("Type %q to confirm: ", expected))
			if err != nil {
				return err
			}
			return runDestructive(ctx, cmd, baseURL, pid, issue.RefForAPI, issue.QualifiedID, requestedProject, "delete", confirm, extra)
		},
	}
	cmd.Flags().BoolVar(&force, "force", false, "required to perform the soft delete")
	cmd.Flags().StringVar(&confirm, "confirm", "", `exact confirmation string ("DELETE <qualified-id>")`)
	cmd.Flags().StringVar(&reason, "reason", "", "free-text reason recorded on the issue.soft_deleted event")
	return cmd
}

// runDestructive POSTs to /actions/{verb} with the X-Kata-Confirm header.
// pathRef is the literal {ref} URL path component; displayRef is the
// qualified "<project>#<short_id>" rendered in human-mode success lines
// so a cross-workspace `kata delete other#abc4` prints an undo hint
// (`kata restore other#abc4`) that resolves against the right project
// regardless of the caller's workspace binding.
//
// pid and baseURL come from the caller's ResolveIssueRefForCommand chain so
// a qualified ref (`other#abc4` from a workspace bound to a different
// project) targets the project the ref names rather than the workspace's
// project.
func runDestructive(ctx context.Context, cmd *cobra.Command, baseURL string, pid int64, pathRef, displayRef, requestedProject, verb, confirm string,
	extraBody map[string]any) error {
	actor, _ := cli.ResolveActor(ctx, cli.Flags.As, nil)
	body := &generated.DestructiveActionRequestBody{Actor: actor}
	if reason, ok := extraBody["reason"].(string); ok {
		body.Reason = &reason
	}
	client, err := cli.HTTPClientFor(ctx, baseURL)
	if err != nil {
		return err
	}
	apiClient, err := kataclient.NewWithHTTPClient(baseURL, client)
	if err != nil {
		return err
	}
	var bs []byte
	switch verb {
	case "delete":
		response, callErr := apiClient.DeleteIssueWithResponse(ctx, &generated.DeleteIssueRequestOptions{
			PathParams: &generated.DeleteIssuePath{ProjectID: pid, Ref: pathRef}, Body: body,
			Header: &generated.DeleteIssueHeaders{XKataConfirm: &confirm},
		})
		if response == nil {
			return cli.ExternalCLITransportError(response, callErr)
		}
		if err := cli.ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
			return err
		}
		bs = response.Body
	case "purge":
		response, callErr := apiClient.PurgeIssueWithResponse(ctx, &generated.PurgeIssueRequestOptions{
			PathParams: &generated.PurgeIssuePath{ProjectID: pid, Ref: pathRef}, Body: body,
			Header: &generated.PurgeIssueHeaders{XKataConfirm: &confirm},
		})
		if response == nil {
			return cli.ExternalCLITransportError(response, callErr)
		}
		if err := cli.ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
			return err
		}
		bs = response.Body
	default:
		return fmt.Errorf("unknown destructive action %q", verb)
	}
	return printDestructive(cmd, displayRef, requestedProject, verb, bs)
}

// printDestructive renders the destructive-action response in the active
// output mode (JSON envelope, quiet, or one-line human).
func printDestructive(cmd *cobra.Command, ref, requestedProject, verb string, bs []byte) error {
	mode := cli.CurrentOutputMode()
	if mode == cli.OutputJSON {
		var buf bytes.Buffer
		if err := cli.EmitJSON(&buf, jsontext.Value(bs)); err != nil {
			return err
		}
		_, err := fmt.Fprint(cmd.OutOrStdout(), buf.String())
		return err
	}
	if mode == cli.OutputAgent {
		displayRef := ref
		if project, shortID, qualified := strings.Cut(ref, "#"); qualified && project == requestedProject {
			displayRef = currentIssueOutputRef(project, shortID)
		}
		if verb == "delete" {
			var m cli.AgentIssueMutation
			if err := json.Unmarshal(bs, &m); err != nil {
				return err
			}
			m.Issue.ShortID = displayRef
			out := cmd.OutOrStdout()
			if !cli.Flags.Quiet {
				if _, err := fmt.Fprintf(out, "OK delete %s", cli.AgentValue(m.Issue.ShortID)); err != nil {
					return err
				}
				if !m.Changed {
					if _, err := fmt.Fprint(out, " changed=false"); err != nil {
						return err
					}
				}
				if _, err := fmt.Fprintln(out); err != nil {
					return err
				}
			}
			if m.Issue.ShortID != "" && m.Issue.Title != "" {
				if _, err := fmt.Fprintf(out, "Issue: %s %s\n", cli.AgentValue(m.Issue.ShortID), cli.AgentValue(m.Issue.Title)); err != nil {
					return err
				}
			}
			if err := cli.WriteAgentField(out, "Status", "deleted"); err != nil {
				return err
			}
			if err := cli.WriteAgentField(out, "Deleted", "true"); err != nil {
				return err
			}
			return cli.WriteAgentField(out, "Undo", "kata restore "+shellQuoteArg(ref)+" --agent")
		}
		if verb == "purge" {
			var b struct {
				PurgeLog struct {
					IssueTitle string `json:"issue_title"`
				} `json:"purge_log"`
			}
			if err := json.Unmarshal(bs, &b); err != nil {
				return err
			}
			shortID := displayRef
			if !cli.Flags.Quiet {
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "OK purge %s\n", cli.AgentValue(shortID)); err != nil {
					return err
				}
			}
			if b.PurgeLog.IssueTitle != "" {
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "Issue: %s %s\n", cli.AgentValue(shortID), cli.AgentValue(b.PurgeLog.IssueTitle)); err != nil {
					return err
				}
			}
			return cli.WriteAgentField(cmd.OutOrStdout(), "Status", "purged")
		}
	}
	if cli.Flags.Quiet {
		return nil
	}
	switch verb {
	case "delete":
		_, err := fmt.Fprintf(cmd.OutOrStdout(),
			"%s deleted (use `kata restore %s` to undo)\n", ref, ref)
		return err
	case "purge":
		_, err := fmt.Fprintf(cmd.OutOrStdout(), "%s purged (irreversible)\n", ref)
		return err
	}
	return nil
}

func shellQuoteArg(s string) string {
	if isShellSafeArg(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

func isShellSafeArg(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		switch {
		case r >= 'a' && r <= 'z':
		case r >= 'A' && r <= 'Z':
		case r >= '0' && r <= '9':
		case strings.ContainsRune("@%_+=:,./-", r):
		case r == '#' && i > 0:
		default:
			return false
		}
	}
	return true
}
