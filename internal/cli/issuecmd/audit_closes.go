package issuecmd

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/authorname"
	"go.kenn.io/kata/internal/cli"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

func newAuditClosesCmd() *cobra.Command {
	var (
		since      string
		until      string
		actor      string
		parent     string
		reason     string
		noEvidence bool
	)
	cmd := &cobra.Command{
		Use:   "closes",
		Short: "list close events, with filters",
		Long: `kata audit closes prints one row per issue.closed event in the
current project. Filter by actor, reason, time window, parent, or
"no-evidence" to spot agents closing en masse, closing without
evidence, or reusing the same prose across siblings.

The default JSON shape is stable; pipe it through jq for ad-hoc
analysis. The text output is a wide table; pass --json for tooling.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Flags().Changed("reason") && reason == "" {
				return &cli.Error{Message: "reason must be one of done, wontfix, duplicate, superseded, or audit-no-change", Code: "validation", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
			}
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
			response, callErr := apiClient.AuditClosesWithResponse(ctx, &generated.AuditClosesRequestOptions{Query: &generated.AuditClosesQuery{ProjectID: pid, Since: &since, Until: &until, Actor: &actor, Parent: &parent, Reason: &reason, NoEvidence: &noEvidence}})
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
			if mode == cli.OutputAgent {
				return printAuditClosesAgent(cmd, bs)
			}
			return printAuditClosesTable(cmd, bs)
		},
	}
	cmd.Flags().StringVar(&since, "since", "",
		"RFC3339 timestamp; default = beginning of time")
	cmd.Flags().StringVar(&until, "until", "",
		"RFC3339 timestamp; default = now")
	cmd.Flags().StringVar(&actor, "actor", "", "filter by actor")
	cmd.Flags().StringVar(&parent, "parent", "",
		"filter to closes of children of this parent ref")
	cmd.Flags().StringVar(&reason, "reason", "",
		"filter by close reason (done|wontfix|duplicate|superseded|audit-no-change)")
	cmd.Flags().BoolVar(&noEvidence, "no-evidence", false,
		"only closes flagged no-evidence (zero evidence items, non-wontfix)")
	return cmd
}

func printAuditClosesTable(cmd *cobra.Command, bs []byte) error {
	// huma serializes the operation's `Body` content directly onto the
	// wire, so the response shape is {"rows":[...]} — not the doubly
	// wrapped {"body":{"rows":[...]}} that unmarshalling into the full
	// api.AuditClosesResponse struct would expect.
	var resp struct {
		Rows []api.AuditCloseRow `json:"rows"`
	}
	if err := json.Unmarshal(bs, &resp); err != nil {
		return err
	}
	w := cmd.OutOrStdout()
	if _, err := fmt.Fprintf(w, "%-20s  %-12s  %-6s  %-7s  %-15s  %-15s  %s\n",
		"TIME", "ACTOR", "ISSUE", "PARENT", "REASON", "EVIDENCE", "FLAGS"); err != nil {
		return err
	}
	for _, r := range resp.Rows {
		parent := "-"
		if r.Parent != "" {
			parent = r.Parent
		}
		flagsCol := strings.Join(r.Flags, ",")
		for _, f := range r.Flags {
			if f == "throttled" || f == "rapid-burst" {
				flagsCol = "!! " + flagsCol
				break
			}
		}
		if _, err := fmt.Fprintf(w, "%-20s  %-12s  %-6s  %-7s  %-15s  %-15s  %s\n",
			r.Time, authorname.Display(r.Actor), r.Issue, parent, r.Reason,
			strings.Join(r.EvidenceTypes, ","),
			flagsCol); err != nil {
			return err
		}
	}
	return nil
}

func printAuditClosesAgent(cmd *cobra.Command, bs []byte) error {
	var resp struct {
		Rows []api.AuditCloseRow `json:"rows"`
	}
	if err := json.Unmarshal(bs, &resp); err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	if _, err := fmt.Fprintf(out, "OK audit count=%d\n", len(resp.Rows)); err != nil {
		return err
	}
	for _, r := range resp.Rows {
		fields := []cli.AgentField{
			cli.AgentRowField("time", r.Time),
			cli.AgentRowField("actor", authorname.Display(r.Actor)),
			cli.AgentRowField("issue", r.Issue),
		}
		if r.Parent != "" {
			fields = append(fields, cli.AgentRowField("parent", r.Parent))
		}
		fields = append(fields,
			cli.AgentRowField("reason", r.Reason),
			cli.AgentRowListField("evidence", r.EvidenceTypes),
			cli.AgentRowListField("flags", r.Flags),
			cli.AgentRowField("actor_filter", r.Actor),
		)
		if err := cli.WriteAgentKVRow(out, fields...); err != nil {
			return err
		}
	}
	return nil
}
