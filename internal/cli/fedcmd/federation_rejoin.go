package fedcmd

import (
	"bufio"
	"context"
	"encoding/json/v2"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/cli"
	clientpkg "go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemonruntime"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/storeopen"
	hubclient "go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/textsafe"
)

func federationRevokeAllCmd() *cobra.Command {
	var target string
	cmd := &cobra.Command{
		Use:   "revoke-all",
		Short: "revoke every active federation enrollment offline",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			store, err := openOfflineFederationStore(cmd.Context(), target, "stop the daemon before running `kata federation revoke-all`")
			if err != nil {
				return err
			}
			defer func() { _ = store.Close() }()
			revoked, err := hubclient.RevokeAllActiveEnrollments(cmd.Context(), store)
			if err != nil {
				return err
			}
			return emitOfflineFederationResult(cmd, "federation-revoke-all", map[string]int{"revoked": revoked},
				fmt.Sprintf("revoked %d active federation enrollment(s)\n", revoked),
				cli.AgentRowField("revoked", strconv.Itoa(revoked)))
		},
	}
	cmd.Flags().StringVar(&target, "target", "", "SQLite database path or PostgreSQL DSN (defaults to configured KATA_DSN)")
	return cmd
}

func federationRejoinCmd() *cobra.Command {
	var opts hubclient.RejoinOptions
	var target string
	var yes bool
	cmd := &cobra.Command{
		Use:   "rejoin",
		Short: "back up the local database and rejoin a restored server",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			opts.ProjectName = strings.TrimSpace(cli.Flags.Project)
			if opts.ProjectName == "" || strings.TrimSpace(opts.HubURL) == "" || opts.HubProjectID <= 0 || strings.TrimSpace(opts.Token) == "" {
				return &cli.Error{Message: "rejoin requires --project, --hub-url, --hub-project-id, and --token", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
			}
			store, err := openOfflineFederationStore(ctx, target, "stop the daemon before running `kata federation rejoin`")
			if err != nil {
				return err
			}
			defer func() { _ = store.Close() }()
			home, err := config.KataHome()
			if err != nil {
				return err
			}
			opts.StateDir = filepath.Join(home, "federation-rejoin")
			preview, err := hubclient.InspectRejoin(ctx, store, opts.ProjectName, opts.StateDir)
			if err != nil {
				return err
			}
			printRejoinPreview(cmd, preview)
			if !yes {
				_, _ = fmt.Fprint(cmd.ErrOrStderr(), "Back up the full local database and replace this project from the restored server? [y/N]: ")
				sc := bufio.NewScanner(cmd.InOrStdin())
				if !sc.Scan() || (!strings.EqualFold(strings.TrimSpace(sc.Text()), "y") && !strings.EqualFold(strings.TrimSpace(sc.Text()), "yes")) {
					if sc.Err() != nil {
						return sc.Err()
					}
					return &cli.Error{Message: "rejoin cancelled (pass --yes to confirm non-interactively)", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
				}
			}
			if !cmd.Flags().Changed("serve-downstream") {
				if existing, bErr := store.FederationBindingByProject(ctx, preview.Project.ID); bErr == nil && existing.RelayConfig != nil {
					opts.ServeDownstream = existing.RelayConfig.ServeDownstream
				}
			}
			res, err := hubclient.Rejoin(ctx, store, config.DefaultFederationCredentialStore(), opts)
			if err != nil {
				return err
			}
			return emitOfflineFederationResult(cmd, "federation-rejoin", res,
				fmt.Sprintf("rejoined %s (verified backup: %s)\n", textsafe.Line(res.ProjectName), res.BackupPath),
				cli.AgentRowField("project", res.ProjectName), cli.AgentRowField("backup_path", res.BackupPath),
				cli.AgentRowField("backup_sha256", res.BackupSHA256), cli.AgentRowField("revoked_downstream", strconv.Itoa(res.RevokedDownstream)))
		},
	}
	f := cmd.Flags()
	f.StringVar(&opts.HubURL, "hub-url", "", "restored hub or relay URL")
	f.Int64Var(&opts.HubProjectID, "hub-project-id", 0, "project ID on the restored hub or relay")
	f.StringVar(&opts.Token, "token", "", "fresh enrollment token from the restored server")
	f.StringVar(&opts.Actor, "actor", "", "actor bound to the new enrollment")
	f.BoolVar(&opts.PushEnabled, "push", false, "enable pushing local changes after rejoin")
	f.BoolVar(&opts.ServeDownstream, "serve-downstream", false, "re-enable serving downstream spokes after relay rejoin")
	f.BoolVar(&opts.AllowInsecure, "allow-insecure", false, "allow plain HTTP for non-loopback hub URLs")
	f.StringVar(&opts.BackupPath, "backup", "", "path for the verified full-database JSONL backup")
	f.StringVar(&target, "target", "", "SQLite database path or PostgreSQL DSN (defaults to configured KATA_DSN)")
	f.BoolVar(&yes, "yes", false, "skip interactive confirmation prompt")
	return cmd
}

func emitOfflineFederationResult(cmd *cobra.Command, op string, body any, human string, fields ...cli.AgentField) error {
	switch cli.CurrentOutputMode() {
	case cli.OutputJSON:
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s\n", raw)
		return err
	case cli.OutputAgent:
		return cli.WriteAgentOKLine(cmd.OutOrStdout(), op, fields...)
	default:
		_, err := fmt.Fprint(cmd.OutOrStdout(), human)
		return err
	}
}

func printRejoinPreview(cmd *cobra.Command, p hubclient.RejoinPreview) {
	if cli.CurrentOutputMode() == cli.OutputJSON {
		return
	}
	w := cmd.ErrOrStderr()
	if p.Resuming != nil {
		_, _ = fmt.Fprintf(w, "Resuming interrupted rejoin for %s from phase %s (backup: %s).\n", textsafe.Line(p.Project.Name), p.Resuming.Phase, p.Resuming.BackupPath)
	}
	suffix := ""
	if p.KnownPendingTruncated {
		suffix = "+"
	}
	_, _ = fmt.Fprintf(w, "Changes we know of for %s (incomplete — %d%s listed):\n", textsafe.Line(p.Project.Name), len(p.KnownPendingChanges), suffix)
	if len(p.KnownPendingChanges) == 0 {
		_, _ = fmt.Fprintln(w, "  (none pending locally)")
	}
	for i, ch := range p.KnownPendingChanges {
		if i >= 20 {
			_, _ = fmt.Fprintf(w, "  ... and %d more\n", len(p.KnownPendingChanges)-i)
			break
		}
		_, _ = fmt.Fprintf(w, "  - %s %s %s\n", ch.EventUID, ch.Type, ch.IssueUID)
	}
	_, _ = fmt.Fprint(w,
		"Note: this list is incomplete. Edits accepted by the server before it was restored to an older backup do not appear here, and earlier history of moved issues may live under other projects.\n"+
			"Warning: changes made after the restored backup may be missing on the server.\n"+
			"Warning: signing keys and passwords/tokens are not included in the JSONL backup export.\n")
	if p.ActiveDownstreamEnrollments > 0 {
		_, _ = fmt.Fprintf(w, "Warning: this relay has %d active downstream enrollment(s); they will be revoked after the backup is verified and before the project reopens.\n", p.ActiveDownstreamEnrollments)
	}
}

func openOfflineFederationStore(ctx context.Context, target, daemonMsg string) (db.Storage, error) {
	ns, err := daemonruntime.NewNamespace()
	if err != nil {
		return nil, err
	}
	if _, running, err := clientpkg.Discover(ctx, ns.DataDir); err != nil {
		return nil, cli.DaemonTargetError(err)
	} else if running {
		return nil, &cli.Error{Message: daemonMsg, Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
	}
	dsn := strings.TrimSpace(target)
	if dsn == "" {
		if dsn, err = config.KataDSN(ctx); err != nil {
			return nil, err
		}
	}
	return storeopen.Open(ctx, dsn)
}
