package setupcmd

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
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/kit/agenthook"
	"go.kenn.io/kit/agentmcp"
	"go.kenn.io/kit/agentsetup"
	"go.kenn.io/kit/pathenv"
	"go.kenn.io/kit/pathresolve"
	"go.kenn.io/kit/tui/termtext"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/config"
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
		if _, err := pathenv.LookPath(name); err == nil {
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

func matchesPortableAgentExecutable(name, executable string) bool {
	if name != "kata" && name != "kata.exe" {
		return false
	}
	path, err := exec.LookPath(name)
	return err == nil && sameAgentHookFile(path, executable)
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
		if err == nil && matchesPortableAgentExecutable(name, opts.Executable) {
			portable[entry.Kind] = name
		}
	}
	return portable
}

// A foreign duplicate must not hide a stale owned registration from Kit's check.
func healthyAgentSetupDuplicates(opts nativeAgentHookOptions, entries []agentHookEntry, portable map[agentHookKind]string) (map[agentHookKind]bool, error) {
	healthy := make(map[agentHookKind]bool)
	foreign := make(map[agentHookKind]bool)
	for _, entry := range entries {
		if entry.ForeignKind != "" {
			foreign[entry.ForeignKind] = true
		}
	}
	if len(foreign) == 0 {
		return healthy, nil
	}
	dir, err := os.MkdirTemp("", "kata-setup-check-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	ownedEntries := slices.DeleteFunc(slices.Clone(entries), func(entry agentHookEntry) bool { return entry.ForeignKind != "" })
	contract, start, end := kitAgentHookConfigured(agenthook.Agent(opts.Agent), entries)
	configured := map[agentHookKind]bool{contractHook: contract, attentionStartHook: start, attentionEndHook: end}
	for kind := range foreign {
		checkOpts := opts
		if executable, ok := portable[kind]; ok {
			checkOpts.Executable = executable
		}
		checkOpts.OwnershipMarkers = agentHookOwnershipMarkers(agenthook.Agent(opts.Agent), opts.ConfigPath, checkOpts.Executable, ownedEntries)
		registration := kitAgentHookRegistration(checkOpts, kind)
		registration.ConfigPath = filepath.Join(dir, string(kind))
		result, err := agenthook.PlanInstall(agenthook.Agent(opts.Agent), registration)
		if err != nil {
			return nil, err
		}
		expected, err := parseAgentHookEntries(agenthook.Agent(opts.Agent), result.Data)
		if err != nil {
			return nil, err
		}
		healthy[kind] = configured[kind] && ownedAgentHookEntriesMatch(entries, expected, kind)
	}
	return healthy, nil
}

func agentSetupItems(name, workspace string) ([]agentsetup.Item, error) {
	return agentSetupItemsWithWarnings(name, workspace, false, nil)
}

func agentSetupItemsWithWarnings(name, workspace string, mcp bool, warn func(string)) ([]agentsetup.Item, error) {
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
				// Offline status only counts hooks. Replan to repair stale
				// executables and missing package files on an existing install.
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
		entries, err := inspectAgentHookEntries(agenthook.Agent(name), opts.ConfigPath)
		if err != nil {
			return err
		}
		healthy, err := healthyAgentSetupDuplicates(opts, entries, portableAgentSetupExecutables(opts))
		if err != nil {
			return err
		}
		repairOpts := opts
		repairOpts.SkipKinds = make(map[agentHookKind]bool)
		for _, entry := range entries {
			if entry.ForeignKind != "" && healthy[entry.ForeignKind] {
				repairOpts.SkipKinds[entry.ForeignKind] = true
			}
		}
		plan, err := planKitAgentHooks(repairOpts, false)
		if err != nil {
			return err
		}
		if len(plan.Foreign) > 0 {
			return fmt.Errorf("%w: hook managed by %s; use %s --replace", agenthook.ErrForeignHook, plan.Foreign[0].ManagedBy, offlineAgentInstallCommand(agentHookCapability{Name: name, Contract: true}, opts.Contract, false))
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
	items := []agentsetup.Item{item}
	if mcp {
		server := agentmcp.Server{Command: opts.Executable, Args: []string{"mcp", "serve"}}
		if name == "codex" {
			server.EnvVars = []string{"KATA_DSN", "KATA_DB", "KATA_SERVER", "KATA_AUTH_TOKEN", "KATA_AUTH_TOKEN_FILE", "KATA_ALLOW_INSECURE", "KATA_TRUST_PRIVATE_NETWORK", "KATA_POSTGRES_SCHEMA", "KATA_POSTGRES_SCHEMA_MODE", "KATA_POSTGRES_SCHEMA_OWNER", "KATA_POSTGRES_ALLOW_INSECURE"}
			if home := os.Getenv("KATA_HOME"); home != "" {
				abs, err := codexMCPHome(home)
				if err != nil {
					return nil, fmt.Errorf("resolve KATA_HOME: %w", err)
				}
				server.Env = map[string]string{"KATA_HOME": abs}
			}
		}
		mcpItem := agentsetup.MCP(name, "kata", server)
		install := mcpItem.Install
		mcpItem.Install = func(ctx context.Context) (err error) {
			path, err := agentmcp.ConfigPath(agentmcp.Agent(name))
			if err != nil {
				return err
			}
			lock, err := lockNativeAgentFile(path)
			if err != nil {
				return err
			}
			defer func() { err = errors.Join(err, lock.Unlock()) }()
			return install(ctx)
		}
		items = append(items, mcpItem)
	}
	return items, nil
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
	opts.KeepPortableExecutable = true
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
	if err := ctx.Err(); err != nil {
		return nil, err
	}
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
	changed, err := publishNativeAgentHookPlan(plan)
	if err != nil {
		return nil, err
	}
	if !changed {
		return warnings, nil
	}
	return append(warnings, plan.Warnings...), nil
}

func codexMCPHome(home string) (string, error) {
	if filepath.VolumeName(home) != "" || (len(home) > 0 && os.IsPathSeparator(home[0])) {
		return filepath.Abs(home)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	cwd, err = pathresolve.EvalSymlinks(cwd)
	if err != nil {
		return "", err
	}
	return filepath.Join(cwd, home), nil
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

// checkAgentHook is a variable so that tests can replace the agent.
var checkAgentHook = agenthook.Check

func checkAgentSetupWithOptions(ctx context.Context, name, workspace string, opts nativeAgentHookOptions, kinds []agentHookKind) (agentsetup.Status, error) {
	status := agentsetup.Status{State: agentsetup.StateOK}
	var missingKinds, outdatedKinds, foreignKinds []agentHookKind
	var missingReason string
	portable := portableAgentSetupExecutables(opts)
	for _, kind := range kinds {
		probe := ctx
		cancel := func() {}
		// Kit bounds each Codex check itself, because its first start is slow.
		if agenthook.Agent(name) != agenthook.AgentCodex {
			probe, cancel = context.WithTimeout(ctx, 5*time.Second)
		}
		checkOpts := opts
		if executable, ok := portable[kind]; ok {
			checkOpts.Executable = executable
		}
		result, err := checkAgentHook(probe, agenthook.Agent(name), setupHookRegistration(checkOpts, kind, workspace))
		cancel()
		if err != nil {
			return agentsetup.Status{}, err
		}
		state := agentsetup.State(result.State)
		if result.State == agenthook.CheckForeign {
			foreignKinds = append(foreignKinds, kind)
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
	var entries []agentHookEntry
	if status.ConfigPath != "" && (status.HookCount > 0 || len(missingKinds) > 0 || len(foreignKinds) > 0) {
		var err error
		entries, err = inspectAgentHookEntries(agenthook.Agent(name), status.ConfigPath)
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
		// Kit may report a foreign duplicate before validating the owned entry.
		healthy, err := healthyAgentSetupDuplicates(opts, entries, portable)
		if err != nil {
			return agentsetup.Status{}, err
		}
		outdatedKinds = slices.DeleteFunc(outdatedKinds, func(kind agentHookKind) bool { return healthy[kind] })
		missingKinds = slices.DeleteFunc(missingKinds, func(kind agentHookKind) bool { return healthy[kind] })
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
	for _, entry := range entries {
		if entry.ForeignKind != "" && (slices.Contains(absentKinds, entry.ForeignKind) || slices.Contains(outdatedKinds, entry.ForeignKind)) {
			cmd := offlineAgentInstallCommand(agentHookCapability{Name: name, Contract: true}, opts.Contract, false) + " --replace"
			return agentsetup.Status{State: agentsetup.StateForeign, Reason: fmt.Sprintf("%s hook managed by %s", entry.Event, entry.ManagedBy), NextStep: cmd, ConfigPath: opts.ConfigPath}, nil
		}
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
	moved := agentHookUsesKit(capability.Name) && offlineKitEntriesMissingExecutable(user.Entries, wantContract, capability)
	if entry, ok := offlineBlockingForeignHook(plan.Foreign, required, absent, moved || needsAttention); ok {
		return agentsetup.Status{State: agentsetup.StateForeign, Reason: fmt.Sprintf("%s hook managed by %s", entry.Event, entry.ManagedBy), NextStep: repairCmd + " --replace", ConfigPath: plan.Path, HookCount: hookCount}, true, nil
	}
	if hookCount > 0 && moved {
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

// offlineBlockingForeignHook returns another manager's hook that would stop the
// advised repair. A full install writes every required hook, so any of them blocks it.
func offlineBlockingForeignHook(foreign []agentHookEntry, required, absent []agentHookKind, fullInstall bool) (agentHookEntry, bool) {
	for _, entry := range foreign {
		if slices.Contains(absent, entry.ForeignKind) || (fullInstall && slices.Contains(required, entry.ForeignKind)) {
			return entry, true
		}
	}
	return agentHookEntry{}, false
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
		if required && entry.ManagedBy == "" && !entry.ExecutableExists {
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
	rows := make([][]string, 0, len(report.Rows))
	wordBreaks := strings.NewReplacer("\r", " ", "\v", " ", "\f", " ")
	failures := 0
	for _, row := range report.Rows {
		reason := termtext.SanitizeLine(wordBreaks.Replace(row.Reason))
		state, detail := string(row.State), reason
		if row.State == agentsetup.StateUntrusted || row.State == agentsetup.StateModified {
			state = "needs you"
		}
		switch {
		case row.State == agentsetup.StateOK && row.ToolCount != nil:
			detail = fmt.Sprintf("%d tools", *row.ToolCount)
		case row.State == agentsetup.StateOK && row.HookCount > 0:
			detail = fmt.Sprintf("%s in %s", agentSetupCount(row.HookCount, "hook"), agentSetupHomePath(row.ConfigPath))
			if reason != "" {
				detail += " (" + reason + ")"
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
		rows = append(rows, []string{row.AgentName, row.Piece, state, detail})
	}
	if err := termtext.WriteTable(w, rows); err != nil {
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

func validateAgentSetupMCPWorkspace(workspace string) error {
	if cli.Flags.Workspace == "" {
		return nil
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	current, err := discoverAgentHookWorkspace(cwd)
	if err != nil {
		return err
	}
	selected, err := discoverAgentHookWorkspace(workspace)
	if err != nil {
		return err
	}
	if !sameAgentHookFile(current, selected) {
		return fmt.Errorf("MCP setup requires the current directory and --workspace to resolve to the same workspace; run setup from the selected directory")
	}
	return nil
}

func newAgentSetupCmd() *cobra.Command {
	var check, mcp bool
	cmd := &cobra.Command{Use: "setup [<harness>...]", Short: "Install and check agent hooks and optional MCP server", Args: cobra.ArbitraryArgs, RunE: func(cmd *cobra.Command, args []string) error {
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
		if mcp {
			if err := validateAgentSetupMCPWorkspace(workspace); err != nil {
				return err
			}
		}
		setup := "kata agent setup"
		repair := setup
		if mcp {
			setup += " --mcp"
			repair = "" // Let Kit include the selected agents in the MCP repair command.
		}
		var warnings []string
		report, err := agentsetup.Run(cmd.Context(), agentsetup.Options{
			Agents: agents, CheckOnly: check, SetupCommand: setup, RepairCommand: repair,
			Items: func(name string) ([]agentsetup.Item, error) {
				if mcp && len(args) > 0 && name != "claude" && name != "codex" {
					return nil, fmt.Errorf("MCP setup is only supported for claude and codex; %s is unsupported", name)
				}
				items, err := agentSetupItemsWithWarnings(name, workspace, mcp, func(warning string) {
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
		if mcp && !slices.ContainsFunc(report.Rows, func(row agentsetup.Row) bool { return row.Piece == "mcp kata" }) {
			agent := report.Rows[0]
			report.Rows = append(report.Rows, agentsetup.Row{
				Agent: agent.Agent, AgentName: agent.AgentName, Piece: "mcp kata",
				State:    agentsetup.StateMissing,
				Reason:   "MCP setup requires Claude Code or Codex",
				NextStep: "Install Claude Code or Codex, or name a supported agent",
			})
		}
		for _, warning := range warnings {
			cmd.PrintErrln(warning)
		}
		// Kit names the selected agents in setup commands; detection repeats
		// as plain kata agent setup.
		selectedSetup := setup + " --agent " + strings.Join(agents, ",")
		for i, row := range report.Rows {
			if row.AgentName == row.Agent {
				report.Rows[i].AgentName = agentSetupDisplayName(row.Agent)
			}
			if mcp && row.NextStep == "kata agent setup" {
				report.Rows[i].NextStep = setup
				if len(args) > 0 {
					report.Rows[i].NextStep += " " + strings.Join(args, " ")
				}
			}
			if detected {
				report.Rows[i].NextStep = strings.ReplaceAll(report.Rows[i].NextStep, selectedSetup, setup)
			} else if prefix, names, ok := strings.Cut(report.Rows[i].NextStep, setup+" --agent "); ok {
				report.Rows[i].NextStep = prefix + setup + " " + strings.ReplaceAll(names, ",", " ")
				report.Rows[i].NextStep = strings.TrimPrefix(report.Rows[i].NextStep, "kata agent setup; ")
			}
		}
		if cli.CurrentOutputMode() == cli.OutputJSON {
			err = cli.EmitJSON(cmd.OutOrStdout(), report)
		} else {
			checkCommand := setup + " --check"
			if mcp && len(args) > 0 {
				checkCommand += " " + strings.Join(args, " ")
			}
			err = writeAgentSetupReportText(cmd.OutOrStdout(), report, checkCommand)
		}
		if err != nil {
			return err
		}
		if report.ExitCode() != 0 {
			return &cli.Error{Kind: cli.KindChecksFailed, ExitCode: 1, Message: "agent setup needs attention"}
		}
		return nil
	}}
	cmd.Flags().BoolVar(&check, "check", false, "Check readiness without installing anything")
	cmd.Flags().BoolVar(&mcp, "mcp", false, "Also register or check kata mcp serve for Claude Code and Codex")
	return cmd
}

// NewAgentCmd builds `kata agent`.
func NewAgentCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "agent", Short: "Set up coding agents"}
	cmd.AddCommand(newAgentSetupCmd())
	return cmd
}
