package commands

import (
	"fmt"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/cli"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

func newCronReapCmd() *cobra.Command {
	var apply, force bool
	cmd := &cobra.Command{Use: "reap <run-uid>", Short: "preview or record an unknown run outcome", Args: cobra.ExactArgs(1)}
	cmd.Long, cmd.Example = cronOperationHelp("run", "reap")
	cmd.Flags().BoolVar(&apply, "apply", false, "record the unknown outcome")
	cmd.Flags().BoolVar(&force, "force", false, "allow a run before its stale deadline")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		ctx := cmd.Context()
		id, err := normalizedCronCLIUID(args[0])
		if err != nil {
			return err
		}
		a, err := cli.DialDaemon(ctx)
		if err != nil {
			return err
		}
		project, err := resolveCronProject(cmd, a, apply)
		if err != nil {
			return err
		}
		c, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
		if err != nil {
			return err
		}
		response, err := c.ShowCronRunWithResponse(ctx, &generated.ShowCronRunRequestOptions{PathParams: &generated.ShowCronRunPath{ProjectID: project.ID, RunUID: id}})
		if response == nil {
			return cli.ExternalCLITransportError(response, err)
		}
		if _, err = cli.CronCLIResponse(response.StatusCode, response.Body, err); err != nil {
			return err
		}
		if response.JSON200 == nil || response.JSON200.Run.UID != id {
			return fmt.Errorf("malformed cron run response")
		}
		run := response.JSON200.Run
		if apply {
			if err := cli.RequireDaemonAPIVersion(ctx, a.Client, a.BaseURL, cli.APIVersionCronReap, "cron run reap"); err != nil {
				return err
			}
			// Applying a reap on a spoke can spend the daemon's full 15-second
			// hub feature-admission budget, which exceeds the default CLI timeout.
			applyHTTP, err := cli.LongRunningClientForResolved(ctx, a.Resolved)
			if err != nil {
				return err
			}
			applyClient, err := kataclient.NewWithHTTPClient(a.BaseURL, applyHTTP)
			if err != nil {
				return err
			}
			actor, _ := cli.ResolveActor(ctx, cli.Flags.As, nil)
			result, err := applyClient.ReapCronRunWithResponse(ctx, &generated.ReapCronRunRequestOptions{PathParams: &generated.ReapCronRunPath{ProjectID: project.ID, RunUID: id}, Body: &generated.ReapCronRunBody{Actor: &actor, ExpectedRevision: run.Revision, Force: &force}})
			if result == nil {
				return cli.ExternalCLITransportError(result, err)
			}
			if _, err := cli.CronCLIResponse(result.StatusCode, result.Body, err); err != nil {
				return err
			}
			if result.JSON200 == nil || result.JSON200.Run.UID != id {
				return fmt.Errorf("malformed cron reap response")
			}
			if !cli.Flags.Quiet || cli.CurrentOutputMode() == cli.OutputJSON {
				return cli.EmitJSON(cmd.OutOrStdout(), result.JSON200)
			}
			return nil
		}
		action := "would_reap"
		switch {
		case run.Status != "running":
			action = "not_running"
		case run.Staleness == nil:
			action = "unevaluated"
		case !run.Staleness.Stale && !force:
			action = "not_stale"
		}
		if !cli.Flags.Quiet || cli.CurrentOutputMode() == cli.OutputJSON {
			return cli.EmitJSON(cmd.OutOrStdout(), struct {
				DryRun bool              `json:"dry_run"`
				Action string            `json:"action"`
				Run    generated.CronRun `json:"run"`
			}{true, action, run})
		}
		return nil
	}
	return cmd
}
