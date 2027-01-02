package transfercmd

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/kit/atomicfile"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemonruntime"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/storeopen"
	"go.kenn.io/kata/internal/jsonl"
)

const explicitExportExample = "KATA_DSN=/path/to/kata.db kata export --allow-running-daemon --output backup.jsonl"

// NewExportCmd builds the `kata export` command.
func NewExportCmd() *cobra.Command {
	var output string
	var projectID int64
	var includeDeleted bool
	var allowRunningDaemon bool
	cmd := &cobra.Command{
		Use:   "export",
		Short: "export the kata database as JSONL",
		Long: `Export host-local storage as JSONL. With an active local profile, select
the database explicitly with KATA_DSN or the legacy KATA_DB. Export uses
the caller's KATA_HOME configuration. With an active local profile and
PostgreSQL, set KATA_POSTGRES_SCHEMA even for the default schema (kata).

Export refuses --daemon, workspace profiles, and remote daemon targets.`,
		Example: explicitExportExample,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			profileHome, err := InspectHostLocalStorage(ctx, true)
			if err != nil {
				return err
			}
			// Only an omitted ID may use the exporter's zero value for all projects.
			if cmd.Flags().Changed("project-id") && projectID <= 0 {
				return exportProjectIDNotFound(projectID)
			}
			if cmd.Flags().Changed("project") && strings.TrimSpace(cli.Flags.Project) == "" {
				return &cli.Error{Message: "--project must not be empty (omit the flag to export every project)", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
			}
			if cmd.Flags().Changed("output") && strings.TrimSpace(output) == "" {
				return &cli.Error{Message: "--output must not be empty (omit the flag to use a default file name)", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
			}
			if !allowRunningDaemon {
				if err := refuseRunningDaemon(ctx, profileHome); err != nil {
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
			// Create the folder before the source check: a path such as
			// missing/../kata.db names the database only once missing exists.
			if err := createBackupParent(output); err != nil {
				return fmt.Errorf("create export output directory: %w", err)
			}
			if backend, _ := storeopen.BackendForDSN(dbPath); backend == storeopen.BackendSQLite {
				sourcePath, err := filepath.EvalSymlinks(d.Path())
				if err != nil {
					return fmt.Errorf("resolve source database: %w", err)
				}
				target, err := os.Stat(output)
				if err != nil && !errors.Is(err, os.ErrNotExist) {
					return fmt.Errorf("inspect export output: %w", err)
				}
				for _, path := range sqliteFileSetPaths(sourcePath) {
					source, err := os.Stat(path)
					if err != nil && !errors.Is(err, os.ErrNotExist) {
						return fmt.Errorf("inspect source database: %w", err)
					}
					if os.SameFile(source, target) {
						return &cli.Error{Message: fmt.Sprintf("--output %s is the source database; choose another path", output), Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
					}
				}
			}
			var attachments int
			opts := jsonl.ExportOptions{
				ProjectID:      projectID,
				IncludeDeleted: includeDeleted,
			}
			if !cli.Flags.Quiet {
				opts.AttachmentCount = &attachments
			}
			if err := WriteExportOutput(ctx, d, output, opts); err != nil {
				return err
			}
			if attachments == 1 {
				_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "warning: 1 attached file is in Docbank and isn't in this export")
			} else if attachments > 1 {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "warning: %d attached files are in Docbank and aren't in this export\n", attachments)
			}
			if cli.Flags.Quiet || cli.CurrentOutputMode() == cli.OutputJSON {
				return nil
			}
			switch cli.CurrentOutputMode() {
			case cli.OutputAgent:
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "OK export output=%s\n", cli.AgentValue(output))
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

// InspectHostLocalStorage refuses to export when the settings select a remote
// daemon, or a source that is ambiguous. It returns the home folder of a
// selected local profile, or nothing when no profile is selected.
func InspectHostLocalStorage(ctx context.Context, cliExport bool) (string, error) {
	if cli.Flags.Daemon != "" {
		message := "export is a host-local storage operation and does not accept --daemon"
		if cliExport {
			message += "; on the daemon host, omit --daemon and run " + explicitExportExample
		}
		return "", &cli.Error{
			Message:  message,
			Kind:     cli.KindValidation,
			ExitCode: cli.ExitValidation,
		}
	}
	source, profileHome, err := client.InspectStorageSelection(ctx, cli.WorkspaceStartForRemote())
	if err != nil {
		return "", err
	}
	if source == client.DaemonSourceLocalRuntime {
		return "", nil
	}
	if profileHome == "" {
		return "", &cli.Error{
			Message:  "export is a host-local storage operation and does not read from a remote daemon; run it on the daemon host after removing the remote server selection",
			Kind:     cli.KindValidation,
			ExitCode: cli.ExitValidation,
		}
	}
	if !cliExport || source != client.DaemonSourceActiveDaemon {
		return "", &cli.Error{Message: "export is a host-local storage operation; select the intended KATA_HOME and clear workspace/active profile selection", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
	}
	dsn, err := config.ExplicitKataDSN()
	if err != nil {
		return "", err
	}
	if dsn == "" {
		return "", &cli.Error{Message: "export is a host-local storage operation; with an active local profile, select the intended KATA_HOME and run " + explicitExportExample, Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
	}
	backend, err := storeopen.BackendForDSN(dsn)
	if err != nil {
		return "", err
	}
	if backend == storeopen.BackendPostgres && strings.TrimSpace(os.Getenv("KATA_POSTGRES_SCHEMA")) == "" {
		return "", &cli.Error{
			Message:  "with an active local profile, set KATA_POSTGRES_SCHEMA explicitly for PostgreSQL export, including KATA_POSTGRES_SCHEMA=kata for the default schema",
			Kind:     cli.KindValidation,
			ExitCode: cli.ExitValidation,
		}
	}
	return profileHome, nil
}

func createBackupParent(path string) error {
	// Split without cleaning so symlinks before .. resolve on disk.
	parent, file := filepath.Split(path)
	if file == "" {
		// The path names a folder, so the write fails.
		return nil
	}
	return os.MkdirAll(cmp.Or(parent, "."), 0o700)
}

// WriteExportOutput exports to a file. It replaces an existing file only when
// the export is complete.
func WriteExportOutput(ctx context.Context, d db.Storage, output string, opts jsonl.ExportOptions) error {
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

func exportProjectIDNotFound(id int64) *cli.Error {
	return &cli.Error{
		Message:  fmt.Sprintf("project ID %d not found", id),
		Kind:     cli.KindNotFound,
		ExitCode: cli.ExitNotFound,
	}
}

// resolveExportProject reconciles the global --project NAME flag with the
// local --project-id N flag. NAME is looked up against the projects table
// using the read-only export handle. Conflicts and unknown names surface as
// validation errors so scripts get a clean failure rather than a silent
// full-DB export.
func resolveExportProject(ctx context.Context, d db.Storage, projectID int64) (int64, error) {
	name := strings.TrimSpace(cli.Flags.Project)
	if name == "" {
		return projectID, nil
	}
	p, err := d.ProjectByName(ctx, name)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return 0, &cli.Error{
				Message:  fmt.Sprintf("project %q not found", name),
				Kind:     cli.KindNotFound,
				ExitCode: cli.ExitNotFound,
			}
		}
		return 0, fmt.Errorf("resolve --project: %w", err)
	}
	if projectID != 0 && projectID != p.ID {
		return 0, &cli.Error{
			Message:  fmt.Sprintf("--project %q resolves to id %d, conflicts with --project-id %d", name, p.ID, projectID),
			Kind:     cli.KindValidation,
			ExitCode: cli.ExitValidation,
		}
	}
	return p.ID, nil
}

func refuseRunningDaemon(ctx context.Context, profileHome string) error {
	const message = "daemon is running for this database; stop it or pass --allow-running-daemon"
	ns, err := daemonruntime.NewNamespace()
	if err != nil {
		return err
	}
	if err := refuseRunningDaemonIn(ctx, ns.DataDir, message); err != nil || profileHome == "" {
		return err
	}
	// A running daemon may still serve this database after the profile's
	// configured DSN changes. Look up the requested hash in the profile home.
	profileNS, err := daemonruntime.NewNamespaceForHome(profileHome, ns.DBHash)
	if err != nil {
		return err
	}
	if profileNS.DataDir == ns.DataDir {
		return nil
	}
	// Probing another home must not create or repair its runtime metadata.
	_, running, err := client.DiscoverResolvedReadOnly(ctx, profileNS.DataDir)
	return runningDaemonError(running, err, message)
}

func refuseRunningDaemonWithMessage(ctx context.Context, message string) error {
	ns, err := daemonruntime.NewNamespace()
	if err != nil {
		return err
	}
	return refuseRunningDaemonIn(ctx, ns.DataDir, message)
}

func refuseRunningDaemonIn(ctx context.Context, dataDir, message string) error {
	_, running, err := client.Discover(ctx, dataDir)
	return runningDaemonError(running, err, message)
}

func runningDaemonError(running bool, err error, message string) error {
	if err != nil {
		return cli.DaemonTargetError(err)
	}
	if running {
		return &cli.Error{
			Message:  message,
			Kind:     cli.KindValidation,
			ExitCode: cli.ExitValidation,
		}
	}
	return nil
}
