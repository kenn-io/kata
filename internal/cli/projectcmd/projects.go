package projectcmd

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/textsafe"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

// shortIDExtensionItem mirrors api.MergeShortIDExtension for decoding the
// merge response. One entry per source-side issue whose short_id was
// auto-extended during the merge to break a target-side collision
// (spec §9.4).
type shortIDExtensionItem struct {
	UID              string `json:"uid"`
	PreMergeShortID  string `json:"pre_merge_short_id"`
	PostMergeShortID string `json:"post_merge_short_id"`
}

// NewProjectsCmd builds the `kata projects` command.
func NewProjectsCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "projects", Short: "list and inspect kata projects"}
	cmd.AddCommand(projectsListCmd(), projectsCreateCmd(), projectsShowCmd(), projectsRenameCmd(),
		projectsMergeCmd(), projectsRemoveCmd(), projectsRestoreCmd(),
		projectsAttachCmd(), projectsDetachCmd(), projectsPurgeCmd(), projectsRewriteAuthorCmd(), projectsAccessCmd(), projectsMetaCmd())
	return cmd
}

func projectsCreateCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "create <name>",
		Short: "create a daemon project without binding a workspace",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := strings.TrimSpace(strings.Join(args, " "))
			if name == "" {
				return &cli.Error{Message: "project name must be non-empty", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
			}

			ctx := cmd.Context()
			actor, _ := cli.ResolveActor(ctx, cli.Flags.As, nil)
			ctx, baseURL, err := cli.EnsureDaemonContext(ctx)
			if err != nil {
				return err
			}
			bs, err := cli.PostProjects(ctx, baseURL, map[string]string{"name": name, "actor": actor})
			if err != nil {
				return err
			}
			if cli.CurrentOutputMode() == cli.OutputJSON {
				var buf bytes.Buffer
				if err := cli.EmitJSON(&buf, jsontext.Value(bs)); err != nil {
					return err
				}
				_, err := fmt.Fprint(cmd.OutOrStdout(), buf.String())
				return err
			}
			var b struct {
				Project cli.ProjectRef `json:"project"`
				Created bool           `json:"created"`
			}
			if err := json.Unmarshal(bs, &b); err != nil {
				return err
			}
			if cli.CurrentOutputMode() == cli.OutputAgent {
				return cli.WriteAgentProjectAction(cmd.OutOrStdout(), "create",
					cli.AgentRowField("id", fmt.Sprint(b.Project.ID)),
					cli.AgentRowField("project", b.Project.Name),
					cli.AgentRowField("created", strconv.FormatBool(b.Created)),
				)
			}
			if b.Created {
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "created project #%d (%s)\n",
					b.Project.ID, textsafe.Line(b.Project.Name))
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "project #%d (%s) already exists\n",
				b.Project.ID, textsafe.Line(b.Project.Name))
			return err
		},
	}
}

func projectsListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "list known projects",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			a, err := cli.DialDaemon(cmd.Context())
			if err != nil {
				return err
			}
			mode := cli.CurrentOutputMode()
			query := &generated.ListProjectsQuery{}
			if mode == cli.OutputAgent {
				query.Include = new("stats")
			}
			apiClient, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
			if err != nil {
				return err
			}
			response, callErr := apiClient.ListProjectsWithResponse(a.Ctx, &generated.ListProjectsRequestOptions{Query: query})
			if err := cli.ExternalCLITransportError(response, callErr); err != nil {
				return err
			}
			if err := cli.ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
				return err
			}
			bs, emitted, err := cli.EmitPassthrough(cmd, response.Body)
			if err != nil || emitted {
				return err
			}
			var b struct {
				Projects []struct {
					ID    int64  `json:"id"`
					Name  string `json:"name"`
					Stats *struct {
						Open   int `json:"open"`
						Closed int `json:"closed"`
					} `json:"stats"`
				} `json:"projects"`
			}
			if err := json.Unmarshal(bs, &b); err != nil {
				return err
			}
			if mode == cli.OutputAgent {
				out := cmd.OutOrStdout()
				if _, err := fmt.Fprintf(out, "OK projects count=%d\n", len(b.Projects)); err != nil {
					return err
				}
				for _, p := range b.Projects {
					open, closed := 0, 0
					if p.Stats != nil {
						open = p.Stats.Open
						closed = p.Stats.Closed
					}
					if err := cli.WriteAgentKVRow(out,
						cli.AgentRowField("project", p.Name),
						cli.AgentRowField("id", fmt.Sprint(p.ID)),
						cli.AgentRowField("open", fmt.Sprint(open)),
						cli.AgentRowField("closed", fmt.Sprint(closed)),
					); err != nil {
						return err
					}
				}
				return nil
			}
			for _, p := range b.Projects {
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%d  %s\n",
					p.ID, textsafe.Line(p.Name)); err != nil {
					return err
				}
			}
			return nil
		},
	}
}

func projectsRenameCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "rename <project> <name>",
		Short: "rename a project",
		Args:  cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := strings.TrimSpace(strings.Join(args[1:], " "))
			if name == "" {
				return &cli.Error{Message: "project name must be non-empty", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
			}

			ctx := cmd.Context()
			actor, _ := cli.ResolveActor(ctx, cli.Flags.As, nil)
			a, err := cli.DialDaemon(ctx)
			if err != nil {
				return err
			}
			project, err := cli.ResolveProjectSelector(a, args[0])
			if err != nil {
				return err
			}
			apiClient, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
			if err != nil {
				return err
			}
			response, callErr := apiClient.RenameProjectWithResponse(a.Ctx, &generated.RenameProjectRequestOptions{PathParams: &generated.RenameProjectPath{ProjectID: project.ID}, Body: &generated.RenameProjectBody{Name: name, Actor: &actor}})
			if err := cli.ExternalCLITransportError(response, callErr); err != nil {
				return err
			}
			if err := cli.ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
				return err
			}
			bs, emitted, err := cli.EmitPassthrough(cmd, response.Body)
			if err != nil || emitted {
				return err
			}
			var b struct {
				Project struct {
					ID   int64  `json:"id"`
					Name string `json:"name"`
				} `json:"project"`
			}
			if err := json.Unmarshal(bs, &b); err != nil {
				return err
			}
			if cli.CurrentOutputMode() == cli.OutputAgent {
				return cli.WriteAgentProjectAction(cmd.OutOrStdout(), "rename",
					cli.AgentRowField("id", fmt.Sprint(b.Project.ID)),
					cli.AgentRowField("project", b.Project.Name),
				)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "renamed project #%d to %s\n",
				b.Project.ID, textsafe.Line(b.Project.Name))
			return err
		},
	}
}

func projectsRewriteAuthorCmd() *cobra.Command {
	var from string
	var to string
	cmd := &cobra.Command{
		Use:   "rewrite-author [project]",
		Short: "rewrite one author identity in a project",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if strings.TrimSpace(from) == "" {
				return &cli.Error{Message: "--from is required", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
			}
			if strings.TrimSpace(to) == "" {
				return &cli.Error{Message: "--to is required", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
			}
			ctx := cmd.Context()
			a, err := cli.DialDaemon(ctx)
			if err != nil {
				return err
			}
			project, err := cli.ResolveProjectArgFlagOrWorkspace(cmd, a, args, true)
			if err != nil {
				return err
			}
			actor, _ := cli.ResolveActor(ctx, cli.Flags.As, nil)
			apiClient, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
			if err != nil {
				return err
			}
			response, callErr := apiClient.RewriteAuthorIdentityWithResponse(a.Ctx, &generated.RewriteAuthorIdentityRequestOptions{PathParams: &generated.RewriteAuthorIdentityPath{ProjectID: project.ID}, Body: &generated.RewriteAuthorIdentityBody{Actor: &actor, From: from, To: to}})
			if err := cli.ExternalCLITransportError(response, callErr); err != nil {
				return err
			}
			if err := cli.ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
				return err
			}
			bs := response.Body
			var result db.RewriteAuthorIdentityResult
			if err := json.Unmarshal(bs, &result); err != nil {
				return err
			}
			switch cli.CurrentOutputMode() {
			case cli.OutputJSON:
				var buf bytes.Buffer
				if err := cli.EmitJSON(&buf, result); err != nil {
					return err
				}
				_, err := fmt.Fprint(cmd.OutOrStdout(), buf.String())
				return err
			case cli.OutputAgent:
				return cli.WriteAgentKVRow(cmd.OutOrStdout(),
					cli.AgentRowField("changed", strconv.FormatBool(result.Changed)),
					cli.AgentRowField("issue_authors", strconv.FormatInt(result.IssueAuthors, 10)),
					cli.AgentRowField("issue_owners", strconv.FormatInt(result.IssueOwners, 10)),
					cli.AgentRowField("comment_authors", strconv.FormatInt(result.CommentAuthors, 10)),
					cli.AgentRowField("link_authors", strconv.FormatInt(result.LinkAuthors, 10)),
					cli.AgentRowField("total", strconv.FormatInt(result.Total(), 10)),
				)
			}
			if cli.Flags.Quiet {
				return nil
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(),
				"author identity rewritten\nissue authors: %d\nissue owners: %d\ncomment authors: %d\nlink authors: %d\ntotal: %d\n",
				result.IssueAuthors, result.IssueOwners, result.CommentAuthors, result.LinkAuthors, result.Total())
			return err
		},
	}
	cmd.Flags().StringVar(&from, "from", "", "author identity to replace")
	cmd.Flags().StringVar(&to, "to", "", "replacement author identity")
	return cmd
}

func projectsMergeCmd() *cobra.Command {
	var targetName string
	cmd := &cobra.Command{
		Use:   "merge <source> <target>",
		Short: "merge one project into a surviving project",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			actor, _ := cli.ResolveActor(ctx, cli.Flags.As, nil)
			a, err := cli.DialDaemon(ctx)
			if err != nil {
				return err
			}
			source, err := cli.ResolveProjectSelector(a, args[0])
			if err != nil {
				return err
			}
			target, err := cli.ResolveProjectSelector(a, args[1])
			if err != nil {
				return err
			}
			if source.ID == target.ID {
				return &cli.Error{
					Message:  "source and target project must be different",
					Kind:     cli.KindValidation,
					ExitCode: cli.ExitValidation,
				}
			}
			body := &generated.MergeProjectBody{SourceProjectID: source.ID, Actor: &actor}
			if strings.TrimSpace(targetName) != "" {
				body.TargetName = new(strings.TrimSpace(targetName))
			}
			apiClient, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
			if err != nil {
				return err
			}
			response, callErr := apiClient.MergeProjectWithResponse(a.Ctx, &generated.MergeProjectRequestOptions{PathParams: &generated.MergeProjectPath{ProjectID: target.ID}, Body: body})
			if err := cli.ExternalCLITransportError(response, callErr); err != nil {
				return err
			}
			if err := cli.ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
				return err
			}
			bs := response.Body
			type mergedProject struct {
				cli.ProjectRef `json:",inline"`
				Metadata       db.JSONBlob `json:"metadata"`
			}
			var b struct {
				Source            mergedProject          `json:"source"`
				Target            mergedProject          `json:"target"`
				IssuesMoved       int64                  `json:"issues_moved"`
				AliasesMoved      int64                  `json:"aliases_moved"`
				EventsMoved       int64                  `json:"events_moved"`
				ShortIDExtensions []shortIDExtensionItem `json:"short_id_extensions,omitempty"`
			}
			if err := json.Unmarshal(bs, &b); err != nil {
				return err
			}
			if err := RepairMergedWorkspaceBinding(source, b.Target.ProjectRef); err != nil {
				return err
			}
			if cli.CurrentOutputMode() == cli.OutputJSON {
				var buf bytes.Buffer
				if err := cli.EmitJSON(&buf, jsontext.Value(bs)); err != nil {
					return err
				}
				_, err := fmt.Fprint(cmd.OutOrStdout(), buf.String())
				return err
			}
			missing, dropped, err := db.MergeProjectMetadata(b.Source.Metadata, b.Target.Metadata)
			if err != nil {
				return fmt.Errorf("projects merged, but compare their metadata: %w", err)
			}
			maps.Copy(dropped, missing) // a daemon that does not copy metadata yet lost these too
			droppedKeys := slices.Sorted(maps.Keys(dropped))
			if cli.CurrentOutputMode() == cli.OutputAgent {
				if err := cli.WriteAgentProjectAction(cmd.OutOrStdout(), "merge",
					cli.AgentRowField("source", fmt.Sprint(b.Source.ID)),
					cli.AgentRowField("target", fmt.Sprint(b.Target.ID)),
					cli.AgentRowField("project", b.Target.Name),
					cli.AgentRowField("issues_moved", fmt.Sprint(b.IssuesMoved)),
					cli.AgentRowField("aliases_moved", fmt.Sprint(b.AliasesMoved)),
					cli.AgentRowField("events_moved", fmt.Sprint(b.EventsMoved)),
				); err != nil {
					return err
				}
				for _, ext := range b.ShortIDExtensions {
					if err := cli.WriteAgentKVRow(cmd.OutOrStdout(),
						cli.AgentRowField("uid", ext.UID),
						cli.AgentRowField("pre_merge_short_id", ext.PreMergeShortID),
						cli.AgentRowField("post_merge_short_id", ext.PostMergeShortID),
					); err != nil {
						return err
					}
				}
				for _, key := range droppedKeys {
					if err := cli.WriteAgentKVRow(cmd.OutOrStdout(),
						cli.AgentRowField("dropped_metadata_key", key),
						cli.AgentRowField("source_value", string(dropped[key])),
					); err != nil {
						return err
					}
				}
				return nil
			}
			if _, err := fmt.Fprintf(cmd.OutOrStdout(),
				"merged project #%d into #%d (%s); moved %s, %s, %s\n",
				b.Source.ID, b.Target.ID, textsafe.Line(b.Target.Name),
				pluralCount(b.IssuesMoved, "issue"),
				pluralCount(b.AliasesMoved, "alias"),
				pluralCount(b.EventsMoved, "event"),
			); err != nil {
				return err
			}
			for _, ext := range b.ShortIDExtensions {
				if _, err := fmt.Fprintf(cmd.OutOrStdout(),
					"extended %s#%s from %s to %s\n",
					textsafe.Line(b.Target.Name), ext.PostMergeShortID,
					ext.PreMergeShortID, ext.PostMergeShortID); err != nil {
					return err
				}
			}
			for _, key := range droppedKeys {
				if _, err := fmt.Fprintf(cmd.OutOrStdout(),
					"dropped metadata from %s: %s = %s\n",
					textsafe.Line(b.Source.Name), textsafe.Line(key),
					textsafe.Line(string(dropped[key]))); err != nil {
					return err
				}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&targetName, "rename-target", "", "rename the surviving target project after merge")
	return cmd
}

// RepairMergedWorkspaceBinding points the workspace at the project that its
// own project was merged into.
func RepairMergedWorkspaceBinding(source, target cli.ProjectRef) error {
	start, err := cli.ResolveStartPath(cli.Flags.Workspace)
	if err != nil {
		return err
	}
	disc, err := config.DiscoverPaths(start)
	if err != nil {
		return err
	}
	if disc.WorkspaceRoot == "" {
		return nil
	}
	cfg, err := config.ReadProjectConfig(disc.WorkspaceRoot)
	if err != nil {
		if errors.Is(err, config.ErrProjectConfigMissing) {
			return nil
		}
		return err
	}
	if !projectConfigReferencesSource(cfg.Project.Name, source) {
		return nil
	}
	if err := config.RepairProjectConfig(disc.WorkspaceRoot, target.Name); err != nil {
		return fmt.Errorf("repair .kata.toml after project merge: %w", err)
	}
	return nil
}

func projectConfigReferencesSource(name string, source cli.ProjectRef) bool {
	if name == source.Name {
		return true
	}
	for _, alias := range source.Aliases {
		if name == alias.AliasIdentity {
			return true
		}
	}
	return false
}

func projectsShowCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "show <project>",
		Short: "show project details",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			a, err := cli.DialDaemon(cmd.Context())
			if err != nil {
				return err
			}
			project, err := cli.ResolveProjectSelectorOrID(a, args[0])
			if err != nil {
				return err
			}
			apiClient, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
			if err != nil {
				return err
			}
			response, callErr := apiClient.ShowProjectWithResponse(a.Ctx, &generated.ShowProjectRequestOptions{PathParams: &generated.ShowProjectPath{ProjectID: project.ID}})
			if err := cli.ExternalCLITransportError(response, callErr); err != nil {
				return err
			}
			if err := cli.ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
				return err
			}
			bs, emitted, err := cli.EmitPassthrough(cmd, response.Body)
			if err != nil || emitted {
				return err
			}
			var b struct {
				Project struct {
					ID   int64  `json:"id"`
					Name string `json:"name"`
				} `json:"project"`
			}
			if err := json.Unmarshal(bs, &b); err != nil {
				return err
			}
			if cli.CurrentOutputMode() == cli.OutputAgent {
				out := cmd.OutOrStdout()
				if _, err := fmt.Fprintln(out, "OK projects count=1"); err != nil {
					return err
				}
				return cli.WriteAgentKVRow(out,
					cli.AgentRowField("project", b.Project.Name),
					cli.AgentRowField("id", fmt.Sprint(b.Project.ID)),
				)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "#%d %s\n",
				b.Project.ID, textsafe.Line(b.Project.Name))
			return err
		},
	}
}

// LoadProjectRefs lists the active projects.
func LoadProjectRefs(a cli.DaemonAPI) ([]cli.ProjectRef, error) {
	return cli.LoadProjectRefsWithArchived(a, false)
}

func pluralCount(n int64, noun string) string {
	if n == 1 {
		return fmt.Sprintf("%d %s", n, noun)
	}
	if strings.HasSuffix(noun, "s") {
		return fmt.Sprintf("%d %ses", n, noun)
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

// projectsRemoveCmd archives a project: DELETE /api/v1/projects/{id}. The
// row stays so events keep a valid FK target, but list/resolve hide it and
// re-init against the same name returns project_archived. --force
// overrides the open-issue refusal.
func projectsRemoveCmd() *cobra.Command {
	var force bool
	cmd := &cobra.Command{
		Use:   "remove <project>",
		Short: "archive a project (hides it from kata; events stay for audit)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			a, err := cli.DialDaemon(ctx)
			if err != nil {
				return err
			}
			project, err := cli.ResolveProjectSelector(a, args[0])
			if err != nil {
				return err
			}
			actor, _ := cli.ResolveActor(ctx, cli.Flags.As, nil)
			apiClient, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
			if err != nil {
				return err
			}
			response, callErr := apiClient.RemoveProjectWithResponse(a.Ctx, &generated.RemoveProjectRequestOptions{PathParams: &generated.RemoveProjectPath{ProjectID: project.ID}, Query: &generated.RemoveProjectQuery{Actor: actor, Force: &force}})
			if err := cli.ExternalCLITransportError(response, callErr); err != nil {
				return err
			}
			if err := cli.ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
				return err
			}
			_, emitted, err := cli.EmitPassthrough(cmd, response.Body)
			if err != nil || emitted {
				return err
			}
			if cli.CurrentOutputMode() == cli.OutputAgent {
				return cli.WriteAgentProjectAction(cmd.OutOrStdout(), "remove",
					cli.AgentRowField("id", fmt.Sprint(project.ID)),
					cli.AgentRowField("project", project.Name),
				)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(),
				"archived project #%d (%s); events preserved, aliases dropped\n",
				project.ID, textsafe.Line(project.Name))
			return err
		},
	}
	cmd.Flags().BoolVar(&force, "force", false, "archive even when open issues remain")
	return cmd
}

func projectsRestoreCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "restore <project>",
		Short: "restore an archived project",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			a, err := cli.DialDaemon(ctx)
			if err != nil {
				return err
			}
			project, err := cli.ResolveProjectSelectorIncludingArchived(a, args[0])
			if err != nil {
				return err
			}
			actor, _ := cli.ResolveActor(ctx, cli.Flags.As, nil)
			apiClient, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
			if err != nil {
				return err
			}
			response, callErr := apiClient.RestoreProjectWithResponse(a.Ctx, &generated.RestoreProjectRequestOptions{PathParams: &generated.RestoreProjectPath{ProjectID: project.ID}, Query: &generated.RestoreProjectQuery{Actor: actor}})
			if err := cli.ExternalCLITransportError(response, callErr); err != nil {
				return err
			}
			if err := cli.ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
				return err
			}
			bs, emitted, err := cli.EmitPassthrough(cmd, response.Body)
			if err != nil || emitted {
				return err
			}
			var b struct {
				Project struct {
					ID   int64  `json:"id"`
					Name string `json:"name"`
				} `json:"project"`
				Changed bool `json:"changed"`
			}
			if err := json.Unmarshal(bs, &b); err != nil {
				return err
			}
			if cli.CurrentOutputMode() == cli.OutputAgent {
				return cli.WriteAgentProjectAction(cmd.OutOrStdout(), "restore",
					cli.AgentRowField("id", fmt.Sprint(b.Project.ID)),
					cli.AgentRowField("project", b.Project.Name),
					cli.AgentRowField("changed", strconv.FormatBool(b.Changed)),
				)
			}
			if !b.Changed {
				_, err = fmt.Fprintf(cmd.OutOrStdout(),
					"project #%d (%s) is already active\n",
					b.Project.ID, textsafe.Line(b.Project.Name))
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(),
				"restored project #%d (%s); run 'kata init' in the workspace to reattach an alias\n",
				b.Project.ID, textsafe.Line(b.Project.Name))
			return err
		},
	}
}

// projectsAttachCmd attaches the alias of the current workspace to an
// existing project: POST /api/v1/projects/{id}/aliases. It writes no file.
func projectsAttachCmd() *cobra.Command {
	var reassign bool
	cmd := &cobra.Command{
		Use:   "attach <project>",
		Short: "attach this workspace's alias to an existing project",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			start, err := cli.ResolveStartPath(cli.Flags.Workspace)
			if err != nil {
				return err
			}
			disc, err := config.DiscoverPaths(start)
			if err != nil {
				return &cli.Error{Message: err.Error(), Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
			}
			alias, err := cli.ComputeAliasInfo(ctx, disc, start)
			if err != nil {
				return &cli.Error{Message: err.Error(), Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
			}
			a, err := cli.DialDaemon(ctx)
			if err != nil {
				return err
			}
			selector := strings.TrimSpace(args[0])
			_, notNumber := strconv.ParseInt(strings.TrimPrefix(selector, "id:"), 10, 64)
			// A bare name is matched exactly, never as a suffix: attaching to a
			// project the caller did not name would bind the workspace to it.
			if notNumber != nil && !strings.HasPrefix(selector, "name:") {
				selector = "name:" + selector
			}
			projects, err := cli.LoadProjectRefsWithArchived(a, notNumber == nil)
			if err != nil {
				return err
			}
			project, err := cli.ResolveActiveProjectFromRefs(selector, projects)
			var cliErr *cli.Error
			if errors.As(err, &cliErr) && cliErr.Kind == cli.KindNotFound {
				return &cli.Error{
					Message:  fmt.Sprintf("project %q not found", args[0]),
					Kind:     cli.KindNotFound,
					ExitCode: cli.ExitNotFound,
				}
			}
			if err != nil {
				return err
			}
			holder, held, err := cli.UniqueProjectMatch(alias.Identity, projects, projectAliasExact)
			if err != nil {
				return err
			}
			if !held || holder.ID != project.ID {
				if err := refuseOtherWorkspaceBinding(cmd, disc, project.Name, holder.Name); err != nil {
					return err
				}
			}
			actor, _ := cli.ResolveActor(ctx, cli.Flags.As, nil)
			apiClient, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
			if err != nil {
				return err
			}
			response, callErr := apiClient.AttachProjectAliasWithResponse(a.Ctx, &generated.AttachProjectAliasRequestOptions{
				PathParams: &generated.AttachProjectAliasPath{ProjectID: project.ID},
				Body:       &generated.AttachProjectAliasBody{Identity: alias.Identity, Kind: alias.Kind, Reassign: &reassign, Actor: &actor},
			})
			if err := cli.ExternalCLITransportError(response, callErr); err != nil {
				return err
			}
			if err := cli.ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
				// A daemon without this route answers 404 without an API error code.
				if missing, ok := errors.AsType[*cli.Error](err); ok && missing.HTTPStatus == http.StatusNotFound && missing.Code == "" {
					return &cli.Error{
						Message:  "this daemon does not support projects attach",
						Hint:     "upgrade the daemon and retry",
						Kind:     cli.KindValidation,
						Code:     "daemon_api_too_old",
						ExitCode: cli.ExitValidation,
					}
				}
				return err
			}
			bs, emitted, err := cli.EmitPassthrough(cmd, response.Body)
			if err != nil || emitted {
				return err
			}
			var b struct {
				Changed bool `json:"changed"`
			}
			if err := json.Unmarshal(bs, &b); err != nil {
				return err
			}
			if cli.CurrentOutputMode() == cli.OutputAgent {
				return cli.WriteAgentProjectAction(cmd.OutOrStdout(), "attach",
					cli.AgentRowField("project", project.Name),
					cli.AgentRowField("alias", alias.Identity),
					cli.AgentRowField("changed", strconv.FormatBool(b.Changed)),
				)
			}
			format := "attached alias %q to project #%d (%s)\n"
			if !b.Changed {
				format = "alias %q is already attached to project #%d (%s)\n"
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), format, alias.Identity, project.ID, textsafe.Line(project.Name))
			return err
		},
	}
	cmd.Flags().BoolVar(&reassign, "reassign", false, "move the alias from another project")
	return cmd
}

// refuseOtherWorkspaceBinding stops an attach when .kata.toml names another
// project: the alias would win during resolve, and the next command would
// rewrite the file. holder is the other project that holds the alias, if any:
// the printed command then has to move it too.
func refuseOtherWorkspaceBinding(cmd *cobra.Command, disc config.DiscoveredPaths, name, holder string) error {
	if disc.WorkspaceRoot == "" {
		return nil
	}
	bound, err := config.ReadProjectConfig(disc.WorkspaceRoot)
	if errors.Is(err, config.ErrProjectConfigMissing) {
		return nil
	}
	if err != nil {
		return &cli.Error{Message: err.Error(), Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
	}
	if bound.Project.Name == name {
		return nil
	}
	set := []string{"--replace"}
	message := fmt.Sprintf(".kata.toml binds this workspace to project %q, not %q", bound.Project.Name, name)
	if holder != "" {
		set = append(set, "--reassign")
		if holder != bound.Project.Name {
			message += fmt.Sprintf(", and its alias belongs to project %q", holder)
		}
	}
	// Both flags are global: setting them here names the target once and the
	// folder that holds the binding, whatever the caller passed.
	if err := errors.Join(cmd.Flags().Set("project", name), cmd.Flags().Set("workspace", disc.WorkspaceRoot)); err != nil {
		return err
	}
	commands, err := cli.RetryCommandArgs(cmd, "init", set, nil, nil)
	if err != nil {
		return err
	}
	next := commands.POSIX
	if runtime.GOOS == "windows" {
		next = commands.PowerShell
	}
	return &cli.Error{Message: message, Hint: "run: " + next, Kind: cli.KindConflict, Code: "project_binding_conflict", ExitCode: cli.ExitConflict}
}

// projectAliasExact reports whether the project holds exactly this alias.
func projectAliasExact(project cli.ProjectRef, identity string) bool {
	return slices.ContainsFunc(project.Aliases, func(alias cli.ProjectAliasRef) bool {
		return alias.AliasIdentity == identity
	})
}

// projectsDetachCmd drops a single alias from a project: DELETE
// /api/v1/projects/{id}/aliases/{alias_id}. The selector is the alias_identity
// (e.g. github.com/foo/bar or local:///abs/path). --force overrides the
// last-alias refusal.
func projectsDetachCmd() *cobra.Command {
	var force bool
	cmd := &cobra.Command{
		Use:   "detach <alias-identity>",
		Short: "remove a single project alias",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			a, err := cli.DialDaemon(ctx)
			if err != nil {
				return err
			}
			selector := strings.TrimSpace(args[0])
			projects, err := LoadProjectRefs(a)
			if err != nil {
				return err
			}
			projectID, aliasID, ok := findAliasBySelector(projects, selector)
			if !ok {
				return &cli.Error{
					Message:  fmt.Sprintf("alias %q did not match any project_aliases row", selector),
					Kind:     cli.KindNotFound,
					ExitCode: cli.ExitNotFound,
				}
			}
			actor, _ := cli.ResolveActor(ctx, cli.Flags.As, nil)
			apiClient, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
			if err != nil {
				return err
			}
			response, callErr := apiClient.DetachProjectAliasWithResponse(a.Ctx, &generated.DetachProjectAliasRequestOptions{PathParams: &generated.DetachProjectAliasPath{ProjectID: projectID, AliasID: aliasID}, Query: &generated.DetachProjectAliasQuery{Actor: actor, Force: &force}})
			if err := cli.ExternalCLITransportError(response, callErr); err != nil {
				return err
			}
			if err := cli.ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
				return err
			}
			_, emitted, err := cli.EmitPassthrough(cmd, response.Body)
			if err != nil || emitted {
				return err
			}
			if cli.CurrentOutputMode() == cli.OutputAgent {
				return cli.WriteAgentProjectAction(cmd.OutOrStdout(), "detach",
					cli.AgentRowField("project_id", fmt.Sprint(projectID)),
					cli.AgentRowField("alias_id", fmt.Sprint(aliasID)),
					cli.AgentRowField("alias", selector),
				)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(),
				"detached alias %q from project #%d\n", selector, projectID)
			return err
		},
	}
	cmd.Flags().BoolVar(&force, "force", false, "drop the alias even when it's the only one for its project")
	return cmd
}

// findAliasBySelector matches an alias_identity exactly across every
// project's pre-loaded aliases. Returns the project_id and alias_id when one
// match exists.
func findAliasBySelector(projects []cli.ProjectRef, selector string) (int64, int64, bool) {
	for _, project := range projects {
		for _, alias := range project.Aliases {
			if alias.AliasIdentity == selector {
				return project.ID, alias.ID, true
			}
		}
	}
	return 0, 0, false
}
