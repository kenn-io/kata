package main

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/kata/internal/githubsync"
	"go.kenn.io/kata/internal/textsafe"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

type githubSyncOptions struct {
	statusSync  string
	repo        string
	host        string
	interval    string
	titlePrefix bool
	since       string
}

type githubSyncBindingBody struct {
	Binding *githubSyncBindingOut `json:"binding"`
	Status  githubSyncStatusOut   `json:"status"`
}

type githubSyncOnceBody struct {
	StatusUpdated int                   `json:"status_updated"`
	Binding       *githubSyncBindingOut `json:"binding"`
	Status        githubSyncStatusOut   `json:"status"`
	Import        struct {
		Created   int `json:"created"`
		Updated   int `json:"updated"`
		Unchanged int `json:"unchanged"`
		Comments  int `json:"comments"`
		Links     int `json:"links"`
	} `json:"import"`
}

type githubSyncBindingOut struct {
	ID              int64          `json:"id"`
	ProjectID       int64          `json:"project_id"`
	Provider        string         `json:"provider"`
	SourceKey       string         `json:"source_key"`
	RemoteID        string         `json:"remote_id"`
	DisplayName     string         `json:"display_name"`
	Config          map[string]any `json:"config"`
	Enabled         bool           `json:"enabled"`
	IntervalSeconds int            `json:"interval_seconds"`
}

type githubSyncStatusOut struct {
	PendingPublication *generated.PendingIssuePublicationOut `json:"pending_publication,omitempty"`
	StatusSync         string                                `json:"status_sync"`
	PendingCount       int                                   `json:"pending_count"`
	Progress           *githubSyncProgressOut                `json:"progress,omitempty"`
	SyncStartedAt      *time.Time                            `json:"sync_started_at,omitempty"`
	LastAttemptAt      *time.Time                            `json:"last_attempt_at,omitempty"`
	LastSuccessAt      *time.Time                            `json:"last_success_at,omitempty"`
	LastErrorAt        *time.Time                            `json:"last_error_at,omitempty"`
	BindingID          int64                                 `json:"binding_id"`
	ProjectID          int64                                 `json:"project_id"`
	Provider           string                                `json:"provider"`
	Enabled            bool                                  `json:"enabled"`
	State              string                                `json:"state"`
	LastError          string                                `json:"last_error"`
	LastCreated        int                                   `json:"last_created"`
	LastUpdated        int                                   `json:"last_updated"`
	LastUnchanged      int                                   `json:"last_unchanged"`
	LastComments       int                                   `json:"last_comments"`
}

func newSyncCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "sync",
		Short: "sync external systems",
	}
	cmd.AddCommand(newGitHubSyncCmd(), newNotionSyncCmd(), newPlaneSyncCmd(), newLinearSyncCmd(), newTwentySyncCmd(), newTodoistSyncCmd(), newTickTickSyncCmd(), newGitLabSyncCmd())
	return cmd
}

func newGitHubSyncCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "github",
		Short: "sync project issues with GitHub",
	}
	cmd.AddCommand(
		newGitHubSyncEnableCmd(),
		newIssueSyncDisableCmd("github"),
		newIssueSyncStatusCmd("github"),
		newIssueSyncOnceCmd("github"), newIssuePublishCmd("github"), newIssueSyncLinkCmd("github"), newIssueSyncUnlinkCmd("github"),
	)
	return cmd
}

func newGitHubSyncEnableCmd() *cobra.Command {
	var source issueSyncSource
	var opts githubSyncOptions
	cmd := &cobra.Command{
		Use:   "enable",
		Short: "enable GitHub sync for this project",
		Long: `Bind the Kata project (bound or --project) to one GitHub repository (--repo
owner/repo; --host for GitHub Enterprise) and start daemon-side polling.
--since limits the import to issues updated after a date; omit it to keep
the saved cutoff, or pass --since= to clear it. Re-enable also keeps an
omitted --status-sync and --title-prefix, but an omitted --interval resets to
5m. An omitted --repo is inferred from the project's GitHub git alias,
or keeps the selected source when --source-key is supplied.
--status-sync two-way also sends close and reopen back to GitHub.`,
		Example: `  kata sync github enable --repo example-org/example-repo --agent
  kata sync github enable --since 2026-09-01 --status-sync two-way --agent`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var mode *generated.EnableIssueSyncRequestBodyStatusSync
			if cmd.Flags().Changed("status-sync") {
				var err error
				mode, err = issueStatusSyncMode(opts.statusSync)
				if err != nil {
					return err
				}
			}
			cutoff, err := githubsync.ParseSince(opts.since)
			if err != nil {
				return &cliError{Message: err.Error(), Kind: kindValidation, ExitCode: ExitValidation}
			}
			a, projectID, err := githubSyncProjectAPI(cmd, true)
			if err != nil {
				return err
			}
			if err := source.check(cmd, a); err != nil {
				return err
			}
			if mode != nil {
				if err := requireIssueStatusSync(a); err != nil {
					return err
				}
			}
			if source.addSource && strings.TrimSpace(opts.repo) == "" {
				return &cliError{Message: "--add-source requires --repo", Kind: kindValidation, ExitCode: ExitValidation}
			}
			body := &generated.EnableIssueSyncBody{StatusSync: mode, Config: map[string]any{}}
			if source.key != "" && strings.TrimSpace(opts.repo) == "" {
				if strings.TrimSpace(opts.host) != "" {
					body.Config["host"] = opts.host
				}
			} else {
				binding, err := githubSyncResolveBinding(a, projectID, opts)
				if err != nil {
					return err
				}
				body.Config["host"], body.Config["owner"], body.Config["repo"] = binding.Host, binding.Owner, binding.Repo
			}
			if cmd.Flags().Changed("title-prefix") {
				body.Config["title_prefix"] = opts.titlePrefix
			}
			if cutoff != nil {
				body.Config["since"] = cutoff.Format(time.RFC3339)
			} else if cmd.Flags().Changed("since") {
				body.Config["since"] = ""
			}
			if strings.TrimSpace(opts.interval) != "" {
				body.Interval = new(strings.TrimSpace(opts.interval))
			}
			apiClient, err := kataclient.NewWithHTTPClient(a.baseURL, a.client)
			if err != nil {
				return err
			}
			response, callErr := apiClient.EnableIssueSyncWithResponse(a.ctx, &generated.EnableIssueSyncRequestOptions{PathParams: &generated.EnableIssueSyncPath{ProjectID: projectID, Provider: "github"}, Query: source.enableQuery(), Body: body})
			if err := externalCLITransportError(response, callErr); err != nil {
				return err
			}
			if err := externalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
				return err
			}
			bs := response.Body
			return githubSyncPrintBindingBody(cmd.OutOrStdout(), bs, "enabled")
		},
	}
	cmd.Flags().StringVar(&opts.statusSync, "status-sync", "", "status direction: one-way or two-way (omitted preserves saved mode; new bindings default to one-way)")
	cmd.Flags().StringVar(&opts.repo, "repo", "", "GitHub repository as owner/repo")
	cmd.Flags().StringVar(&opts.host, "host", "", "GitHub host (default: github.com)")
	cmd.Flags().StringVar(&opts.interval, "interval", "", "sync interval duration, such as 5m")
	cmd.Flags().StringVar(&opts.since, "since", "", "only import issues updated after YYYY-MM-DD (UTC) or RFC3339 with whole seconds; omit to keep the cutoff, use --since= to clear it")
	cmd.Flags().BoolVar(&opts.titlePrefix, "title-prefix", true, "prefix titles with [GitHub #N]; false keeps source titles and adds the github label (omitted preserves saved choice)")
	source.register(cmd, true)
	source.registerImportMode(cmd)
	return cmd
}

// githubSyncProjectAPI is the connected daemon plus the workspace's project
// ID — the pairing githubSyncProjectClient used to return as a four-value
// tuple.
func githubSyncProjectAPI(cmd *cobra.Command, write bool) (daemonAPI, int64, error) {
	a, err := dialDaemon(cmd.Context())
	if err != nil {
		return daemonAPI{}, 0, err
	}
	start, err := resolveStartPath(flags.Workspace)
	if err != nil {
		return daemonAPI{}, 0, err
	}
	project, err := offerInit(cmd, a, start, write, func() (projectRef, error) {
		id, _, err := resolveProjectIDAndNameWithClient(a, start)
		return projectRef{ID: id}, err
	})
	if err != nil {
		return daemonAPI{}, 0, err
	}
	return a, project.ID, nil
}

func githubSyncResolveBinding(
	a daemonAPI,
	projectID int64,
	opts githubSyncOptions,
) (githubsync.Binding, error) {
	if strings.TrimSpace(opts.repo) != "" {
		owner, repo, err := parseGitHubSyncRepo(opts.repo)
		if err != nil {
			return githubsync.Binding{}, err
		}
		host := strings.ToLower(strings.TrimSpace(opts.host))
		if host == "" {
			host = "github.com"
		}
		return githubsync.Binding{Host: host, Owner: owner, Repo: repo}, nil
	}
	return inferIssueSyncBinding(a, projectID, opts.host)
}

func parseGitHubSyncRepo(repo string) (string, string, error) {
	parts := strings.Split(strings.TrimSpace(repo), "/")
	if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[1]) == "" {
		return "", "", &cliError{
			Message:  "--repo must be owner/repo",
			Kind:     kindValidation,
			ExitCode: ExitValidation,
		}
	}
	return strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1]), nil
}

func inferIssueSyncBinding(a daemonAPI, projectID int64, requestedHost string) (githubsync.Binding, error) {
	requestedHost = strings.ToLower(strings.TrimSpace(requestedHost))
	aliases, err := projectGitAliases(a, projectID)
	if err != nil {
		return githubsync.Binding{}, err
	}
	matches := make([]githubsync.Binding, 0, 1)
	seen := map[string]bool{}
	for _, alias := range aliases {
		if alias.AliasKind != "git" {
			continue
		}
		binding, err := githubsync.ParseGitHubRemote(alias.AliasIdentity)
		if err != nil {
			continue
		}
		if requestedHost != "" && binding.Host != requestedHost {
			continue
		}
		key := binding.Host + "/" + binding.Owner + "/" + binding.Repo
		if seen[key] {
			continue
		}
		seen[key] = true
		matches = append(matches, binding)
	}
	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		return githubsync.Binding{}, &cliError{
			Message:  "could not infer GitHub repository; pass --repo owner/repo",
			Kind:     kindValidation,
			ExitCode: ExitValidation,
		}
	default:
		return githubsync.Binding{}, &cliError{
			Message:  "ambiguous GitHub repository aliases; pass --repo owner/repo",
			Kind:     kindValidation,
			ExitCode: ExitValidation,
		}
	}
}

// projectGitAliases reads the project's aliases so a sync provider can infer
// its remote from the workspace's git identity.
func projectGitAliases(a daemonAPI, projectID int64) ([]projectAliasRef, error) {
	apiClient, err := kataclient.NewWithHTTPClient(a.baseURL, a.client)
	if err != nil {
		return nil, err
	}
	response, callErr := apiClient.ShowProjectWithResponse(a.ctx, &generated.ShowProjectRequestOptions{PathParams: &generated.ShowProjectPath{ProjectID: projectID}})
	if response == nil {
		return nil, externalCLITransportError(response, callErr)
	}
	if err := externalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
		return nil, err
	}
	var out struct {
		Aliases []projectAliasRef `json:"aliases"`
	}
	if err := json.Unmarshal(response.Body, &out); err != nil {
		return nil, err
	}
	return out.Aliases, nil
}

func githubSyncPrintBindingBody(w io.Writer, bs []byte, action string) error {
	switch currentOutputMode() {
	case outputJSON:
		var buf bytes.Buffer
		if err := emitJSON(&buf, jsontext.Value(bs)); err != nil {
			return err
		}
		_, err := fmt.Fprint(w, buf.String())
		return err
	}
	var body githubSyncBindingBody
	if err := json.Unmarshal(bs, &body); err != nil {
		return err
	}
	if currentOutputMode() == outputAgent {
		return githubSyncPrintAgent(w, action, body.Status, body.Binding)
	}
	return githubSyncPrintHumanBinding(w, action, body)
}

func githubSyncPrintOnceBody(w io.Writer, bs []byte) error {
	switch currentOutputMode() {
	case outputJSON:
		var buf bytes.Buffer
		if err := emitJSON(&buf, jsontext.Value(bs)); err != nil {
			return err
		}
		_, err := fmt.Fprint(w, buf.String())
		return err
	}
	var body githubSyncOnceBody
	if err := json.Unmarshal(bs, &body); err != nil {
		return err
	}
	if currentOutputMode() == outputAgent {
		if err := githubSyncPrintAgent(w, "once", body.Status, body.Binding, body.StatusUpdated); err != nil {
			return err
		}
		return nil
	}
	_, err := fmt.Fprintf(w,
		"GitHub sync ran: created=%d updated=%d unchanged=%d comments=%d links=%d status_updated=%d\n",
		body.Import.Created, body.Import.Updated, body.Import.Unchanged, body.Import.Comments, body.Import.Links, body.StatusUpdated)
	return err
}

func githubSyncPrintAgent(w io.Writer, action string, status githubSyncStatusOut, binding *githubSyncBindingOut, statusUpdated ...int) error {
	if _, err := fmt.Fprintf(w, "OK github-sync action=%s state=%s enabled=%s",
		agentValue(action), agentValue(githubSyncState(status, binding)), strconv.FormatBool(githubSyncEnabled(status, binding))); err != nil {
		return err
	}
	if binding != nil {
		if _, err := fmt.Fprintf(w, " repo=%s source_key=%s", agentValue(githubSyncRepoLabel(binding)), agentValue(binding.SourceKey)); err != nil {
			return err
		}
	}
	if err := githubSyncPrintAgentDetails(w, status, binding); err != nil {
		return err
	}
	if status.LastError != "" {
		if _, err := fmt.Fprintf(w, " last_error=%s", agentValue(status.LastError)); err != nil {
			return err
		}
	}
	if len(statusUpdated) > 0 {
		if _, err := fmt.Fprintf(w, " status_updated=%d", statusUpdated[0]); err != nil {
			return err
		}
	}
	_, err := fmt.Fprintln(w)
	return err
}

func githubSyncPrintHumanBinding(w io.Writer, action string, body githubSyncBindingBody) error {
	switch action {
	case "enabled":
		if body.Binding == nil {
			_, err := fmt.Fprintln(w, "GitHub sync enabled")
			return err
		}
		if _, err := fmt.Fprintf(w, "GitHub sync enabled for %s",
			textsafe.Line(githubSyncRepoLabel(body.Binding))); err != nil {
			return err
		}
		if body.Binding.IntervalSeconds > 0 {
			if _, err := fmt.Fprintf(w, " every %ds", body.Binding.IntervalSeconds); err != nil {
				return err
			}
		}
		if _, err := fmt.Fprintf(w, "\nSource key: %s\n", textsafe.Line(body.Binding.SourceKey)); err != nil {
			return err
		}
	case "disabled":
		if _, err := fmt.Fprintln(w, "GitHub sync disabled"); err != nil {
			return err
		}
	default:
		state := githubSyncState(body.Status, body.Binding)
		if _, err := fmt.Fprintf(w, "GitHub sync %s\n", textsafe.Line(state)); err != nil {
			return err
		}
	}
	if action != "status" {
		if _, err := fmt.Fprintf(w, "Status sync: %s\nPending status changes: %d\n", textsafe.Line(issueStatusSyncDisplayMode(body.Status.StatusSync)), body.Status.PendingCount); err != nil {
			return err
		}
	}
	if action == "status" {
		if err := githubSyncPrintHumanDetails(w, body); err != nil {
			return err
		}
	}
	if body.Status.LastError != "" {
		_, err := fmt.Fprintf(w, "Last error: %s\n", textsafe.Line(body.Status.LastError))
		return err
	}
	return nil
}

func githubSyncRepoLabel(binding *githubSyncBindingOut) string {
	if binding == nil {
		return ""
	}
	host := githubSyncConfigString(binding.Config, "host")
	owner := githubSyncConfigString(binding.Config, "owner")
	repo := githubSyncConfigString(binding.Config, "repo")
	if host != "" && owner != "" && repo != "" {
		return host + "/" + owner + "/" + repo
	}
	if binding.DisplayName != "" {
		return binding.DisplayName
	}
	return binding.Provider + "/" + binding.RemoteID
}

func githubSyncConfigString(config map[string]any, key string) string {
	if config == nil {
		return ""
	}
	if value, ok := config[key].(string); ok {
		return value
	}
	return ""
}

func githubSyncState(status githubSyncStatusOut, binding *githubSyncBindingOut) string {
	if status.State != "" {
		return status.State
	}
	if githubSyncEnabled(status, binding) {
		return "enabled"
	}
	return "disabled"
}

func githubSyncEnabled(status githubSyncStatusOut, binding *githubSyncBindingOut) bool {
	if binding != nil {
		return binding.Enabled
	}
	return status.Enabled
}
