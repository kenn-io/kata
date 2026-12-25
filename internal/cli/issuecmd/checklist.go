package issuecmd

import (
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/metadata"
	"go.kenn.io/kata/internal/metadata/metadataclient"
	"go.kenn.io/kata/internal/recurrence/recurrenceclient"
	"go.kenn.io/kata/internal/textsafe"
)

// NewChecklistCmd builds the checklist command.
func NewChecklistCmd() *cobra.Command {
	root := &cobra.Command{
		Use:   "checklist",
		Short: "manage small steps inside one issue",
		Long: `Use kata show to find checklist item IDs. Each edit checks the issue
revision it read. On conflict, review the issue before trying again.`,
		Example: `  kata checklist add abc4 "Review logs"
  kata checklist done abc4 01ARZ3NDEKTSV4RRFFQ69G5FAV`,
	}
	for _, spec := range []struct{ use, short string }{
		{"add <ref> <text>", "add a checklist item with a new ID"},
		{"done <ref> <item-id>", "mark a checklist item done"},
		{"undone <ref> <item-id>", "mark a checklist item incomplete"},
		{"rename <ref> <item-id> <text>", "change checklist item text"},
		{"remove <ref> <item-id>", "remove a checklist item"},
	} {
		root.AddCommand(newChecklistAction(spec.use, spec.short))
	}
	return root
}

func newChecklistAction(use, short string) *cobra.Command {
	var ifMatch string
	cmd := &cobra.Command{Use: use, Short: short, Args: cobra.ExactArgs(2)}
	if cmd.Name() == "rename" {
		cmd.Args = cobra.ExactArgs(3)
	}
	cmd.Flags().StringVar(&ifMatch, "if-match", "", "also require this issue revision (N or rev-N)")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if cmd.Flags().Changed("if-match") && strings.TrimSpace(ifMatch) == "" {
			return cli.RefError(errors.New("--if-match must not be blank; omit the flag to use the current revision"))
		}
		var id, text string
		switch cmd.Name() {
		case "add":
			text = args[1]
		case "rename":
			id, text = args[1], args[2]
		default:
			id = args[1]
		}
		edit, err := metadata.NewChecklistEdit(cmd.Name(), id, text)
		if err != nil {
			return cli.RefError(err)
		}
		return runChecklist(cmd, args[0], edit, ifMatch)
	}
	return cmd
}

func runChecklist(cmd *cobra.Command, rawRef string, edit metadata.ChecklistEdit, ifMatch string) error {
	ctx, baseURL, pid, ref, err := cli.ResolveIssueRefForWrite(cmd, rawRef, false)
	if err != nil {
		return err
	}
	client, err := cli.HTTPClientFor(ctx, baseURL)
	if err != nil {
		return err
	}
	issue, err := fetchIssueMetadata(ctx, client, baseURL, pid, ref.RefForAPI)
	if err != nil {
		return err
	}
	if err := checkIssueIfMatch(ifMatch, issue.Revision); err != nil {
		return err
	}
	value, id, err := edit.Apply(issue.Metadata["checklist"])
	if errors.Is(err, metadata.ErrChecklistItemNotFound) {
		return &cli.Error{Message: err.Error(), Kind: cli.KindNotFound, ExitCode: cli.ExitNotFound, Cause: err}
	}
	if err != nil {
		return cli.RefError(err)
	}
	opts := metadataclient.PatchOptions(pid, ref.RefForAPI, map[string]any{"checklist": value}, recurrenceclient.ETag(issue.Revision))
	body, err := sendMetaPatch(ctx, client, baseURL, opts)
	if err != nil {
		return err
	}
	return printChecklist(cmd, body, ref.ProjectName, id)
}

func printChecklist(cmd *cobra.Command, body []byte, project, id string) error {
	if cli.CurrentOutputMode() == cli.OutputJSON {
		return cli.EmitJSON(cmd.OutOrStdout(), struct {
			ItemID string         `json:"item_id"`
			Patch  jsontext.Value `json:",embed"`
		}{id, body})
	}
	if cli.Flags.Quiet {
		return nil
	}
	display, rev, changed, err := metaPatchForOutput(cmd, body, project)
	if err != nil {
		return err
	}
	if cli.CurrentOutputMode() == cli.OutputAgent {
		return cli.WriteAgentOKLine(cmd.OutOrStdout(), "checklist "+cmd.Name(),
			cli.AgentRowField("ref", display),
			cli.AgentRowField("item_id", id),
			cli.AgentRowField("revision", rev),
			cli.AgentRowField("changed", strconv.FormatBool(changed)),
		)
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "checklist %s %s %s %s\n", cmd.Name(), textsafe.Line(display), id, rev)
	return err
}
