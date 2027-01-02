package issuecmd

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/pkg/client/generated"
)

// NewNextCmd builds the `kata next` command.
func NewNextCmd() *cobra.Command {
	var (
		all      bool
		unowned  bool
		owner    string
		labels   []string
		noLabels []string
		full     bool
		claim    bool
		ttl      time.Duration
		key      string
	)
	cmd := &cobra.Command{
		Use:   "next",
		Short: "show or claim the highest-priority ready issue",
		Long: `Print the single highest-priority issue from kata ready, with the same
filters. An empty queue succeeds (exit 0): --agent prints "OK next found=false",
--json returns a null issue.

--claim also assigns the issue to you in the same step, so two agents can't
take the same one. It skips issues that already have an owner. Set how long
you keep the issue with --ttl (1m to 24h). If you don't get a reply, run the
same command again with the same --idempotency-key to get the same issue. Start
work only if the output says held=true.

On a spoke (a synced copy of a hub's project), the hub picks the issue and
assigns it to the name the spoke is enrolled under, not --as. A read-only spoke
can't claim.`,
		Example: `  kata next --unowned --agent
  kata next --label bug --full --json
  kata next --claim --ttl 2h --idempotency-key run-123 --agent`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			options := readyOptions{
				Limit: 1, PriorityFirst: true, AllowUnboundedPriorityFallback: true,
				All: all, Unowned: unowned, Owner: owner,
				Labels: labels, NoLabels: noLabels,
			}
			if claim {
				return runNextClaim(cmd, options, ttl, key)
			}
			if cmd.Flags().Changed("ttl") || cmd.Flags().Changed("idempotency-key") {
				return cli.ExternalCLIValidation("--ttl and --idempotency-key require --claim")
			}
			result, err := options.fetch(cmd)
			if err != nil {
				return err
			}

			selected, found := selectNextReadyIssue(result.Issues)
			return printNext(cmd, selected, found, all, full, nil)
		},
	}
	cmd.Flags().BoolVar(&all, "all", false, "select a ready issue across all non-archived projects")
	cmd.Flags().BoolVar(&unowned, "unowned", false, "only issues with no owner")
	cmd.Flags().StringVar(&owner, "owner", "", "only issues owned by this actor")
	cmd.Flags().StringSliceVar(&labels, "label", nil, "only issues with this label (repeatable, AND logic)")
	cmd.Flags().StringSliceVar(&noLabels, "no-label", nil, "exclude issues with this label (repeatable)")
	cmd.Flags().BoolVar(&full, "full", false, "show full issue details")
	cmd.Flags().BoolVar(&claim, "claim", false, "assign the next unowned issue to yourself; without --idempotency-key, running it again can claim a second issue")
	cmd.Flags().Var(cli.DurationFlag{D: &ttl}, "ttl", "how long you keep the claimed issue, from 1m to 24h (required with --claim)")
	cmd.Flags().StringVar(&key, "idempotency-key", "", "name this claim, so running it again with the same key returns the same issue (requires --claim)")
	cmd.MarkFlagsMutuallyExclusive("claim", "all")
	cmd.MarkFlagsMutuallyExclusive("claim", "owner")
	cmd.MarkFlagsMutuallyExclusive("claim", "full")
	return cmd
}

func runNextClaim(cmd *cobra.Command, options readyOptions, ttl time.Duration, key string) error {
	if err := options.validate(cmd); err != nil {
		return err
	}
	if cmd.Flags().Changed("idempotency-key") && strings.TrimSpace(key) == "" {
		return cli.ExternalCLIValidation("--idempotency-key must not be blank")
	}
	seconds, err := assignmentTTLSeconds(cmd, ttl)
	if err != nil {
		return err
	}
	if seconds == nil {
		return cli.ExternalCLIValidation("--ttl is required with --claim")
	}
	start, err := cli.ResolveStartPath(cli.Flags.Workspace)
	if err != nil {
		return err
	}
	a, err := cli.DialDaemon(cmd.Context())
	if err != nil {
		return err
	}
	if err := cli.RequireDaemonAPIVersion(a.Ctx, a.Client, a.BaseURL, api.NextClaimAPIVersion, "next --claim"); err != nil {
		return err
	}
	project, err := cli.PrepareProjectMutation(cmd, a, start, true)
	if err != nil {
		return err
	}
	project.API.Client, err = cli.HTTPClientWithTimeout(a.Ctx, a.BaseURL, cli.EnvHTTPTimeout(claimHTTPTimeout))
	if err != nil {
		return err
	}
	apiClient, err := project.GeneratedClient()
	if err != nil {
		return err
	}
	actor, _ := cli.ResolveActor(a.Ctx, cli.Flags.As, nil)
	req := &generated.ClaimNextReadyIssueRequestOptions{
		PathParams: &generated.ClaimNextReadyIssuePath{ProjectID: project.ID},
		Body: &generated.ClaimNextReadyIssueBody{
			Actor: &actor, TTLSeconds: *seconds, Labels: options.Labels, ExcludeLabels: options.NoLabels,
		},
	}
	if key != "" {
		req.Header = &generated.ClaimNextReadyIssueHeaders{IdempotencyKey: &key}
	}
	resp, callErr := apiClient.ClaimNextReadyIssueWithResponse(a.Ctx, req)
	if resp == nil {
		return cli.ExternalCLITransportError(resp, callErr)
	}
	if err := cli.ExternalCLIResponseError(resp.StatusCode, resp.Body, callErr); err != nil {
		return err
	}
	var result nextClaimOutput
	if err := json.Unmarshal(resp.Body, &result); err != nil {
		return err
	}
	var issue readyIssueForCLI
	if err := json.Unmarshal(result.Issue, &issue); err != nil {
		return err
	}
	found := result.Issue.Kind() != 'n'
	if err := printNext(cmd, issue, found, false, false, &result); err != nil {
		return err
	}
	if found && !result.Held {
		return &cli.Error{Message: fmt.Sprintf("you no longer hold the claim on %s (status %s); do not start work on it", issue.ShortID, issue.Status), Kind: cli.KindConflict, ExitCode: cli.ExitConflict}
	}
	return nil
}

type nextClaimOutput struct {
	Issue   jsontext.Value `json:"issue"`
	Changed bool           `json:"changed"`
	Held    bool           `json:"held"`
}

func printNext(cmd *cobra.Command, selected readyIssueForCLI, found, all, full bool, claim *nextClaimOutput) error {
	mode := cli.CurrentOutputMode()
	suffix := ""
	if claim != nil {
		if mode == cli.OutputJSON {
			return cli.EmitJSON(cmd.OutOrStdout(), claim)
		}
		if cli.Flags.Quiet {
			if found && claim.Held {
				_, err := fmt.Fprintln(cmd.OutOrStdout(), selected.ShortID)
				return err
			}
			return nil
		}
		suffix = fmt.Sprintf(" changed=%t held=%t", claim.Changed, claim.Held)
		if selected.AssignmentExpiresOn != nil {
			suffix += " assignment_expires_on=" + *selected.AssignmentExpiresOn
		}
	}
	if !found {
		switch mode {
		case cli.OutputJSON:
			return cli.EmitJSON(cmd.OutOrStdout(), struct {
				Issue jsontext.Value `json:"issue"`
			}{Issue: jsontext.Value("null")})
		case cli.OutputAgent:
			_, err := fmt.Fprintln(cmd.OutOrStdout(), "OK next found=false"+suffix)
			return err
		default:
			_, err := fmt.Fprintln(cmd.OutOrStdout(), "No ready issues.")
			return err
		}
	}

	issueRef := selected.ShortID
	if all {
		issueRef = selected.ProjectName + "#" + selected.ShortID
	}
	if full {
		return runShow(cmd, issueRef, "next", showRunOptions{
			EffectiveOwner: &effectiveOwnerOverride{
				Owner:               selected.Owner,
				AssignmentExpiresOn: selected.AssignmentExpiresOn,
			},
		})
	}
	switch mode {
	case cli.OutputJSON:
		return cli.EmitJSON(cmd.OutOrStdout(), struct {
			Issue jsontext.Value `json:"issue"`
		}{Issue: selected.Raw})
	case cli.OutputAgent:
		return writeNextAgent(cmd.OutOrStdout(), issueRef, selected, suffix)
	default:
		owner := "-"
		if selected.Owner != nil {
			owner = *selected.Owner
		}
		if claim != nil {
			owner += cli.AssignmentExpirySuffix(selected.AssignmentExpiresOn)
		}
		return cli.NewRowRenderer(cmd.OutOrStdout()).RenderRows(cmd.OutOrStdout(), []cli.IssueRow{{
			ID: issueRef, Title: selected.Title, Owner: owner,
			Priority: selected.Priority, Status: selected.Status,
		}})
	}
}

func writeNextAgent(w io.Writer, issueRef string, issue readyIssueForCLI, suffix string) error {
	if _, err := fmt.Fprintf(w, "OK next issue=%s", cli.AgentValue(issueRef)); err != nil {
		return err
	}
	if issue.Priority != nil {
		if _, err := fmt.Fprintf(w, " priority=%d", *issue.Priority); err != nil {
			return err
		}
	}
	if issue.Owner != nil && *issue.Owner != "" {
		if _, err := fmt.Fprintf(w, " owner=%s", cli.AgentValue(*issue.Owner)); err != nil {
			return err
		}
	}
	_, err := fmt.Fprintf(w, " title=%s%s\n", cli.AgentText(issue.Title), suffix)
	return err
}
