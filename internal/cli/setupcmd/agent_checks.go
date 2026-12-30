package setupcmd

import (
	"context"
	"fmt"
	"os/exec"
	"slices"

	"go.kenn.io/kit/agenthook"
	"go.kenn.io/kit/agentsetup"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/diagnostics"
)

// AgentChecks reports for `kata doctor` whether each coding agent is connected
// to the workspace.
func AgentChecks(ctx context.Context, workspace string) []diagnostics.Check {
	installedOthers := doctorInstalledOtherAgents(ctx, workspace)
	hasOtherAgents := slices.ContainsFunc(installedOthers, func(check diagnostics.Check) bool {
		return check.Status != diagnostics.StatusFail
	})
	checks := make([]diagnostics.Check, 0, 2+len(installedOthers))
	for _, name := range []string{"claude", "codex"} {
		checks = append(checks, diagnostics.Run("agent."+name, "agent", func() diagnostics.Check {
			return doctorPrimaryAgentInWorkspace(ctx, name, workspace, hasOtherAgents)
		}))
	}
	return append(checks, installedOthers...)
}

func doctorAgent(ctx context.Context, name string) diagnostics.Check {
	return doctorAgentInWorkspace(ctx, name, "")
}

func doctorAgentInWorkspace(ctx context.Context, name, workspace string) diagnostics.Check {
	return doctorPrimaryAgentInWorkspace(ctx, name, workspace, false)
}

func doctorPrimaryAgentInWorkspace(ctx context.Context, name, workspace string, hasOtherAgents bool) diagnostics.Check {
	display := agentSetupDisplayName(name)
	if _, err := exec.LookPath(name); err != nil {
		return diagnostics.Check{Status: diagnostics.StatusInfo, Summary: display + " is not installed"}
	}
	if hasOtherAgents && !agentUserConfigExists(name, workspace) {
		return diagnostics.Check{Status: diagnostics.StatusInfo, Summary: display + " is not configured (other agent hooks are installed)"}
	}
	status, err := checkAgentSetupInWorkspace(ctx, name, workspace)
	if err != nil {
		return diagnostics.Check{Status: diagnostics.StatusFail, Summary: display + ": " + err.Error()}
	}
	return doctorCheckFromSetupStatus(display, status)
}

func doctorInstalledOtherAgents(ctx context.Context, workspace string) []diagnostics.Check {
	if workspace == "" {
		var err error
		workspace, err = agentHookWorkspacePath()
		if err != nil {
			return nil
		}
	}
	prefs, err := config.ReadAgentHooksConfig()
	if err != nil {
		return nil
	}
	var installed []diagnostics.Check
	for _, capability := range agentHookCapabilities() {
		if capability.Name == "claude" || capability.Name == "codex" {
			continue
		}
		var include bool
		check := diagnostics.Run("agent."+capability.Name, "agent", func() diagnostics.Check {
			status, owned, err := inspectOfflineAgentSetupWithPrefs(ctx, capability, workspace, prefs)
			if err != nil || (status.State != agentsetup.StateOK && status.HookCount == 0 && !owned) {
				return diagnostics.Check{}
			}
			include = true
			return doctorCheckFromSetupStatus(agentSetupDisplayName(capability.Name), status)
		})
		if include || check.Status == diagnostics.StatusFail {
			installed = append(installed, check)
		}
	}
	return installed
}

func doctorCheckFromSetupStatus(display string, status agentsetup.Status) diagnostics.Check {
	result := diagnostics.Check{Status: diagnostics.StatusWarn, Summary: display + ": " + status.Reason, Fix: status.NextStep}
	switch status.State {
	case agentsetup.StateOK:
		result.Status = diagnostics.StatusOK
		result.Summary = display + ": Kata hooks are ready"
		if status.Reason != "" {
			result.Summary += " (" + status.Reason + ")"
		}
	case agentsetup.StateUntrusted:
		result.Summary = fmt.Sprintf("%s: %d Kata hooks wait for review", display, status.HookCount)
	}
	return result
}

func agentUserConfigExists(name, workspace string) bool {
	path, err := agentHookScopePath(name, "user", workspace)
	if err != nil {
		return false
	}
	configured, err := nativeAgentHookConfigurationExists(name, "user", path)
	return err != nil || configured
}

func agentSetupDisplayName(name string) string {
	lookup := name
	switch name {
	case "antigravity":
		lookup = string(agenthook.AgentAgy)
	case "omp":
		// Kit names omp by its command; people know it as oh-my-pi.
		return "oh-my-pi"
	}
	if profile, ok := agenthook.LookupProfile(agenthook.Agent(lookup)); ok && profile.DisplayName != "" {
		return profile.DisplayName
	}
	switch name {
	case "amp":
		return "Amp"
	case "openclaw":
		return "OpenClaw"
	case "kimi-code":
		return "Kimi Code"
	case "kimi":
		return "Kimi"
	case "grok":
		return "Grok"
	case "zcode":
		return "ZCode"
	default:
		return name
	}
}
