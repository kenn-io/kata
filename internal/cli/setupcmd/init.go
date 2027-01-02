package setupcmd

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/spf13/cobra"
	"go.kenn.io/kit/atomicfile"
	"go.kenn.io/kit/fslink"
	"go.kenn.io/kit/pathresolve"

	"go.kenn.io/kata/internal/agentguide"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/textsafe"
)

// initOptions holds the flags specific to `kata init`.
type initOptions struct {
	Project         string
	Replace         bool
	Reassign        bool
	WithAgents      bool
	AgentMode       string
	WithHooks       bool
	WithCodexHooks  bool
	WithAgentHooks  []string
	AgentHooks      []string
	ContractOnly    bool
	OpenCodeAPI     string
	Actor           string
	SkipLocalWrites bool
}

func init() { cli.LinkFolder = initForOffer }

// initForOffer runs kata init with the --workspace limits and --as actor.
func initForOffer(ctx context.Context, baseURL, start string) (string, error) {
	var opts initOptions
	if err := checkWorkspaceBinding(start, &opts); err != nil {
		return "", err
	}
	actor, _ := cli.ResolveActor(ctx, cli.Flags.As, nil)
	return callInit(ctx, baseURL, start, cli.CallInitOpts{Actor: actor, SkipLocalWrites: opts.SkipLocalWrites})
}

// checkWorkspaceBinding refuses a binding whose symlink resolves outside the
// workspace, and an explicit --workspace whose binding lives outside it and
// would be changed. It runs before Kata starts or contacts a daemon.
func checkWorkspaceBinding(workspace string, opts *initOptions) error {
	paths, err := config.DiscoverPaths(workspace)
	if err != nil {
		return nil
	}
	dest := config.WriteDestination(paths, workspace)
	if cli.Flags.Workspace == "" {
		_, err := bindingTarget(bindingBoundary(paths, workspace), filepath.Join(dest, config.ProjectConfigFilename))
		return err
	}
	if paths.WorkspaceRoot != "" && !sameAgentHookFile(dest, workspace) {
		return checkEnclosingBinding(workspace, dest, opts)
	}
	return checkBindingLinks(workspace, dest)
}

// bindingBoundary is the folder that the binding file must stay inside. Without
// --workspace, a folder in a repository may share the repository's own binding.
func bindingBoundary(paths config.DiscoveredPaths, start string) string {
	switch {
	case cli.Flags.Workspace != "":
		return start
	case paths.GitRoot != "":
		return paths.GitRoot
	default:
		return config.WriteDestination(paths, start)
	}
}

func checkEnclosingBinding(workspace, dest string, opts *initOptions) error {
	if enclosingInitIsNoOp(dest, *opts) {
		opts.SkipLocalWrites = true
		return nil
	}
	return initBindingConflict(fmt.Sprintf("%q already binds %q.", filepath.Join(dest, config.ProjectConfigFilename), workspace),
		"To change the enclosing binding, set --workspace to its folder, keep your other options, and use --replace when changing projects.")
}

func checkBindingLinks(workspace, dest string) error {
	for _, dir := range []string{workspace, dest} {
		if _, err := bindingTarget(workspace, filepath.Join(dir, config.ProjectConfigFilename)); err != nil {
			return err
		}
	}
	return nil
}

func enclosingInitIsNoOp(dest string, opts initOptions) bool {
	if opts.Reassign || opts.WithAgents || opts.WithHooks || opts.WithCodexHooks || len(opts.WithAgentHooks) != 0 || len(opts.AgentHooks) != 0 {
		return false
	}
	cfg, err := config.ReadProjectConfig(dest)
	if err != nil || (strings.TrimSpace(opts.Project) != "" && strings.TrimSpace(opts.Project) != cfg.Project.Name) {
		return false
	}
	data, err := os.ReadFile(filepath.Join(dest, config.ProjectConfigFilename)) //nolint:gosec // dest is the discovered binding directory
	if err != nil || !config.HasProjectConfigHeader(data) {
		return false
	}
	data, err = os.ReadFile(filepath.Join(dest, ".gitignore")) //nolint:gosec // dest is the discovered binding directory
	return err == nil && config.HasGitignoreEntry(data, ".kata.local.toml")
}

// bindingTarget refuses a binding symlink, dangling or not, that resolves
// outside the explicit workspace. A regular or missing file passes.
func bindingTarget(workspace, bindingPath string) (string, error) {
	dir, err := pathresolve.EvalSymlinks(workspace)
	if err != nil {
		return "", err
	}
	target, err := pathresolve.EvalSymlinksAllowMissing(bindingPath)
	if err != nil {
		return "", err
	}
	parent, err := pathresolve.EvalSymlinks(filepath.Dir(bindingPath))
	if err != nil {
		return "", err
	}
	if rel, err := filepath.Rel(dir, target); target != filepath.Join(parent, filepath.Base(bindingPath)) && (err != nil || !filepath.IsLocal(rel)) {
		return "", initBindingConflict(fmt.Sprintf("%q links to %q, outside %q.", bindingPath, target, workspace),
			"Replace this workspace's .kata.toml symlink with a local binding before retrying.")
	}
	return target, nil
}

func initBindingConflict(message, hint string) error {
	return &cli.Error{Message: message, Hint: hint, Kind: cli.KindConflict, Code: "project_binding_conflict", ExitCode: cli.ExitConflict}
}

// NewInitCmd returns the cobra.Command for `kata init`.
func NewInitCmd() *cobra.Command {
	var opts initOptions
	var agentHooksCSV string

	cmd := &cobra.Command{
		Use:   "init",
		Short: "bind workspace to a project",
		Long: `Initialize kata in this workspace.

Writes a committed .kata.toml that binds the workspace to a project
name. The daemon derives the name from a git remote when one is present;
pass --project to choose the project name explicitly.

Also adds .kata.local.toml to .gitignore so a developer's per-machine
overrides (e.g., a remote daemon URL via [server] url = "...") never
get committed.

--with-agents: committed guidance for everyone on the repo.
--with-hooks / --with-codex-hooks: this workspace's Claude Code / Codex hooks.
--agent-hooks=codex,pi: project contract and available attention hooks; --contract-only opts out of attention.
--with-agent-hooks <harness>: project contract and available attention hooks (repeatable).
kata agent-hook install: discover configured agents and install contract plus available attention hooks.
Name agents for explicit setup; use --local for project scope. If a user-level hook exists, --with-codex-hooks skips the workspace contract hook unless the workspace config is tracked.`,
		Example: `  kata init --project example-project --agent
  kata init --with-agents --agent`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Flags().Changed("agent-mode") {
				if opts.AgentMode != "cli" && opts.AgentMode != "mcp" {
					return agentHookUsage("--agent-mode must be cli or mcp")
				}
				if !opts.WithAgents {
					return agentHookUsage("--agent-mode requires --with-agents")
				}
			}
			if cmd.Flags().Changed("agent-hooks") {
				for name := range strings.SplitSeq(agentHooksCSV, ",") {
					name = strings.TrimSpace(name)
					if name == "" {
						return agentHookUsage("--agent-hooks requires nonempty comma-separated agent names")
					}
					opts.AgentHooks = append(opts.AgentHooks, name)
				}
			}
			if cmd.Flags().Changed("contract-only") && len(opts.AgentHooks) == 0 {
				return agentHookUsage("init --contract-only requires --agent-hooks")
			}
			startPath, err := cli.ResolveStartPath(cli.Flags.Workspace)
			if err != nil {
				return err
			}
			opts.Project = cli.Flags.Project
			if err := checkWorkspaceBinding(startPath, &opts); err != nil {
				return err
			}
			callOpts, err := prepareInitHookOptions(cmd.Context(), cli.CallInitOpts(opts))
			if err != nil {
				return err
			}
			if _, _, err := planInitHookOptions(cmd.Context(), callOpts, startPath); err != nil {
				return err
			}
			ctx, baseURL, err := cli.EnsureDaemonContext(cmd.Context())
			if err != nil {
				return fmt.Errorf("daemon: %w", err)
			}
			callOpts.Actor, _ = cli.ResolveActor(ctx, cli.Flags.As, nil)
			out, err := callInit(ctx, baseURL, startPath, callOpts)
			if err != nil {
				return err
			}
			if _, err := fmt.Fprint(cmd.OutOrStdout(), out); err != nil {
				return err
			}
			cli.ShowPromo(cmd.OutOrStdout(), cmd.ErrOrStderr())
			return nil
		},
	}

	cmd.Flags().BoolVar(&opts.Replace, "replace", false, "overwrite .kata.toml binding when it conflicts")
	cmd.Flags().BoolVar(&opts.Reassign, "reassign", false, "move an existing alias to this project")
	cmd.Flags().BoolVar(&opts.WithAgents, "with-agents", false, "write kata agent guidance into AGENTS.md/CLAUDE.md in the workspace")
	cmd.Flags().StringVar(&opts.AgentMode, "agent-mode", "", "with --with-agents, select cli (default) or mcp instructions")
	cmd.Flags().BoolVar(&opts.WithHooks, "with-hooks", false, "install work.attention harness hooks into the workspace's Claude Code config (.claude/)")
	cmd.Flags().StringVar(&agentHooksCSV, "agent-hooks", "", "install project contract and available attention hooks for comma-separated agents")
	cmd.Flags().BoolVar(&opts.ContractOnly, "contract-only", false, "with --agent-hooks, install contracts without adding attention")
	cmd.Flags().StringArrayVar(&opts.WithAgentHooks, "with-agent-hooks", nil, "install a project contract and available attention hooks; repeat per harness")
	cmd.Flags().BoolVar(&opts.WithCodexHooks, "with-codex-hooks", false, "install Codex CLI contract and work.attention hooks (.codex/hooks.json)")

	return cmd
}

// callInit dispatches `kata init` between the path-free flow (client
// derives the project name locally, daemon registers project, client writes
// files) and the path-based flow (daemon does everything).
//
// Path-free runs whenever the client can resolve the name locally —
// from .kata.toml, --project, or a discoverable git workspace. That's
// the contract that lets a daemon on another host serve init without
// filesystem access to the client workspace. The client falls back to
// the path-based request only when local derivation can't produce an
// name, so the daemon (or its absence) emits the validation error.
func callInit(ctx context.Context, baseURL, startPath string, opts cli.CallInitOpts) (string, error) {
	var err error
	opts, err = prepareInitHookOptions(ctx, opts)
	if err != nil {
		return "", err
	}
	if _, _, err := planInitHookOptions(ctx, opts, startPath); err != nil {
		return "", err
	}
	if strings.TrimSpace(opts.Actor) == "" {
		opts.Actor, _ = cli.ResolveActor(ctx, "", nil)
	}
	if opts.Project == "" {
		opts.Project = cli.Flags.Project
	}
	derived, err := cli.LocalDerive(ctx, startPath, opts)
	switch {
	case err == nil:
		return runNameInit(ctx, baseURL, derived, opts)
	case errors.Is(err, config.ErrNameConflict):
		return "", &cli.Error{
			Message:  err.Error(),
			Kind:     cli.KindConflict,
			Code:     "project_binding_conflict",
			ExitCode: cli.ExitConflict,
		}
	case errors.Is(err, config.ErrNoNameSource):
		return runStartPathInit(ctx, baseURL, startPath, opts)
	default:
		return "", &cli.Error{
			Message:  err.Error(),
			Kind:     cli.KindValidation,
			ExitCode: cli.ExitValidation,
		}
	}
}

// nameInitFields returns the request fields that name the project. Older daemons
// receive an explicit name for git remotes and reject automatic local naming.
func nameInitFields(ctx context.Context, baseURL string, in cli.LocalInit, opts cli.CallInitOpts) (map[string]any, error) {
	fields := map[string]any{}
	auto := opts.Project == "" && (in.ExistingToml == nil || strings.TrimSpace(in.ExistingToml.Project.Name) == "") &&
		in.Alias != nil
	if !auto {
		fields["name"] = in.Choice.Name
		return fields, nil
	}
	client, err := cli.HTTPClientFor(ctx, baseURL)
	if err != nil {
		return nil, fmt.Errorf("client: %w", err)
	}
	version, feature := cli.APIVersionInitNameFromRemote, "naming a project from its git remote"
	if in.Alias.Kind == "local" {
		version, feature = cli.APIVersionInitNameFromLocalPath, "naming a project from its local path"
	}
	err = cli.RequireDaemonAPIVersion(ctx, client, baseURL, version, feature)
	tooOld, isTooOld := errors.AsType[*cli.Error](err)
	isTooOld = isTooOld && tooOld.Code == "daemon_api_too_old"
	switch {
	case isTooOld && in.Alias.Kind == "git":
		fields["name"] = in.Choice.Name
	case err != nil:
		return nil, err
	case in.Alias.Kind == "local":
		// Only this machine knows its path rules, so it lists the names.
		fields["name_candidates"] = config.LocalNameCandidates(strings.TrimPrefix(in.Alias.Identity, "local://"))
	}
	return fields, nil
}

// runNameInit POSTs the init request to the daemon, then
// writes .kata.toml and .gitignore on the client's filesystem. The
// daemon never sees the client's workspace path.
func runNameInit(ctx context.Context, baseURL string, in cli.LocalInit, opts cli.CallInitOpts) (string, error) {
	reqBody, err := nameInitFields(ctx, baseURL, in, opts)
	if err != nil {
		return "", err
	}
	if opts.Actor != "" {
		reqBody["actor"] = opts.Actor
	}
	if opts.Replace {
		reqBody["replace"] = true
	}
	if opts.Reassign {
		reqBody["reassign"] = true
	}
	if in.Alias != nil {
		reqBody["alias"] = map[string]any{
			"identity": in.Alias.Identity,
			"kind":     in.Alias.Kind,
		}
	}
	bs, err := cli.PostProjects(ctx, baseURL, reqBody)
	if err != nil {
		return "", err
	}

	var resp struct {
		Project struct {
			Name string `json:"name"`
		} `json:"project"`
		Created bool `json:"created"`
	}
	if err := json.Unmarshal(bs, &resp); err != nil {
		return "", fmt.Errorf("decode response: %w", err)
	}

	dest := config.WriteDestination(in.Disc, in.StartPath)
	if opts.SkipLocalWrites {
		return formatInitOutput(bs, resp.Project.Name, dest, resp.Created, resp.Created, nil, "")
	}
	// The link can change while the daemon answers.
	bindingPath, err := bindingTarget(bindingBoundary(in.Disc, in.StartPath), filepath.Join(dest, config.ProjectConfigFilename))
	if err != nil {
		return "", err
	}
	guidanceWarning := ""
	tomlChanged := needsTomlWrite(in.ExistingToml, resp.Project.Name)
	if tomlChanged {
		if err := config.ReplaceProjectConfig(bindingPath, resp.Project.Name); err != nil {
			return "", fmt.Errorf("write .kata.toml: %w", err)
		}
	} else if tomlChanged, err = config.EnsureProjectConfigHeader(bindingPath); err != nil {
		err = fmt.Errorf("write .kata.toml: %w", err)
		warnAgentsUpdate(err)
		guidanceWarning = err.Error()
	}
	gitignoreChanged, err := config.EnsureGitignoreEntry(dest, ".kata.local.toml")
	if err != nil {
		warnGitignoreUpdate(err)
	}
	agentsChanged := false
	if opts.WithAgents {
		agentsChanged, err = applyAgentGuidance(dest, opts.AgentMode)
		if err != nil {
			warnAgentsUpdate(err)
			if guidanceWarning != "" {
				guidanceWarning += "; "
			}
			guidanceWarning += err.Error()
		}
	}
	hooksChanged := false
	if opts.WithHooks {
		hooksChanged, err = applyClaudeHooks(dest)
		if err != nil {
			warnHooksUpdate(err)
		}
	}
	codexHooksChanged := false
	if opts.WithCodexHooks {
		var warnings []string
		codexHooksChanged, warnings, err = applyCodexHooks(ctx, dest)
		if err != nil {
			warnCodexHooksUpdate(err)
		}
		cli.EmitHookWarnings(warnings)
	}

	nativeHooksChanged, hookResults, err := applyInitHookOptions(ctx, opts, dest)
	if err != nil {
		return "", initAgentHooksFailure(bs, resp.Project.Name, dest, resp.Created, nativeHooksChanged, err)
	}
	return formatInitOutput(bs, resp.Project.Name, dest, resp.Created, resp.Created || tomlChanged || gitignoreChanged || agentsChanged || hooksChanged || codexHooksChanged || nativeHooksChanged, hookResults, guidanceWarning)
}

// runStartPathInit is the fallback used when the client cannot derive a name
// locally (no .kata.toml, no --project, no git). It
// preserves today's behavior: the daemon walks its own filesystem,
// writes .kata.toml, and reports back the workspace root so the client
// places .gitignore beside it.
func runStartPathInit(ctx context.Context, baseURL, startPath string, opts cli.CallInitOpts) (string, error) {
	reqBody := map[string]any{"start_path": startPath}
	if opts.Actor != "" {
		reqBody["actor"] = opts.Actor
	}
	if opts.Project != "" {
		reqBody["name"] = opts.Project
	}
	if opts.Replace {
		reqBody["replace"] = true
	}
	if opts.Reassign {
		reqBody["reassign"] = true
	}
	bs, err := cli.PostProjects(ctx, baseURL, reqBody)
	if err != nil {
		return "", err
	}

	var resp struct {
		Project struct {
			Name string `json:"name"`
		} `json:"project"`
		WorkspaceRoot string `json:"workspace_root,omitempty"`
		Created       bool   `json:"created"`
	}
	if err := json.Unmarshal(bs, &resp); err != nil {
		return "", fmt.Errorf("decode response: %w", err)
	}

	gitignoreDir := resp.WorkspaceRoot
	if gitignoreDir == "" {
		gitignoreDir = startPath
	}
	gitignoreChanged, err := config.EnsureGitignoreEntry(gitignoreDir, ".kata.local.toml")
	if err != nil {
		warnGitignoreUpdate(err)
	}
	agentsChanged, guidanceWarning := false, ""
	if opts.WithAgents {
		agentsChanged, err = applyAgentGuidance(gitignoreDir, opts.AgentMode)
		if err != nil {
			warnAgentsUpdate(err)
			guidanceWarning = err.Error()
		}
	}
	hooksChanged := false
	if opts.WithHooks {
		hooksChanged, err = applyClaudeHooks(gitignoreDir)
		if err != nil {
			warnHooksUpdate(err)
		}
	}
	codexHooksChanged := false
	if opts.WithCodexHooks {
		var warnings []string
		codexHooksChanged, warnings, err = applyCodexHooks(ctx, gitignoreDir)
		if err != nil {
			warnCodexHooksUpdate(err)
		}
		cli.EmitHookWarnings(warnings)
	}

	nativeHooksChanged, hookResults, err := applyInitHookOptions(ctx, opts, gitignoreDir)
	if err != nil {
		return "", initAgentHooksFailure(bs, resp.Project.Name, gitignoreDir, resp.Created, nativeHooksChanged, err)
	}
	// The path-based daemon flow writes workspace files remotely and exposes no
	// local file-change bit today; project creation is the closest stable signal.
	return formatInitOutput(bs, resp.Project.Name, gitignoreDir, resp.Created, resp.Created || gitignoreChanged || agentsChanged || hooksChanged || codexHooksChanged || nativeHooksChanged, hookResults, guidanceWarning)
}

func warnGitignoreUpdate(err error) {
	if cli.CurrentOutputMode() != cli.OutputHuman {
		return
	}
	fmt.Fprintf(os.Stderr, "kata: warning: could not update .gitignore: %v\n", err)
}

func warnAgentsUpdate(err error) {
	if cli.CurrentOutputMode() != cli.OutputHuman {
		return
	}
	fmt.Fprintf(os.Stderr, "kata: warning: could not update agent guidance: %v\n", err)
}

func warnHooksUpdate(err error) {
	fmt.Fprintf(os.Stderr, "kata: warning: could not install attention hooks: %v\n", err)
}

func warnCodexHooksUpdate(err error) {
	fmt.Fprintf(os.Stderr, "kata: warning: could not install Codex attention hooks: %v\n", err)
}

// warnBeadsConflict tells the user kata declined to edit a file in place
// because it still carries a Beads block, and points at the sidecar proposal
// kata wrote instead. If the proposal still mentions `bd`, it also gives the
// first and last lines that do. The warning goes to stderr in every mode.
func warnBeadsConflict(originalPath, sidecarPath, proposed string) {
	cwd, err := os.Getwd()
	if err != nil {
		cwd = ""
	}
	fmt.Fprint(os.Stderr, beadsConflictMessage(cwd, originalPath, sidecarPath))
	first, last := 0, 0
	for i, line := range strings.Split(proposed, "\n") {
		if bdWord.MatchString(line) {
			if first == 0 {
				first = i + 1
			}
			last = i + 1
		}
	}
	if first != 0 {
		location := fmt.Sprintf("line %d", first)
		if last != first {
			location = fmt.Sprintf("lines %d to %d", first, last)
		}
		fmt.Fprintf(os.Stderr, "      The copy still mentions `bd` on %s. Remove any outdated instructions before adopting it.\n", location)
	}
}

// beadsConflictMessage builds the human hint for a declined in-place edit.
// Paths are rendered relative to cwd when they sit under it, else absolute, so
// the `mv` command is copy-pasteable no matter which directory init was invoked
// from — the write destination is the workspace root, which need not be cwd.
func beadsConflictMessage(cwd, originalPath, sidecarPath string) string {
	label := filepath.Base(originalPath)
	sidecar := displayPath(cwd, sidecarPath)
	original := displayPath(cwd, originalPath)
	return fmt.Sprintf(
		"kata: %s still contains a Beads block; left it untouched.\n"+
			"      Wrote a migrated copy to %s (Beads blocks removed, kata guidance added).\n"+
			"      Review it, then `mv %s %s` to adopt it, or delete it to keep the original.\n",
		label, sidecar, cli.ShellQuote(sidecar), cli.ShellQuote(original))
}

// displayPath renders abs for a shell hint: relative to cwd when abs sits under
// it, else abs unchanged. An empty or unusable cwd yields the absolute path.
func displayPath(cwd, abs string) string {
	if cwd == "" {
		return abs
	}
	rel, err := filepath.Rel(cwd, abs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return abs
	}
	return rel
}

// needsTomlWrite reports whether .kata.toml needs to be written: true
// when no toml exists yet or its name doesn't match the chosen value.
// Mirrors the daemon-side guard so re-running init in the
// same workspace is a no-op rather than a redundant rewrite.
func needsTomlWrite(existing *config.ProjectConfig, name string) bool {
	if existing == nil {
		return true
	}
	return existing.Project.Name != name
}

// formatInitOutput renders the selected output mode for init, shared between
// the path-free and path-based flows.
func formatInitOutput(bs []byte, name, workspace string, projectCreated, changed bool, hookResults []agentHookMutation, guidanceWarning string) (string, error) {
	switch cli.CurrentOutputMode() {
	case cli.OutputJSON:
		if hookResults != nil || guidanceWarning != "" {
			var response map[string]jsontext.Value
			if err := json.Unmarshal(bs, &response); err != nil {
				return "", err
			}
			if response == nil {
				return "", errors.New("init response must be a JSON object")
			}
			if hookResults != nil {
				encoded, err := json.Marshal(hookResults)
				if err != nil {
					return "", err
				}
				response["agent_hooks"] = encoded
			}
			if guidanceWarning != "" {
				encoded, err := json.Marshal(guidanceWarning)
				if err != nil {
					return "", err
				}
				response["agent_guidance_warning"] = encoded
			}
			var err error
			bs, err = json.Marshal(response, json.Deterministic(true))
			if err != nil {
				return "", err
			}
		}
		var buf bytes.Buffer
		if err := cli.EmitJSON(&buf, jsontext.Value(bs)); err != nil {
			return "", fmt.Errorf("emit json: %w", err)
		}
		return buf.String(), nil
	case cli.OutputAgent:
		var out strings.Builder
		fmt.Fprintf(&out, "OK init project=%s workspace=%s changed=%t\n", cli.AgentValue(name), cli.AgentValue(workspace), changed)
		if guidanceWarning != "" {
			fmt.Fprintf(&out, "agent_guidance_warning=%s\n", cli.AgentValue(guidanceWarning))
		}
		for _, result := range hookResults {
			fmt.Fprintf(&out, "agent_hooks_harness=%s agent_hooks_state=%s changed=%t reason=%s\n", cli.AgentValue(result.Harness), result.State, result.Changed, cli.AgentValue(result.Reason))
		}
		return out.String(), nil
	}
	action := "bound"
	if projectCreated {
		action = "created and bound"
	}
	var out strings.Builder
	fmt.Fprintf(&out, "%s project %s\n", action, textsafe.Line(name))
	for _, result := range hookResults {
		fmt.Fprintf(&out, "%s: %s — %s\n", result.Harness, result.State, textsafe.Line(result.ConfigPath))
		if result.Reason != "" {
			out.WriteString(textsafe.Line(result.Reason) + "\n")
		}
	}
	out.WriteString(agentSetupHint())
	return out.String(), nil
}

// beadsBlockBeginPrefix and beadsBlockEnd match the integration block Beads
// writes into AGENTS.md/CLAUDE.md. The begin marker carries a trailing
// version/profile/hash, so we match on its prefix and scan to the end marker.
const (
	beadsBlockBeginPrefix = "<!-- BEGIN BEADS INTEGRATION"
	beadsBlockEnd         = "<!-- END BEADS INTEGRATION -->"
)

// agentsProposalSuffix names the sidecar kata writes when it refuses to edit a
// file in place because it still carries a Beads block. The user reviews it and
// moves it over the original when ready.
const agentsProposalSuffix = ".kata-proposed"

// applyAgentGuidance is the entry point for `--with-agents`. It writes kata's
// block into existing real agent guidance files (AGENTS.md and CLAUDE.md), or
// creates AGENTS.md when neither exists. When migrating off beads, it sidesteps
// a destructive edit: if a file still carries a Beads integration or Codex setup
// block, kata leaves it untouched and writes a <file>.kata-proposed copy (Beads
// blocks removed, kata block added) for the user to adopt or discard.
func applyAgentGuidance(dir, mode string) (bool, error) {
	block, err := agentguide.ManagedBlock(mode)
	if err != nil {
		return false, err
	}
	changed := false

	agentsPath := filepath.Join(dir, "AGENTS.md")
	// Refuse a symlinked AGENTS.md before reading it. Following the link would
	// let a hostile repo copy an outside file's content into the workspace via
	// the migration sidecar, or rewrite the link target.
	if fi, lerr := os.Lstat(agentsPath); lerr == nil && fi.Mode()&os.ModeSymlink != 0 {
		return changed, fmt.Errorf("refusing to manage symlinked %s", agentsPath)
	}

	claudePath := filepath.Join(dir, "CLAUDE.md")
	agentsExists, err := regularGuidanceFileExists(agentsPath)
	if err != nil {
		return changed, err
	}
	claudeExists, err := regularGuidanceFileExists(claudePath)
	if err != nil {
		return changed, err
	}

	// A conflict stays confined to its file so one bad file cannot leave the
	// other on a stale instruction mode.
	var failures []error
	apply := func(path string, exists bool) {
		c, err := applyAgentGuidanceFile(path, exists, block)
		changed = changed || c
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", filepath.Base(path), err))
		}
	}
	if agentsExists || !claudeExists {
		apply(agentsPath, agentsExists)
	}
	if claudeExists {
		apply(claudePath, true)
	}

	return changed, errors.Join(failures...)
}

// regularGuidanceFileExists reports whether path is an existing real guidance
// file. Symlinks and directories are not managed through this path.
func regularGuidanceFileExists(path string) (bool, error) {
	fi, err := os.Lstat(path)
	switch {
	case err == nil:
		return fi.Mode()&os.ModeSymlink == 0 && !fi.IsDir(), nil
	case errors.Is(err, os.ErrNotExist):
		return false, nil
	default:
		return false, err
	}
}

func applyAgentGuidanceFile(path string, exists bool, block string) (bool, error) {
	content, readExists, err := cli.ReadIfExists(path)
	if err != nil {
		return false, err
	}
	exists = exists && readExists
	if exists && (!utf8.ValidString(content) || strings.IndexByte(content, 0) >= 0) {
		return false, errors.New("not valid UTF-8; convert it to UTF-8 and try again")
	}
	if stripped := stripBeadsBlocks(content); exists && stripped != content {
		err := writeMigrationProposal(path, stripped, block)
		if err != nil {
			return false, err
		}
		return true, nil
	}
	return ensureAgentsBlock(path, content, exists, block)
}

// ensureAgentsBlock writes kata's block into an agent guidance file whose
// current content is already known. It creates the file when absent, appends
// the block when the file has no kata markers, and rewrites the block in place
// when its content drifts. A begin marker with no matching end marker is an
// error rather than a guessed span. Returns whether the file changed.
func ensureAgentsBlock(path, content string, exists bool, block string) (bool, error) {
	updated, err := agentguide.UpsertManagedBlock(content, block)
	if err != nil {
		return false, err
	}
	if exists && updated == content {
		return false, nil
	}
	if exists {
		if err := rewriteGuidanceFile(path, []byte(updated)); err != nil {
			return false, err
		}
	} else if err := writeNewGuidanceFile(path, []byte(updated)); err != nil {
		return false, err
	}
	return true, nil
}

// writeMigrationProposal adds kata's block to content, which the caller has
// already stripped of Beads blocks, and writes the result to <path><suffix>. It
// leaves the original untouched and tells the user where the copy is.
func writeMigrationProposal(path, content, block string) error {
	proposed, err := agentguide.UpsertManagedBlock(content, block)
	if err != nil {
		return err
	}
	sidecar := path + agentsProposalSuffix
	if err := writeNewGuidanceFile(sidecar, []byte(proposed)); err != nil {
		return err
	}
	warnBeadsConflict(path, sidecar, proposed)
	return nil
}

// writeNewGuidanceFile creates path with data, refusing to follow a symlink a
// hostile repo may have planted there. O_EXCL fails (EEXIST) when anything —
// regular file or symlink — already occupies the path, so kata never redirects
// its write onto a victim file the path merely points at.
func writeNewGuidanceFile(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644) //nolint:gosec
	if err != nil {
		return err
	}
	_, werr := f.Write(data)
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	return werr
}

// rewriteGuidanceFile atomically replaces an existing regular file, keeping its
// permission bits and refusing to write through a symlink so kata never
// rewrites a file the path merely points at.
func rewriteGuidanceFile(path string, data []byte) error {
	err := atomicfile.WriteFile(path, data, atomicfile.WithPreserveMode())
	if errors.Is(err, fslink.ErrIsLink) {
		return fmt.Errorf("refusing to write through symlinked %s", path)
	}
	return err
}

var bdWord = regexp.MustCompile(`\bbd\b`)

// Beads can install either or both blocks. Leave unmatched markers alone.
func stripBeadsBlocks(content string) string {
	content = stripBeadsBlock(content, beadsBlockBeginPrefix, beadsBlockEnd)
	return stripBeadsBlock(content, "<!-- BEGIN BEADS CODEX SETUP", "<!-- END BEADS CODEX SETUP -->")
}

// stripBeadsBlock removes each block whose markers fill their own lines. Text
// that only starts like a marker is the user's, so it never opens or closes one.
func stripBeadsBlock(content, beginPrefix, endMarker string) string {
	begin := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(beginPrefix) + `.*-->[ \t\r]*$`)
	end := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(endMarker) + `[ \t\r]*$`)
	first := begin.FindStringIndex(content)
	if first == nil {
		return content
	}
	closer := end.FindStringIndex(content[first[1]:])
	if closer == nil {
		return content
	}
	openers := begin.FindAllStringIndex(content[:first[1]+closer[0]], -1)
	start := openers[len(openers)-1][0]
	prefix := strings.TrimRight(content[:start], "\r\n")
	suffix := strings.TrimLeft(stripBeadsBlock(content[first[1]+closer[1]:], beginPrefix, endMarker), "\r\n")
	switch {
	case prefix == "":
		return suffix
	case suffix == "":
		return prefix + "\n"
	default:
		return prefix + "\n\n" + suffix
	}
}
