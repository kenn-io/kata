package main

import (
	"encoding/json/jsontext"
	"fmt"
	"strconv"

	"github.com/spf13/cobra"
	"go.kenn.io/kata/internal/metadata"
	"go.kenn.io/kata/internal/metadata/metadataclient"
	"go.kenn.io/kata/internal/recurrence/recurrenceclient"
	"go.kenn.io/kata/internal/textsafe"
)

func newChecklistCmd() *cobra.Command {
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
		var ifMatch string
		cmd := &cobra.Command{Use: spec.use, Short: spec.short, Args: cobra.ExactArgs(2)}
		if cmd.Name() == "rename" {
			cmd.Args = cobra.ExactArgs(3)
		}
		cmd.Flags().StringVar(&ifMatch, "if-match", "", "also require this issue revision (N or rev-N)")
		cmd.RunE = func(cmd *cobra.Command, args []string) error {
			if err := validateMetaIfMatchFlag(cmd, ifMatch); err != nil {
				return err
			}
			switch cmd.Name() {
			case "add":
				return runChecklist(cmd, args[0], "", args[1], ifMatch)
			case "rename":
				return runChecklist(cmd, args[0], args[1], args[2], ifMatch)
			default:
				return runChecklist(cmd, args[0], args[1], "", ifMatch)
			}
		}
		root.AddCommand(cmd)
	}
	return root
}

func runChecklist(cmd *cobra.Command, rawRef, id, text, ifMatch string) error {
	ctx, baseURL, pid, ref, err := resolveIssueRefForWrite(cmd, rawRef, false)
	if err != nil {
		return err
	}
	client, err := httpClientFor(ctx, baseURL)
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
	value, id, err := metadata.EditChecklist(issue.Metadata["checklist"], cmd.Name(), id, text)
	if err != nil {
		return refError(err)
	}
	opts := metadataclient.PatchOptions(pid, ref.RefForAPI, map[string]any{"checklist": value}, recurrenceclient.ETag(issue.Revision))
	body, err := sendMetaPatch(ctx, client, baseURL, opts)
	if err != nil {
		return err
	}
	if currentOutputMode() == outputJSON {
		return emitJSON(cmd.OutOrStdout(), struct {
			ItemID string         `json:"item_id"`
			Patch  jsontext.Value `json:",embed"`
		}{id, body})
	}
	if flags.Quiet {
		return nil
	}
	display, rev, changed, err := metaPatchForOutput(cmd, body, ref.ProjectName)
	if err != nil {
		return err
	}
	if currentOutputMode() == outputAgent {
		return writeAgentOKLine(cmd.OutOrStdout(), "checklist "+cmd.Name(),
			agentRowField("ref", display),
			agentRowField("item_id", id),
			agentRowField("revision", rev),
			agentRowField("changed", strconv.FormatBool(changed)),
		)
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "checklist %s %s %s %s\n", cmd.Name(), textsafe.Line(display), id, rev)
	return err
}
