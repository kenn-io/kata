// Package doctorcmd is the doctor command, which checks the configuration, the
// agents and the daemon.
package doctorcmd

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/setupcmd"
	"go.kenn.io/kata/internal/diagnostics"
	"go.kenn.io/kata/internal/textsafe"
)

const doctorRequestTimeout = 5 * time.Second

// doctorDocbankProbeTimeout covers the daemon's own five-second request to
// Docbank plus the time to receive its answer. The probe call must outlast
// the daemon's, or a Docbank that withholds headers hides the daemon's
// unreachable result.
const doctorDocbankProbeTimeout = 10 * time.Second

// NewDoctorCmd builds `kata doctor`.
func NewDoctorCmd() *cobra.Command {
	return &cobra.Command{
		Use: "doctor", Short: "diagnose setup problems without starting or changing the daemon",
		Long:    `Diagnose configuration and connectivity without starting or changing the daemon. Use kata health for a running daemon. The agent check may create Codex state.`,
		Example: `  kata doctor --json`,
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			report := collectDoctor(cmd.Context())
			if err := writeDoctorReport(cmd.OutOrStdout(), report, cli.CurrentOutputMode(), cli.Flags.Quiet); err != nil {
				return err
			}
			if report.Failed() {
				return &cli.Error{Kind: cli.KindChecksFailed, ExitCode: 1, Message: "doctor found failed checks; see the report for suggested fixes"}
			}
			return nil
		},
	}
}

func collectDoctor(ctx context.Context) diagnostics.Report {
	s := &doctorState{}
	s.localChecks(ctx)
	s.checks = append(s.checks, setupcmd.AgentChecks(ctx, s.workspace)...)
	s.daemonChecks(ctx)
	return diagnostics.NewReport(s.checks)
}

func writeDoctorReport(w io.Writer, report diagnostics.Report, mode cli.OutputMode, quiet bool) error {
	if mode == cli.OutputJSON {
		return cli.EmitJSON(w, report)
	}
	for _, check := range report.Checks {
		if quiet && (check.Status == diagnostics.StatusOK || check.Status == diagnostics.StatusInfo) {
			continue
		}
		if mode == cli.OutputAgent {
			if _, err := fmt.Fprintf(w, "- id=%s category=%s status=%s summary=%q fix=%q", check.ID, check.Category, check.Status, check.Summary, check.Fix); err != nil {
				return err
			}
			for _, detail := range check.Details {
				if _, err := fmt.Fprintf(w, " detail=%q", detail); err != nil {
					return err
				}
			}
			if _, err := fmt.Fprintln(w); err != nil {
				return err
			}
		} else {
			if _, err := fmt.Fprintf(w, "[%s] %s: %s\n", check.Status, check.ID, check.Summary); err != nil {
				return err
			}
			if check.Fix != "" {
				if _, err := fmt.Fprintf(w, "  Fix: %s\n", check.Fix); err != nil {
					return err
				}
			}
		}
		if mode != cli.OutputAgent {
			for _, detail := range check.Details {
				if _, err := fmt.Fprintf(w, "  %s\n", textsafe.Line(detail)); err != nil {
					return err
				}
			}
		}
	}
	_, err := fmt.Fprintf(w, "doctor: %d ok, %d info, %d warn, %d fail\n", report.Summary.OK, report.Summary.Info, report.Summary.Warn, report.Summary.Fail)
	return err
}
