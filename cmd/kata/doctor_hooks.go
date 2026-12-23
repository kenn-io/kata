package main

import (
	"context"
	"fmt"
	"net/http"
	"os/exec"

	"go.kenn.io/kata/internal/agentsview"
	"go.kenn.io/kata/internal/diagnostics"
	kataapi "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

func (s *doctorState) hookChecks(ctx context.Context, apiClient *kataapi.Client) {
	var h generated.Hooks
	var usage generated.DoctorAgentsView
	s.add("daemon.hooks", "hooks", func() diagnostics.Check {
		if apiClient == nil {
			return skippedDoctorCheck("Daemon connection could not be verified")
		}
		response, err := apiClient.DoctorWithResponse(ctx)
		status := 0
		if response != nil {
			status = response.StatusCode
		}
		if err == nil && response != nil && status == http.StatusOK && response.JSON200 != nil && response.JSON200.Agentsview != nil {
			usage = *response.JSON200.Agentsview
		}
		if err != nil || response == nil || status != http.StatusOK || response.JSON200 == nil || !response.JSON200.Hooks.Available {
			return diagnostics.Check{Status: diagnostics.StatusWarn, Summary: "Live hook diagnostics are unsupported, unavailable or not visible to this principal", Details: doctorHTTPStatus(status), Fix: "Use operator credentials and a daemon with hook diagnostics support; custom hook sinks may not provide diagnostics."}
		}
		h = response.JSON200.Hooks
		check := diagnostics.Check{Status: diagnostics.StatusOK, Summary: "Active hook executables and working directories are available to the daemon"}
		if len(h.Hooks) == 0 {
			check.Status, check.Summary = diagnostics.StatusInfo, "Selected daemon has no active hooks"
		}
		for _, hook := range h.Hooks {
			if !hook.ExecutableAvailable {
				check.Status = diagnostics.StatusFail
				check.Details = append(check.Details, fmt.Sprintf("hook %d command %q is unavailable to the daemon", hook.Index, hook.Command))
				if _, err := exec.LookPath(hook.Command); err == nil {
					check.Details = append(check.Details, "The invoking CLI can find this command; compare the daemon's PATH and filesystem with the invoking shell.")
				}
			}
			if !hook.WorkingDirectoryAvailable {
				check.Status = diagnostics.StatusFail
				check.Details = append(check.Details, fmt.Sprintf("hook %d working directory is unavailable to the daemon", hook.Index))
			}
		}
		if check.Status == diagnostics.StatusFail {
			check.Summary = "Active hooks have unavailable executables or working directories"
			check.Fix = "Correct hook commands, working directories or the daemon's PATH on the daemon host; explicitly reload hooks after changing configuration."
		}
		return check
	})
	s.add("daemon.agentsview", "integration", func() diagnostics.Check { return doctorAgentsView(string(usage.State), usage.APIVersion) })
	s.add("daemon.hook_queue", "hooks", func() diagnostics.Check {
		if !h.Available {
			return skippedDoctorCheck("Live hook diagnostics are unavailable")
		}
		check := diagnostics.Check{Status: diagnostics.StatusOK, Summary: "Hook queue reports no dropped events or saturation", Details: []string{fmt.Sprintf("queued: %d/%d; in flight: %d; dropped since daemon start: %d", h.QueueLength, h.QueueCapacity, h.InFlight, h.Dropped)}}
		if h.Dropped > 0 || (h.QueueCapacity > 0 && h.QueueLength >= h.QueueCapacity) {
			check.Status, check.Summary = diagnostics.StatusWarn, "Hook queue is saturated or has dropped events since daemon start"
			check.Fix = "Inspect hook execution time and daemon logs; reduce hook latency or tune hook queue capacity."
		}
		return check
	})
	s.add("daemon.hook_runs", "hooks", func() diagnostics.Check {
		if !h.Available {
			return skippedDoctorCheck("Live hook diagnostics are unavailable")
		}
		check := diagnostics.Check{Status: diagnostics.StatusOK, Summary: "No hook failures from the last seven days were found in scanned history", Details: []string{fmt.Sprintf("recent runs found: %d; failures: %d; scan truncated: %t; history read errors: %t", h.RecentRuns, h.RecentFailures, h.HistoryTruncated, h.HistoryIncomplete)}}
		if h.RecentRuns == 0 {
			check.Status, check.Summary = diagnostics.StatusInfo, "No hook runs from the last seven days were found in scanned history"
		}
		if h.HistoryTruncated {
			check.Status, check.Summary = diagnostics.StatusInfo, "Hook history scan reached its limit; counts cover only scanned records"
		}
		if h.RecentFailures > 0 || h.HistoryIncomplete {
			check.Status, check.Summary = diagnostics.StatusWarn, "Scanned hook history has recent failures or could not be fully read"
			check.Fix = "Inspect retained hook run logs on the daemon host; historical indices do not identify the current hook configuration."
		}
		return check
	})
}

func doctorAgentsView(state string, version *int64) diagnostics.Check {
	result := diagnostics.Check{Status: diagnostics.StatusWarn, Details: []string{"Raw session IDs require AgentsView v0.47.0 or newer."}}
	switch state {
	case "off":
		result.Status = diagnostics.StatusInfo
		result.Summary = "AgentsView usage: off"
	case "ok":
		result.Status = diagnostics.StatusOK
		result.Summary = "AgentsView usage: ok"
	case "unauthorized":
		result.Summary = "AgentsView usage: unauthorized"
		result.Fix = "Repair the configured AgentsView token on the daemon host."
	case "unreachable":
		result.Summary = "AgentsView usage: unreachable"
		result.Fix = "Check the configured AgentsView URL and connectivity from the daemon host."
	case "unsupported_version":
		result.Summary = "AgentsView API version is not supported"
		if version != nil {
			result.Summary = fmt.Sprintf("AgentsView API %d is not supported (supported: %d or newer)", *version, agentsview.MinAPIVersion)
		}
		result.Fix = "Update AgentsView to v0.47.0 or newer."
	case "not_agentsview":
		result.Summary = "AgentsView usage: not AgentsView"
		result.Fix = "Select a valid AgentsView base URL running v0.47.0 or newer."
	default:
		result.Status = diagnostics.StatusInfo
		result.Summary = "AgentsView usage: unavailable from selected daemon"
	}
	return result
}
