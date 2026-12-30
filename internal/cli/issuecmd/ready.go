package issuecmd

import (
	"bytes"
	"fmt"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/cli"
)

// NewReadyCmd builds the `kata ready` command.
func NewReadyCmd() *cobra.Command {
	var (
		limit    int
		sort     string
		all      bool
		unowned  bool
		owner    string
		labels   []string
		noLabels []string
	)
	cmd := &cobra.Command{
		Use:   "ready",
		Short: "list open issues that are ready to work on",
		Long: `List open issues that nothing open blocks (--blocked-by), that are not
scheduled for a future date, and not marked someday. Parent links do not
block. Most recently updated first by default. Use --sort priority to order
by priority (0 = highest, unset last) before applying --limit.
Use --unowned to see unclaimed work; kata next returns just the top one.
For stages with human approval, see docs/workflows/gated-workflows.md.`,
		Example: `  kata ready --unowned --agent
  kata ready --project example-project --label bug --no-label blocked --agent`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Flags().Changed("sort") && sort != "priority" {
				return &cli.Error{
					Message:  fmt.Sprintf("unknown --sort value %q; use priority or omit --sort", sort),
					Kind:     cli.KindUsage,
					ExitCode: cli.ExitUsage,
				}
			}
			options := readyOptions{
				Limit: limit, All: all, Unowned: unowned, Owner: owner,
				Labels: labels, NoLabels: noLabels, PriorityFirst: sort == "priority",
			}
			result, err := options.fetch(cmd)
			if err != nil {
				return err
			}
			mode := cli.CurrentOutputMode()
			if mode == cli.OutputJSON {
				var buf bytes.Buffer
				if err := cli.EmitJSON(&buf, result.Raw); err != nil {
					return err
				}
				_, err := fmt.Fprint(cmd.OutOrStdout(), buf.String())
				return err
			}

			if all {
				if mode == cli.OutputAgent {
					out := cmd.OutOrStdout()
					if _, err := fmt.Fprintf(out, "OK ready count=%d\n", len(result.Issues)); err != nil {
						return err
					}
					for _, i := range result.Issues {
						if err := cli.WriteAgentKVRow(out,
							cli.AgentRowField("issue", i.ProjectName+"#"+i.ShortID),
							cli.AgentRowIntField("priority", i.Priority),
							cli.AgentOptionalRowField("owner", i.Owner),
							cli.AgentRowField("title", i.Title).Text(),
							// Appended last: agent field order is a
							// stability contract; new fields go at the end.
							cli.AgentRowListField("labels", i.Labels),
						); err != nil {
							return err
						}
					}
					return nil
				}
				rows := make([]cli.IssueRow, len(result.Issues))
				for idx, i := range result.Issues {
					owner := "-"
					if i.Owner != nil {
						owner = *i.Owner
					}
					rows[idx] = cli.IssueRow{
						ID:       i.ProjectName + "#" + i.ShortID,
						Title:    i.Title,
						Owner:    owner,
						Priority: i.Priority,
						Status:   "open",
						Labels:   i.Labels,
					}
				}
				renderer := cli.NewRowRenderer(cmd.OutOrStdout())
				if err := renderer.RenderRows(cmd.OutOrStdout(), rows); err != nil {
					return err
				}
				// ready's default limit is 0 (no limit); a positive limit
				// that returned exactly that many rows may be truncating.
				truncated := limit > 0 && len(rows) == limit
				if !cli.Flags.Quiet && len(rows) > 0 {
					if err := renderer.RenderReadyFooter(cmd.OutOrStdout(), len(rows), truncated); err != nil {
						return err
					}
				}
				return nil
			}

			if mode == cli.OutputAgent {
				out := cmd.OutOrStdout()
				if _, err := fmt.Fprintf(out, "OK ready count=%d\n", len(result.Issues)); err != nil {
					return err
				}
				for _, i := range result.Issues {
					if err := cli.WriteAgentKVRow(out,
						cli.AgentRowField("issue", i.ShortID),
						cli.AgentRowIntField("priority", i.Priority),
						cli.AgentOptionalRowField("owner", i.Owner),
						cli.AgentRowField("title", i.Title).Text(),
						// Appended last: agent field order is a
						// stability contract; new fields go at the end.
						cli.AgentRowListField("labels", i.Labels),
					); err != nil {
						return err
					}
				}
				return nil
			}
			rows := make([]cli.IssueRow, len(result.Issues))
			for idx, i := range result.Issues {
				ownerStr := "-"
				if i.Owner != nil {
					ownerStr = *i.Owner
				}
				rows[idx] = cli.IssueRow{
					ID:       i.ShortID,
					Title:    i.Title,
					Owner:    ownerStr,
					Priority: i.Priority,
					Status:   "open",
					Labels:   i.Labels,
				}
			}
			renderer := cli.NewRowRenderer(cmd.OutOrStdout())
			if err := renderer.RenderRows(cmd.OutOrStdout(), rows); err != nil {
				return err
			}
			// ready's default limit is 0 (no limit); a positive limit
			// that returned exactly that many rows may be truncating.
			truncated := limit > 0 && len(rows) == limit
			if !cli.Flags.Quiet && len(rows) > 0 {
				if err := renderer.RenderReadyFooter(cmd.OutOrStdout(), len(rows), truncated); err != nil {
					return err
				}
			}
			return nil
		},
	}
	cmd.Flags().IntVar(&limit, "limit", 0, "max rows (0 = no limit)")
	cmd.Flags().StringVar(&sort, "sort", "", "order by priority (default: most recently updated)")
	cmd.Flags().BoolVar(&all, "all", false, "list ready issues across all non-archived projects")
	cmd.Flags().BoolVar(&unowned, "unowned", false, "only issues with no owner")
	cmd.Flags().StringVar(&owner, "owner", "", "only issues owned by this actor")
	cmd.Flags().StringSliceVar(&labels, "label", nil, "only issues with this label (repeatable, AND logic)")
	cmd.Flags().StringSliceVar(&noLabels, "no-label", nil, "exclude issues with this label (repeatable)")
	return cmd
}
