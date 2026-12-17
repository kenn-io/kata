package main

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/kata/internal/agentguide"
	"go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/pkg/client/generated"
)

func newNextCmd() *cobra.Command {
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

Use --claim with --ttl (1m to 24h) to take the next unowned issue.
A writable spoke forwards the claim to its hub and requires --idempotency-key.
Retry a lost reply with the same key and options. Work only when held=true.
` + agentguide.NextClaimVersions,
		Example: `  kata next --unowned --agent
  kata next --label bug --full --json
  kata next --claim --ttl 2h --idempotency-key run-123 --agent`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			options := readyOptions{
				Limit: 1, PriorityFirst: true,
				All: all, Unowned: unowned, Owner: owner,
				Labels: labels, NoLabels: noLabels,
			}
			if claim {
				return runNextClaim(cmd, options, ttl, key)
			}
			if cmd.Flags().Changed("ttl") || cmd.Flags().Changed("idempotency-key") {
				return externalCLIValidation("--ttl and --idempotency-key require --claim")
			}
			result, err := options.fetch(cmd)
			if err != nil {
				return err
			}

			selected, found := selectNextReadyIssue(result.Issues)
			if found && all {
				selected.ShortID = selected.ProjectName + "#" + selected.ShortID
			}
			if found && full {
				return runShow(cmd, selected.ShortID, "next", showRunOptions{})
			}
			return printNext(cmd, selected, found, nextPrintOptions{})
		},
	}
	cmd.Flags().BoolVar(&all, "all", false, "select a ready issue across all non-archived projects")
	cmd.Flags().BoolVar(&unowned, "unowned", false, "only issues with no owner")
	cmd.Flags().StringVar(&owner, "owner", "", "only issues owned by this actor")
	cmd.Flags().StringSliceVar(&labels, "label", nil, "only issues with this label (repeatable, AND logic)")
	cmd.Flags().StringSliceVar(&noLabels, "no-label", nil, "exclude issues with this label (repeatable)")
	cmd.Flags().BoolVar(&full, "full", false, "show full issue details")
	cmd.Flags().BoolVar(&claim, "claim", false, "atomically claim the next unowned issue for yourself. Without --idempotency-key, retrying after a lost reply can claim a second issue.")
	cmd.Flags().Var(durationFlag{d: &ttl}, "ttl", "expire the assignment after 1m through 24h (requires --claim)")
	cmd.Flags().StringVar(&key, "idempotency-key", "", "reuse this key to retry the same claim, including an empty result. Use a new key for a fresh selection (requires --claim)")
	cmd.MarkFlagsMutuallyExclusive("claim", "all")
	cmd.MarkFlagsMutuallyExclusive("claim", "owner")
	cmd.MarkFlagsMutuallyExclusive("claim", "full")
	return cmd
}

func runNextClaim(cmd *cobra.Command, options readyOptions, ttl time.Duration, key string) error {
	if cmd.Flags().Changed("idempotency-key") && strings.TrimSpace(key) == "" {
		return externalCLIValidation("--idempotency-key must not be blank")
	}
	seconds, err := assignmentTTLSeconds(cmd, ttl)
	if err != nil {
		return err
	}
	if seconds == nil {
		return externalCLIValidation("--ttl is required with --claim")
	}
	start, err := resolveStartPath(flags.Workspace)
	if err != nil {
		return err
	}
	a, err := dialResolved(cmd.Context(), func(ctx context.Context, resolved client.ResolvedDaemon) (*http.Client, error) {
		return resolvedHTTPClientWithTimeout(ctx, resolved, envHTTPTimeout(claimHTTPTimeout))
	})
	if err != nil {
		return err
	}
	if err := requireDaemonAPIVersion(a.ctx, a.client, a.baseURL, apiVersionNextClaim, "next --claim"); err != nil {
		return err
	}
	project, err := prepareProjectMutation(cmd, a, start, true)
	if err != nil {
		return err
	}
	apiClient, err := project.generatedClient()
	if err != nil {
		return err
	}
	actor, _ := resolveActor(a.ctx, flags.As, nil) // The second result names the source for whoami.
	req := &generated.ClaimNextReadyIssueRequestOptions{
		PathParams: &generated.ClaimNextReadyIssuePath{ProjectID: project.id},
		Body: &generated.ClaimNextReadyIssueBody{
			Actor: &actor, TTLSeconds: *seconds, Labels: options.Labels, ExcludeLabels: options.NoLabels,
		},
	}
	if key != "" {
		req.Header = &generated.ClaimNextReadyIssueHeaders{IdempotencyKey: &key}
	}
	resp, callErr := apiClient.ClaimNextReadyIssueWithResponse(a.ctx, req)
	if resp == nil {
		return externalCLITransportError(resp, callErr)
	}
	if err := externalCLIResponseError(resp.StatusCode, resp.Body, callErr); err != nil {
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
	if !flags.Quiet || currentOutputMode() != outputHuman {
		if err := printNext(cmd, issue, found, nextPrintOptions{claim: &result, showExpiry: true}); err != nil {
			return err
		}
	}
	if found && !result.Held {
		return &cliError{Message: fmt.Sprintf("claim on %s is no longer held (status %s)", issue.ShortID, issue.Status), Kind: kindConflict, ExitCode: ExitConflict}
	}
	return nil
}

type nextClaimOutput struct {
	Issue   jsontext.Value `json:"issue"`
	Changed bool           `json:"changed"`
	Held    bool           `json:"held"`
}

type nextPrintOptions struct {
	claim      *nextClaimOutput
	showExpiry bool
}

func printNext(cmd *cobra.Command, selected readyIssueForCLI, found bool, opts nextPrintOptions) error {
	out := cmd.OutOrStdout()
	claim := opts.claim
	var expiry *string
	if opts.showExpiry {
		expiry = selected.AssignmentExpiresOn
	}
	switch currentOutputMode() {
	case outputJSON:
		if claim != nil {
			return emitJSON(out, claim)
		}
		if !found {
			selected.Raw = jsontext.Value("null")
		}
		return emitJSON(out, struct {
			Issue jsontext.Value `json:"issue"`
		}{Issue: selected.Raw})
	case outputAgent:
		fields := []agentField{agentRowField("found", "false")}
		if found {
			fields = []agentField{
				agentRowField("issue", selected.ShortID),
				agentRowIntField("priority", selected.Priority),
				agentOptionalRowField("owner", selected.Owner),
				agentOptionalRowField("assignment-expires-on", expiry),
			}
		}
		if claim != nil {
			fields = append(fields, agentRowField("changed", strconv.FormatBool(claim.Changed)), agentRowField("held", strconv.FormatBool(claim.Held)))
		}
		if found {
			fields = append(fields, agentRowField("title", selected.Title))
		}
		return writeAgentOKLine(out, "next", fields...)
	default:
		if !found {
			message := "No ready issues."
			if claim != nil && cmd.Flags().Changed("idempotency-key") {
				// First and replayed empty claims have identical responses.
				message = "The saved result for this request is empty. Use a new --idempotency-key for a fresh selection."
			}
			_, err := fmt.Fprintln(out, message)
			return err
		}
		owner := "-"
		if selected.Owner != nil {
			owner = *selected.Owner
		}
		owner += assignmentExpirySuffix(expiry)
		return newRowRenderer(out).renderRows(out, []issueRow{{
			ID: selected.ShortID, Title: selected.Title, Owner: owner,
			Priority: selected.Priority, Status: cmp.Or(selected.Status, "open"),
		}})
	}
}
