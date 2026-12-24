package commands

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/uid"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

func newCronRequestWriteCmd(cancel bool) *cobra.Command {
	action, short := "request-run", "ask an optional runtime to run an execute job now"
	if cancel {
		action, short = "request-cancel", "ask an optional runtime to cancel a running run"
	}
	var requestUID string
	var ttl int64
	cmd := &cobra.Command{Use: action + " <uid>", Short: short, Args: cobra.ExactArgs(1), Long: "Submit an advisory request at the project's owning hub. A fresh request UID is generated when --request-uid is omitted. After a lost response, retry with the same --request-uid and --ttl so the hub replays the original request instead of admitting a second one. Request admission launches or cancels nothing itself."}
	cmd.Flags().StringVar(&requestUID, "request-uid", "", "request ULID to retry; generated when omitted")
	cmd.Flags().Int64Var(&ttl, "ttl", 600, "request lifetime in seconds (60..86400)")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		return runCronProjectCommand(cmd, true, true, func(ctx context.Context, c *kataclient.Client, projectID int64, actor string) ([]byte, error) {
			target := strings.ToUpper(strings.TrimSpace(args[0]))
			id := strings.ToUpper(strings.TrimSpace(requestUID))
			if id == "" {
				// Generate just before sending so the hub's freshness check passes.
				var err error
				if id, err = uid.New(); err != nil {
					return nil, err
				}
			}
			body := &generated.CronRequestBody{UID: id, Actor: &actor, TTLSeconds: &ttl}
			var raw []byte
			var err error
			if cancel {
				wire, callErr := c.RequestCronRunCancelWithResponse(ctx, &generated.RequestCronRunCancelRequestOptions{PathParams: &generated.RequestCronRunCancelPath{ProjectID: projectID, RunUID: target}, Body: body})
				if wire == nil {
					return nil, cronRequestRetryError(cli.ExternalCLITransportError(wire, callErr), id, ttl)
				}
				raw, err = cli.CronCLIResponse(wire.StatusCode, wire.Body, callErr)
			} else {
				wire, callErr := c.RequestCronJobRunWithResponse(ctx, &generated.RequestCronJobRunRequestOptions{PathParams: &generated.RequestCronJobRunPath{ProjectID: projectID, CronUID: target}, Body: body})
				if wire == nil {
					return nil, cronRequestRetryError(cli.ExternalCLITransportError(wire, callErr), id, ttl)
				}
				raw, err = cli.CronCLIResponse(wire.StatusCode, wire.Body, callErr)
			}
			if err != nil {
				return nil, cronRequestRetryError(err, id, ttl)
			}
			return raw, nil
		})
	}
	return cmd
}

// cronRequestRetryError names the request UID when the outcome is unknown, so
// a retry replays the same request instead of admitting a second one. A
// definite client error needs no retry.
func cronRequestRetryError(err error, requestUID string, ttl int64) error {
	hint := fmt.Sprintf("the hub may have accepted the request; retry with --request-uid %s --ttl %d", requestUID, ttl)
	if cli, ok := errors.AsType[*cli.Error](err); ok {
		if cli.HTTPStatus != 0 && cli.HTTPStatus < 500 {
			return err
		}
		retry := *cli
		retry.Hint = hint
		return &retry
	}
	return fmt.Errorf("%w; %s", err, hint)
}

func newCronRequestListCmd() *cobra.Command {
	var state string
	cmd := &cobra.Command{Use: "list", Short: "inspect retained runtime requests and their current answer state", Args: cobra.NoArgs}
	cmd.Flags().StringVar(&state, "state", "", "filter pending, answered or expired requests")
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		return runCronProjectCommand(cmd, false, false, func(ctx context.Context, c *kataclient.Client, projectID int64, _ string) ([]byte, error) {
			query := &generated.ListCronRequestsQuery{}
			if state != "" {
				query.State = new(generated.ListCronRequestsQueryState(state))
			}
			wire, err := c.ListCronRequestsWithResponse(ctx, &generated.ListCronRequestsRequestOptions{PathParams: &generated.ListCronRequestsPath{ProjectID: projectID}, Query: query})
			if wire == nil {
				return nil, cli.ExternalCLITransportError(wire, err)
			}
			return cli.CronCLIResponse(wire.StatusCode, wire.Body, err)
		})
	}
	return cmd
}
