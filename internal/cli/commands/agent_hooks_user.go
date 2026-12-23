package commands

import (
	"fmt"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/kit/agenthook"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/textsafe"
)

func contractRegistrationHook(agent agenthook.Agent) agenthook.Hook {
	if agent == agenthook.AgentHermes {
		return agenthook.Hook{Event: agenthook.EventUserPromptSubmit, Timeout: 10 * time.Second}
	}
	hook := agenthook.Hook{Event: agenthook.EventSessionStart, Timeout: 10 * time.Second}
	if agent == agenthook.AgentCodex {
		hook.Matcher = codexContractSessionStartMatcher
	}
	return hook
}

const codexAgentHookTrustNote = "Codex runs new hooks only after you trust them: open Codex and run /hooks."

type agentHookSelection struct {
	Contract  bool `json:"contract"`
	Attention bool `json:"attention"`
}
type agentHookMutationChange struct {
	Path   string `json:"path"`
	Action string `json:"action"`
}

type agentHookMutation struct {
	Scope      string                     `json:"scope,omitempty"`
	Selected   *agentHookSelection        `json:"selected,omitempty"`
	Before     *agentHookConfigured       `json:"before,omitempty"`
	After      *agentHookConfigured       `json:"after,omitempty"`
	Changes    *[]agentHookMutationChange `json:"changes,omitzero"`
	API        string                     `json:"api,omitempty"`
	Harness    string                     `json:"harness"`
	ConfigPath string                     `json:"config_path"`
	Changed    bool                       `json:"changed"`
	State      string                     `json:"state"`
	Reason     string                     `json:"reason"`
	Warnings   []string                   `json:"warnings"`
	foreign    bool                       // Reason names another manager's hook.
}

func validateAgentHookConfigFlag(cmd *cobra.Command, config string) error {
	if cmd.Flags().Changed("config") && config == "" {
		return agentHookUsage("--config must not be empty")
	}
	return nil
}

func agentHookUserCompletion(single bool) func(*cobra.Command, []string, string) ([]string, cobra.ShellCompDirective) {
	return func(_ *cobra.Command, args []string, prefix string) ([]string, cobra.ShellCompDirective) {
		if single && len(args) > 0 {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		return nativeHookNames(prefix, args), cobra.ShellCompDirectiveNoFileComp
	}
}

func newAgentHooksUninstallCmd() *cobra.Command { return newNativeAgentHooksMutationCmd(true) }

func printAgentHookMutations(cmd *cobra.Command, verb string, dryRun bool, results []agentHookMutation) error {
	if cli.CurrentOutputMode() == cli.OutputJSON {
		return cli.EmitJSON(cmd.OutOrStdout(), struct {
			Action  string              `json:"action"`
			DryRun  bool                `json:"dry_run"`
			Results []agentHookMutation `json:"results"`
		}{verb, dryRun, results})
	}
	if cli.Flags.Quiet {
		return nil
	}
	for _, result := range results {
		if cli.CurrentOutputMode() == cli.OutputAgent {
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "harness=%s config_path=%s state=%s changed=%t reason=%s dry_run=%t\n", cli.AgentValue(result.Harness), cli.AgentValue(result.ConfigPath), result.State, result.Changed, cli.AgentValue(result.Reason), dryRun); err != nil {
				return err
			}
		} else {
			state := result.State
			if dryRun {
				switch state {
				case "installed":
					state = "would install"
				case "removed":
					state = "would remove"
				case "absent":
					state = "unchanged"
				}
			}
			if result.Reason != "" {
				state += " (" + result.Reason + ")"
			}
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%s: %s — %s\n", textsafe.Line(result.Harness), textsafe.Line(state), textsafe.Line(result.ConfigPath)); err != nil {
				return err
			}
		}
		if dryRun && result.Selected != nil {
			prefix := "  "
			if cli.CurrentOutputMode() == cli.OutputAgent {
				prefix = ""
			}
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%sscope=%s selected_contract=%t selected_attention=%t", prefix, cli.AgentValue(result.Scope), result.Selected.Contract, result.Selected.Attention); err != nil {
				return err
			}
			if result.API != "" {
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), " api=%s", cli.AgentValue(result.API)); err != nil {
					return err
				}
			}
			if _, err := fmt.Fprintln(cmd.OutOrStdout()); err != nil {
				return err
			}
			if result.Before != nil && result.After != nil {
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%sbefore_contract=%t before_attention_start=%t before_attention_end=%t after_contract=%t after_attention_start=%t after_attention_end=%t\n", prefix, result.Before.Contract, result.Before.AttentionStart, result.Before.AttentionEnd, result.After.Contract, result.After.AttentionStart, result.After.AttentionEnd); err != nil {
					return err
				}
			}
		}
		if dryRun && cli.CurrentOutputMode() != cli.OutputAgent && result.Changes != nil {
			for _, change := range *result.Changes {
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "  %s %s\n", textsafe.Line(change.Action), textsafe.Line(change.Path)); err != nil {
					return err
				}
			}
		}
		if dryRun && cli.CurrentOutputMode() == cli.OutputAgent && result.Changes != nil {
			for _, change := range *result.Changes {
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "change=%s path=%s\n", change.Action, cli.AgentValue(change.Path)); err != nil {
					return err
				}
			}
		}
		for _, warning := range result.Warnings {
			if cli.CurrentOutputMode() == cli.OutputAgent {
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "warning=%s\n", cli.AgentValue(warning)); err != nil {
					return err
				}
			} else if _, err := fmt.Fprintln(cmd.OutOrStdout(), textsafe.Line(warning)); err != nil {
				return err
			}
		}
	}
	return nil
}
