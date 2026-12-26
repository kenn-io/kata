package synccmd

import (
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/cli"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

func issueSyncLabel(provider string) string {
	switch provider {
	case "github":
		return "GitHub"
	case "notion":
		return "Notion"
	case "twenty":
		return "Twenty"
	case "todoist":
		return "Todoist"
	case "plane":
		return "Plane"
	case "linear":
		return "Linear"
	case "ticktick":
		return "TickTick"
	case "apple-reminders":
		return "Apple Reminders"
	case "gitlab":
		return "GitLab"
	default:
		return provider
	}
}

// issueSyncIntervalFlag accepts a duration or whole seconds, at least one second.
func issueSyncIntervalFlag(provider, value string) (string, error) {
	value = strings.TrimSpace(value)
	seconds, err := strconv.Atoi(value)
	if err == nil && seconds >= 1 {
		return value, nil
	}
	if err != nil {
		duration, parseErr := time.ParseDuration(value)
		if parseErr == nil && duration >= time.Second {
			return value, nil
		}
	}
	return "", &cli.Error{Message: issueSyncLabel(provider) + " sync interval must be at least one second", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
}

func newIssueSyncDisableCmd(provider string) *cobra.Command {
	return &cobra.Command{
		Use:     "disable",
		Short:   "disable " + issueSyncLabel(provider) + " polling and retain imported issues",
		Long:    "Stop " + issueSyncLabel(provider) + " polling for this project. Imported issues stay.",
		Example: "  kata sync " + provider + " disable --agent",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			a, projectID, err := githubSyncProjectAPI(cmd, true)
			if err != nil {
				return err
			}
			client, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
			if err != nil {
				return err
			}
			response, callErr := client.DisableIssueSyncWithResponse(a.Ctx, &generated.DisableIssueSyncRequestOptions{PathParams: &generated.DisableIssueSyncPath{ProjectID: projectID, Provider: provider}, Body: &generated.DisableIssueSyncBody{}})
			if err := cli.ExternalCLITransportError(response, callErr); err != nil {
				return err
			}
			if err := cli.ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
				return err
			}
			return issueSyncPrintBinding(cmd.OutOrStdout(), response.Body, provider, "disabled")
		},
	}
}

func newIssueSyncStatusCmd(provider string) *cobra.Command {
	return &cobra.Command{
		Use:     "status",
		Short:   "show " + issueSyncLabel(provider) + " source and sync progress",
		Long:    "Show the bound " + issueSyncLabel(provider) + " source and sync progress for this project.",
		Example: "  kata sync " + provider + " status --agent",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			a, projectID, err := githubSyncProjectAPI(cmd, false)
			if err != nil {
				return err
			}
			client, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
			if err != nil {
				return err
			}
			response, callErr := client.GetIssueSyncStatusWithResponse(a.Ctx, &generated.GetIssueSyncStatusRequestOptions{PathParams: &generated.GetIssueSyncStatusPath{ProjectID: projectID, Provider: provider}})
			if err := cli.ExternalCLITransportError(response, callErr); err != nil {
				return err
			}
			if err := cli.ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
				return err
			}
			return issueSyncPrintBinding(cmd.OutOrStdout(), response.Body, provider, "status")
		},
	}
}

func newIssueSyncOnceCmd(provider string) *cobra.Command {
	return &cobra.Command{
		Use:     "once",
		Short:   "run one daemon-side " + issueSyncLabel(provider) + " sync now",
		Long:    "Run one " + issueSyncLabel(provider) + " sync pass now instead of waiting for the poll interval.",
		Example: "  kata sync " + provider + " once --agent",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			a, projectID, err := githubSyncProjectAPI(cmd, true)
			if err != nil {
				return err
			}
			a.Client, err = cli.LongRunningClientForResolved(cmd.Context(), a.Resolved)
			if err != nil {
				return err
			}
			client, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
			if err != nil {
				return err
			}
			response, callErr := client.RunIssueSyncOnceWithResponse(a.Ctx, &generated.RunIssueSyncOnceRequestOptions{PathParams: &generated.RunIssueSyncOncePath{ProjectID: projectID, Provider: provider}, Body: &generated.RunIssueSyncOnceBody{}})
			if err := cli.ExternalCLITransportError(response, callErr); err != nil {
				return err
			}
			if err := cli.ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
				return err
			}
			return issueSyncPrintOnce(cmd.OutOrStdout(), response.Body, provider)
		},
	}
}
