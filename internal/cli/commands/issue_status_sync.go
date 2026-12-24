package commands

import (
	"encoding/json/v2"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/cli"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

func issueStatusSyncMode(value string) (*generated.EnableIssueSyncRequestBodyStatusSync, error) {
	if value != "one-way" && value != "two-way" {
		return nil, &cli.Error{Message: "--status-sync must be one-way or two-way", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
	}
	mode := generated.EnableIssueSyncRequestBodyStatusSync(value)
	return &mode, nil
}

func requireIssueStatusSync(a cli.DaemonAPI) error {
	return requireDaemonCapability(a, "issue_status_sync", "issue status sync")
}

// requireDaemonCapability rejects a daemon that does not advertise the named
// instance capability, reporting <capability>_unsupported.
func requireDaemonCapability(a cli.DaemonAPI, capability, feature string) error {
	client, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
	if err != nil {
		return err
	}
	response, callErr := client.InstanceWithResponse(a.Ctx)
	if response == nil {
		return cli.ExternalCLITransportError(response, callErr)
	}
	if err := cli.ExternalCLITransportError(response, callErr); err != nil {
		return err
	}
	if err := cli.ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
		return err
	}
	var capabilities map[string]any
	if err := json.Unmarshal(response.Body, &capabilities); err != nil {
		return err
	}
	if supported, _ := capabilities[capability].(bool); !supported {
		return &cli.Error{Message: "the selected daemon does not support " + feature + "; upgrade the daemon", Kind: cli.KindValidation, Code: capability + "_unsupported", ExitCode: cli.ExitValidation}
	}
	return nil
}

func notionStatusSyncFlagsChanged(cmd *cobra.Command) bool {
	for _, flag := range []string{"status-sync", "complete-group", "todo-group", "closed-status", "open-status"} {
		if cmd.Flags().Changed(flag) {
			return true
		}
	}
	return false
}

func issueStatusSyncDisplayMode(mode string) string {
	if mode == "" {
		return "one-way"
	}
	return mode
}
