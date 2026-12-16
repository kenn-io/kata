package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kit/agenthook"
	"go.kenn.io/kit/agentsetup"
)

const (
	agentSetupContractSuppliedElsewhere = "contract supplied elsewhere"
	agentSetupOfflineNote               = "offline, cannot confirm runtime loading"
)

// agentSetupDetectable lists the agents that bare kata agent setup selects
// when their command is on PATH, in report order. Antigravity's command is agy.
var agentSetupDetectable = []string{"claude", "codex", "agy", "omp", "opencode"}

func detectedSetupAgents() []string {
	var names []string
	for _, name := range agentSetupDetectable {
		if _, err := exec.LookPath(name); err == nil {
			names = append(names, name)
		}
	}
	return names
}

// agentSetupHint names the agents on PATH that kata agent setup connects, or
// every agent it detects when none is installed.
func agentSetupHint() string {
	names := detectedSetupAgents()
	if len(names) == 0 {
		names = agentSetupDetectable
	}
	display := make([]string, len(names))
	for i, name := range names {
		display[i] = agentSetupDisplayName(name)
	}
	list := display[0]
	switch {
	case len(display) == 2:
		list = display[0] + " or " + display[1]
	case len(display) > 2:
		list = strings.Join(display[:len(display)-1], ", ") + ", or " + display[len(display)-1]
	}
	return "Run kata agent setup to connect " + list + ".\n"
}

// agentSetupInstallsNative reports whether kata agent setup installs this
// harness's owned user-scope adapter, beyond Claude Code and Codex hooks.
func agentSetupInstallsNative(name string) bool {
	return name == "omp" || name == "opencode"
}

func agentSetupOptions(name string) (nativeAgentHookOptions, error) {
	workspace, err := agentHookWorkspacePath()
	if err != nil {
		return nativeAgentHookOptions{}, err
	}
	return agentSetupOptionsInWorkspace(name, workspace)
}

func agentSetupOptionsInWorkspace(name, workspace string) (nativeAgentHookOptions, error) {
	dir := workspace
	targets, err := selectNativeAgentHookTargets([]string{name}, false, "user", "", dir)
	if err != nil {
		return nativeAgentHookOptions{}, err
	}
	if len(targets) == 0 {
		return nativeAgentHookOptions{}, fmt.Errorf("no hook target for %s", name)
	}
	opts := targets[0].options
	opts.Executable, _, err = resolveAgentHookExecutable("", defaultAgentHookExecutableEnv())
	if err != nil {
		return opts, err
	}
	prefs, err := config.ReadAgentHooksConfig()
	if err != nil {
		return opts, err
	}
	opts.Contract, opts.Attention = prefs.ContractEnabled(name), true
	opts.OwnershipMarkers = agentHookConfigOwnershipMarkers(agenthook.Agent(opts.Agent), opts.ConfigPath, opts.Executable)
	return opts, nil
}

func agentSetupRequiredKinds(opts nativeAgentHookOptions) []agentHookKind {
	if opts.Contract {
		return []agentHookKind{contractHook, attentionStartHook, attentionEndHook}
	}
	return []agentHookKind{attentionStartHook, attentionEndHook}
}

func setupHookRegistration(opts nativeAgentHookOptions, kind agentHookKind, workspace string) agenthook.InstallOptions {
	registration := kitAgentHookRegistration(opts, kind)
	registration.WorkspaceDir = workspace
	return registration
}

// portableAgentSetupExecutables keeps the spelling of existing portable hooks
// when the invoking process resolves them to this Kata binary. Kit still
// validates their registration, ownership, and runtime trust.
func portableAgentSetupExecutables(opts nativeAgentHookOptions) map[agentHookKind]string {
	agent := agenthook.Agent(opts.Agent)
	entries, err := inspectAgentHookEntries(agent, opts.ConfigPath)
	if err != nil {
		return nil // Kit reports invalid or inaccessible config in the check.
	}
	portable := make(map[agentHookKind]string)
	for _, entry := range entries {
		if entry.Kind == "" {
			continue
		}
		cmd, powershell := agentHookCommandForPlatform(agent, entry, runtime.GOOS)
		name, err := agentHookCommandExecutable(cmd, runtime.GOOS, powershell)
		if executable, _, execForm, _ := agentHookExecForm(agent, entry.Fields); execForm {
			name, err = executable, nil
		}
		if err != nil || (name != "kata" && name != "kata.exe") {
			continue
		}
		if path, err := exec.LookPath(name); err == nil && sameAgentHookFile(path, opts.Executable) {
			portable[entry.Kind] = name
		}
	}
	return portable
}

func agentSetupItems(name, workspace string) ([]agentsetup.Item, error) {
	return agentSetupItemsWithWarnings(name, workspace, nil)
}

func agentSetupItemsWithWarnings(name, workspace string, warn func(string)) ([]agentsetup.Item, error) {
	item := agentsetup.Item{Name: "hooks"}
	if name != "claude" && name != "codex" {
		capability, err := lookupAgentHookCapability(name)
		if err != nil {
			item.Check = func(context.Context) (agentsetup.Status, error) {
				return agentsetup.Status{
					State: agentsetup.StateUnknown, Reason: "Hook inspection is unavailable for this agent",
					NextStep: "kata agent-hook status",
				}, nil
			}
			return []agentsetup.Item{item}, nil
		}
		item.Check = func(ctx context.Context) (agentsetup.Status, error) {
			return checkOfflineAgentSetup(ctx, capability, workspace)
		}
		if agentSetupInstallsNative(capability.Name) {
			item.Install = func(ctx context.Context) error {
				status, err := checkOfflineAgentSetup(ctx, capability, workspace)
				if err != nil {
					return err
				}
				if status.State == agentsetup.StateOK {
					// An upgraded OpenCode runtime can outgrow an owned plugin that
					// still reads as configured offline; reject it as direct
					// installation does, leaving the files untouched.
					if capability.Name == "opencode" {
						opts, err := nativeAgentSetupOptions(capability, workspace)
						if err != nil {
							return err
						}
						_, _, err = resolveOwnedOpenCodeAPI(ctx, opts)
						return err
					}
					return nil
				}
				warnings, err := installNativeAgentSetup(ctx, capability, workspace)
				if err != nil {
					return err
				}
				if warn != nil {
					for _, warning := range warnings {
						warn(warning)
					}
				}
				return nil
			}
		}
		return []agentsetup.Item{item}, nil
	}
	opts, err := agentSetupOptionsInWorkspace(name, workspace)
	if err != nil {
		return nil, err
	}
	kinds := agentSetupRequiredKinds(opts)
	item.Install = func(ctx context.Context) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		status, err := checkAgentSetupWithOptions(ctx, name, workspace, opts, kinds)
		if err != nil {
			return err
		}
		if status.State == agentsetup.StateOK || status.State == agentsetup.StateUntrusted {
			return nil
		}
		plan, err := planKitAgentHooks(opts, false)
		if err != nil {
			return err
		}
		if _, err := publishNativeAgentHookPlan(plan); err != nil {
			return err
		}
		if warn != nil {
			for _, warning := range plan.Warnings {
				warn(warning)
			}
		}
		return nil
	}
	item.Check = func(ctx context.Context) (agentsetup.Status, error) {
		return checkAgentSetupWithOptions(ctx, name, workspace, opts, kinds)
	}
	return []agentsetup.Item{item}, nil
}

// nativeAgentSetupOptions selects what kata agent setup installs for an owned
// user-scope adapter, matching kata agent-hook install: the contract unless
// preferences disable it, plus every available attention direction.
func nativeAgentSetupOptions(capability agentHookCapability, workspace string) (nativeAgentHookOptions, error) {
	targets, err := selectNativeAgentHookTargets([]string{capability.Name}, false, "user", "", workspace)
	if err != nil {
		return nativeAgentHookOptions{}, err
	}
	if len(targets) == 0 {
		return nativeAgentHookOptions{}, fmt.Errorf("no hook target for %s", capability.Name)
	}
	opts := targets[0].options
	opts.Executable, _, err = resolveAgentHookExecutable("", defaultAgentHookExecutableEnv())
	if err != nil {
		return opts, err
	}
	prefs, err := config.ReadAgentHooksConfig()
	if err != nil {
		return opts, err
	}
	opts.Contract = capability.Contract && prefs.ContractEnabled(capability.Name)
	opts.Attention = capability.AttentionStart || capability.AttentionEnd
	return opts, nil
}

// resolveOwnedOpenCodeAPI picks the plugin API for setup: an owned
// installation keeps its SDK choice, which the runtime must still match, and a
// fresh one follows the installed runtime's version.
func resolveOwnedOpenCodeAPI(ctx context.Context, opts nativeAgentHookOptions) (api, warning string, err error) {
	opts.API = ""
	installed, err := planNativeAgentHooks(opts, false)
	if err != nil {
		return "", "", err
	}
	return resolveOpenCodeRuntimeAPI(ctx, installed.CurrentAPI)
}

// installNativeAgentSetup installs an owned user-scope adapter with the same
// selection as kata agent-hook install: the contract unless preferences
// disable it, plus every available attention direction. It returns the
// adapter's setup warnings.
func installNativeAgentSetup(ctx context.Context, capability agentHookCapability, workspace string) ([]string, error) {
	opts, err := nativeAgentSetupOptions(capability, workspace)
	if err != nil {
		return nil, err
	}
	var warnings []string
	if opts.Agent == "opencode" {
		var runtimeWarning string
		opts.API, runtimeWarning, err = resolveOwnedOpenCodeAPI(ctx, opts)
		if err != nil {
			return nil, err
		}
		if runtimeWarning != "" {
			warnings = append(warnings, runtimeWarning)
		}
	}
	plan, err := planNativeAgentHooks(opts, false)
	if err != nil {
		return nil, err
	}
	if _, err := publishNativeAgentHookPlan(plan); err != nil {
		return nil, err
	}
	return append(warnings, plan.Warnings...), nil
}

func checkAgentSetup(ctx context.Context, name string) (agentsetup.Status, error) {
	workspace, err := agentHookWorkspacePath()
	if err != nil {
		return agentsetup.Status{}, err
	}
	items, err := agentSetupItems(name, workspace)
	if err != nil {
		return agentsetup.Status{}, err
	}
	return items[0].Check(ctx)
}

func checkAgentSetupInWorkspace(ctx context.Context, name, workspace string) (agentsetup.Status, error) {
	if workspace == "" {
		return checkAgentSetup(ctx, name)
	}
	items, err := agentSetupItems(name, workspace)
	if err != nil {
		return agentsetup.Status{}, err
	}
	return items[0].Check(ctx)
}

func checkAgentSetupWithOptions(ctx context.Context, name, workspace string, opts nativeAgentHookOptions, kinds []agentHookKind) (agentsetup.Status, error) {
	status := agentsetup.Status{State: agentsetup.StateOK}
	var missingKinds, outdatedKinds []agentHookKind
	var missingReason string
	portable := portableAgentSetupExecutables(opts)
	for _, kind := range kinds {
		probe := ctx
		cancel := func() {}
		// Kit v0.64.1 bounds each Codex check at 28 seconds.
		if agenthook.Agent(name) != agenthook.AgentCodex {
			probe, cancel = context.WithTimeout(ctx, 5*time.Second)
		}
		checkOpts := opts
		if executable, ok := portable[kind]; ok {
			checkOpts.Executable = executable
		}
		result, err := agenthook.Check(probe, agenthook.Agent(name), setupHookRegistration(checkOpts, kind, workspace))
		cancel()
		if err != nil {
			return agentsetup.Status{}, err
		}
		state := agentsetup.State(result.State)
		if result.State == agenthook.CheckForeign {
			state = agentsetup.StateOutdated
		}
		if state == agentsetup.StateUntrusted {
			if status.State == agentsetup.StateOK {
				status.State, status.Reason, status.NextStep = state, result.Reason, result.NextStep
			}
			status.HookCount += result.HookCount
			if status.ConfigPath == "" {
				status.ConfigPath = result.ConfigPath
			}
			continue
		}
		status.HookCount += result.HookCount
		if status.ConfigPath == "" {
			status.ConfigPath = result.ConfigPath
		}
		switch state {
		case agentsetup.StateMissing:
			missingKinds = append(missingKinds, kind)
			if missingReason == "" {
				missingReason = result.Reason
			}
		case agentsetup.StateOutdated:
			outdatedKinds = append(outdatedKinds, kind)
		case agentsetup.StateOK:
		default:
			return agentsetup.Status{
				State: state, Reason: result.Reason, NextStep: result.NextStep,
				ConfigPath: result.ConfigPath, HookCount: result.HookCount,
			}, nil
		}
	}
	var absentKinds []agentHookKind
	if status.ConfigPath != "" && (status.HookCount > 0 || len(missingKinds) > 0) {
		entries, err := inspectAgentHookEntries(agenthook.Agent(name), status.ConfigPath)
		if err != nil {
			return agentsetup.Status{}, err
		}
		contract, start, end := kitAgentHookConfigured(agenthook.Agent(name), entries)
		owned := make(map[agentHookKind]bool, len(entries))
		for _, entry := range entries {
			if entry.Kind != "" {
				owned[entry.Kind] = true
			}
		}
		configured := map[agentHookKind]bool{
			contractHook:       contract,
			attentionStartHook: start,
			attentionEndHook:   end,
		}
		for _, kind := range kinds {
			if slices.Contains(missingKinds, kind) {
				if owned[kind] {
					outdatedKinds = append(outdatedKinds, kind)
				} else {
					absentKinds = append(absentKinds, kind)
				}
				continue
			}
			if !configured[kind] && !slices.Contains(outdatedKinds, kind) {
				outdatedKinds = append(outdatedKinds, kind)
			}
		}
	} else {
		absentKinds = missingKinds
	}
	if len(outdatedKinds) > 0 {
		return agentsetup.Status{
			State: agentsetup.StateOutdated, Reason: "Kata hooks need updating",
			NextStep: "kata agent setup", ConfigPath: status.ConfigPath, HookCount: status.HookCount,
		}, nil
	}
	if len(absentKinds) > 0 {
		if status.HookCount == 0 && len(absentKinds) == len(kinds) {
			reason := missingReason
			if !opts.Contract {
				reason = "attention hooks are not installed"
			} else if reason == "" {
				reason = "Kata hooks are not installed"
			}
			return agentsetup.Status{
				State: agentsetup.StateMissing, Reason: reason,
				NextStep: "kata agent setup", ConfigPath: status.ConfigPath, HookCount: 0,
			}, nil
		}
		reason, nextStep := absentAgentHookStatus(name, absentKinds, "kata agent setup")
		return agentsetup.Status{
			State: agentsetup.StateOutdated, Reason: reason,
			NextStep: nextStep, ConfigPath: status.ConfigPath, HookCount: status.HookCount,
		}, nil
	}
	if status.State == agentsetup.StateOK && !opts.Contract {
		status.Reason = agentSetupContractSuppliedElsewhere
	}
	return status, nil
}

func checkOfflineAgentSetup(ctx context.Context, capability agentHookCapability, workspace string) (agentsetup.Status, error) {
	if err := ctx.Err(); err != nil {
		return agentsetup.Status{}, err
	}
	prefs, err := config.ReadAgentHooksConfig()
	if err != nil {
		return agentsetup.Status{}, err
	}
	status, _, err := inspectOfflineAgentSetupWithPrefs(ctx, capability, workspace, prefs)
	return status, err
}

func inspectOfflineAgentSetupWithPrefs(ctx context.Context, capability agentHookCapability, workspace string, prefs config.AgentHooksConfig) (agentsetup.Status, bool, error) {
	if err := ctx.Err(); err != nil {
		return agentsetup.Status{}, false, err
	}
	targets, err := selectNativeAgentHookTargets([]string{capability.Name}, false, "user", "", workspace)
	if err != nil {
		return agentsetup.Status{
			State:    agentsetup.StateUnknown,
			Reason:   err.Error(),
			NextStep: fmt.Sprintf("kata agent-hook status %s", capability.Name),
		}, false, nil
	}
	if len(targets) == 0 {
		return agentsetup.Status{
			State:    agentsetup.StateUnknown,
			Reason:   fmt.Sprintf("no hook target for %s", capability.Name),
			NextStep: fmt.Sprintf("kata agent-hook status %s", capability.Name),
		}, false, nil
	}
	plan, user, err := inspectNativeAgentHookTarget(targets[0], workspace)
	owned := plan.hasOwnedHooks()
	if err != nil {
		return agentsetup.Status{
			State:      agentsetup.StateUnknown,
			Reason:     err.Error(),
			NextStep:   fmt.Sprintf("kata agent-hook status %s", capability.Name),
			ConfigPath: user.ConfigPath,
		}, owned, nil
	}
	wantContract := capability.Contract && prefs.ContractEnabled(capability.Name)
	var required, absent []agentHookKind
	if wantContract {
		required = append(required, contractHook)
		if !plan.CurrentContract {
			absent = append(absent, contractHook)
		}
	}
	if capability.AttentionStart {
		required = append(required, attentionStartHook)
		if !plan.CurrentAttentionStart {
			absent = append(absent, attentionStartHook)
		}
	}
	if capability.AttentionEnd {
		required = append(required, attentionEndHook)
		if !plan.CurrentAttentionEnd {
			absent = append(absent, attentionEndHook)
		}
	}
	hookCount := 0
	if plan.CurrentContract {
		hookCount++
	}
	if plan.CurrentAttentionStart {
		hookCount++
	}
	if plan.CurrentAttentionEnd {
		hookCount++
	}
	needsAttention := slices.Contains(absent, attentionStartHook) || slices.Contains(absent, attentionEndHook)
	repairCmd := offlineAgentInstallCommand(capability, wantContract, needsAttention)
	if hookCount > 0 && agentHookUsesKit(capability.Name) && offlineKitEntriesMissingExecutable(user.Entries, wantContract, capability) {
		return agentsetup.Status{
			State:      agentsetup.StateOutdated,
			Reason:     "Kata hooks need updating",
			NextStep:   repairCmd,
			ConfigPath: plan.Path,
			HookCount:  hookCount,
		}, owned, nil
	}
	if len(absent) == 0 {
		reason := agentSetupOfflineNote
		if capability.Contract && !wantContract {
			reason = agentSetupContractSuppliedElsewhere + "; " + agentSetupOfflineNote
		}
		return agentsetup.Status{
			State:      agentsetup.StateOK,
			Reason:     reason,
			ConfigPath: plan.Path,
			HookCount:  hookCount,
		}, owned, nil
	}
	if hookCount == 0 && len(absent) == len(required) {
		if owned {
			return agentsetup.Status{
				State:      agentsetup.StateOutdated,
				Reason:     "Kata hooks need updating",
				NextStep:   repairCmd,
				ConfigPath: plan.Path,
				HookCount:  0,
			}, true, nil
		}
		reason := "Kata hooks are not installed"
		if !wantContract {
			reason = "attention hooks are not installed"
		}
		return agentsetup.Status{
			State:      agentsetup.StateMissing,
			Reason:     reason,
			NextStep:   repairCmd,
			ConfigPath: plan.Path,
			HookCount:  0,
		}, false, nil
	}
	reason, nextStep := absentAgentHookStatus(capability.Name, absent, repairCmd)
	return agentsetup.Status{
		State:      agentsetup.StateOutdated,
		Reason:     reason,
		NextStep:   nextStep,
		ConfigPath: plan.Path,
		HookCount:  hookCount,
	}, owned, nil
}

func offlineAgentInstallCommand(capability agentHookCapability, wantContract, needsAttention bool) string {
	cmd := "kata agent-hook install " + capability.Name
	if capability.Contract && !wantContract {
		cmd += " --contract=false"
	}
	if capability.Name == "muse" && needsAttention {
		cmd += " --managed-attention"
	}
	return cmd
}

func offlineKitEntriesMissingExecutable(entries []agentHookStatusEntry, wantContract bool, capability agentHookCapability) bool {
	for _, entry := range entries {
		required := (entry.Kind == "contract" && wantContract) || (entry.Kind == "attention" && (capability.AttentionStart || capability.AttentionEnd))
		if required && !entry.ExecutableExists {
			return true
		}
	}
	return false
}

func absentAgentHookStatus(name string, absent []agentHookKind, repairCmd string) (reason, nextStep string) {
	hasContract := slices.Contains(absent, contractHook)
	hasStart := slices.Contains(absent, attentionStartHook)
	hasEnd := slices.Contains(absent, attentionEndHook)
	switch {
	case hasContract && !hasStart && !hasEnd:
		return "contract hook is not installed", fmt.Sprintf("kata agent-hook install %s --contract-only", name)
	case !hasContract && hasStart && hasEnd:
		return "attention hooks are not installed", repairCmd
	case !hasContract && hasStart:
		return "attention start hook is not installed", repairCmd
	case !hasContract && hasEnd:
		return "attention end hook is not installed", repairCmd
	case hasContract && hasStart:
		return "contract and attention start hooks are not installed", repairCmd
	case hasContract && hasEnd:
		return "contract and attention end hooks are not installed", repairCmd
	default:
		return "Kata hooks need updating", repairCmd
	}
}

func writeAgentSetupReportText(w io.Writer, report agentsetup.Report, checkCommand string) error {
	hasOKNote := slices.ContainsFunc(report.Rows, func(row agentsetup.Row) bool {
		return row.State == agentsetup.StateOK && row.HookCount > 0 && row.Reason != ""
	})
	if !hasOKNote {
		return report.WriteText(w, checkCommand)
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	failures := 0
	for _, row := range report.Rows {
		state, detail := string(row.State), row.Reason
		if row.State == agentsetup.StateUntrusted || row.State == agentsetup.StateModified {
			state = "needs you"
		}
		switch {
		case row.State == agentsetup.StateOK && row.ToolCount != nil:
			detail = fmt.Sprintf("%d tools", *row.ToolCount)
		case row.State == agentsetup.StateOK && row.HookCount > 0:
			detail = fmt.Sprintf("%s in %s", agentSetupCount(row.HookCount, "hook"), agentSetupHomePath(row.ConfigPath))
			if row.Reason != "" {
				detail += " (" + row.Reason + ")"
			}
		case row.State != agentsetup.StateOK:
			failures++
			if row.HookCount > 0 {
				detail = fmt.Sprintf("%s: %s", agentSetupCount(row.HookCount, "hook"), detail)
			}
			if row.NextStep != "" && detail != "" {
				detail += ": "
			}
			detail += row.NextStep
		}
		if _, err := fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", agentSetupTextCell(row.AgentName), agentSetupTextCell(row.Piece), agentSetupTextCell(state), agentSetupTextCell(detail)); err != nil {
			return err
		}
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	summary := "Done."
	if failures > 0 {
		summary = "Attention needed for " + agentSetupCount(failures, "step") + "."
	}
	if failures > 0 && checkCommand != "" {
		summary += fmt.Sprintf(" Run `%s` afterwards.", checkCommand)
	}
	_, err := fmt.Fprintln(w, summary)
	return err
}

func agentSetupTextCell(s string) string {
	return strings.NewReplacer("\n", " ", "\r", " ", "\t", " ", "\v", " ", "\f", " ", "\xff", " ").Replace(s)
}

func agentSetupCount(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

func agentSetupHomePath(path string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return path
	}
	if rel, err := filepath.Rel(home, path); err == nil && filepath.IsLocal(rel) {
		return "~/" + filepath.ToSlash(rel)
	}
	return path
}

func newAgentSetupCmd() *cobra.Command {
	var check bool
	cmd := &cobra.Command{Use: "setup [<harness>...]", Short: "Install and check agent hooks", RunE: func(cmd *cobra.Command, args []string) error {
		workspace, err := agentHookWorkspacePath()
		if err != nil {
			return err
		}
		agents := args
		detected := len(args) == 0
		if detected {
			agents = detectedSetupAgents()
			if len(agents) == 0 {
				return errors.New("no supported agent found on PATH. Install Claude Code, Codex, oh-my-pi, OpenCode, or Antigravity CLI, or name an agent")
			}
		}
		var warnings []string
		report, err := agentsetup.Run(cmd.Context(), agentsetup.Options{
			Agents: agents, CheckOnly: check, SetupCommand: "kata agent setup", RepairCommand: "kata agent setup",
			Items: func(name string) ([]agentsetup.Item, error) {
				items, err := agentSetupItemsWithWarnings(name, workspace, func(warning string) {
					warnings = append(warnings, warning)
				})
				if err != nil || !check {
					return items, err
				}
				for i := range items {
					items[i].Install = nil
				}
				return items, nil
			},
		})
		if err != nil {
			return err
		}
		for _, warning := range warnings {
			cmd.PrintErrln(warning)
		}
		// Kit names the selected agents in setup commands; detection repeats
		// as plain kata agent setup.
		selectedSetup := "kata agent setup --agent " + strings.Join(agents, ",")
		for i, row := range report.Rows {
			if row.AgentName == row.Agent {
				report.Rows[i].AgentName = agentSetupDisplayName(row.Agent)
			}
			if detected {
				report.Rows[i].NextStep = strings.ReplaceAll(row.NextStep, selectedSetup, "kata agent setup")
			} else if names, ok := strings.CutPrefix(row.NextStep, "kata agent setup --agent "); ok {
				report.Rows[i].NextStep = "kata agent setup " + strings.ReplaceAll(names, ",", " ")
			}
		}
		if currentOutputMode() == outputJSON {
			err = emitJSON(cmd.OutOrStdout(), report)
		} else {
			err = writeAgentSetupReportText(cmd.OutOrStdout(), report, "kata agent setup --check")
		}
		if err != nil {
			return err
		}
		if report.ExitCode() != 0 {
			return &cliError{Kind: kindChecksFailed, ExitCode: 1, Message: "agent setup needs attention"}
		}
		return nil
	}}
	cmd.Flags().BoolVar(&check, "check", false, "Check readiness without installing hooks")
	return cmd
}

func newAgentCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "agent", Short: "Set up coding agents"}
	cmd.AddCommand(newAgentSetupCmd())
	return cmd
}
