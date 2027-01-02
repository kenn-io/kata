package transfercmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/kit/atomicfile"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/db/storeopen"
	"go.kenn.io/kata/internal/jsonl"
)

// NewImportCmd builds the `kata import` command.
func NewImportCmd() *cobra.Command {
	var input string
	var target string
	var force bool
	var newInstance bool
	var asStandalone bool
	var merge bool
	var revokeEnrollments bool
	var keepEnrollments bool
	var sourceFormat string
	cmd := &cobra.Command{
		Use:   "import",
		Short: "import a kata database export",
		RunE: func(cmd *cobra.Command, _ []string) error {
			format, err := resolveImportSourceFormat(cmd, sourceFormat)
			if err != nil {
				return err
			}
			switch strings.TrimSpace(format) {
			case "", "kata":
				return runKataJSONLImport(cmd, input, target, force, newInstance, merge, asStandalone, revokeEnrollments, keepEnrollments)
			case "beads":
				if err := validateBeadsImportFlags(cmd); err != nil {
					return err
				}
				return runBeadsImport(cmd)
			default:
				return &cli.Error{
					Message:  fmt.Sprintf("unsupported import format %q", format),
					Kind:     cli.KindValidation,
					ExitCode: cli.ExitValidation,
				}
			}
		},
	}
	cmd.Flags().StringVar(&sourceFormat, "source-format", "kata", "import source format (kata or beads)")
	cmd.Flags().StringVar(&input, "input", "", "path to JSONL export")
	cmd.Flags().StringVar(&target, "target", "", "SQLite database path or Postgres DSN to create or merge into")
	cmd.Flags().BoolVar(&force, "force", false, "replace existing target database")
	cmd.Flags().BoolVar(&newInstance, "new-instance", false,
		"keep the target database's new identity instead of reusing the source identity; useful when restoring into a separate copy")
	cmd.Flags().BoolVar(&merge, "merge", false,
		"merge one project snapshot into an existing target database")
	cmd.Flags().BoolVar(&asStandalone, "as-standalone", false,
		"create an independent copy without source connections, credentials, or write leases. The copy keeps issue owners and their --ttl deadlines")
	cmd.Flags().BoolVar(&revokeEnrollments, "revoke-enrollments", false,
		"this replaces a server that was lost or damaged: revoke every active federation enrollment before the server answers anyone")
	cmd.Flags().BoolVar(&keepEnrollments, "keep-enrollments", false,
		"moving this server to new hardware with no data loss: keep active federation enrollments")
	return cmd
}

func resolveImportSourceFormat(cmd *cobra.Command, sourceFormat string) (string, error) {
	// During the import flag migration, root --format values human|json|agent
	// select output mode, while kata|beads are temporary legacy import source
	// values. The sets are intentionally disjoint so this fallback can be
	// removed after the deprecation window without ambiguity.
	legacy := legacyImportSourceFormat()
	if cli.IsImportLegacySourceFormat(legacy) {
		if cmd.Flags().Changed("source-format") {
			return "", &cli.Error{
				Message:  fmt.Sprintf("--format %s cannot be combined with --source-format; use --source-format only", legacy),
				Kind:     cli.KindUsage,
				ExitCode: cli.ExitUsage,
			}
		}
		return legacy, nil
	}
	return strings.TrimSpace(sourceFormat), nil
}

func legacyImportSourceFormat() string {
	for _, format := range cli.Flags.Sel.Formats {
		format = strings.TrimSpace(format)
		if cli.IsImportLegacySourceFormat(format) {
			return format
		}
	}
	// No legacy value: fall back to the last --format occurrence, which is what
	// the removed singular format field held. The caller only acts on a legacy
	// value, so a non-legacy string here is inert.
	if n := len(cli.Flags.Sel.Formats); n > 0 {
		return strings.TrimSpace(cli.Flags.Sel.Formats[n-1])
	}
	return ""
}

func validateBeadsImportFlags(cmd *cobra.Command) error {
	for _, name := range []string{"input", "target", "force", "new-instance", "merge", "as-standalone", "revoke-enrollments", "keep-enrollments"} {
		if cmd.Flags().Changed(name) {
			return &cli.Error{
				Message:  fmt.Sprintf("--%s is not supported with --source-format beads", name),
				Kind:     cli.KindValidation,
				ExitCode: cli.ExitValidation,
			}
		}
	}
	return nil
}

func runKataJSONLImport(cmd *cobra.Command, input, target string, force, newInstance, merge, asStandalone, revokeEnrollments, keepEnrollments bool) error {
	if asStandalone && force {
		return &cli.Error{Message: "--as-standalone cannot be combined with --force", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
	}
	if asStandalone && merge {
		return &cli.Error{Message: "--as-standalone cannot be combined with --merge", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
	}
	if merge && force {
		return &cli.Error{Message: "--force cannot be combined with --merge", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
	}
	if merge && newInstance {
		return &cli.Error{Message: "--new-instance cannot be combined with --merge", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
	}
	if input == "" {
		return &cli.Error{Message: "import requires --input", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
	}
	if target == "" {
		return &cli.Error{Message: "import requires --target", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
	}
	if err := refuseRunningDaemonWithMessage(cmd.Context(),
		"daemon is running in the current KATA_HOME; stop it before importing, or restore to a fresh SQLite path from a separate idle KATA_HOME"); err != nil {
		return err
	}
	backend, err := storeopen.BackendForDSN(target)
	if err != nil {
		return err
	}
	if backend == storeopen.BackendPostgres {
		if merge {
			return runPostgresJSONLMerge(cmd, input, target)
		}
		return runPostgresJSONLImport(cmd, input, target, force, newInstance, asStandalone, revokeEnrollments, keepEnrollments)
	}
	if merge {
		return runSQLiteJSONLMerge(cmd, input, target)
	}
	// Remember whether the main file existed before opening the input. Force
	// authorizes replacement of that target, not a concurrently created one.
	_, mainErr := os.Stat(target)
	mainExists := mainErr == nil
	if mainErr != nil && !errors.Is(mainErr, os.ErrNotExist) {
		return fmt.Errorf("stat import target: %w", mainErr)
	}
	targetExists, err := sqliteFileSetExists(target)
	if err != nil {
		return fmt.Errorf("stat import target: %w", err)
	}
	if targetExists && !force {
		if asStandalone {
			return &cli.Error{Message: "standalone copy requires a fresh target; choose another --target", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
		}
		return &cli.Error{
			Message:  "target already exists; pass --force to replace it",
			Kind:     cli.KindValidation,
			ExitCode: cli.ExitValidation,
		}
	}
	if force && targetExists && !mainExists {
		return fmt.Errorf("target appeared or has orphan SQLite sidecars; recover that file set or choose a fresh destination")
	}
	in, err := os.Open(input) //nolint:gosec // import path is user-provided CLI input
	if err != nil {
		return fmt.Errorf("open import input: %w", err)
	}
	defer func() { _ = in.Close() }()
	tmpTarget, cleanupTmp, err := prepareImportTempTarget(target)
	if err != nil {
		return err
	}
	installed := false
	defer func() {
		if !installed {
			cleanupTmp()
		}
	}()
	d, err := storeopen.Open(cmd.Context(), tmpTarget)
	if err != nil {
		return err
	}
	if err := jsonl.ImportWithOptions(cmd.Context(), in, d, jsonl.ImportOptions{
		RequireFreshTarget:      true,
		NewInstance:             newInstance,
		AsStandalone:            asStandalone,
		RequireEnrollmentChoice: !asStandalone,
		RevokeActiveEnrollments: revokeEnrollments,
		KeepActiveEnrollments:   keepEnrollments,
	}); err != nil {
		_ = d.Close()
		return importCLIError(err)
	}
	if err := d.Close(); err != nil {
		return fmt.Errorf("close import target: %w", err)
	}
	if err := installPreparedSQLiteImport(cmd.Context(), tmpTarget, target, force && mainExists); err != nil {
		return err
	}
	installed = true
	return writeImportSuccess(cmd, target)
}

func projectMergeError(err error) error {
	if _, ok := errors.AsType[*db.ProjectMergeUIDCollisionError](err); !ok {
		return err
	}
	return &cli.Error{
		Message:  err.Error(),
		Kind:     cli.KindConflict,
		Code:     "project_merge_uid_conflict",
		ExitCode: cli.ExitConflict,
		Cause:    err,
	}
}

func runSQLiteJSONLMerge(cmd *cobra.Command, input, target string) error {
	if _, err := os.Stat(target); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &cli.Error{Message: "merge target does not exist", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
		}
		return fmt.Errorf("stat merge target: %w", err)
	}
	version, err := storeopen.PeekSchemaVersion(cmd.Context(), target)
	if err != nil {
		return fmt.Errorf("inspect merge target: %w", err)
	}
	if version == 0 {
		return &cli.Error{Message: "merge target is not initialized", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
	}
	in, err := os.Open(input) //nolint:gosec // import path is user-provided CLI input
	if err != nil {
		return fmt.Errorf("open import input: %w", err)
	}
	defer func() { _ = in.Close() }()
	store, err := storeopen.Open(cmd.Context(), target)
	if err != nil {
		return err
	}
	if err := jsonl.ImportWithOptions(cmd.Context(), in, store, jsonl.ImportOptions{MergeProject: true}); err != nil {
		_ = store.Close()
		return projectMergeError(err)
	}
	if err := store.Close(); err != nil {
		return fmt.Errorf("close merge target: %w", err)
	}
	return writeImportSuccess(cmd, target)
}

func runPostgresJSONLMerge(cmd *cobra.Command, input, target string) error {
	identity, err := config.CanonicalDSNIdentity(target)
	if err != nil {
		return err
	}
	pgConfig, err := postgresRestoreConfig(cmd.Context())
	if err != nil {
		return err
	}
	version, err := pgstore.PeekSchemaVersionWithConfig(cmd.Context(), target, pgConfig)
	if err != nil {
		return err
	}
	if version == 0 {
		return &cli.Error{Message: "merge target does not exist", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
	}
	in, err := os.Open(input) //nolint:gosec // import path is user-provided CLI input
	if err != nil {
		return fmt.Errorf("open import input: %w", err)
	}
	defer func() { _ = in.Close() }()
	store, err := pgstore.OpenWithConfig(cmd.Context(), target, pgConfig)
	if err != nil {
		return err
	}
	if err := jsonl.ImportWithOptions(cmd.Context(), in, store, jsonl.ImportOptions{MergeProject: true}); err != nil {
		_ = store.Close()
		return projectMergeError(err)
	}
	if err := store.Close(); err != nil {
		return fmt.Errorf("close merge target: %w", err)
	}
	return writeImportSuccess(cmd, identity)
}

func importCLIError(err error) error {
	if errors.Is(err, jsonl.ErrEnrollmentChoiceRequired) || errors.Is(err, jsonl.ErrEnrollmentOptionInvalid) {
		return &cli.Error{Message: err.Error(), Code: "enrollment_choice_required", Kind: cli.KindValidation, ExitCode: cli.ExitValidation, Cause: err}
	}
	return err
}

func runPostgresJSONLImport(cmd *cobra.Command, input, target string, force, newInstance, asStandalone, revokeEnrollments, keepEnrollments bool) error {
	identity, err := config.CanonicalDSNIdentity(target)
	if err != nil {
		return err
	}
	pgConfig, err := postgresRestoreConfig(cmd.Context())
	if err != nil {
		return err
	}
	version, err := pgstore.PeekSchemaVersionWithConfig(cmd.Context(), target, pgConfig)
	if err != nil {
		return err
	}
	if version != 0 && !force {
		if asStandalone {
			return &cli.Error{Message: "standalone copy requires a fresh target; choose another --target", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
		}
		return &cli.Error{
			Message:  "target already exists; pass --force to replace it",
			Kind:     cli.KindValidation,
			ExitCode: cli.ExitValidation,
		}
	}
	in, err := os.Open(input) //nolint:gosec // import path is user-provided CLI input
	if err != nil {
		return fmt.Errorf("open import input: %w", err)
	}
	defer func() { _ = in.Close() }()
	store, err := pgstore.OpenWithConfig(cmd.Context(), target, pgConfig)
	if err != nil {
		return err
	}
	installedFreshSchema := store.InstalledFreshSchema()
	instanceUID := store.InstanceUID()
	if err := jsonl.ImportWithOptions(cmd.Context(), in, store, jsonl.ImportOptions{
		RequireFreshTarget:      version == 0,
		NewInstance:             newInstance,
		AsStandalone:            asStandalone,
		RequireEnrollmentChoice: !asStandalone,
		RevokeActiveEnrollments: revokeEnrollments,
		KeepActiveEnrollments:   keepEnrollments,
	}); err != nil {
		_ = store.Close()
		if installedFreshSchema {
			return importCLIError(errors.Join(err, removeFreshPostgresTargetAfterFailure(
				cmd.Context(), target, instanceUID, pgConfig,
			)))
		}
		return importCLIError(err)
	}
	if err := store.Close(); err != nil {
		return fmt.Errorf("close import target: %w", err)
	}
	return writeImportSuccess(cmd, identity)
}

func postgresRestoreConfig(ctx context.Context) (pgstore.Config, error) {
	storageConfig, err := config.KataPostgresStorageConfig(ctx)
	if err != nil {
		return pgstore.Config{}, err
	}
	pgConfig := pgstore.ConfigFromValues(
		storageConfig.Schema, storageConfig.Mode, storageConfig.SchemaOwner,
		storageConfig.AllowInsecure,
	)
	// Import is an explicit offline schema-owner operation. It must prepare a
	// fresh target even when the long-running runtime is validation-only.
	pgConfig.SchemaMode = pgstore.SchemaModeBootstrap
	return pgConfig, nil
}

func removeFreshPostgresTargetAfterFailure(
	parent context.Context,
	target, instanceUID string,
	pgConfig pgstore.Config,
) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 10*time.Second)
	defer cancel()
	return pgstore.RemoveFreshSchemaWithConfig(ctx, target, instanceUID, pgConfig)
}

func writeImportSuccess(cmd *cobra.Command, target string) error {
	if cli.Flags.Quiet || cli.CurrentOutputMode() == cli.OutputJSON {
		return nil
	}
	var err error
	switch cli.CurrentOutputMode() {
	case cli.OutputAgent:
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "OK import source_format=kata target=%s\n", cli.AgentValue(target))
	default:
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "imported %s\n", target)
	}
	return err
}

func prepareImportTempTarget(target string) (string, func(), error) {
	dir := filepath.Dir(target)
	base := filepath.Base(target)
	f, err := os.CreateTemp(dir, "."+base+".import-*")
	if err != nil {
		return "", nil, fmt.Errorf("create import target: %w", err)
	}
	tmpTarget := f.Name()
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpTarget) //nolint:gosec // tmpTarget comes from os.CreateTemp above.
		return "", nil, fmt.Errorf("close import target placeholder: %w", err)
	}
	_ = removeSQLiteFileSetMain(tmpTarget)
	return tmpTarget, func() { _ = removeSQLiteFileSetMain(tmpTarget) }, nil
}

func installImportedTarget(tmpTarget, target string) error {
	targetExists, err := sqliteFileSetExists(target)
	if err != nil {
		return fmt.Errorf("stat import target before install: %w", err)
	}
	if targetExists {
		return fmt.Errorf("target already exists; refusing to overwrite a destination that appeared during import")
	}
	if _, err := moveSQLiteFileSet(tmpTarget, target); err != nil {
		return fmt.Errorf("install import target: %w", err)
	}
	return nil
}

func moveSQLiteFileSet(from, to string) (bool, error) {
	moved := make([]string, 0, 3)
	for _, suffix := range []string{"", "-wal", "-shm"} {
		src := from + suffix
		dst := to + suffix
		if _, err := os.Stat(src); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return len(moved) > 0, fmt.Errorf("stat %s: %w", src, err)
		}
		if err := atomicfile.RenameNoReplace(src, dst); err != nil {
			var rollbackErr error
			for _, m := range slices.Backward(moved) {
				oldSrc := to + m
				oldDst := from + m
				if err := atomicfile.RenameNoReplace(oldSrc, oldDst); err != nil {
					rollbackErr = errors.Join(rollbackErr, fmt.Errorf("rollback %s: %w", m, err))
				}
			}
			return len(moved) > 0, errors.Join(fmt.Errorf("rename %s: %w", suffix, err), rollbackErr)
		}
		moved = append(moved, suffix)
	}
	return len(moved) > 0, nil
}

func sqliteFileSetExists(path string) (bool, error) {
	for _, name := range sqliteFileSetPaths(path) {
		if _, err := os.Stat(name); err == nil { //nolint:gosec // path is an explicit import target or temp/backup path, plus SQLite sidecars.
			return true, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
	}
	return false, nil
}

func removeSQLiteFileSetMain(path string) error {
	var out error
	for _, name := range sqliteFileSetPaths(path) {
		if err := os.Remove(name); err != nil && !os.IsNotExist(err) { //nolint:gosec // path is os.CreateTemp output or a suffix of explicit --target for import replacement.
			out = errors.Join(out, err)
		}
	}
	return out
}

func sqliteFileSetPaths(path string) []string {
	return []string{path, path + "-wal", path + "-shm"}
}
