package commands

import (
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/cli"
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
		daemon, err := cli.DialDaemon(cmd.Context())
		if err != nil {
			return err
		}
		project, err := resolveCronProject(cmd, daemon, false)
		if err != nil {
			return err
		}
		client, err := kataclient.NewWithHTTPClient(daemon.BaseURL, daemon.Client)
		if err != nil {
			return err
		}
		caps, err := client.GetCronCapabilitiesWithResponse(daemon.Ctx, &generated.GetCronCapabilitiesRequestOptions{PathParams: &generated.GetCronCapabilitiesPath{ProjectID: project.ID}})
		if caps == nil {
			return cli.ExternalCLITransportError(caps, err)
		}
		_, err = cli.CronCLIResponse(caps.StatusCode, caps.Body, err)
		if err != nil {
			return err
		}
		if caps.JSON200 == nil || caps.JSON200.Usage == nil || caps.JSON200.Usage.Source != generated.CronUsageSourceAgentsView {
			return errors.New("usage source is disabled or unsupported on the selected daemon")
		}
		hc, err := cli.LongRunningClientForResolved(cmd.Context(), daemon.Resolved)
		if err != nil {
			return err
		}
		hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		usageClient, err := kataclient.NewWithHTTPClient(daemon.BaseURL, hc)
		if err != nil {
			return err
		}
		response, err := usageClient.GetCronRunUsageWithResponse(daemon.Ctx, &generated.GetCronRunUsageRequestOptions{
			PathParams: &generated.GetCronRunUsagePath{ProjectID: project.ID, RunUID: id},
		})
		if response == nil {
			return cli.ExternalCLITransportError(response, err)
		}
		body, err := cli.CronCLIResponse(response.StatusCode, response.Body, err)
		if err != nil {
			return err
		}
		if cli.CurrentOutputMode() == cli.OutputJSON {
			return cli.EmitJSON(cmd.OutOrStdout(), jsontext.Value(body))
		}
		if response.JSON200 == nil {
			return errors.New("cron usage response is empty")
		}
		if cli.Flags.Quiet {
			return nil
		}
		if err := validateCronUsage(*response.JSON200); err != nil {
			return err
		}
		if cli.CurrentOutputMode() == cli.OutputAgent {
			if err := cli.WriteAgentOKLine(cmd.OutOrStdout(), "cron-run-usage", cli.AgentRowField("run_uid", response.JSON200.RunUID), cli.AgentRowField("state", string(response.JSON200.State))); err != nil {
				return err
			}
		}
		return writeCronUsage(cmd.OutOrStdout(), *response.JSON200)
	}
	return cmd
}

type usageAmountMode int

const (
	usageRounded usageAmountMode = iota
	usageLowerBound
	usagePartialDetail
)

func usageAmount(value int64, estimated bool, mode usageAmountMode) string {
	prefix := ""
	if estimated {
		prefix = "~"
	}
	if mode != usageRounded && value > 0 && (value < 10000 || (mode == usagePartialDetail && value%10000 >= 5000)) {
		return fmt.Sprintf("%s$%d.%s", prefix, value/1000000, strings.TrimRight(fmt.Sprintf("%06d", value%1000000), "0"))
	}
	cents := value / 10000
	if mode != usageLowerBound && value%10000 >= 5000 {
		cents++
	}
	if value > 0 && cents == 0 {
		return prefix + "<$0.01"
	}
	return fmt.Sprintf("%s$%d.%02d", prefix, cents/100, cents%100)
}

func validateCronUsage(usage generated.RunUsage) error {
	if err := usage.State.Validate(); err != nil {
		return errors.New("unsupported cron usage state")
	}
	for _, session := range usage.Sessions {
		if err := session.State.Validate(); err != nil {
			return errors.New("unsupported cron session usage state")
		}
	}
	return nil
}

func writeCronUsage(out io.Writer, usage generated.RunUsage) error {
	total := "no sessions"
	switch usage.State {
	case "unknown":
		total = "unknown"
	case "complete", "partial":
		if usage.CostMicrodollars == nil {
			total = "unknown"
			break
		}
		total = usageAmount(*usage.CostMicrodollars, usage.Estimated, usageRounded)
		if usage.State == "partial" {
			total = usageAmount(*usage.CostMicrodollars, usage.Estimated, usageLowerBound)
			missing := 0
			for _, s := range usage.Sessions {
				if s.State != "priced" {
					missing++
				}
			}
			total += "+"
			if missing > 0 {
				total += fmt.Sprintf(" (%d of %d sessions not priced)", missing, len(usage.Sessions))
			}
		}
	}
	if _, err := fmt.Fprintln(out, "Cost:", total); err != nil {
		return err
	}
	if usage.SessionsIncomplete {
		if _, err := fmt.Fprintln(out, "The recorded session list is incomplete; the total may omit usage."); err != nil {
			return err
		}
	}
	for _, s := range usage.Sessions {
		desc := "AgentsView unavailable"
		switch s.State {
		case "priced":
			if s.CostMicrodollars != nil {
				mode := usageRounded
				if usage.State == "partial" {
					mode = usagePartialDetail
				}
				desc = usageAmount(*s.CostMicrodollars, s.CostSource != nil && (*s.CostSource == "computed" || *s.CostSource == "mixed"), mode)
			}
		case "unpriced":
			desc = "unpriced"
			if len(s.UnpricedModels) > 0 {
				desc += " (" + textsafe.Line(strings.Join(s.UnpricedModels, ", ")) + ")"
			}
		case "no_usage":
			desc = "no usage recorded"
		case "not_found":
			desc = "not in AgentsView yet"
		case "ambiguous":
			desc = "ambiguous session"
			if len(s.Candidates) > 0 {
				desc += " (" + textsafe.Line(strings.Join(s.Candidates, ", ")) + ")"
			}
		case "unsupported_version":
			desc = "unsupported AgentsView API version"
		case "budget_exhausted":
			desc = "usage lookup budget exhausted; retry"
		case "agent_mismatch":
			desc = "agent mismatch; check the recorded agent"
		case "unauthorized":
			desc = "AgentsView rejected Kata's token"
		}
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
