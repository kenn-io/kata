package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http/httptrace"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/kit/telemetry/posthog"

	"go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/hooks"
	"go.kenn.io/kata/internal/telemetry"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

// UseReportTimeout bounds the use request if the process outlives the exit wait;
// var so tests can shorten it.
var UseReportTimeout = time.Second

// AgentUseReportTimeout bounds hook requests and how long a hook waits for its
// report to be written.
var AgentUseReportTimeout = 100 * time.Millisecond

// CLIUseNow picks the UTC day a report counts for; var so tests can move it.
var CLIUseNow = time.Now

// cliUseRetryBackoff spaces attempts whose outcome the process never observed.
const cliUseRetryBackoff = 15 * time.Minute

// UseTarget is the resolved daemon this invocation built its own client from.
var UseTarget atomic.Pointer[client.ResolvedDaemon]

// agentFacingCommands run for agents or hook runners, not a person at a prompt.
var agentFacingCommands = []string{"mcp serve", "agent-hook", "attention-hook", "agent-contract-hook"}

// RecordCLIUseTarget remembers the daemon that receives this command's usage
// report.
func RecordCLIUseTarget(resolved client.ResolvedDaemon) {
	UseTarget.Store(&resolved)
}

// ReportsCLIUse reports whether a successful cmd counts as a person's use.
func ReportsCLIUse(cmd *cobra.Command) bool {
	if !telemetry.Eligible() {
		return false
	}
	// A person at a prompt reads stdout on a terminal; agents and scripts read it through a pipe.
	if !IsTTY(os.Stdout) {
		return false
	}
	if mode := CurrentOutputMode(); mode == OutputAgent || mode == OutputContract {
		return false
	}
	if os.Getenv(hooks.HookVersionEnv) != "" {
		return false
	}
	// --context emits bounded output for an agent harness, such as inbox --context.
	if flag := cmd.Flags().Lookup("context"); flag != nil && flag.Changed {
		return false
	}
	return !isAgentFacingCommand(cmd)
}

func isAgentFacingCommand(cmd *cobra.Command) bool {
	fields := strings.Fields(cmd.CommandPath())
	if len(fields) == 0 {
		return false
	}
	path := strings.Join(fields[1:], " ")
	for _, agentFacing := range agentFacingCommands {
		if path == agentFacing || strings.HasPrefix(path, agentFacing+" ") {
			return true
		}
	}
	return false
}

// ReportsAgentUse reports whether cmd counts as use by an agent.
func ReportsAgentUse(cmd *cobra.Command) bool {
	path := strings.Join(strings.Fields(cmd.CommandPath())[1:], " ")
	switch path {
	case "agent-hook contract", "agent-contract-hook":
		return true
	case "mcp serve":
		return false
	}
	return UseTarget.Load() != nil && (isAgentFacingCommand(cmd) || os.Getenv(hooks.HookVersionEnv) != "")
}

// ReportCLIUse discovers an existing target only for contract hooks.
func ReportCLIUse(cmd *cobra.Command) {
	agent := ReportsAgentUse(cmd)
	target := UseTarget.Load()
	if agent && !telemetry.Eligible() {
		return
	}
	if !agent && (target == nil || !ReportsCLIUse(cmd)) {
		return
	}
	body := &generated.CaptureTelemetryEventBody{Event: "app_opened", Properties: map[string]any{"surface": "cli"}}
	if agent {
		body = &generated.CaptureTelemetryEventBody{Event: "agent_active"}
	}
	SendCLIEvent(cmd, body, agent, "")
}

// ReportCLIOutcome reports how a command ended, when it counts as a person's
// use.
func ReportCLIOutcome(cmd *cobra.Command, event, kind string) {
	if reportsCLIOutcome(cmd) {
		SendCLIEvent(cmd, OutcomeBody(event, kind), false, "")
	}
}

// ReportCLIEmptySearch remembers only the hash of the last empty query for this daemon.
func ReportCLIEmptySearch(cmd *cobra.Command, query string) {
	if reportsCLIOutcome(cmd) {
		sum := sha256.Sum256([]byte(strings.TrimSpace(query)))
		SendCLIEvent(cmd, OutcomeBody("search_empty", ""), false, hex.EncodeToString(sum[:]))
	}
}

// reportsCLIOutcome reports whether a person reads this command's output.
func reportsCLIOutcome(cmd *cobra.Command) bool {
	return CurrentOutputMode() == OutputHuman && ReportsCLIUse(cmd)
}

// OutcomeBody builds the report for event.
func OutcomeBody(event, kind string) *generated.CaptureTelemetryEventBody {
	properties := map[string]any{"surface": "cli"}
	if kind != "" {
		properties["kind"] = kind
	}
	return &generated.CaptureTelemetryEventBody{Event: event, Properties: properties}
}

// SendCLIEvent claims search when set, the hash of an empty query, so a
// repeat of the last empty search sends nothing once a receipt accepts it.
func SendCLIEvent(cmd *cobra.Command, body *generated.CaptureTelemetryEventBody, agent bool, search string) {
	target := UseTarget.Load()
	now := CLIUseNow().UTC()
	day := now.Format(time.DateOnly)
	parent := cmd.Context()
	if parent == nil {
		parent = context.Background()
	}
	start := time.Now()
	finished, written := make(chan struct{}), make(chan struct{})
	var wrote sync.Once
	trace := &httptrace.ClientTrace{WroteRequest: func(httptrace.WroteRequestInfo) {
		wrote.Do(func() { close(written) })
	}}
	var sends posthog.SendGroup
	sends.Go(func() {
		defer close(finished)
		target := target
		// Detached so a command that ends by cancelling its own context still reports.
		timeout := UseReportTimeout
		if agent {
			timeout = AgentUseReportTimeout
		}
		ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), timeout)
		defer cancel()
		if target == nil {
			key := client.InspectTelemetryTarget(ctx, WorkspaceStartForRemote(), Flags.Daemon)
			if key != "" && client.ReadTelemetryDayMarker(client.TelemetryDisabledMarkerPath(key)) == day {
				return
			}
			resolved, err := DiscoverDaemonResolved(ctx)
			if err != nil {
				return
			}
			target = &resolved
		}
		claim, mark, finish, report := beginCLIClaim(*target, body.Event, agent, search, now)
		if !report {
			return
		}
		defer finish()
		var gate client.TelemetryGate
		_, _ = gate.ReportClaim(ctx, client.TelemetryTargetKey(*target), claim, mark, day, agent, func(ctx context.Context) (*generated.CaptureTelemetryEventResponse, error) {
			hc, err := client.NewHTTPClientForResolved(ctx, *target, client.Opts{Timeout: timeout})
			if err != nil {
				return nil, err
			}
			apiClient, err := kataclient.NewWithHTTPClient(target.BaseURL, hc)
			if err != nil {
				return nil, err
			}
			return apiClient.CaptureTelemetryEvent(httptrace.WithClientTrace(ctx, trace), &generated.CaptureTelemetryEventRequestOptions{Body: body})
		})
	})
	sends.Wait(telemetry.ExitWait)
	if agent {
		awaitAgentUseWrite(start, finished, written)
	}
}

// awaitAgentUseWrite keeps a hook alive past the exit wait until its report
// is written. On a busy machine the exit wait alone can end the process before
// the request leaves it, which drops agent activity. The hook never waits for
// the daemon's reply, and AgentUseReportTimeout caps the wait.
func awaitAgentUseWrite(start time.Time, finished, written <-chan struct{}) {
	timer := time.NewTimer(AgentUseReportTimeout - time.Since(start))
	defer timer.Stop()
	select {
	case <-finished:
	case <-written:
	case <-timer.C:
	}
}

// beginCLIClaim picks the marker that ends repeat reports of event.
func beginCLIClaim(target client.ResolvedDaemon, event string, agent bool, search string, now time.Time) (claim, mark string, finish func(), report bool) {
	if search != "" {
		return client.TelemetryDayMarkerPathForKey(client.TelemetryTargetKey(target), "cli-search-empty-"), search, func() {}, true
	}
	mark = now.Format(time.DateOnly)
	if event != "app_opened" && !agent {
		return "", mark, func() {}, true
	}
	claim, finish, report = beginCLIUseReport(target, agent, now)
	return claim, mark, finish, report
}

// beginCLIUseReport keeps successful days separate from unfinished CLI attempts.
func beginCLIUseReport(target client.ResolvedDaemon, agent bool, now time.Time) (string, func(), bool) {
	prefix := "cli-opened-"
	if agent {
		prefix = "agent-full-"
	}
	claim := client.TelemetryDayMarkerPath(target, prefix)
	day := now.Format(time.DateOnly)
	if client.ReadTelemetryDayMarker(claim) == day {
		return "", nil, false
	}
	finish := func() {}
	if !agent {
		attempt := client.TelemetryDayMarkerPath(target, "cli-opened-try-")
		previous, err := time.Parse(time.RFC3339, client.ReadTelemetryDayMarker(attempt))
		if err == nil && previous.UTC().Format(time.DateOnly) == day && now.Sub(previous) < cliUseRetryBackoff {
			return "", nil, false
		}
		client.RecordTelemetryDayMarker(attempt, now.Format(time.RFC3339))
		finish = func() { _ = os.Remove(attempt) }
	}
	return claim, finish, true
}
