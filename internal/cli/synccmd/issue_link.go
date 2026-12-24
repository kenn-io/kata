package synccmd

import (
	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/db"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

func addIssueSyncCommands(cmd, enable *cobra.Command, provider string) {
	enable.Flags().Bool("link-only", false, "import nothing; sync only whether issues you link are open or closed, in both directions (fixed after the first enable)")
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
	use, short, n := "link <issue-ref> <remote-id>", "link an issue to an existing "+db.IssueSyncLabel(provider)+" task to sync open and closed", 2
	if unlink {
		use, short, n = "unlink <issue-ref>", "stop syncing an issue's status with "+db.IssueSyncLabel(provider), 1
	}
	long := `Link a Kata issue to a task that already exists in ` + db.IssueSyncLabel(provider) + `. Closing or
reopening either one then changes the other. Titles, bodies, and other fields
stay separate. Both must be open, or both closed, when you link them.
Enable sync with --link-only first.`
	if provider == "ticktick" {
		long += `

Kata can't reopen a TickTick task. If you reopen the issue in Kata, reopen
the task in TickTick too.`
	}
	if unlink {
		long = `Remove the link between a Kata issue and its ` + db.IssueSyncLabel(provider) + ` task. Both stay as they
are. A close or reopen that Kata has not sent yet is dropped.`
	}
	return &cobra.Command{Use: use, Short: short, Long: long, Args: cobra.ExactArgs(n), RunE: func(cmd *cobra.Command, args []string) error {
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
