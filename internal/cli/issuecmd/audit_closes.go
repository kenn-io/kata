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
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/shortid"
	"go.kenn.io/kata/internal/textsafe"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

func newAuditClosesCmd() *cobra.Command {
	var (
		since      string
		until      string
		actor      string
		issue      string
		session    string
		parent     string
		reason     string
		noEvidence bool
	)
	cmd := &cobra.Command{
		Use:   "closes",
		Short: "list close events, with filters",
		Long: `kata audit closes prints one row per issue.closed event, by default in
the selected project. Use --issue to find the sessions that closed an issue,
including closes from before it moved to this project. Use --session to
find the issues a session closed. Either filter searches every project
you can access. Both require daemon API ` + api.AuditClosesFiltersAPIVersion + ` or newer and
combine with actor, reason, time window, parent, and no-evidence filters.

When a close recorded a session, its row includes the agent, session ID,
and optional URL. Use --json to read them as a transcript object.`,
		Example: `  kata audit closes --issue spoke-project#abc4 --json
  kata audit closes --session 00000000-0000-4000-8000-000000000001 --agent`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Flags().Changed("issue") && strings.TrimSpace(issue) == "" {
				return cli.ExternalCLIValidation("--issue must not be empty")
			}
			if cmd.Flags().Changed("session") && strings.TrimSpace(session) == "" {
				return cli.ExternalCLIValidation("--session must not be empty")
			}
			if cmd.Flags().Changed("reason") && reason == "" {
				return &cli.Error{Message: db.InvalidClosedReasonMessage, Code: "validation", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
			}
			start, err := cli.ResolveStartPath(cli.Flags.Workspace)
			if err != nil {
				return err
			}
			a, err := cli.DialDaemon(cmd.Context())
			if err != nil {
				return err
			}
			if issue != "" || session != "" {
				if err := cli.RequireDaemonAPIVersion(a.Ctx, a.Client, a.BaseURL, api.AuditClosesFiltersAPIVersion, "audit closes by issue or session"); err != nil {
					return err
				}
			}
			project := cli.Flags.Project
			if issue != "" {
				parsed, err := shortid.Parse(issue)
				if err != nil {
					return cli.RefError(err)
				}
				// Only an explicit qualifier overrides --project or workspace alias resolution.
				if parsed.Project != "" {
					project = parsed.Project
				}
			}
			pid, _, err := cli.ResolveProjectIDAndNameForRef(a, start, project, false)
			if err != nil {
				return err
			}
			apiClient, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
			if err != nil {
				return err
			}
			response, callErr := apiClient.AuditClosesWithResponse(a.Ctx, &generated.AuditClosesRequestOptions{Query: &generated.AuditClosesQuery{
				ProjectID: pid, Since: &since, Until: &until, Actor: &actor,
				Issue: cli.OptionalString(issue), Session: cli.OptionalString(session),
				Parent: &parent, Reason: &reason, NoEvidence: &noEvidence,
			}})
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
	cmd.Flags().StringVar(&issue, "issue", "", "filter by issue ref (a qualified ref selects its project)")
	cmd.Flags().StringVar(&session, "session", "", "filter by exact recorded session ID")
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
		if tr := r.Transcript; tr != nil {
			if flagsCol != "" {
				flagsCol += "  "
			}
			flagsCol += "session: " + tr.Agent + " " + tr.SessionID
			if tr.URL != "" {
				flagsCol += " " + tr.URL
			}
		}
		if _, err := fmt.Fprintf(w, "%-20s  %-12s  %-6s  %-7s  %-15s  %-15s  %s\n",
			r.Time, textsafe.Line(authorname.Display(r.Actor)), textsafe.Line(r.Issue), textsafe.Line(parent), textsafe.Line(r.Reason),
			textsafe.Line(strings.Join(r.EvidenceTypes, ",")),
			textsafe.Line(flagsCol)); err != nil {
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
		if tr := r.Transcript; tr != nil {
			fields = append(fields, cli.AgentRowField("agent", tr.Agent), cli.AgentRowField("session_id", tr.SessionID),
				cli.AgentOptionalRowField("url", &tr.URL))
		}
		if err := cli.WriteAgentKVRow(out, fields...); err != nil {
			return err
		}
	}
	return nil
}
