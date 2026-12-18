package main

import (
	"encoding/json/v2"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/kata/internal/gitlabsync"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

func newGitLabSyncCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "gitlab", Short: "sync project issues with GitLab"}
	cmd.AddCommand(newGitLabSyncEnableCmd(), newIssueSyncDisableCmd("gitlab"), newIssueSyncStatusCmd("gitlab"), newIssueSyncOnceCmd("gitlab"))
	return cmd
}

func newGitLabSyncEnableCmd() *cobra.Command {
	var source issueSyncSource
	var repo, host, interval, since, statusSync string
	var titlePrefix bool
	cmd := &cobra.Command{
		Use:   "enable",
		Short: "enable GitLab sync for this project",
		Long: `Bind the Kata project (bound or --project) to one GitLab project (--repo
group/subgroup/project; --host for self-managed GitLab) and start
daemon-side polling. The daemon resolves the path to GitLab's numeric
project ID, which stays fixed across renames and transfers. An omitted
--repo keeps the saved binding; at first enable it is inferred from the
project's single GitLab git alias. Re-enable keeps every other option you omit. --since limits
the import to issues updated after a date; --since= clears it.
--status-sync two-way also sends close and reopen back to GitLab.`,
		Example: `  kata sync gitlab enable --repo example-group/example-project --agent
  kata sync gitlab enable --host gitlab.example --repo example-group/sub-group/example-project --agent
  kata sync gitlab enable --since 2026-09-01 --status-sync two-way --agent`,
		Args: cobra.NoArgs,
	}
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		invalid := func(message string) error {
			return &cliError{Message: message, Kind: kindValidation, ExitCode: ExitValidation}
		}
		body := &generated.EnableIssueSyncBody{Config: map[string]any{}}
		if cmd.Flags().Changed("status-sync") {
			mode, err := issueStatusSyncMode(statusSync)
			if err != nil {
				return err
			}
			body.StatusSync = mode
		}
		if cmd.Flags().Changed("since") {
			cutoff, err := gitlabsync.ParseSince(since)
			if err != nil {
				return invalid(err.Error())
			}
			body.Config["since"] = ""
			if cutoff != nil {
				body.Config["since"] = cutoff.Format(time.RFC3339)
			}
		}
		if cmd.Flags().Changed("title-prefix") {
			body.Config["title_prefix"] = titlePrefix
		}
		if cmd.Flags().Changed("interval") {
			value, err := issueSyncIntervalFlag("gitlab", interval)
			if err != nil {
				return err
			}
			body.Interval = &value
		}
		host = strings.ToLower(strings.TrimSpace(host))
		if strings.TrimSpace(repo) != "" {
			path, err := gitlabsync.NormalizeProjectPath(repo)
			if err != nil {
				return invalid("--repo must be a GitLab namespace/project path: " + err.Error())
			}
			body.Config["project_path"] = path
		}
		a, projectID, err := githubSyncProjectAPI(cmd, true)
		if err != nil {
			return err
		}
		if err := source.check(cmd, a); err != nil {
			return err
		}
		if body.StatusSync != nil {
			if err := requireIssueStatusSync(a); err != nil {
				return err
			}
		}
		// Re-enable keeps the saved project and its numeric identity. Git
		// aliases can be stale after a GitLab rename, so infer only at first
		// enable.
		if _, ok := body.Config["project_path"]; !ok && source.addSource {
			return invalid("--add-source requires --repo")
		} else if !ok && source.key == "" {
			saved, err := hasSavedGitLabBinding(a, projectID)
			if err != nil {
				return err
			}
			binding, found := gitlabsync.Binding{}, false
			if !saved {
				if binding, found, err = inferGitLabSyncBinding(a, projectID, host); err != nil {
					return err
				}
			}
			if found {
				body.Config["project_path"] = binding.ProjectPath
				host = binding.Host
			}
		}
		if host != "" {
			body.Config["host"] = host
		}
		a.client, err = longRunningClientForResolved(cmd.Context(), a.resolved)
		if err != nil {
			return err
		}
		client, err := kataclient.NewWithHTTPClient(a.baseURL, a.client)
		if err != nil {
			return err
		}
		response, callErr := client.EnableIssueSyncWithResponse(a.ctx, &generated.EnableIssueSyncRequestOptions{PathParams: &generated.EnableIssueSyncPath{ProjectID: projectID, Provider: "gitlab"}, Query: source.enableQuery(), Body: body})
		if err := externalCLITransportError(response, callErr); err != nil {
			return err
		}
		if err := externalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
			return err
		}
		return issueSyncPrintBinding(cmd.OutOrStdout(), response.Body, "gitlab", "enabled")
	}
	source.register(cmd, true)
	cmd.Flags().StringVar(&repo, "repo", "", "GitLab project path, such as group/subgroup/project")
	cmd.Flags().StringVar(&host, "host", "", "GitLab host (default: gitlab.com; self-managed hosts must be in KATA_GITLAB_SYNC_ALLOWED_HOSTS on the daemon)")
	cmd.Flags().StringVar(&interval, "interval", "", "poll duration or seconds (initial default: 5m; re-enable preserves saved interval)")
	cmd.Flags().StringVar(&since, "since", "", "only import issues updated after YYYY-MM-DD (UTC) or RFC3339 with whole seconds; omit to keep the cutoff, use --since= to clear it")
	cmd.Flags().StringVar(&statusSync, "status-sync", "", "status direction: one-way or two-way (omitted preserves saved mode; new bindings default to one-way)")
	cmd.Flags().BoolVar(&titlePrefix, "title-prefix", true, "prefix titles with [GitLab #N]; false keeps source titles and adds the gitlab label (omitted preserves saved choice)")
	return cmd
}

// hasSavedGitLabBinding reports whether the project already has a GitLab
// binding, enabled or not.
func hasSavedGitLabBinding(a daemonAPI, projectID int64) (bool, error) {
	client, err := kataclient.NewWithHTTPClient(a.baseURL, a.client)
	if err != nil {
		return false, err
	}
	response, callErr := client.GetIssueSyncStatusWithResponse(a.ctx, &generated.GetIssueSyncStatusRequestOptions{PathParams: &generated.GetIssueSyncStatusPath{ProjectID: projectID, Provider: "gitlab"}})
	if response == nil {
		return false, externalCLITransportError(response, callErr)
	}
	if err := externalCLITransportError(response, callErr); err != nil {
		return false, err
	}
	if err := externalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
		return false, err
	}
	var out struct {
		Binding *struct {
			Provider string `json:"provider"`
		} `json:"binding"`
	}
	if err := json.Unmarshal(response.Body, &out); err != nil {
		return false, err
	}
	return out.Binding != nil && out.Binding.Provider == "gitlab", nil
}

// inferGitLabSyncBinding picks the single GitLab git alias. Finding none is
// not an error: the daemon then keeps the saved project or asks for --repo.
func inferGitLabSyncBinding(a daemonAPI, projectID int64, requestedHost string) (gitlabsync.Binding, bool, error) {
	aliases, err := projectGitAliases(a, projectID)
	if err != nil {
		return gitlabsync.Binding{}, false, err
	}
	var matches []gitlabsync.Binding
	for _, alias := range aliases {
		if alias.AliasKind != "git" {
			continue
		}
		binding, err := gitlabsync.ParseRemote(alias.AliasIdentity)
		if err != nil || (requestedHost != "" && binding.Host != requestedHost) {
			continue
		}
		duplicate := false
		for _, m := range matches {
			duplicate = duplicate || m == binding
		}
		if !duplicate {
			matches = append(matches, binding)
		}
	}
	switch len(matches) {
	case 0:
		return gitlabsync.Binding{}, false, nil
	case 1:
		return matches[0], true, nil
	default:
		return gitlabsync.Binding{}, false, &cliError{Message: "ambiguous GitLab project aliases; pass --repo group/project", Kind: kindValidation, ExitCode: ExitValidation}
	}
}
