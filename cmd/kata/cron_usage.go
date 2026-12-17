package main

import (
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/spf13/cobra"
	"go.kenn.io/kata/internal/cronusage"
	"go.kenn.io/kata/internal/textsafe"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

func newCronUsageCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use: "usage <run-uid>", Short: "show live usage for a recorded run",
		Long:    "Show live AgentsView cost and per-session usage for a recorded cron run.",
		Example: "  kata cron run usage 01HXYZ00000000000000000000",
		Args:    cobra.ExactArgs(1),
	}
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		id, err := normalizedCronCLIUID(args[0])
		if err != nil {
			return err
		}
		daemon, err := dialDaemon(cmd.Context())
		if err != nil {
			return err
		}
		project, err := resolveCronProject(cmd, daemon, false)
		if err != nil {
			return err
		}
		client, err := kataclient.NewWithHTTPClient(daemon.baseURL, daemon.client)
		if err != nil {
			return err
		}
		caps, err := client.GetCronCapabilitiesWithResponse(daemon.ctx, &generated.GetCronCapabilitiesRequestOptions{PathParams: &generated.GetCronCapabilitiesPath{ProjectID: project.ID}})
		if caps == nil {
			return externalCLITransportError(caps, err)
		}
		_, err = cronCLIResponse(caps.StatusCode, caps.Body, err)
		if err != nil {
			return err
		}
		if caps.JSON200 == nil || caps.JSON200.Usage == nil || caps.JSON200.Usage.Source != generated.CronUsageSourceAgentsView {
			return errors.New("usage source is disabled or unsupported on the selected daemon")
		}
		hc, err := longRunningClientForResolved(cmd.Context(), daemon.resolved)
		if err != nil {
			return err
		}
		hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		usageClient, err := kataclient.NewWithHTTPClient(daemon.baseURL, hc)
		if err != nil {
			return err
		}
		response, err := usageClient.GetCronRunUsageWithResponse(daemon.ctx, &generated.GetCronRunUsageRequestOptions{
			PathParams: &generated.GetCronRunUsagePath{ProjectID: project.ID, RunUID: id},
		})
		if response == nil {
			return externalCLITransportError(response, err)
		}
		body, err := cronCLIResponse(response.StatusCode, response.Body, err)
		if err != nil {
			return err
		}
		if currentOutputMode() == outputJSON {
			return emitJSON(cmd.OutOrStdout(), jsontext.Value(body))
		}
		if response.JSON200 == nil {
			return errors.New("cron usage response is empty")
		}
		if flags.Quiet {
			return nil
		}
		if err := cronusage.Validate(*response.JSON200); err != nil {
			return err
		}
		if currentOutputMode() == outputAgent {
			if err := writeAgentOKLine(cmd.OutOrStdout(), "cron-run-usage", agentRowField("run_uid", response.JSON200.RunUID), agentRowField("state", string(response.JSON200.State))); err != nil {
				return err
			}
		}
		return writeCronUsage(cmd.OutOrStdout(), *response.JSON200)
	}
	return cmd
}

func writeCronUsage(out io.Writer, usage generated.RunUsage) error {
	total := cronusage.Total(usage)
	if _, err := fmt.Fprintln(out, "Cost:", total); err != nil {
		return err
	}
	if usage.SessionsIncomplete {
		if _, err := fmt.Fprintln(out, "The recorded session list is incomplete; the total may omit usage."); err != nil {
			return err
		}
	}
	for _, s := range usage.Sessions {
		desc := cronusage.Session(s, usage.State == "partial")
		step := ""
		if s.Step != nil {
			step = " " + textsafe.Line(*s.Step)
		}
		link := ""
		if s.URL != nil && *s.URL != "" {
			link = " " + textsafe.Line(*s.URL)
		}
		if _, err := fmt.Fprintf(out, "%s %s%s: %s%s\n", textsafe.Line(s.Agent), textsafe.Line(s.SessionID), step, desc, link); err != nil {
			return err
		}
	}
	return nil
}
