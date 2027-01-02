package daemoncmd

import (
	"fmt"
	"strconv"

	"github.com/oklog/ulid/v2"
	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/daemon/federationapi"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/textsafe"
)

func daemonDiagnoseCmd() *cobra.Command {
	var expected string
	cmd := &cobra.Command{Use: "diagnose", Short: "inspect the selected daemon without starting it", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		if err := validateExpectedProjectUID(cmd, expected); err != nil {
			return err
		}
		result, _, _ := cli.DiagnoseDaemon(cmd.Context(), expected)
		return printDaemonDiagnosis(cmd, result)
	}}
	cmd.Flags().StringVar(&expected, "expect-project-uid", "", "assert the existing bound project's UID")
	return cmd
}

func daemonRecoverCmd() *cobra.Command {
	var expected string
	cmd := &cobra.Command{Use: "recover", Short: "reach the selected existing local profile and verify its identity", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		if err := validateExpectedProjectUID(cmd, expected); err != nil {
			return err
		}
		result, selection, _ := cli.DiagnoseDaemon(cmd.Context(), expected)
		if selection.Profile == nil {
			return &cli.Error{Message: "daemon recover requires a registered local profile with home and instance_uid; explicit URLs stay pinned", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
		}
		// local_unreachable comes only from the live probe, after storage and
		// project checks. A supervised profile can be mid-restart, so its wait
		// retries that gap and still rejects credential or identity failures.
		restartGap := result.State == "local_unreachable" && !selection.Profile.Config.AutostartEnabled()
		if result.State != "ready" && result.State != "stopped_local_profile" && result.State != "version_mismatch" && !restartGap {
			return cli.DiagnosisError(result)
		}
		if result.SchemaVersion != db.CurrentSchemaVersion() {
			return cli.DiagnosisError(result)
		}
		if _, err := client.EnsureLocalProfileSelection(cmd.Context(), selection); err != nil {
			return cli.DaemonTargetError(err)
		}
		result, _, err := cli.DiagnoseDaemonSelection(cmd.Context(), expected, selection)
		if err != nil {
			return err
		}
		if result.State != "ready" {
			return cli.DiagnosisError(result)
		}
		return printDaemonDiagnosis(cmd, result)
	}}
	cmd.Flags().StringVar(&expected, "expect-project-uid", "", "assert the existing bound project's UID before and after recovery")
	return cmd
}

func validateExpectedProjectUID(cmd *cobra.Command, value string) error {
	if cmd.Flags().Changed("expect-project-uid") {
		if _, err := ulid.ParseStrict(value); err != nil {
			return &cli.Error{Message: "--expect-project-uid must be a valid ULID", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
		}
	}
	return nil
}

func printDaemonDiagnosis(cmd *cobra.Command, result cli.DaemonDiagnosis) error {
	if cli.CurrentOutputMode() == cli.OutputJSON {
		return cli.EmitJSON(cmd.OutOrStdout(), result)
	}
	showDaemon := result.State == "version_mismatch" && result.PID > 0
	if cli.CurrentOutputMode() == cli.OutputAgent {
		writable := "unknown"
		if result.Writable != nil {
			writable = strconv.FormatBool(*result.Writable)
		}
		process := ""
		if showDaemon {
			process = fmt.Sprintf(" pid=%d runtime_version=%s", result.PID, cli.AgentValue(result.RuntimeVersion))
		}
		_, err := fmt.Fprintf(cmd.OutOrStdout(), "OK daemon state=%s source=%s kind=%s profile=%s home=%s instance_uid=%s project_uid=%s writable=%s actor_policy=%s project_state=%s message=%s next_action=%s%s\n", result.State, cli.AgentValue(result.Source), result.Kind, cli.AgentValue(result.Profile), cli.AgentValue(result.Home), cli.AgentValue(result.ObservedInstanceUID), cli.AgentValue(result.ProjectUID), writable, cli.AgentValue(result.ActorPolicy), cli.AgentValue(result.ProjectState), cli.AgentValue(result.Message), cli.AgentValue(result.NextAction), process)
		return err
	}
	_, err := fmt.Fprintf(cmd.OutOrStdout(), "Selected daemon: %s\n  source: %s\n", result.State, result.Source)
	if err != nil {
		return err
	}
	if showDaemon {
		if _, err = fmt.Fprintf(cmd.OutOrStdout(), "  daemon: pid=%d version=%s\n", result.PID, result.RuntimeVersion); err != nil {
			return err
		}
	}
	if result.Message != "" {
		if _, err = fmt.Fprintf(cmd.OutOrStdout(), "  reason: %s\n", textsafe.Line(result.Message)); err != nil {
			return err
		}
	}
	if result.RootSigning != nil {
		if _, err = fmt.Fprintf(cmd.OutOrStdout(), "  warning: %s\n", federationapi.RootSigningWarning(*result.RootSigning)); err != nil {
			return err
		}
	}
	if result.ProjectState != "" {
		if _, err = fmt.Fprintf(cmd.OutOrStdout(), "  project state: %s\n", result.ProjectState); err != nil {
			return err
		}
	}
	if result.Profile != "" {
		if _, err = fmt.Fprintf(cmd.OutOrStdout(), "  profile: %s\n  home: %s\n", result.Profile, result.Home); err != nil {
			return err
		}
	}
	if result.Endpoint != "" {
		if _, err = fmt.Fprintf(cmd.OutOrStdout(), "  endpoint: %s\n", result.Endpoint); err != nil {
			return err
		}
	}
	if result.ObservedInstanceUID != "" {
		if _, err = fmt.Fprintf(cmd.OutOrStdout(), "  instance UID: %s\n", result.ObservedInstanceUID); err != nil {
			return err
		}
	}
	if result.Project != "" {
		if _, err = fmt.Fprintf(cmd.OutOrStdout(), "  project: %s (%s)\n", textsafe.Line(result.Project), textsafe.Line(result.ProjectUID)); err != nil {
			return err
		}
	}
	if result.Writable != nil {
		if _, err = fmt.Fprintf(cmd.OutOrStdout(), "  writable: %t\n  actor policy: %s\n", *result.Writable, result.ActorPolicy); err != nil {
			return err
		}
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "  next: %s\n", result.NextAction)
	return err
}

func requireCurrentHomeDaemonCommand() error {
	if cli.Flags.Daemon == "" {
		return nil
	}
	return &cli.Error{Message: "this daemon command administers the current KATA_HOME and does not accept --daemon; set KATA_HOME explicitly or use daemon recover for a local profile", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
}
