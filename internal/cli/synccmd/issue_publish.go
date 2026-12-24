package synccmd

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/textsafe"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

func newIssuePublishCmd(provider string) *cobra.Command {
	var adopt, attempt, message string
	var resolve bool
	cmd := &cobra.Command{Use: "publish <issue-ref>", Short: "publish one native issue to " + db.IssueSyncLabel(provider), Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		if (cmd.Flags().Changed("adopt") && strings.TrimSpace(adopt) == "") || (resolve && (strings.TrimSpace(attempt) == "" || strings.TrimSpace(message) == "")) || (!resolve && (cmd.Flags().Changed("attempt") || cmd.Flags().Changed("message"))) {
			return &cli.Error{Message: "use --adopt or --resolve-not-created; resolution requires --attempt and --message", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
		}
		ctx, baseURL, pid, ref, err := cli.ResolveIssueRefForCommand(cmd, args[0])
		if err != nil {
			return err
		}
		hc, err := cli.LongRunningClientFor(ctx, baseURL)
		if err != nil {
			return err
		}
		a := cli.DaemonAPI{Ctx: ctx, BaseURL: baseURL, Client: hc}
		client, err := kataclient.NewWithHTTPClient(baseURL, hc)
		if err != nil {
			return err
		}
		if err := requireDaemonCapability(a, "issue_publish", "issue publishing"); err != nil {
			return err
		}
		actor, _ := cli.ResolveActor(ctx, cli.Flags.As, nil)
		var adoptArg *string
		if cmd.Flags().Changed("adopt") {
			adoptArg = &adopt
		}
		response, callErr := client.PublishIssueWithResponse(ctx, &generated.PublishIssueRequestOptions{PathParams: &generated.PublishIssuePath{ProjectID: pid, Provider: provider}, Body: &generated.PublishIssueBody{IssueRef: ref.RefForAPI, Actor: &actor, Adopt: adoptArg, ResolveNotCreated: &resolve, Attempt: &attempt, Message: &message}})
		if err := cli.ExternalCLITransportError(response, callErr); err != nil {
			return err
		}
		if err := cli.ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
			return err
		}
		return printIssuePublication(cmd, response.Body)
	}}
	cmd.Flags().StringVar(&adopt, "adopt", "", "adopt a verified remote identity without creating")
	cmd.Flags().BoolVar(&resolve, "resolve-not-created", false, "record that inspection found no remote object; a wrong attestation can create a duplicate on the next publish")
	cmd.Flags().StringVar(&attempt, "attempt", "", "exact pending publication attempt UID")
	cmd.Flags().StringVar(&message, "message", "", "inspection evidence for resolving an attempt")
	cmd.MarkFlagsMutuallyExclusive("adopt", "resolve-not-created")
	return cmd
}

func issuePublishHumanOutcome(result string) string {
	switch result {
	case "already_linked":
		return "already linked"
	case "already_published":
		return "already published"
	case "resolved_not_created":
		return "confirmed not created"
	default:
		return result
	}
}

func printIssuePublication(cmd *cobra.Command, body []byte) error {
	var err error
	if cli.CurrentOutputMode() == cli.OutputJSON {
		return cli.EmitJSON(cmd.OutOrStdout(), jsontext.Value(body))
	}
	var result struct {
		Provider   string `json:"provider"`
		IssueRef   string `json:"issue_ref"`
		ExternalID string `json:"external_id"`
		Result     string `json:"result"`
		URL        string `json:"url"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return err
	}
	if cli.CurrentOutputMode() == cli.OutputAgent {
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "provider=%s issue_ref=%s external_id=%s result=%s url=%s\n", cli.AgentValue(result.Provider), cli.AgentValue(result.IssueRef), cli.AgentValue(result.ExternalID), cli.AgentValue(result.Result), cli.AgentValue(result.URL))
		return err
	}
	line := fmt.Sprintf("%s: %s", textsafe.Line(result.IssueRef), textsafe.Line(issuePublishHumanOutcome(result.Result)))
	if result.ExternalID != "" {
		line += " (" + textsafe.Line(result.ExternalID) + ")"
	}
	if result.URL != "" {
		line += " " + textsafe.Line(result.URL)
	}
	_, err = fmt.Fprintln(cmd.OutOrStdout(), line)
	return err
}
