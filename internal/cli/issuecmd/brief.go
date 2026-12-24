package issuecmd

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/brief"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/config"
	kataclient "go.kenn.io/kata/pkg/client"
)

// NewBriefCmd builds the `kata brief` command.
func NewBriefCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "brief <issue-ref>",
		Short: "show an issue with parent, blockers, related issues and handoff guidance",
		Example: `  kata brief abc4 --agent
  kata brief example-project#abc4 --json`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runShow(cmd, args[0], "brief", showRunOptions{})
		},
	}
}

func buildBrief(ctx context.Context, client *kataclient.Client, raw []byte, project, requestedProject string) (*brief.Context, error) {
	var b showResponseForCLI
	if err := json.Unmarshal(raw, &b); err != nil {
		return nil, err
	}
	packet := brief.New()
	linkProject := project
	if linkProject == "" {
		linkProject = requestedProject
	}
	for _, link := range b.Links {
		kind, ref := linkLabelFromPOV(link.Type, b.Issue.UID, linkProject, link.From, link.To)
		peer := link.To
		if peer.UID == b.Issue.UID {
			peer = link.From
		}
		if err := packet.AddLink(ctx, client, kind, ref, peer.UID, nil); err != nil {
			return nil, err
		}
	}
	for _, comment := range b.Comments {
		packet.AddComment(comment.UID, comment.Reply, comment.Backlinks)
	}
	briefReadingList(&packet, b.Issue.Metadata, project)
	return &packet, nil
}

func briefReadingList(packet *brief.Context, metadata map[string]jsontext.Value, project string) {
	urls, err := brief.Strings("context.urls", metadata["context.urls"])
	if err != nil {
		packet.Warnings = append(packet.Warnings, err.Error())
	} else {
		packet.URLs = urls
	}
	paths, err := brief.Strings("context.paths", metadata["context.paths"])
	if err != nil {
		packet.Warnings = append(packet.Warnings, err.Error())
	} else if len(paths) > 0 {
		packet.Paths = briefPaths(paths, project)
	}
}

func briefPaths(paths []string, project string) []brief.Path {
	var workspace *os.Root
	var start string
	if project != "" {
		if candidate, err := cli.ResolveStartPath(cli.Flags.Workspace); err == nil {
			if cfg, root, findErr := config.FindProjectConfig(candidate); findErr == nil && root != "" && cfg.Project.Name == project {
				start = root
				workspace, _ = os.OpenRoot(root)
			}
		}
	}
	if workspace != nil {
		defer func() { _ = workspace.Close() }()
	}
	entries := make([]brief.Path, 0, len(paths))
	for _, path := range paths {
		entry := brief.Path{Path: path}
		if workspace != nil && filepath.IsLocal(path) {
			entry.Path = filepath.Join(start, path)
			_, statErr := workspace.Stat(path)
			if statErr == nil || os.IsNotExist(statErr) {
				exists := statErr == nil
				entry.Exists = &exists
			}
		}
		entries = append(entries, entry)
	}
	return entries
}

// printBrief writes the brief packet; width wraps the parent body as agent
// output does (0 leaves lines whole).
func printBrief(w io.Writer, packet *brief.Context, width int) error {
	if packet == nil {
		return nil
	}
	if _, err := fmt.Fprintln(w, "\nBrief context:"); err != nil {
		return err
	}
	var parentBody string
	for _, issue := range packet.Issues {
		if err := cli.WriteAgentKVRow(w,
			cli.AgentRowField("kind", issue.Kind), cli.AgentRowField("ref", issue.Ref),
			cli.AgentRowField("title", issue.Title), cli.AgentRowField("status", issue.Status),
			cli.AgentOptionalRowField("owner", issue.Owner),
		); err != nil {
			return err
		}
		if issue.Kind == "parent" {
			parentBody = issue.Body
		}
	}
	if parentBody != "" {
		if _, err := fmt.Fprint(w, "\nParent body:\n", cli.AgentFencedText(parentBody, width)); err != nil {
			return err
		}
	}
	for _, path := range packet.Paths {
		exists := "unknown"
		if path.Exists != nil {
			exists = fmt.Sprint(*path.Exists)
		}
		if err := cli.WriteAgentKVRow(w, cli.AgentRowField("reading_path", path.Path), cli.AgentRowField("exists", exists)); err != nil {
			return err
		}
	}
	for _, url := range packet.URLs {
		if err := cli.WriteAgentKVRow(w, cli.AgentRowField("reading_url", url)); err != nil {
			return err
		}
	}
	for _, uid := range packet.Findings {
		if err := cli.WriteAgentKVRow(w, cli.AgentRowField("open_finding", uid)); err != nil {
			return err
		}
	}
	for _, warning := range packet.Warnings {
		if err := cli.WriteAgentKVRow(w, cli.AgentRowField("warning", warning)); err != nil {
			return err
		}
	}
	_, err := fmt.Fprint(w, "\nHandoff and closure:\n", packet.Guidance)
	return err
}
