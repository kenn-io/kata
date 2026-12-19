package main

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"

	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/authorname"
	"go.kenn.io/kata/internal/shortid"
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
		Long: `kata audit closes prints one row per issue.closed event in the
selected project. Use --issue to find the sessions that closed an issue,
or --session to find issues closed by that session. Both filters require
daemon API ` + api.AuditClosesFiltersAPIVersion + ` or newer and combine with actor, reason, time window,
parent and no-evidence filters.

Use --json for the stored transcript with agent, session_id and optional url.`,
		Example: `  kata audit closes --issue spoke-project#abc4 --json
  kata audit closes --session 00000000-0000-4000-8000-000000000001 --agent`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Flags().Changed("issue") && strings.TrimSpace(issue) == "" {
				return externalCLIValidation("--issue must not be empty")
			}
			if cmd.Flags().Changed("session") && strings.TrimSpace(session) == "" {
				return externalCLIValidation("--session must not be empty")
			}
			start, err := resolveStartPath(flags.Workspace)
			if err != nil {
				return err
			}
			a, err := dialDaemon(cmd.Context())
			if err != nil {
				return err
			}
			if issue != "" || session != "" {
				if err := requireDaemonAPIVersion(a.ctx, a.client, a.baseURL, api.AuditClosesFiltersAPIVersion, "audit closes by issue or session"); err != nil {
					return err
				}
			}
			var project, caller string
			if issue != "" {
				parsed, err := shortid.Parse(issue)
				if err != nil {
					return refError(err)
				}
				// Only an explicit qualifier overrides workspace alias resolution.
				project = parsed.Project
				caller, _ = resolveActor(a.ctx, flags.As, nil)
			}
			pid, _, err := resolveProjectIDAndNameForRef(a, start, project, false)
			if err != nil {
				return err
			}
			apiClient, err := kataclient.NewWithHTTPClient(a.baseURL, a.client)
			if err != nil {
				return err
			}
			response, callErr := apiClient.AuditClosesWithResponse(a.ctx, &generated.AuditClosesRequestOptions{Query: &generated.AuditClosesQuery{
				ProjectID: pid, Since: &since, Until: &until, Actor: &actor,
				Caller: optionalString(caller), Issue: optionalString(issue), Session: optionalString(session),
				Parent: &parent, Reason: &reason, NoEvidence: &noEvidence,
			}})
			if err := externalCLITransportError(response, callErr); err != nil {
				return err
			}
			if err := externalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
				return err
			}
			bs := response.Body
			mode := currentOutputMode()
			if mode == outputJSON {
				var buf bytes.Buffer
				if err := emitJSON(&buf, jsontext.Value(bs)); err != nil {
					return err
				}
				_, err := fmt.Fprint(cmd.OutOrStdout(), buf.String())
				return err
			}
			if mode == outputAgent {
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
		fields := []agentField{
			agentRowField("time", r.Time),
			agentRowField("actor", authorname.Display(r.Actor)),
			agentRowField("issue", r.Issue),
		}
		if r.Parent != "" {
			fields = append(fields, agentRowField("parent", r.Parent))
		}
		fields = append(fields,
			agentRowField("reason", r.Reason),
			agentRowListField("evidence", r.EvidenceTypes),
			agentRowListField("flags", r.Flags),
			agentRowField("actor_filter", r.Actor),
		)
		if tr := r.Transcript; tr != nil {
			fields = append(fields, agentRowField("agent", tr.Agent), agentRowField("session_id", tr.SessionID),
				agentOptionalRowField("url", &tr.URL))
		}
		if err := writeAgentKVRow(out, fields...); err != nil {
			return err
		}
	}
	return nil
}
