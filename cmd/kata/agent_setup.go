package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kit/agenthook"
	"go.kenn.io/kit/agentsetup"
)

const agentSetupContractSuppliedElsewhere = "contract supplied elsewhere"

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

func agentSetupItems(name, workspace string) ([]agentsetup.Item, error) {
	return agentSetupItemsWithWarnings(name, workspace, nil)
}

func agentSetupItemsWithWarnings(name, workspace string, warn func(string)) ([]agentsetup.Item, error) {
	item := agentsetup.Item{Name: "hooks"}
	if name != "claude" && name != "codex" {
		item.Check = func(context.Context) (agentsetup.Status, error) {
			return agentsetup.Status{
				State: agentsetup.StateUnknown, Reason: "Hook inspection is unavailable for this agent",
				NextStep: "Inspect hooks in the agent",
			}, nil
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
	for _, kind := range kinds {
		probe, cancel := context.WithTimeout(ctx, 5*time.Second)
		result, err := agenthook.Check(probe, agenthook.Agent(name), setupHookRegistration(opts, kind, workspace))
		cancel()
		if err != nil {
			return agentsetup.Status{}, err
		}
		state := agentsetup.State(result.State)
		if state == agentsetup.StateForeign {
			// Kit calls a marked hook foreign when it has no record of writing
			// it. Kata writes its hooks itself and keeps no such record, so a
			// hook from another kata version or install path lands here. Kata's
			// installer rewrites every hook it classifies as its own, so the
			// hook is outdated, and setup repairs it.
			state, result.Reason = agentsetup.StateOutdated, "Kata hooks need updating"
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
		reason, nextStep := absentAgentHookStatus(name, absentKinds)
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

func absentAgentHookStatus(name string, absent []agentHookKind) (reason, nextStep string) {
	hasContract := slices.Contains(absent, contractHook)
	hasStart := slices.Contains(absent, attentionStartHook)
	hasEnd := slices.Contains(absent, attentionEndHook)
	switch {
	case hasContract && !hasStart && !hasEnd:
		return "contract hook is not installed", fmt.Sprintf("kata agent-hook install %s --contract-only", name)
	case !hasContract && hasStart && hasEnd:
		return "attention hooks are not installed", "kata agent setup"
	case !hasContract && hasStart:
		return "attention start hook is not installed", "kata agent setup"
	case !hasContract && hasEnd:
		return "attention end hook is not installed", "kata agent setup"
	case hasContract && hasStart:
		return "contract and attention start hooks are not installed", "kata agent setup"
	case hasContract && hasEnd:
		return "contract and attention end hooks are not installed", "kata agent setup"
	default:
		return "Kata hooks need updating", "kata agent setup"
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
		// Kata sets up hooks for Claude Code and Codex. Kit's own detection also
		// finds agents kata cannot inspect, which would fail the run for them.
		names := args
		if len(names) == 0 {
			for _, name := range []string{"claude", "codex"} {
				if _, err := exec.LookPath(name); err == nil {
					names = append(names, name)
				}
			}
			if len(names) == 0 {
				return errors.New("no supported agent found; install Claude Code or Codex, or name an agent")
			}
		}
		var warnings []string
		report, err := agentsetup.Run(cmd.Context(), agentsetup.Options{
			Agents: names, CheckOnly: check, SetupCommand: "kata agent setup", RepairCommand: "kata agent setup",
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
			return fmt.Errorf("%s", strings.ReplaceAll(err.Error(), "or pass --agent", "or name an agent"))
		}
		for _, warning := range warnings {
			cmd.PrintErrln(warning)
		}
		for i, row := range report.Rows {
			if names, ok := strings.CutPrefix(row.NextStep, "kata agent setup --agent "); ok {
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
