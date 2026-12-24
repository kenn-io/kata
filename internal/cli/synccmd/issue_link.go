package synccmd

import (
	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/cli"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

func addIssueSyncCommands(cmd, enable *cobra.Command, provider string) {
	enable.Flags().Bool("link-only", false, "sync status only for linked tasks")
	cmd.AddCommand(enable, newIssueSyncDisableCmd(provider), newIssueSyncStatusCmd(provider), newIssueSyncOnceCmd(provider), newIssuePublishCmd(provider), newIssueLinkCmd(provider, false), newIssueLinkCmd(provider, true))
}

func applyLinkOnly(cmd *cobra.Command, a cli.DaemonAPI, body *generated.EnableIssueSyncBody) error {
	if !cmd.Flags().Changed("link-only") {
		return nil
	}
	if err := requireDaemonCapability(a, "issue_status_link", "status links"); err != nil {
		return err
	}
	enabled, err := cmd.Flags().GetBool("link-only")
	body.LinkOnly = &enabled
	return err
}

func newIssueLinkCmd(provider string, unlink bool) *cobra.Command {
	use, short, n := "link <issue-ref> <remote-id>", "sync status with an existing "+issueSyncLabel(provider)+" task", 2
	if unlink {
		use, short, n = "unlink <issue-ref>", "stop syncing status with "+issueSyncLabel(provider), 1
	}
	return &cobra.Command{Use: use, Short: short, Args: cobra.ExactArgs(n), RunE: func(cmd *cobra.Command, args []string) error {
		ctx, baseURL, pid, ref, err := cli.ResolveIssueRefForCommand(cmd, args[0])
		if err != nil {
			return err
		}
		hc, err := cli.LongRunningClientFor(ctx, baseURL)
		if err != nil {
			return err
		}
		a := cli.DaemonAPI{Ctx: ctx, BaseURL: baseURL, Client: hc}
		client, err := kataclient.NewWithHTTPClient(baseURL, hc)
		if err != nil {
			return err
		}
		if err := requireDaemonCapability(a, "issue_status_link", "status links"); err != nil {
			return err
		}
		actor, _ := cli.ResolveActor(ctx, cli.Flags.As, nil)

		body := &generated.IssueStatusLinkBody{Actor: &actor, IssueRef: ref.RefForAPI}
		var status int
		var raw []byte
		if unlink {
			response, callErr := client.UnlinkIssueStatusWithResponse(ctx, &generated.UnlinkIssueStatusRequestOptions{PathParams: &generated.UnlinkIssueStatusPath{ProjectID: pid, Provider: provider}, Body: body})
			if err := cli.ExternalCLITransportError(response, callErr); err != nil {
				return err
			}
			status, raw, err = response.StatusCode, response.Body, callErr
		} else {
			body.RemoteID = &args[1]
			response, callErr := client.LinkIssueStatusWithResponse(ctx, &generated.LinkIssueStatusRequestOptions{PathParams: &generated.LinkIssueStatusPath{ProjectID: pid, Provider: provider}, Body: body})
			if err := cli.ExternalCLITransportError(response, callErr); err != nil {
				return err
			}
			status, raw, err = response.StatusCode, response.Body, callErr
		}
		if err := cli.ExternalCLIResponseError(status, raw, err); err != nil {
			return err
		}
		return printIssuePublication(cmd, raw)
	}}
}
