package synccmd

import (
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/reminderssync"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

// remindersSyncOptions contains only values selected by the CLI. The daemon
// owns native Reminders access and resolves a list name to its opaque ID.
type remindersSyncOptions struct {
	listID     string
	listName   string
	interval   string
	since      string
	statusSync string
	titlePref  bool
}

func newRemindersSyncCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "apple-reminders", Short: "mirror Apple Reminders into this project"}
	cmd.AddCommand(
		newRemindersSyncEnableCmd(),
		newIssueSyncDisableCmd("apple-reminders"),
		newIssueSyncStatusCmd("apple-reminders"),
		newIssueSyncOnceCmd("apple-reminders"),
		newIssuePublishCmd("apple-reminders"),
	)
	return cmd
}

func newRemindersSyncEnableCmd() *cobra.Command {
	var opts remindersSyncOptions
	cmd := &cobra.Command{
		Use:   "enable",
		Short: "enable daemon-side Apple Reminders sync for this project",
		Long: `Bind the Kata project (bound or --project) to one Apple Reminders list
and start daemon-side polling. The simplest first enable is:
  kata sync apple-reminders enable --list-name "Work"
If macOS asks for Reminders access, choose Allow.
If access was denied, open System Settings > Privacy & Security > Reminders,
enable the requesting app, and retry. The daemon keeps the selected list's opaque ID;
re-enable keeps every option you omit. --since limits imported reminders to
those updated after a UTC date or whole-second RFC3339 timestamp.
--status-sync two-way sends explicit close and reopen actions for non-recurring
reminders back to Reminders. Complete repeating items in Apple Reminders.
Kata follows the next occurrence. Titles, notes, dates, and priority remain
incoming-only. Use publish --adopt for recovery when a native reminder was
created outside Kata.`,
		Example: `  kata sync apple-reminders enable --list-name "Work"
  kata sync apple-reminders enable --list-id <opaque-id> --agent
  kata sync apple-reminders enable --list-name 'Work' --status-sync two-way
  kata sync apple-reminders enable --since 2026-01-01 --interval 10m`,
		Args: cobra.NoArgs,
	}
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		invalid := func(message string) error {
			return &cli.Error{Message: message, Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
		}
		if cmd.Flags().Changed("list-id") && cmd.Flags().Changed("list-name") {
			return invalid("provide exactly one Reminders --list-id or --list-name")
		}
		config := map[string]any{}
		if cmd.Flags().Changed("list-id") {
			if strings.TrimSpace(opts.listID) == "" {
				return invalid("Reminders --list-id must be nonempty")
			}
			config["list_id"] = strings.TrimSpace(opts.listID)
		}
		if cmd.Flags().Changed("list-name") {
			if strings.TrimSpace(opts.listName) == "" {
				return invalid("Reminders --list-name must be nonempty")
			}
			// Preserve the user's exact spelling and whitespace. The daemon uses
			// an exact, case-sensitive match and reports ambiguity itself.
			config["list_name"] = opts.listName
		}
		if cmd.Flags().Changed("title-prefix") {
			config["title_prefix"] = opts.titlePref
		}
		if cmd.Flags().Changed("since") {
			cutoff, err := reminderssync.ParseSince(opts.since)
			if err != nil {
				return invalid(err.Error())
			}
			config["since"] = ""
			if cutoff != nil {
				config["since"] = cutoff.Format(time.RFC3339)
			}
		}
		body := &generated.EnableIssueSyncBody{Config: config}
		statusChanged := false
		if cmd.Flags().Changed("status-sync") {
			var err error
			body.StatusSync, err = issueStatusSyncMode(opts.statusSync)
			if err != nil {
				return err
			}
			statusChanged = true
		}
		if cmd.Flags().Changed("interval") {
			value, err := issueSyncIntervalFlag("apple-reminders", opts.interval)
			if err != nil {
				return err
			}
			body.Interval = &value
		}

		a, projectID, err := githubSyncProjectAPI(cmd, true)
		if err != nil {
			return err
		}
		if statusChanged {
			if err := requireIssueStatusSync(a); err != nil {
				return err
			}
		}
		a.Client, err = cli.LongRunningClientForResolved(cmd.Context(), a.Resolved)
		if err != nil {
			return err
		}
		client, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
		if err != nil {
			return err
		}
		if err := printRemindersPermissionGuidance(cmd); err != nil {
			return err
		}
		response, callErr := client.EnableIssueSyncWithResponse(a.Ctx, &generated.EnableIssueSyncRequestOptions{
			PathParams: &generated.EnableIssueSyncPath{ProjectID: projectID, Provider: "apple-reminders"},
			Body:       body,
		})
		if err := cli.ExternalCLITransportError(response, callErr); err != nil {
			return err
		}
		if err := cli.ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
			return err
		}
		return issueSyncPrintBinding(cmd.OutOrStdout(), response.Body, "apple-reminders", "enabled")
	}
	cmd.Flags().StringVar(&opts.listID, "list-id", "", "opaque Apple Reminders list ID (required initially; immutable after enable)")
	cmd.Flags().StringVar(&opts.listName, "list-name", "", "exact Apple Reminders list name (convenience locator for initial enable)")
	cmd.Flags().StringVar(&opts.statusSync, "status-sync", "", "status direction: one-way or two-way (omitted preserves saved mode; new bindings default to one-way)")
	cmd.Flags().BoolVar(&opts.titlePref, "title-prefix", true, "prefix titles with [Apple Reminders]; false keeps source titles and adds the apple-reminders label (omitted preserves saved choice)")
	cmd.Flags().StringVar(&opts.since, "since", "", "updated-after UTC date or whole-second RFC3339; empty clears, omitted preserves saved cutoff")
	cmd.Flags().StringVar(&opts.interval, "interval", "", "poll duration or seconds (initial default: 5m; re-enable preserves saved interval)")
	return cmd
}

const remindersPermissionGuidance = "If macOS asks for Reminders access, choose Allow. If access was denied, open System Settings > Privacy & Security > Reminders, enable the requesting app, and retry."

func printRemindersPermissionGuidance(cmd *cobra.Command) error {
	if !cli.PersonAtTerminal(cmd) {
		return nil
	}
	_, err := fmt.Fprintln(cmd.ErrOrStderr(), remindersPermissionGuidance)
	return err
}
