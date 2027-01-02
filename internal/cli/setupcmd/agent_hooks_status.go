package setupcmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/kit/agenthook"

	"go.kenn.io/kata/internal/agentguide"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/textsafe"
)

type agentHookStatusEntry struct {
	Event            string `json:"event"`
	GroupIndex       int    `json:"group_index"`
	HandlerIndex     int    `json:"handler_index"`
	Matcher          string `json:"matcher"`
	Command          string `json:"command"`
	Executable       string `json:"executable"`
	ExecutableExists bool   `json:"executable_exists"`
	Kind             string `json:"kind"`
	ManagedBy        string `json:"managed_by,omitempty"`
}

type agentHookUserStatus struct {
	ConfigPath string                 `json:"config_path"`
	Present    bool                   `json:"present"`
	Entries    []agentHookStatusEntry `json:"entries"`
}

type agentHookWorkspaceStatus struct {
	Path              string                   `json:"path"`
	Claude            agentHookUserStatus      `json:"claude"`
	Codex             agentHookUserStatus      `json:"codex"`
	CommittedGuidance []string                 `json:"committed_guidance"`
	Harnesses         []agentHookHarnessStatus `json:"harnesses,omitempty"`
}

type agentHookConfigured struct {
	Contract       bool `json:"contract"`
	AttentionStart bool `json:"attention_start"`
	AttentionEnd   bool `json:"attention_end"`
}

type agentHookHarnessStatus struct {
	InspectionError string               `json:"inspection_error,omitempty"`
	Scope           string               `json:"scope"`
	Capabilities    agentHookCapability  `json:"capabilities"`
	Configured      agentHookConfigured  `json:"configured"`
	Harness         string               `json:"harness"`
	User            agentHookUserStatus  `json:"user,omitzero"`
	Config          *agentHookUserStatus `json:"config,omitempty"`
	Duplicate       bool                 `json:"duplicate"`
	Overlap         bool                 `json:"overlap"`
}

type agentHookStatusReport struct {
	Harnesses []agentHookHarnessStatus `json:"harnesses"`
	Workspace agentHookWorkspaceStatus `json:"workspace"`
	Warnings  []string                 `json:"warnings"`
}

func readAgentHookStatus(agent agenthook.Agent, path, workspace string) (agentHookUserStatus, error) {
	status := agentHookUserStatus{ConfigPath: path, Entries: []agentHookStatusEntry{}}
	entries, err := inspectAgentHookEntries(agent, path)
	if err != nil {
		return status, err
	}
	claimForeignAgentHooks(entries)
	status.Present = hasAgentHookContract(agent, entries)
	for _, entry := range entries {
		if !entry.Contract && !entry.Attention {
			continue
		}
		kind := "attention"
		if entry.Contract {
			kind = "contract"
		}
		goos := runtime.GOOS
		command, powershell := agentHookCommandForPlatform(agent, entry, goos)
		executable, parseErr := agentHookCommandExecutable(command, goos, powershell)
		if execExecutable, _, execForm, _ := agentHookExecForm(agent, entry.Fields); execForm {
			executable, parseErr = execExecutable, nil
		}
		exists := false
		if parseErr == nil {
			path := executable
			var lookupErr error
			if !filepath.IsAbs(path) {
				if strings.ContainsAny(path, "/\\") {
					path = filepath.Join(workspace, path)
				} else {
					path, lookupErr = exec.LookPath(path)
				}
			}
			if lookupErr == nil {
				info, err := os.Stat(path)
				exists = err == nil && info != nil && info.Mode().IsRegular()
			}
		}
		status.Entries = append(status.Entries, agentHookStatusEntry{
			Event: entry.Event, GroupIndex: entry.GroupIndex, HandlerIndex: entry.HandlerIndex,
			Matcher: entry.Matcher, Command: command, Executable: executable, ExecutableExists: exists, Kind: kind, ManagedBy: entry.ManagedBy,
		})
	}
	return status, nil
}

func agentHookCommandForPlatform(agent agenthook.Agent, entry agentHookEntry, goos string) (string, bool) {
	commandField := func(name string) string {
		command, _ := entry.Fields[name].(string)
		return command
	}
	if goos == "windows" {
		if agent == agenthook.AgentCopilot {
			if command := commandField("powershell"); command != "" {
				return command, true
			}
		}
		if command := commandField("commandWindows"); command != "" {
			return command, strings.HasPrefix(strings.TrimSpace(command), "& ")
		}
		if command := commandField("powershell"); command != "" {
			return command, true
		}
	} else if agent == agenthook.AgentCopilot {
		if command := commandField("bash"); command != "" {
			return command, false
		}
	}
	return entry.Command, goos == "windows" && strings.HasPrefix(strings.TrimSpace(entry.Command), "& ")
}

func collectAgentHookWorkspaceStatus(ctx context.Context, workspace string) agentHookStatusReport {
	report := agentHookStatusReport{Harnesses: []agentHookHarnessStatus{}, Workspace: agentHookWorkspaceStatus{Path: workspace}, Warnings: []string{}}
	var err error
	report.Workspace.Claude, err = readAgentHookStatus(agenthook.AgentClaude, filepath.Join(workspace, ".claude", "settings.json"), workspace)
	if err != nil {
		report.Warnings = append(report.Warnings, fmt.Sprintf("inspect workspace Claude hooks: %v", err))
	}
	report.Workspace.Codex, err = readAgentHookStatus(agenthook.AgentCodex, filepath.Join(workspace, ".codex", "hooks.json"), workspace)
	if err != nil {
		report.Warnings = append(report.Warnings, fmt.Sprintf("inspect workspace Codex hooks: %v", err))
	}
	report.Workspace.CommittedGuidance, err = readCommittedGuidance(ctx, workspace)
	if err != nil {
		if report.Workspace.CommittedGuidance == nil {
			report.Workspace.CommittedGuidance = []string{}
		}
		report.Warnings = append(report.Warnings, fmt.Sprintf("inspect committed guidance: %v", err))
	}
	return report
}

// guidanceGit reads objects that the repository already has. In a partial clone
// Git would otherwise fetch a missing one with a command that the repository's
// own configuration names.
func guidanceGit(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", args...) //nolint:gosec // G204: callers pass fixed read-only Git commands, a directory and literal file names; no shell.
	cmd.Env = append(os.Environ(), "GIT_NO_LAZY_FETCH=1", "GIT_ALLOW_PROTOCOL=")
	return cmd
}

// Overlap means committed team guidance, not a local or staged-only marker.
// One unreadable file does not hide what the other one holds.
func readCommittedGuidance(ctx context.Context, workspace string) ([]string, error) {
	result := []string{}
	output, err := exec.CommandContext(ctx, "git", "-C", workspace, "rev-parse", "--show-toplevel").CombinedOutput() //nolint:gosec // G204: workspace is a directory argument to fixed read-only git commands; no shell.
	if err != nil {
		return nil, fmt.Errorf("inspect workspace git root: %w: %s", err, strings.TrimSpace(string(output)))
	}
	prefixOutput, err := exec.CommandContext(ctx, "git", "-C", workspace, "rev-parse", "--show-prefix").Output() //nolint:gosec // G204: workspace is a directory argument to fixed read-only Git commands; no shell.
	if err != nil {
		return nil, fmt.Errorf("inspect workspace git prefix: %w", err)
	}
	prefix := strings.TrimRight(string(prefixOutput), "\r\n")
	if _, err := exec.CommandContext(ctx, "git", "-C", workspace, "rev-parse", "--verify", "--quiet", "HEAD").Output(); err != nil { //nolint:gosec // G204: workspace and revision are fixed directory and Git arguments; no shell.
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			return result, nil
		}
		return nil, fmt.Errorf("inspect committed guidance HEAD: %w", err)
	}
	var unread error
	for _, name := range []string{"AGENTS.md", "CLAUDE.md"} {
		path := prefix + name
		tracked, err := guidanceGit(ctx, "-C", workspace, "ls-tree", "-z", "HEAD", "--", ":(top)"+path).Output()
		if err != nil {
			return nil, err
		}
		if len(tracked) == 0 {
			continue
		}
		data, err := guidanceGit(ctx, "-C", workspace, "show", "HEAD:"+path).Output()
		if err != nil {
			unread = errors.Join(unread, fmt.Errorf("read committed %s: %w", name, err))
			continue
		}
		if bytes.Contains(data, []byte(agentguide.BlockBegin)) {
			result = append(result, name)
		}
	}
	return result, unread
}

func printAgentHookStatus(cmd *cobra.Command, report agentHookStatusReport) error {
	if cli.CurrentOutputMode() == cli.OutputJSON {
		return cli.EmitJSON(cmd.OutOrStdout(), report)
	}
	if cli.Flags.Quiet {
		return nil
	}
	for _, warning := range report.Warnings {
		if cli.CurrentOutputMode() == cli.OutputAgent {
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "warning=%s\n", cli.AgentValue(warning)); err != nil {
				return err
			}
		} else if _, err := fmt.Fprintf(cmd.OutOrStdout(), "Warning: %s\n", textsafe.Line(warning)); err != nil {
			return err
		}
	}
	for _, harness := range slices.Concat(report.Harnesses, report.Workspace.Harnesses) {
		if harness.InspectionError != "" {
			if cli.CurrentOutputMode() == cli.OutputAgent {
				_, err := fmt.Fprintf(cmd.OutOrStdout(), "harness=%s scope=%s inspection_error=%s observation=offline\n", harness.Harness, harness.Scope, cli.AgentValue(harness.InspectionError))
				if err != nil {
					return err
				}
			} else {
				_, err := fmt.Fprintf(cmd.OutOrStdout(), "%s (%s): inspection unavailable: %s\n", harness.Harness, harness.Scope, textsafe.Line(harness.InspectionError))
				if err != nil {
					return err
				}
			}
			continue
		}
		if cli.CurrentOutputMode() == cli.OutputAgent {
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "harness=%s duplicate=%t overlap=%t\n", harness.Harness, harness.Duplicate, harness.Overlap); err != nil {
				return err
			}
		} else if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%s: duplicate contract: %t; guidance overlap: %t\n", harness.Harness, harness.Duplicate, harness.Overlap); err != nil {
			return err
		}
		scope := harness.Scope
		if scope == "" {
			scope = "user"
		}
		format := "  Configured: contract=%t attention_start=%t attention_end=%t (offline)\n"
		if cli.CurrentOutputMode() == cli.OutputAgent {
			format = "configured_contract=%t configured_attention_start=%t configured_attention_end=%t observation=offline\n"
		}
		if _, err := fmt.Fprintf(cmd.OutOrStdout(), format, harness.Configured.Contract, harness.Configured.AttentionStart, harness.Configured.AttentionEnd); err != nil {
			return err
		}
		config := harness.User
		if harness.Config != nil {
			config = *harness.Config
		}
		if err := printAgentHookScope(cmd, scope, harness.Harness, config); err != nil {
			return err
		}
	}
	if cli.CurrentOutputMode() == cli.OutputAgent {
		if _, err := fmt.Fprintf(cmd.OutOrStdout(), "workspace=%s committed_guidance=%s\n", cli.AgentValue(report.Workspace.Path), cli.AgentValue(strings.Join(report.Workspace.CommittedGuidance, ","))); err != nil {
			return err
		}
	} else if _, err := fmt.Fprintf(cmd.OutOrStdout(), "Workspace: %s\n  Committed guidance: %s\n", textsafe.Line(report.Workspace.Path), textsafe.Line(strings.Join(report.Workspace.CommittedGuidance, ", "))); err != nil {
		return err
	}
	if err := printAgentHookScope(cmd, "workspace", "claude", report.Workspace.Claude); err != nil {
		return err
	}
	return printAgentHookScope(cmd, "workspace", "codex", report.Workspace.Codex)
}

func printAgentHookScope(cmd *cobra.Command, scope, harness string, status agentHookUserStatus) error {
	if cli.CurrentOutputMode() == cli.OutputAgent {
		if _, err := fmt.Fprintf(cmd.OutOrStdout(), "scope=%s harness=%s config_path=%s present=%t\n", scope, harness, cli.AgentValue(status.ConfigPath), status.Present); err != nil {
			return err
		}
	} else if _, err := fmt.Fprintf(cmd.OutOrStdout(), "  %s %s: %s (contract: %t)\n", scope, harness, textsafe.Line(status.ConfigPath), status.Present); err != nil {
		return err
	}
	for _, entry := range status.Entries {
		if cli.CurrentOutputMode() == cli.OutputAgent {
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "  kind=%s event=%s group_index=%d handler_index=%d matcher=%s command=%s executable=%s executable_exists=%t", entry.Kind, cli.AgentValue(entry.Event), entry.GroupIndex, entry.HandlerIndex, cli.AgentValue(entry.Matcher), cli.AgentValue(entry.Command), cli.AgentValue(entry.Executable), entry.ExecutableExists); err != nil {
				return err
			}
			if entry.ManagedBy != "" {
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), " managed_by=%s", cli.AgentValue(entry.ManagedBy)); err != nil {
					return err
				}
			}
			if _, err := fmt.Fprintln(cmd.OutOrStdout()); err != nil {
				return err
			}
		} else if _, err := fmt.Fprintf(cmd.OutOrStdout(), "    %s on %s (group %d, handler %d)\n      Matcher: %s\n      Command: %s\n      Executable: %s (exists: %t)\n", entry.Kind, textsafe.Line(entry.Event), entry.GroupIndex, entry.HandlerIndex, textsafe.Line(entry.Matcher), textsafe.Line(entry.Command), textsafe.Line(entry.Executable), entry.ExecutableExists); err != nil {
			return err
		} else if entry.ManagedBy != "" {
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "      managed by %s, not written by kata\n", textsafe.Line(entry.ManagedBy)); err != nil {
				return err
			}
		}
	}
	return nil
}
