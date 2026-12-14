package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemonruntime"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/storeopen"
	"go.kenn.io/kata/internal/jsonl"
	"go.kenn.io/kit/atomicfile"
)

func newExportCmd() *cobra.Command {
	var output string
	var projectID int64
	var includeDeleted bool
	var allowRunningDaemon bool
	cmd := &cobra.Command{
		Use:   "export",
		Short: "export the kata database as JSONL",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if err := requireHostLocalExport(ctx); err != nil {
				return err
			}
			// Only an omitted ID may use the exporter's zero value for all projects.
			if cmd.Flags().Changed("project-id") && projectID <= 0 {
				return exportProjectIDNotFound(projectID)
			}
			if !allowRunningDaemon {
				if err := refuseRunningDaemon(ctx); err != nil {
					return err
				}
			}
			dbPath, err := config.KataDSN(ctx)
			if err != nil {
				return err
			}
			if output == "" {
				output = "kata-export-" + time.Now().UTC().Format("20060102T150405Z") + ".jsonl"
			}
			// Export opens read-only so it cannot mutate the source DB:
			// storeopen.Open returns a writable handle that runs a WAL
			// checkpoint on Close, which fails on a read-only mount and
			// races a running daemon's writes when --allow-running-daemon
			// is in play. The read-only handle skips both.
			d, err := storeopen.OpenReadOnly(ctx, dbPath)
			if err != nil {
				return err
			}
			defer func() { _ = d.Close() }()
			projectID, err = resolveExportProject(ctx, d, projectID)
			if err != nil {
				return err
			}
			if err := writeExportOutput(ctx, d, output, jsonl.ExportOptions{
				ProjectID:      projectID,
				IncludeDeleted: includeDeleted,
			}); err != nil {
				return err
			}
			if flags.Quiet || currentOutputMode() == outputJSON {
				return nil
			}
			switch currentOutputMode() {
			case outputAgent:
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "OK export output=%s\n", agentValue(output))
			default:
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "exported %s\n", output)
			}
			return err
		},
	}
	cmd.Flags().StringVar(&output, "output", "", "path to write JSONL export")
	cmd.Flags().Int64Var(&projectID, "project-id", 0, "export only one project id")
	cmd.Flags().BoolVar(&includeDeleted, "include-deleted", true, "include soft-deleted rows")
	cmd.Flags().BoolVar(&allowRunningDaemon, "allow-running-daemon", false, "export even if a daemon is running")
	return cmd
}

func requireHostLocalExport(ctx context.Context) error {
	if flags.Daemon != "" {
		return &cliError{
			Message:  "export is a host-local storage operation and does not accept --daemon; run it on the daemon host with that daemon's storage configuration",
			Kind:     kindValidation,
			ExitCode: ExitValidation,
		}
	}
	selection, err := client.InspectSelection(ctx, workspaceStartForRemote(), "")
	if err != nil {
		return err
	}
	if selection.Profile != nil {
		return &cliError{Message: "export is a host-local storage operation; select the intended KATA_HOME and clear workspace/active profile selection", Kind: kindValidation, ExitCode: ExitValidation}
	}
	_, remote, err := client.ResolveRemote(ctx, workspaceStartForRemote())
	if err != nil && !errors.Is(err, client.ErrRemoteUnavailable) {
		return err
	}
	if remote || errors.Is(err, client.ErrRemoteUnavailable) {
		return &cliError{
			Message:  "export is a host-local storage operation and does not read from a remote daemon; run it on the daemon host after removing the remote server selection",
			Kind:     kindValidation,
			ExitCode: ExitValidation,
		}
	}
	return nil
}

func writeExportOutput(ctx context.Context, d db.Storage, output string, opts jsonl.ExportOptions) error {
	f, err := atomicfile.Create(output)
	if err != nil {
		return fmt.Errorf("create export output: %w", err)
	}
	defer func() { _ = f.Abort() }()

	bw := bufio.NewWriter(f)
	if err := jsonl.Export(ctx, d, bw, opts); err != nil {
		if errors.Is(err, jsonl.ErrExportProjectNotFound) {
			return exportProjectIDNotFound(opts.ProjectID)
		}
		return err
	}
	if err := bw.Flush(); err != nil {
		return fmt.Errorf("flush export output: %w", err)
	}
	if err := f.Commit(); err != nil {
		if errors.Is(err, atomicfile.ErrPublished) {
			return fmt.Errorf("export output %s was written, but a later step failed: %w", output, err)
		}
		return fmt.Errorf("replace export output: %w", err)
	}
	return nil
}

func exportProjectIDNotFound(id int64) *cliError {
	return &cliError{
		Message:  fmt.Sprintf("project ID %d not found", id),
		Kind:     kindNotFound,
		ExitCode: ExitNotFound,
	}
}

// resolveExportProject reconciles the global --project NAME flag with the
// local --project-id N flag. NAME is looked up against the projects table
// using the read-only export handle. Conflicts and unknown names surface as
// validation errors so scripts get a clean failure rather than a silent
// full-DB export.
func resolveExportProject(ctx context.Context, d db.Storage, projectID int64) (int64, error) {
	name := strings.TrimSpace(flags.Project)
	if name == "" {
		return projectID, nil
	}
	p, err := d.ProjectByName(ctx, name)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return 0, &cliError{
				Message:  fmt.Sprintf("project %q not found", name),
				Kind:     kindNotFound,
				ExitCode: ExitNotFound,
			}
		}
		return 0, fmt.Errorf("resolve --project: %w", err)
	}
	if projectID != 0 && projectID != p.ID {
		return 0, &cliError{
			Message:  fmt.Sprintf("--project %q resolves to id %d, conflicts with --project-id %d", name, p.ID, projectID),
			Kind:     kindValidation,
			ExitCode: ExitValidation,
		}
	}
	return p.ID, nil
}

func refuseRunningDaemon(ctx context.Context) error {
	return refuseRunningDaemonWithMessage(ctx,
		"daemon is running for this database; stop it or pass --allow-running-daemon")
}

func refuseRunningDaemonWithMessage(ctx context.Context, message string) error {
	ns, err := daemonruntime.NewNamespace()
	if err != nil {
		return err
	}
	_, ok, err := client.Discover(ctx, ns.DataDir)
	if err != nil {
		return cliDaemonTargetError(err)
	}
	if ok {
		return &cliError{
			Message:  message,
			Kind:     kindValidation,
			ExitCode: ExitValidation,
		}
	}
	return nil
}
