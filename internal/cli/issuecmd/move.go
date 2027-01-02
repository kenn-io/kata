package issuecmd

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/teammate/selection"
	"go.kenn.io/kata/internal/textsafe"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

// NewMoveCmd builds the `kata move` command.
func NewMoveCmd() *cobra.Command {
	var dryRun, single bool
	var refsFrom string
	cmd := &cobra.Command{
		Use:   "move <issue-ref>... <project>",
		Short: "move issues to another project",
		Long: `Move an issue and all its descendants to another project.
Use --single to move only the selected issue.

Two or more refs, or --refs-from, move each issue alone and report a result
for every input.

The issue keeps its UID, comments, history, and all of its links
(parent, blocks/blocked-by, related) — relationships are never severed
by a move and may span projects afterward. A fresh short_id is
assigned in the target project.`,
		Example: `  kata move abc4 example-project --dry-run --agent
  kata move source#abc4 source#def5 example-project
  kata move --refs-from routing.tsv --comment "routed"`,
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed("refs-from") && refsFrom == "" {
				return moveBatchUsage("--refs-from requires a file path")
			}
			if !cmd.Flags().Changed("refs-from") && len(args) == 2 {
				return runMove(cmd, args[0], args[1], dryRun, single)
			}
			if dryRun {
				return moveBatchUsage("--dry-run accepts one issue ref and a target project")
			}
			return runMoveBatch(cmd, args, refsFrom)
		},
	}
	cli.RegisterDryRunFlags(cmd, &dryRun, "validate and preview without mutating")
	cmd.Flags().BoolVar(&single, "single", false, "move only the selected issue")
	cmd.Flags().StringVar(&refsFrom, "refs-from", "", "read ref or ref<TAB>project per line from a file")
	cli.AddCommentFlag(cmd)
	return cmd
}

type moveIssueWire struct {
	ID         int64  `json:"id"`
	ProjectID  int64  `json:"project_id"`
	ShortID    string `json:"short_id"`
	Revision   int64  `json:"revision"`
	UID        string `json:"uid"`
	Title      string `json:"title"`
	ProjectUID string `json:"project_uid"`
}

type moveResponseWire struct {
	Issue      moveIssueWire   `json:"issue"`
	Issues     []moveIssueWire `json:"issues"`
	EventID    int64           `json:"event_id"`
	NewShortID string          `json:"new_short_id"`
	Changed    bool            `json:"changed"`
	Warnings   []string        `json:"warnings,omitempty"`
}

func runMove(cmd *cobra.Command, rawRef, targetProject string, dryRun, single bool) error {
	comment, handle, err := cli.PrepareFollowupComment(cmd)
	if err != nil {
		return err
	}
	ctx, baseURL, pid, ref, err := cli.ResolveIssueRefForWrite(cmd, rawRef, dryRun)
	if err != nil {
		return err
	}
	client, err := cli.HTTPClientFor(ctx, baseURL)
	if err != nil {
		return err
	}
	if dryRun {
		if err := cli.RequireDaemonAPIVersion(ctx, client, baseURL, cli.APIVersionMoveDryRun, "move --dry-run"); err != nil {
			return err
		}
	}

	// Older daemons move only the selected issue and reject the single field.
	// Never silently turn the default subtree move into a single-issue move.
	subtreeSupported := true
	if err := cli.RequireDaemonAPIVersion(ctx, client, baseURL, cli.APIVersionMoveSubtree, "subtree move"); err != nil {
		compatibility, oldDaemon := errors.AsType[*cli.Error](err)
		if !single || !oldDaemon || compatibility.Code != "daemon_api_too_old" {
			return err
		}
		subtreeSupported = false
	}

	target, err := cli.ResolveProjectSelector(
		cli.DaemonAPI{Ctx: ctx, Client: client, BaseURL: baseURL}, targetProject)
	if err != nil {
		return err
	}
	if target.UID == "" {
		return &cli.Error{
			Message:  fmt.Sprintf("project %q has no UID", target.Name),
			Kind:     cli.KindValidation,
			ExitCode: cli.ExitValidation,
		}
	}
	// Showing an issue may refresh federation claims. Previews obtain the
	// source issue from the validation response instead, without that GET.
	sourceProject := ref.ProjectName
	var sourceIssue moveIssueWire
	if !dryRun {
		sourceIssue, err = fetchMoveIssue(ctx, client, baseURL, pid, ref.RefForAPI)
		if err != nil {
			return err
		}
	}
	if !dryRun {
		sourceProject, err = moveSourceProjectName(ctx, client, baseURL, pid, sourceIssue.ProjectID, sourceProject)
		if err != nil {
			return err
		}
	}
	actor, _ := cli.ResolveActor(ctx, cli.Flags.As, nil)
	moveClient, err := cli.LongRunningClientFor(ctx, baseURL)
	if err != nil {
		return err
	}
	apiClient, err := kataclient.NewWithHTTPClient(baseURL, moveClient)
	if err != nil {
		return err
	}
	request := moveRequest(pid, ref.RefForAPI, actor, target.UID, sourceIssue.Revision, dryRun, single && subtreeSupported)
	response, callErr := apiClient.MoveIssueWithResponse(selection.WithTranscriptProject(ctx, target.Name), request)
	if response == nil {
		return cli.ExternalCLITransportError(response, callErr)
	}
	if err := cli.ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
		return err
	}
	bs := response.Body
	var moved moveResponseWire
	if err := json.Unmarshal(bs, &moved); err != nil {
		return err
	}
	if dryRun {
		sourceProject, err = moveSourceProjectName(ctx, client, baseURL, pid, moved.Issue.ProjectID, sourceProject)
		if err != nil {
			return err
		}
		names := map[int64]string{}
		if ref.ProjectName != "" {
			names[pid] = ref.ProjectName
		}
		refs, err := moveIssueRefs(ctx, client, baseURL, names, moved.Issues)
		if err != nil {
			return err
		}
		return printMovePreview(cmd, sourceProject, moved.Issue.ShortID, target.Name, moved.Issues, refs, moved.Warnings)
	}
	if err := cli.PostFollowupComment(ctx, client, baseURL, moved.Issue.ProjectID, moved.Issue.ShortID, actor, comment, handle, bs); err != nil {
		return err
	}
	return printMove(cmd, bs, sourceProject, sourceIssue.ShortID, target.Name)
}

func moveRequest(pid int64, ref, actor, targetUID string, revision int64, dryRun, single bool) *generated.MoveIssueRequestOptions {
	request := &generated.MoveIssueRequestOptions{
		PathParams: &generated.MoveIssuePath{ProjectID: pid, Ref: ref},
		Body:       &generated.MoveIssueBody{Actor: &actor, ToProjectUID: targetUID},
	}
	if dryRun {
		request.Body.DryRun = &dryRun
	} else {
		etag := fmt.Sprintf(`"rev-%d"`, revision)
		request.Header = &generated.MoveIssueHeaders{IfMatch: &etag}
	}
	if single {
		request.Body.Single = &single
	}
	return request
}

func moveSourceProjectName(ctx context.Context, client *http.Client, baseURL string, requestedProjectID, currentProjectID int64, requestedName string) (string, error) {
	if currentProjectID == 0 || currentProjectID == requestedProjectID {
		return requestedName, nil
	}
	project, err := cli.ResolveProjectByID(cli.DaemonAPI{Ctx: ctx, Client: client, BaseURL: baseURL}, currentProjectID, false)
	if err != nil {
		return "", err
	}
	return project.Name, nil
}

// moveIssueRefs qualifies each issue by its current project. Subtrees can
// include children from other projects whose short IDs are ambiguous alone.
func moveIssueRefs(ctx context.Context, client *http.Client, baseURL string, names map[int64]string, issues []moveIssueWire) ([]string, error) {
	refs := make([]string, 0, len(issues))
	for _, issue := range issues {
		name, known := names[issue.ProjectID]
		if !known {
			project, err := cli.ResolveProjectByID(cli.DaemonAPI{Ctx: ctx, Client: client, BaseURL: baseURL}, issue.ProjectID, false)
			if err != nil {
				return nil, err
			}
			name = project.Name
			names[issue.ProjectID] = name
		}
		refs = append(refs, moveQualifiedID(name, issue.ShortID))
	}
	return refs, nil
}

func fetchMoveIssue(ctx context.Context, client *http.Client, baseURL string, projectID int64, ref string) (moveIssueWire, error) {
	_, bs, err := fetchMetaIssue(ctx, client, baseURL, projectID, ref)
	if err != nil {
		return moveIssueWire{}, err
	}
	var out struct {
		Issue moveIssueWire `json:"issue"`
	}
	if err := json.Unmarshal(bs, &out); err != nil {
		return moveIssueWire{}, err
	}
	return out.Issue, nil
}

// fetchIssueByUID looks up an issue by UID in any project.
func fetchIssueByUID(ctx context.Context, client *kataclient.Client, uid string) (moveIssueWire, error) {
	response, callErr := client.ShowIssueByUIDWithResponse(ctx, &generated.ShowIssueByUIDRequestOptions{PathParams: &generated.ShowIssueByUIDPath{UID: uid}})
	if response == nil {
		return moveIssueWire{}, cli.ExternalCLITransportError(response, callErr)
	}
	if err := cli.ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
		return moveIssueWire{}, err
	}
	var out struct {
		Issue moveIssueWire `json:"issue"`
	}
	err := json.Unmarshal(response.Body, &out)
	return out.Issue, err
}

func printMove(cmd *cobra.Command, bs []byte, sourceProject, oldShortID, targetProject string) error {
	mode := cli.CurrentOutputMode()
	if mode == cli.OutputJSON {
		var buf bytes.Buffer
		if err := cli.EmitJSON(&buf, jsontext.Value(bs)); err != nil {
			return err
		}
		_, err := fmt.Fprint(cmd.OutOrStdout(), buf.String())
		return err
	}
	var b moveResponseWire
	if err := json.Unmarshal(bs, &b); err != nil {
		return err
	}
	oldRef := moveQualifiedID(sourceProject, oldShortID)
	newRef := moveQualifiedID(targetProject, b.NewShortID)
	descendants := make([]moveIssueWire, 0, len(b.Issues))
	for _, issue := range b.Issues {
		if issue.UID != b.Issue.UID {
			descendants = append(descendants, issue)
		}
	}
	if mode == cli.OutputAgent {
		if _, err := fmt.Fprintf(cmd.OutOrStdout(), "OK move %s changed=%t dry_run=%t\n",
			cli.AgentValue(oldRef), b.Changed, false); err != nil {
			return err
		}
		if err := cli.WriteAgentKVRow(cmd.OutOrStdout(),
			cli.AgentRowField("from", oldRef),
			cli.AgentRowField("to", newRef),
			cli.AgentRowField("event_id", strconv.FormatInt(b.EventID, 10)),
		); err != nil {
			return err
		}
		for _, issue := range descendants {
			if err := cli.WriteAgentKVRow(cmd.OutOrStdout(), cli.AgentRowField("descendant_uid", issue.UID),
				cli.AgentRowField("to", moveQualifiedID(targetProject, issue.ShortID)), cli.AgentRowField("title", issue.Title).Text()); err != nil {
				return err
			}
		}
		for _, warning := range b.Warnings {
			if err := cli.WriteAgentKVRow(cmd.OutOrStdout(), cli.AgentRowField("warning", warning).Text()); err != nil {
				return err
			}
		}
		return nil
	}
	if !cli.Flags.Quiet {
		if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%s %s to %s\n",
			"moved", textsafe.Line(oldRef), textsafe.Line(newRef)); err != nil {
			return err
		}
		for _, issue := range descendants {
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "  %s %s %s\n", textsafe.Line(moveQualifiedID(targetProject, issue.ShortID)),
				textsafe.Line(issue.UID), textsafe.ProseLine(issue.Title)); err != nil {
				return err
			}
		}
	}
	for _, warning := range b.Warnings {
		if _, err := fmt.Fprintf(cmd.ErrOrStderr(), "warning: %s\n", textsafe.ProseLine(warning)); err != nil {
			return err
		}
	}
	return nil
}

func printMovePreview(cmd *cobra.Command, sourceProject, oldShortID, targetProject string, issues []moveIssueWire, refs, warnings []string) error {
	oldRef := moveQualifiedID(sourceProject, oldShortID)
	mode := cli.CurrentOutputMode()
	if mode == cli.OutputJSON {
		if cli.Flags.Quiet {
			return nil
		}
		var buf bytes.Buffer
		payload := map[string]any{
			"dry_run":         true,
			"changed":         false,
			"from":            oldRef,
			"to_project":      targetProject,
			"target_ref_note": "target short_id is assigned by the daemon during move",
			"issues":          issues,
		}
		if len(warnings) > 0 {
			payload["warnings"] = warnings
		}
		if err := cli.EmitJSON(&buf, payload); err != nil {
			return err
		}
		_, err := fmt.Fprint(cmd.OutOrStdout(), buf.String())
		return err
	}
	if mode == cli.OutputAgent {
		if cli.Flags.Quiet {
			return nil
		}
		if _, err := fmt.Fprintf(cmd.OutOrStdout(), "OK move %s changed=false dry_run=true\n", cli.AgentValue(oldRef)); err != nil {
			return err
		}
		for index, issue := range issues {
			if err := cli.WriteAgentKVRow(cmd.OutOrStdout(), cli.AgentRowField("uid", issue.UID), cli.AgentRowField("ref", refs[index]), cli.AgentRowField("short_id", issue.ShortID), cli.AgentRowField("project_uid", issue.ProjectUID), cli.AgentRowField("title", issue.Title).Text()); err != nil {
				return err
			}
		}
		for _, warning := range warnings {
			if err := cli.WriteAgentKVRow(cmd.OutOrStdout(), cli.AgentRowField("warning", warning).Text()); err != nil {
				return err
			}
		}
		return cli.WriteAgentKVRow(cmd.OutOrStdout(), cli.AgentRowField("from", oldRef), cli.AgentRowField("to_project", targetProject))
	}
	if !cli.Flags.Quiet {
		_, err := fmt.Fprintf(cmd.OutOrStdout(),
			"dry-run: would move %s to project %s; target short_id will be assigned by the daemon\n",
			textsafe.Line(oldRef), textsafe.Line(targetProject))
		if err != nil {
			return err
		}
		for index, issue := range issues {
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "  %s %s\n", textsafe.Line(refs[index]), textsafe.ProseLine(issue.Title)); err != nil {
				return err
			}
		}
	}
	for _, warning := range warnings {
		if _, err := fmt.Fprintf(cmd.ErrOrStderr(), "warning: %s\n", textsafe.ProseLine(warning)); err != nil {
			return err
		}
	}
	return nil
}

func moveQualifiedID(projectName, shortID string) string {
	return projectName + "#" + shortID
}
