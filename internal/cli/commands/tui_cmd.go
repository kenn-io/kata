package commands

import (
	"context"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/tui"
)

var runTUI = tui.Run

func newTUICmd() *cobra.Command {
	var uidFormat string
	var mouse bool
	var limit int
	cmd := &cobra.Command{
		Use:   "tui [issue-ref]",
		Short: "browse issues, jobs, runs, and workflows",
		Long: `kata tui opens a Bubble Tea TUI scoped to the current project (per .kata.toml).
Pass an optional issue ref to open that issue's detail view directly.
Press 1-4 to switch between Kata, Jobs, Runs, and Workflows tabs.
Press ? for help, q to quit.

Mouse support is opt-in. Set [tui] mouse = true in <KATA_HOME>/config.toml
or pass --mouse for one run. Hold Option (macOS) or Shift (Linux) for native
terminal text selection while mouse tracking is enabled.

Set [tui] confirm_quit = false in <KATA_HOME>/config.toml to make q quit immediately.

The issue list loads up to 2000 issues by default. Set [tui] limit in
<KATA_HOME>/config.toml or pass --limit for one run (0 disables the limit).`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if cli.CurrentOutputMode() == cli.OutputAgent {
				return &cli.Error{Message: "kata tui does not support --agent; run without output formatting", Kind: cli.KindUsage, ExitCode: cli.ExitUsage}
			}
			ctx := cmd.Context()
			if ctx == nil {
				ctx = context.Background()
			}
			if !validTUIUIDFormat(uidFormat) {
				return &cli.Error{
					Message:  "uid format must be one of none, short, full",
					Kind:     cli.KindValidation,
					ExitCode: cli.ExitValidation,
				}
			}
			tuiConfig, err := resolveTUIConfig(cmd, mouse, limit)
			if err != nil {
				return err
			}
			var initialIssueRef string
			if len(args) == 1 {
				initialIssueRef = args[0]
			}
			workspace := strings.TrimSpace(cli.Flags.Workspace)
			if workspace != "" {
				workspace, err = cli.ResolveStartPath(workspace)
				if err != nil {
					return err
				}
			}
			return runTUI(ctx, tui.Options{
				Stdout:           cmd.OutOrStdout(),
				Stderr:           cmd.ErrOrStderr(),
				DisplayUIDFormat: uidFormat,
				DaemonName:       cli.Flags.Daemon,
				Mouse:            tuiConfig.Mouse,
				SkipQuitConfirm:  tuiConfig.ConfirmQuit != nil && !*tuiConfig.ConfirmQuit,
				Limit:            tuiConfig.Limit,
				InitialIssueRef:  initialIssueRef,
				ProjectName:      strings.TrimSpace(cli.Flags.Project),
				Workspace:        workspace,
				OpenURL:          platformOpenTarget,
			})
		},
	}
	cmd.Flags().StringVar(&uidFormat, "uid-format", "none", "show issue UIDs in detail (none|short|full)")
	cmd.Flags().BoolVar(&mouse, "mouse", false, "enable opt-in mouse support for this run (or set [tui] mouse = true in config.toml)")
	cmd.Flags().IntVar(&limit, "limit", tui.DefaultIssueLimit, "max issues to load (0 = no limit; or set [tui] limit in config.toml)")
	return cmd
}

func resolveTUIConfig(cmd *cobra.Command, mouseFlag bool, limitFlag int) (config.TUIConfig, error) {
	if cmd.Flags().Changed("limit") {
		if err := config.ValidateTUILimit(limitFlag); err != nil {
			return config.TUIConfig{}, &cli.Error{
				Message:  fmt.Sprintf("--limit %s", err.Error()),
				Kind:     cli.KindValidation,
				ExitCode: cli.ExitValidation,
			}
		}
	}
	cfg, err := config.ReadTUIConfig()
	if err != nil {
		return config.TUIConfig{}, err
	}
	if cmd.Flags().Changed("mouse") {
		cfg.Mouse = mouseFlag
	}
	if cmd.Flags().Changed("limit") {
		cfg.Limit = new(limitFlag)
	}
	return cfg, nil
}

func validTUIUIDFormat(v string) bool {
	switch v {
	case "none", "short", "full":
		return true
	default:
		return false
	}
}
