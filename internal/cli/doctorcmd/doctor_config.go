package doctorcmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/diagnostics"
	"go.kenn.io/kata/internal/federationsigning/signingpolicy"
	"go.kenn.io/kata/internal/hooks"
	kataapi "go.kenn.io/kata/pkg/client"
)

type doctorState struct {
	checks         []diagnostics.Check
	workspace      string
	project        string
	workspaceValid bool
	// probeClient talks to the selected daemon with the longer Docbank probe timeout.
	probeClient *kataapi.Client
	// daemonLog is the selected daemon's log as a fix names it.
	daemonLog string
}

func (s *doctorState) add(id, category string, fn func() diagnostics.Check) {
	s.checks = append(s.checks, diagnostics.Run(id, category, fn))
}

func (s *doctorState) localChecks(ctx context.Context) {
	s.add("config.daemon", "config", func() diagnostics.Check { return doctorDaemonConfig(ctx) })
	s.add("config.workspace", "config", func() diagnostics.Check { return s.workspaceConfig(ctx) })
	s.add("config.hooks", "config", doctorHookConfig)
	s.add("config.federation_signing", "config", doctorFederationSigningConfig)
}

func doctorDaemonConfig(ctx context.Context) diagnostics.Check {
	cfg, err := config.ReadDaemonConfig()
	if err != nil {
		check := diagnostics.Check{Status: diagnostics.StatusFail, Summary: "Local daemon configuration or environment overrides are invalid", Fix: "Correct <KATA_HOME>/config.toml using kata's configuration reference; check spelling, value types, URLs and environment overrides."}
		if safe, ok := errors.AsType[*config.SafeDiagnosticError](err); ok {
			check.Details = []string{safe.Error()}
		}
		return check
	}
	target := cfg.AgentsView
	target.TokenFile, target.TokenEnv = "", ""
	if _, err := target.Resolve(ctx, cfg.Auth.TrustPrivateNetwork); err != nil {
		return diagnostics.Check{Status: diagnostics.StatusFail, Summary: "Local AgentsView configuration is invalid", Fix: "Correct [agentsview] URLs and network trust in <KATA_HOME>/config.toml."}
	}
	if _, err := config.ReadDisplayConfig(); err != nil {
		return diagnostics.Check{Status: diagnostics.StatusFail, Summary: "Local display configuration is invalid", Fix: "Correct [display] in <KATA_HOME>/config.toml; markdown_renderer must begin with an executable."}
	}
	if _, err := config.ReadCreateConfig(); err != nil {
		return diagnostics.Check{Status: diagnostics.StatusFail, Summary: "Local [create] configuration is invalid", Fix: "Correct [create] in <KATA_HOME>/config.toml; default_priority must be an integer 0 through 4."}
	}
	if _, err := config.ReadSearchDefaultStatus(); err != nil {
		return diagnostics.Check{Status: diagnostics.StatusFail, Summary: "Local [search] default_status is invalid", Fix: "Set [search].default_status in <KATA_HOME>/config.toml to open, closed or all."}
	}
	if _, err := config.ReadAgentHooksConfig(); err != nil {
		return diagnostics.Check{Status: diagnostics.StatusFail, Summary: "Local [agent_hooks] configuration is invalid", Fix: "Correct [agent_hooks] in <KATA_HOME>/config.toml; each section must name a supported agent with boolean contract."}
	}
	if out, err := config.ReadAgentOutputConfig(); err != nil ||
		out.LineWidth != nil && !cli.ValidAgentOutputValue(*out.LineWidth, cli.AgentLineWidthMin) ||
		out.IndexThreshold != nil && !cli.ValidAgentOutputValue(*out.IndexThreshold, cli.AgentIndexThresholdMin) {
		return diagnostics.Check{Status: diagnostics.StatusFail, Summary: "Local [agent_output] configuration is invalid", Fix: "Correct [agent_output] in <KATA_HOME>/config.toml; line_width must be 0 or at least 80 and index_threshold 0 or at least 4096."}
	}
	path, err := config.DaemonConfigPath()
	if err != nil {
		return diagnostics.Check{Status: diagnostics.StatusFail, Summary: "Cannot resolve local configuration path", Fix: "Set KATA_HOME to the intended local data directory."}
	}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return diagnostics.Check{Status: diagnostics.StatusInfo, Summary: "No optional local daemon config file; defaults and environment overrides validated"}
	}
	return diagnostics.Check{Status: diagnostics.StatusOK, Summary: "Local daemon and client configuration are valid"}
}

func doctorFederationSigningConfig() diagnostics.Check {
	cfg, err := config.ReadDaemonConfig()
	if err != nil {
		return diagnostics.Check{Status: diagnostics.StatusInfo, Summary: "Not checked; config.daemon reports the configuration error"}
	}
	if cfg.Federation.Signing.ExternalURL == "" {
		return diagnostics.Check{Status: diagnostics.StatusInfo, Summary: "Optional hub-side federation request signing is off"}
	}
	if err := signingpolicy.CheckDistinctSecrets(cfg.Federation.Signing.Keys, time.Now()); err != nil {
		return diagnostics.Check{Status: diagnostics.StatusFail, Summary: err.Error(), Fix: "Rotate the shared secret."}
	}
	return diagnostics.Check{Status: diagnostics.StatusOK, Summary: "No two available federation signing keys share a secret"}
}

func doctorHookConfig() diagnostics.Check {
	path, err := config.HookConfigPath()
	if err != nil {
		return diagnostics.Check{Status: diagnostics.StatusFail, Summary: "Cannot resolve local hooks configuration", Fix: "Check KATA_HOME."}
	}
	if _, err := hooks.LoadStartup(path); err != nil {
		return diagnostics.Check{Status: diagnostics.StatusFail, Summary: "Local hooks.toml is invalid", Fix: "Correct hook event names, commands, timeouts, working directories and tunable keys in <KATA_HOME>/hooks.toml."}
	}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return diagnostics.Check{Status: diagnostics.StatusInfo, Summary: "No optional local hooks.toml"}
	}
	return diagnostics.Check{Status: diagnostics.StatusOK, Summary: "Local hooks configuration is valid; active daemon hooks are checked separately"}
}

func (s *doctorState) workspaceConfig(ctx context.Context) diagnostics.Check {
	s.project = strings.TrimSpace(cli.Flags.Project)
	start, err := cli.ResolveStartPath(cli.Flags.Workspace)
	if err != nil {
		return invalidDoctorWorkspace()
	}
	disc, err := config.DiscoverPaths(start)
	if err != nil {
		return invalidDoctorWorkspace()
	}
	s.workspace = start
	s.workspaceValid = true
	var unknown int
	if disc.WorkspaceRoot != "" {
		cfg, err := config.ReadProjectConfig(disc.WorkspaceRoot)
		if err != nil {
			return diagnostics.Check{Status: diagnostics.StatusFail, Summary: "Workspace .kata.toml is invalid", Fix: "Correct version = 1 and [project].name in .kata.toml."}
		}
		if s.project == "" {
			s.project = cfg.Project.Name
		}
		unknown += doctorUnknownProjectKeys(filepath.Join(disc.WorkspaceRoot, config.ProjectConfigFilename))
	}
	_, localPath, _, err := config.FindLocalConfig(ctx, start)
	if err != nil {
		return diagnostics.Check{Status: diagnostics.StatusFail, Summary: "Workspace local override could not be verified", Fix: "Ensure git is available and the workspace is trusted; keep .kata.local.toml untracked."}
	}
	if localPath != "" {
		_, err := config.ReadLocalConfig(filepath.Dir(localPath))
		if err != nil && !errors.Is(err, config.ErrLocalConfigMissing) {
			return diagnostics.Check{Status: diagnostics.StatusFail, Summary: "Workspace .kata.local.toml is invalid", Fix: "Correct version = 1 and the local override fields; keep this file untracked."}
		}
		unknown += doctorUnknownProjectKeys(localPath)
	}
	if unknown > 0 {
		return diagnostics.Check{Status: diagnostics.StatusWarn, Summary: "Workspace configuration contains ignored keys", Details: []string{fmt.Sprintf("%d unrecognized key(s) in .kata.toml or .kata.local.toml", unknown)}, Fix: "Check key spelling against the configuration reference; ignored fields do not change Kata's behavior."}
	}
	if s.project == "" {
		return diagnostics.Check{Status: diagnostics.StatusWarn, Summary: "No project binding or explicit project; project lookup will be skipped", Fix: "Use --project <name> or initialize the intended workspace with kata init."}
	}
	return diagnostics.Check{Status: diagnostics.StatusOK, Summary: "Workspace configuration is valid and supplies a project name"}
}

func invalidDoctorWorkspace() diagnostics.Check {
	return diagnostics.Check{Status: diagnostics.StatusFail, Summary: "Workspace path cannot be resolved", Fix: "Pass --workspace with an existing accessible path."}
}

// Only key counts are reported: parser errors and arbitrary key names may contain secrets.
func doctorUnknownProjectKeys(path string) int {
	var cfg config.ProjectConfig
	md, err := toml.DecodeFile(path, &cfg)
	if err != nil {
		return 0
	}
	return len(md.Undecoded())
}
