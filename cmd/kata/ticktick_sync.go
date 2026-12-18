package main

import (
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/kata/internal/tickticksync"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

func newTickTickSyncCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "ticktick", Short: "mirror TickTick tasks into this project"}
	cmd.AddCommand(newTickTickSyncEnableCmd(), newIssueSyncDisableCmd("ticktick"), newIssueSyncStatusCmd("ticktick"), newIssueSyncOnceCmd("ticktick"), newIssuePublishCmd("ticktick"), newIssueSyncLinkCmd("ticktick"), newIssueSyncUnlinkCmd("ticktick"))
	return cmd
}

func newTickTickSyncEnableCmd() *cobra.Command {
	var source issueSyncSource
	var project, interval, statusSync string
	var titlePrefix bool
	cmd := &cobra.Command{
		Use:   "enable",
		Short: "enable daemon-side TickTick sync for this project",
		Long: `Bind the Kata project (bound or --project) to one TickTick task project and
start daemon-side polling. The first enable needs --ticktick-project (the
project ID from the API or the TickTick web link); it is fixed after that.
The daemon reads its API token from KATA_TICKTICK_TOKEN, or the variable
named by [ticktick_sync] token_env.
Re-enable keeps every option you omit. --status-sync two-way also completes
the TickTick task when you close its Kata issue; reopening is not sent back,
so reopen the task in TickTick.`,
		Example: `  kata sync ticktick enable --ticktick-project <project-id> --agent
  kata sync ticktick enable --status-sync two-way --interval 10m --agent
  kata sync ticktick enable --title-prefix=false --agent`,
		Args: cobra.NoArgs,
	}
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		config := map[string]any{}
		invalid := func(message string) error {
			return &cliError{Message: message, Kind: kindValidation, ExitCode: ExitValidation}
		}
		if cmd.Flags().Changed("ticktick-project") {
			if err := tickticksync.ValidateID(project); err != nil {
				return invalid(err.Error())
			}
			config["project_id"] = project
		}
		if cmd.Flags().Changed("title-prefix") {
			config["title_prefix"] = titlePrefix
		}
		body := &generated.EnableIssueSyncBody{Config: config}
		statusFlagsChanged := false
		if cmd.Flags().Changed("status-sync") {
			var err error
			body.StatusSync, err = issueStatusSyncMode(statusSync)
			if err != nil {
				return err
			}
			statusFlagsChanged = true
		}
		if cmd.Flags().Changed("interval") {
			value := strings.TrimSpace(interval)
			seconds, err := strconv.Atoi(value)
			if err != nil {
				duration, parseErr := time.ParseDuration(value)
				if parseErr != nil || duration < time.Second {
					return invalid("TickTick sync interval must be at least one second")
				}
			} else if seconds < 1 {
				return invalid("TickTick sync interval must be at least one second")
			}
			body.Interval = &value
		}
		a, projectID, err := githubSyncProjectAPI(cmd, true)
		if err != nil {
			return err
		}
		if err := source.check(cmd, a); err != nil {
			return err
		}
		if statusFlagsChanged {
			if err := requireIssueStatusSync(a); err != nil {
				return err
			}
		}
		a.client, err = longRunningClientForResolved(cmd.Context(), a.resolved)
		if err != nil {
			return err
		}
		client, err := kataclient.NewWithHTTPClient(a.baseURL, a.client)
		if err != nil {
			return err
		}
		response, callErr := client.EnableIssueSyncWithResponse(a.ctx, &generated.EnableIssueSyncRequestOptions{PathParams: &generated.EnableIssueSyncPath{ProjectID: projectID, Provider: "ticktick"}, Query: source.enableQuery(), Body: body})
		if err := externalCLITransportError(response, callErr); err != nil {
			return err
		}
		if err := externalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
			return err
		}
		return issueSyncPrintBinding(cmd.OutOrStdout(), response.Body, "ticktick", "enabled")
	}
	cmd.Flags().StringVar(&project, "ticktick-project", "", "TickTick project ID (required initially; --project selects the Kata project)")
	cmd.Flags().StringVar(&interval, "interval", "", "poll duration or seconds (initial default: 5m; re-enable preserves saved interval)")
	cmd.Flags().BoolVar(&titlePrefix, "title-prefix", true, "prefix titles with [TickTick]; false keeps source titles and adds the ticktick label (omitted preserves saved choice)")
	cmd.Flags().StringVar(&statusSync, "status-sync", "", "status direction: one-way or two-way (omitted preserves saved mode; new bindings default to one-way)")
	source.register(cmd, true)
	source.registerImportMode(cmd)
	return cmd
}
