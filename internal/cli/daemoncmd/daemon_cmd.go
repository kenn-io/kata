package daemoncmd

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
	"uuid"

	"go.kenn.io/kata/internal/db/sqlitestore"

	"github.com/spf13/cobra"
	kitdaemon "go.kenn.io/kit/daemon"
	"go.kenn.io/kit/embedlocal"
	"go.kenn.io/kit/safefileio"

	"go.kenn.io/kata/internal/activity"
	"go.kenn.io/kata/internal/agentsview"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/mcpcmd"
	"go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/daemon/cronapi"
	"go.kenn.io/kata/internal/daemon/federationapi"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/daemon/search"
	"go.kenn.io/kata/internal/daemon/sweep"
	"go.kenn.io/kata/internal/daemonruntime"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/db/storeopen"
	"go.kenn.io/kata/internal/docbank"
	"go.kenn.io/kata/internal/embedding"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/federationsigning"
	"go.kenn.io/kata/internal/githubsync"
	"go.kenn.io/kata/internal/hooks"
	"go.kenn.io/kata/internal/httpurl"
	"go.kenn.io/kata/internal/issuesync"
	"go.kenn.io/kata/internal/linearsync"
	"go.kenn.io/kata/internal/notionsync"
	"go.kenn.io/kata/internal/planesync"
	"go.kenn.io/kata/internal/reminderssync"
	"go.kenn.io/kata/internal/rootbridge"
	"go.kenn.io/kata/internal/teammate/selection"
	"go.kenn.io/kata/internal/telemetry"
	"go.kenn.io/kata/internal/todoistsync"
	"go.kenn.io/kata/internal/twentysync"
	"go.kenn.io/kata/internal/vector"
	"go.kenn.io/kata/internal/version"
	kataweb "go.kenn.io/kata/internal/web"
	kataclient "go.kenn.io/kata/pkg/client"
)

// NewDaemonCmd builds the `kata daemon` command.
func NewDaemonCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "daemon", Short: "manage the kata daemon"}
	cmd.AddCommand(daemonLocalEmbeddingsCmd(), daemonStartCmd(), daemonStatusCmd(), daemonLocateCmd(), daemonStopCmd(), daemonRestartCmd(), daemonReloadCmd(), daemonLogsCmd(), daemonDiagnoseCmd(), daemonRecoverCmd())
	return cmd
}

const daemonTelemetryHeartbeatInterval = 24 * time.Hour

const (
	// daemonShutdownDrainTimeout is the shared budget for draining HTTP
	// handlers, daemon workers, hooks, and platform cleanup.
	daemonShutdownDrainTimeout = 25 * time.Second
	// daemonRestartProcessWaitTimeout leaves time after the internal drain
	// deadline for final cleanup and observable process exit.
	daemonRestartProcessWaitTimeout = daemonShutdownDrainTimeout + 5*time.Second
)

// daemonOwnerLockWait lets a replaced daemon finish its drain, which outlasts
// its runtime record, before startup refuses its store. A var for tests.
var daemonOwnerLockWait = daemonRestartProcessWaitTimeout

// daemonReadinessWait is the ordinary budget for a detached daemon that can
// open its store to publish readiness. A var for tests.
var daemonReadinessWait = 5 * time.Second

var newTelemetryReporter = func(opts telemetry.Options) telemetry.Client {
	return telemetry.NewReporterOrDisabled(opts)
}

var runExternalRootRunner = func(ctx context.Context, runner *rootbridge.Runner) error {
	return runner.Run(ctx)
}

type issueSyncDaemonRunner interface {
	Run(context.Context) error
}

var newGitHubSyncDaemonRunner = func(config githubsync.RunnerConfig) issueSyncDaemonRunner {
	return githubsync.NewRunner(config)
}

var newNotionSyncDaemonRunner = func(cfg notionsync.RunnerConfig) issueSyncDaemonRunner {
	return notionsync.NewRunner(cfg)
}

var newNotionSyncClient = notionsync.NewClient

var newPlaneSyncDaemonRunner = func(cfg planesync.RunnerConfig) issueSyncDaemonRunner {
	return planesync.NewRunner(cfg)
}

var newPlaneSyncClient = planesync.NewClient
var newTwentySyncDaemonRunner = func(cfg twentysync.RunnerConfig) issueSyncDaemonRunner {
	return twentysync.NewRunner(cfg)
}

var newTwentySyncClient = twentysync.NewClient

var newLinearSyncDaemonRunner = func(cfg linearsync.RunnerConfig) issueSyncDaemonRunner {
	return linearsync.NewRunner(cfg)
}

var newLinearSyncClient = linearsync.NewClient

var newTodoistSyncDaemonRunner = func(cfg todoistsync.RunnerConfig) issueSyncDaemonRunner { return todoistsync.NewRunner(cfg) }
var newTodoistSyncClient = todoistsync.NewClient

var newRemindersSyncDaemonRunner = func(cfg reminderssync.RunnerConfig) issueSyncDaemonRunner {
	return reminderssync.NewRunner(cfg)
}
var newRemindersSyncClient = reminderssync.NewClient

var newGitHubSyncHTTPFetcher = githubsync.NewHTTPFetcher

var openEmbeddingVectorIndex = func(
	ctx context.Context,
	store db.Storage,
	vectorsPath string,
) (*vector.Index, error) {
	if postgresStore, ok := store.(*pgstore.Store); ok {
		return vector.OpenPostgres(ctx, postgresStore.DB)
	}
	return vector.Open(ctx, vectorsPath)
}

func newConfiguredGitHubSyncFetcher(cfg config.GitHubSyncConfig) githubsync.Fetcher {
	return newGitHubSyncHTTPFetcher(githubsync.HTTPFetcherConfig{
		CredentialResolver: githubsync.NewCredentialResolver(cfg, nil),
	})
}

func newConfiguredNotionSyncFetcher(cfg config.NotionSyncConfig) notionsync.Fetcher {
	return newNotionSyncClient(notionsync.ClientConfig{TokenEnv: cfg.TokenEnv})
}
func newConfiguredPlaneSyncFetcher(cfg config.PlaneSyncConfig) planesync.Fetcher {
	return newPlaneSyncClient(planesync.ClientConfig{Daemon: cfg})
}
func newConfiguredLinearSyncFetcher(cfg config.LinearSyncConfig) linearsync.Fetcher {
	return newLinearSyncClient(linearsync.ClientConfig{Daemon: cfg})
}
func newConfiguredTwentySyncFetcher(cfg config.TwentySyncConfig) twentysync.Fetcher {
	return newTwentySyncClient(twentysync.ClientConfig{Daemon: cfg})
}
func newConfiguredTodoistSyncFetcher(cfg config.TodoistSyncConfig) todoistsync.Fetcher {
	return newTodoistSyncClient(todoistsync.ClientConfig{Daemon: cfg})
}

func newConfiguredRemindersSyncFetcher(cfg config.RemindersSyncConfig) reminderssync.Fetcher {
	_, scheduled := newConfiguredRemindersSyncFetchers(cfg)
	return scheduled
}

func newConfiguredRemindersSyncFetchers(cfg config.RemindersSyncConfig) (raw, scheduled reminderssync.Fetcher) {
	raw = newRemindersSyncClient()
	return raw, reminderssync.NewAllowlistFetcher(raw, cfg.AllowedListIDs)
}

type daemonStartOutput struct {
	Action      string `json:"action"`
	PID         int    `json:"pid"`
	ReplacedPID int    `json:"replaced_pid,omitzero"`
	Address     string `json:"address"`
	DBPath      string `json:"db_path,omitempty"`
	WebURL      string `json:"web_url,omitempty"`
}

type daemonLocateOutput struct {
	Source         string `json:"source"`
	Kind           string `json:"kind"`
	Network        string `json:"network"`
	Scheme         string `json:"scheme"`
	Address        string `json:"address"`
	RequestBaseURL string `json:"request_base_url,omitempty"`
}

func daemonLocateCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "locate",
		Short: "inspect the selected daemon endpoint without starting it",
		Long: "Print the running daemon endpoint selected by Kata without starting or restarting it. Stopped targets return diagnosis and recovery guidance. Resolution order is " +
			"--daemon, KATA_SERVER, .kata.local.toml [server].url or daemon walking up from " +
			"--workspace or the current directory, active_daemon, then the local daemon. " +
			"Local addresses use unix:///path for Unix sockets or host:port for HTTP over TCP; " +
			"configured remotes use their canonical HTTP(S) URL. Output never includes authentication credentials.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			out, err := locateDaemon(cmd.Context())
			if err != nil {
				return err
			}
			if cli.CurrentOutputMode() == cli.OutputJSON {
				return cli.EmitJSON(cmd.OutOrStdout(), out)
			}
			if cli.CurrentOutputMode() == cli.OutputAgent {
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "OK daemon source=%s kind=%s network=%s scheme=%s address=%s",
					cli.AgentValue(out.Source), cli.AgentValue(out.Kind), cli.AgentValue(out.Network),
					cli.AgentValue(out.Scheme), cli.AgentValue(out.Address))
				if err == nil && out.RequestBaseURL != "" {
					_, err = fmt.Fprintf(cmd.OutOrStdout(), " request_base_url=%s", cli.AgentValue(out.RequestBaseURL))
				}
				if err == nil {
					_, err = fmt.Fprintln(cmd.OutOrStdout())
				}
				return err
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), out.Address)
			return err
		},
	}
}

func locateDaemon(ctx context.Context) (daemonLocateOutput, error) {
	var target client.RunningDaemon
	source := client.DiscoveryLabelLocalDefault
	kind := "local"
	if injected, ok := ctx.Value(client.BaseURLKey{}).(string); ok && injected != "" && cli.Flags.Daemon == "" {
		target = client.RunningDaemon{BaseURL: injected, Address: injected, Network: "tcp", Scheme: "http"}
	} else {
		budget := cli.EnvHTTPTimeout(cli.DefaultHTTPTimeout)
		inspectCtx, cancelInspect := context.WithTimeout(ctx, budget)
		defer cancelInspect()
		selection, err := client.InspectSelection(inspectCtx, cli.WorkspaceStartForRemote(), cli.Flags.Daemon)
		if err != nil {
			return daemonLocateOutput{}, cli.DaemonTargetError(err)
		}
		probeCtx, cancelProbe := context.WithTimeout(ctx, httpurl.TimeoutFor(selection.Resolved.BaseURL, budget))
		defer cancelProbe()
		diagnosis, selection, err := cli.ProbeDaemonSelection(probeCtx, cli.SelectedDaemonDiagnosis(selection, ""), selection)
		if err != nil {
			return daemonLocateOutput{}, err
		}
		if diagnosis.State != "ready" {
			return daemonLocateOutput{}, cli.DiagnosisError(diagnosis)
		}
		target = selection.Resolved.Running()
		source = selection.Resolved.DiscoveryLabel()
		if cli.Flags.Daemon != "" {
			source = client.DiscoveryLabelDaemonFlag
		}
		if target.ConfiguredRemote {
			kind = "remote"
		}
	}
	requestBaseURL := target.BaseURL
	if target.Network == "unix" {
		requestBaseURL = ""
	}
	return daemonLocateOutput{Source: source, Kind: kind, Network: target.Network, Scheme: target.Scheme, Address: target.Address, RequestBaseURL: requestBaseURL}, nil
}

var (
	startDetachedDaemon  = defaultStartDetachedDaemon
	runDaemonForeground  = runDaemonWithConsent
	launchDetachedDaemon = defaultLaunchDetachedDaemon
)

func daemonStartCmd() *cobra.Command {
	var (
		listen            string
		insecureReadonly  bool
		foreground        bool
		checkStartup      bool
		allowDevMigration bool
		noAutoToken       bool
	)
	cmd := &cobra.Command{
		Use:   "start",
		Short: "start the daemon",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := requireCurrentHomeDaemonCommand(); err != nil {
				return err
			}
			if cli.CurrentOutputMode() == cli.OutputAgent {
				return &cli.Error{
					Message:  "kata daemon start does not support --agent; run without output formatting",
					Kind:     cli.KindUsage,
					ExitCode: cli.ExitUsage,
				}
			}
			allowMigration := allowDevMigrationFromEnv(allowDevMigration)
			if checkStartup {
				return checkDaemonStartupAndMigration(cmd.Context(), listen, insecureReadonly, noAutoToken, allowMigration)
			}
			if foreground {
				ctx, cancel := context.WithCancel(cmd.Context())
				defer cancel()
				cli.DaemonProcessEntered = true
				return runDaemonForeground(ctx, listen, insecureReadonly, noAutoToken, allowMigration)
			}
			out, err := startDetachedDaemonLocked(cmd.Context(), listen, insecureReadonly, noAutoToken, allowMigration)
			if err != nil {
				return err
			}
			if cli.CurrentOutputMode() == cli.OutputJSON {
				return cli.EmitJSON(cmd.OutOrStdout(), out)
			}
			switch out.Action {
			case "already_running":
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "daemon already running pid=%d address=%s\n", out.PID, out.Address)
			case "replaced":
				_, err = fmt.Fprintf(cmd.OutOrStdout(),
					"replaced auto-started daemon pid=%d; started pid=%d address=%s\n",
					out.ReplacedPID, out.PID, out.Address)
			default:
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "started pid=%d address=%s\n", out.PID, out.Address)
			}
			if err == nil {
				err = writeDaemonWebURL(cmd.OutOrStdout(), out.WebURL)
			}
			return err
		},
	}
	cmd.Flags().BoolVar(&checkStartup, "check-startup", false, "check startup settings")
	_ = cmd.Flags().MarkHidden("check-startup")
	cmd.Flags().BoolVar(&allowDevMigration, "allow-dev-migration", false,
		"allow this development build to upgrade an existing SQLite database (also KATA_ALLOW_DEV_MIGRATION=1)")
	cmd.Flags().BoolVar(&foreground, "foreground", false,
		"run the daemon in the current process instead of starting it in the background")
	cmd.Flags().BoolVar(&noAutoToken, "no-auto-token", false, "disable creating a persisted daemon token; eligible existing tokens are still reused")
	cmd.Flags().StringVar(&listen, "listen", "",
		"bind TCP at host:port (admin-only; non-public addresses only). "+
			"Falls back to $KATA_HOME/config.toml's `listen` value when "+
			"unset. Default with neither: Unix socket on Unix; loopback TCP on Windows.")
	cmd.Flags().BoolVar(&insecureReadonly, "insecure-readonly", false,
		"permit unauthenticated reads on non-loopback TCP when no token "+
			"is configured (DEV ONLY — production must use a token).")
	return cmd
}

// startDetachedDaemonLocked holds the start lock an in-place restart holds
// until its replacement is ready, so an explicit start adopts that replacement
// instead of launching into the handoff. Restart's own startup already holds it.
func startDetachedDaemonLocked(ctx context.Context, listen string, insecureReadonly, noAutoToken, allowDevMigration bool) (daemonStartOutput, error) {
	if err := requireUnmanagedCurrentDaemon(ctx); err != nil {
		return daemonStartOutput{}, err
	}
	ns, err := daemonruntime.NewNamespace()
	if err != nil {
		return daemonStartOutput{}, err
	}
	release, err := (kitdaemon.RuntimeStore{Dir: ns.DataDir}).AcquireStartLock(ctx)
	if err != nil {
		return daemonStartOutput{}, err
	}
	defer release()
	return startDetachedDaemon(ctx, listen, insecureReadonly, noAutoToken, allowDevMigration)
}

func defaultStartDetachedDaemon(ctx context.Context, listen string, insecureReadonly, noAutoToken, allowDevMigration bool) (daemonStartOutput, error) {
	if err := requireUnmanagedCurrentDaemon(ctx); err != nil {
		return daemonStartOutput{}, err
	}
	ns, err := daemonruntime.NewNamespace()
	if err != nil {
		return daemonStartOutput{}, err
	}
	if err := ns.EnsureDirs(); err != nil {
		return daemonStartOutput{}, err
	}
	effectiveListen, err := effectiveDaemonListen(listen)
	if err != nil {
		return daemonStartOutput{}, err
	}
	requestedEndpoint, err := chooseEndpoint(ns, effectiveListen)
	if err != nil {
		return daemonStartOutput{}, err
	}
	replacedPID := 0
	if rec, ok := liveDaemonRecord(ns.DataDir, 0); ok {
		if err := requireUnmanagedRecords([]kitdaemon.RuntimeRecord{rec}); err != nil {
			return daemonStartOutput{}, err
		}
		address := rec.Endpoint().ConfigAddress()
		if effectiveListen != "" && !daemonEndpointMatches(requestedEndpoint, rec.Endpoint()) {
			return daemonStartOutput{}, fmt.Errorf("daemon already running at %s; stop it before starting with listener %s", address, effectiveListen)
		}
		// An explicit start means "keep a daemon resident". An auto-started
		// daemon with idle shutdown armed would exit later, so replace it
		// with an explicit process instead of reporting it as running.
		if !daemonRecordAdvertisesIdleShutdown(ctx, rec) {
			return daemonStartOutputFromRecord("already_running", rec), nil
		}
		if err := checkDaemonStartupAndMigration(ctx, listen, insecureReadonly, noAutoToken, allowDevMigration); err != nil {
			return daemonStartOutput{}, err
		}
		if err := stopIdleShutdownDaemon(ctx, ns, rec); err != nil {
			return daemonStartOutput{}, err
		}
		replacedPID = rec.PID
	}
	var out daemonStartOutput
	for attempts := 0; ; attempts++ {
		out, err = launchDetachedDaemon(ctx, ns.DataDir, listen, insecureReadonly, noAutoToken, allowDevMigration)
		if err != nil {
			return daemonStartOutput{}, err
		}
		if out.Action != "already_running" {
			break
		}
		rec, ok := liveDaemonRecord(ns.DataDir, out.PID)
		if !ok || effectiveListen != "" && !daemonEndpointMatches(requestedEndpoint, rec.Endpoint()) {
			return daemonStartOutput{}, errors.New("daemon disappeared or changed listener while startup was waiting")
		}
		if err := requireUnmanagedRecords([]kitdaemon.RuntimeRecord{rec}); err != nil {
			return daemonStartOutput{}, err
		}
		if !daemonRecordAdvertisesIdleShutdown(ctx, rec) {
			out = daemonStartOutputFromRecord("already_running", rec)
			break
		}
		if attempts >= 1 {
			return daemonStartOutput{}, errors.New("auto-started daemon kept reappearing during explicit start; retry kata daemon start")
		}
		if err := checkDaemonStartupAndMigration(ctx, listen, insecureReadonly, noAutoToken, allowDevMigration); err != nil {
			return daemonStartOutput{}, err
		}
		if err := stopIdleShutdownDaemon(ctx, ns, rec); err != nil {
			return daemonStartOutput{}, err
		}
		replacedPID = rec.PID
	}
	if replacedPID != 0 {
		out.Action = "replaced"
		out.ReplacedPID = replacedPID
	}
	return out, nil
}

func stopIdleShutdownDaemon(ctx context.Context, ns *daemonruntime.Namespace, rec kitdaemon.RuntimeRecord) error {
	if err := requireUnmanagedRecords([]kitdaemon.RuntimeRecord{rec}); err != nil {
		return err
	}
	if err := daemonruntime.SignalDaemonStop(rec, ns.DBHash); err != nil {
		return fmt.Errorf("stop auto-started daemon pid %d: %w", rec.PID, err)
	}
	if err := waitForDaemonProcesses(ctx, []int{rec.PID}, daemonRestartProcessWaitTimeout, kitdaemon.ProcessAlive); err != nil {
		return fmt.Errorf("stop auto-started daemon pid %d: %w", rec.PID, err)
	}
	return nil
}

// daemonRecordAdvertisesIdleShutdown reports whether the live daemon behind
// rec is an owner-local process that will stop itself when idle. Remote
// records are never idle-eligible, and an unreachable daemon is treated as
// resident so an explicit start does not signal a process it cannot inspect.
func daemonRecordAdvertisesIdleShutdown(ctx context.Context, rec kitdaemon.RuntimeRecord) bool {
	endpoint := rec.Endpoint()
	if !endpoint.IsUnix() {
		host, _, err := net.SplitHostPort(endpoint.Address)
		if err != nil {
			return false
		}
		if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
			return false
		}
	}
	httpClient, baseURL := client.LocalHTTPClient(endpoint.ConfigAddress())
	apiClient, err := kataclient.NewWithHTTPClient(baseURL, httpClient)
	if err != nil {
		return false
	}
	resp, err := apiClient.HealthWithResponse(ctx)
	if err != nil || resp == nil || resp.StatusCode >= http.StatusBadRequest {
		return false
	}
	body := resp.Body
	var health cli.DaemonAPIHealth
	if err := json.Unmarshal(body, &health); err != nil {
		return false
	}
	return health.IdleShutdown != nil
}

func detachedDaemonArgs(listen string, insecureReadonly, noAutoToken, allowDevMigration bool) []string {
	args := []string{"daemon", "start", "--foreground"}
	if allowDevMigration {
		args = append(args, "--allow-dev-migration")
	}
	if listen != "" {
		args = append(args, "--listen", listen)
	}
	if insecureReadonly {
		args = append(args, "--insecure-readonly")
	}
	if noAutoToken {
		args = append(args, "--no-auto-token")
	}
	return args
}

func defaultLaunchDetachedDaemon(
	ctx context.Context, dataDir, listen string, insecureReadonly, noAutoToken, allowDevMigration bool,
) (daemonStartOutput, error) {
	ns, err := daemonruntime.NewNamespace()
	if err != nil {
		return daemonStartOutput{}, err
	}
	if filepath.Clean(ns.DataDir) != filepath.Clean(dataDir) {
		return daemonStartOutput{}, errors.New("daemon startup namespace changed while launching")
	}
	effectiveListen, err := effectiveDaemonListen(listen)
	if err != nil {
		return daemonStartOutput{}, err
	}
	requestedEndpoint, err := chooseEndpoint(ns, effectiveListen)
	if err != nil {
		return daemonStartOutput{}, err
	}
	args := detachedDaemonArgs(listen, insecureReadonly, noAutoToken, allowDevMigration)
	opts := kitdaemon.StartDetachedOptions{
		Args:            args,
		Env:             os.Environ(),
		RefuseEphemeral: true,
	}
	logStart := int64(-1)
	if logw := client.DaemonLogWriter(dataDir); logw != nil {
		if info, err := logw.Stat(); err == nil {
			logStart = info.Size()
		}
		opts.Stdout = logw
		opts.Stderr = logw
		defer func() { _ = logw.Close() }()
	}
	exited := make(chan error, 1)
	var pid int
	var childExited atomic.Bool
	opts.AfterStart = func(cmd *exec.Cmd) { pid = cmd.Process.Pid }
	opts.Exited = func(err error) {
		childExited.Store(true)
		exited <- err
	}
	var ownerLocks []string
	if dsn, dsnErr := config.KataDSN(ctx); dsnErr == nil {
		ownerLocks = daemonruntime.StoreOwnerLockPaths(dataDir, dsn)
	}
	if err := daemonruntime.RefuseForeignStoreOwner(ctx, dataDir, ownerLocks); err != nil {
		return daemonStartOutput{}, err
	}
	if err := kitdaemon.StartDetached(ctx, opts); err != nil {
		return daemonStartOutput{}, fmt.Errorf("start daemon: %w", err)
	}

	var record kitdaemon.RuntimeRecord
	adoptedConcurrentDaemon := false
	// The child may first wait for a replaced daemon to release the store.
	err = client.WaitForDaemonStartup(ctx, ownerLocks, daemonOwnerLockWait+daemonReadinessWait, exited, func(context.Context) (bool, error) {
		var ok bool
		record, ok = liveDaemonRecord(dataDir, pid)
		if ok || !childExited.Load() {
			return ok, nil
		}
		record, ok = liveCompatibleDaemonRecord(dataDir, pid, requestedEndpoint, effectiveListen != "")
		adoptedConcurrentDaemon = ok
		return ok, nil
	})
	if err != nil {
		if !childExited.Load() {
			logStart = -1
		}
		return daemonStartOutput{}, cli.DaemonTargetError(client.WithDaemonLog(err, dataDir, logStart))
	}
	action := "started"
	if adoptedConcurrentDaemon {
		action = "already_running"
	}
	return daemonStartOutputFromRecord(action, record), nil
}

func liveCompatibleDaemonRecord(dataDir string, excludePID int, requested kitdaemon.Endpoint, listenerSpecified bool) (kitdaemon.RuntimeRecord, bool) {
	records, err := daemonruntime.ListRuntimeRecords(dataDir)
	if err != nil {
		return kitdaemon.RuntimeRecord{}, false
	}
	for _, record := range records {
		if record.PID == excludePID || !daemonruntime.RuntimeProcessAlive(record) {
			continue
		}
		if listenerSpecified && !daemonEndpointMatches(requested, record.Endpoint()) {
			continue
		}
		return record, true
	}
	return kitdaemon.RuntimeRecord{}, false
}

func daemonEndpointMatches(requested, actual kitdaemon.Endpoint) bool {
	if requested.Network != actual.Network {
		return false
	}
	if requested.Network != kitdaemon.NetworkTCP {
		return filepath.Clean(requested.Address) == filepath.Clean(actual.Address)
	}
	requestedHost, requestedPort, requestedErr := net.SplitHostPort(requested.Address)
	actualHost, actualPort, actualErr := net.SplitHostPort(actual.Address)
	if requestedErr != nil || actualErr != nil || !strings.EqualFold(requestedHost, actualHost) {
		return false
	}
	requestedPortNumber, requestedErr := strconv.Atoi(requestedPort)
	actualPortNumber, actualErr := strconv.Atoi(actualPort)
	if requestedErr != nil || actualErr != nil {
		return false
	}
	if requestedPortNumber == 0 {
		return actualPortNumber > 0 && actualPortNumber <= 65535
	}
	return requestedPortNumber == actualPortNumber
}

func daemonStartOutputFromRecord(action string, rec kitdaemon.RuntimeRecord) daemonStartOutput {
	return daemonStartOutput{
		Action:  action,
		PID:     rec.PID,
		Address: rec.Endpoint().ConfigAddress(),
		DBPath:  rec.Metadata["db_path"],
		WebURL:  rec.Metadata["web_origin"],
	}
}

func writeDaemonWebURL(w io.Writer, webURL string) error {
	if webURL == "" {
		return nil
	}
	_, err := fmt.Fprintf(w, "  web UI:  %s\n", webURL)
	return err
}

func effectiveDaemonListen(listen string) (string, error) {
	if listen != "" {
		return httpd.ResolveInterfaceListen(listen)
	}
	dcfg, err := config.ReadDaemonConfig()
	if err != nil {
		return "", err
	}
	return httpd.ResolveInterfaceListen(effectiveDaemonListenWithConfig(listen, dcfg))
}

func effectiveDaemonListenWithConfig(listen string, dcfg *config.DaemonConfig) string {
	if listen != "" {
		return listen
	}
	if dcfg.Listen != "" {
		return dcfg.Listen
	}
	if addr, ok := listenFromPortEnv(); ok {
		return addr
	}
	return ""
}

func liveDaemonRecord(dataDir string, pid int) (kitdaemon.RuntimeRecord, bool) {
	recs, err := daemonruntime.ListRuntimeRecords(dataDir)
	if err != nil {
		return kitdaemon.RuntimeRecord{}, false
	}
	for _, rec := range recs {
		if pid != 0 && rec.PID != pid {
			continue
		}
		if daemonruntime.RuntimeProcessAlive(rec) {
			return rec, true
		}
	}
	return kitdaemon.RuntimeRecord{}, false
}

func daemonStatusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "report whether a daemon is running",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ns, err := daemonruntime.NewNamespace()
			if err != nil {
				return err
			}
			var recs []kitdaemon.RuntimeRecord
			if _, statErr := os.Stat(ns.DataDir); statErr == nil {
				// Never read runtime records from an unsafe directory. Diagnose below
				// reports the current home as local_unreachable.
				if validationErr := safefileio.ValidatePrivateDir(ns.DataDir); validationErr == nil {
					recs, err = daemonruntime.ListRuntimeRecords(ns.DataDir)
				}
			} else if !errors.Is(statErr, os.ErrNotExist) {
				return statErr
			}
			if err != nil {
				return err
			}
			out := daemonStatusOutput{Daemons: make([]daemonStatusEntry, 0, len(recs))}
			selected, _, err := cli.DiagnoseDaemon(cmd.Context(), "")
			out.Selected = &selected
			var statusErr error
			if err != nil {
				statusErr = cli.DaemonTargetError(err)
			} else if selected.State != "ready" {
				statusErr = cli.DiagnosisError(selected)
			}
			for _, r := range recs {
				// Match discovery, which can select a record controls skip.
				if daemonruntime.RuntimeRecordWorthProbing(r) {
					out.Daemons = append(out.Daemons, daemonStatusEntry{
						PID:              r.PID,
						AutoStarted:      r.Metadata[daemonruntime.RuntimeAutoStartKey] == "1",
						SocketActivation: r.Metadata[daemonruntime.RuntimeSocketActivationKey],
						Version:          daemonRuntimeVersion(r),
						Address:          r.Endpoint().ConfigAddress(),
						WebURL:           r.Metadata["web_origin"],
						DBPath:           r.Metadata["db_path"],
						StartedAt:        r.StartedAt,
						MCP:              r.Metadata["mcp"],
						ConfigSources:    runtimeConfigSources(r.Metadata),
					})
				}
			}
			switch cli.CurrentOutputMode() {
			case cli.OutputAgent:
				status := "stopped"
				if len(out.Daemons) > 0 {
					status = "running"
				}
				daemonFields := ""
				if len(out.Daemons) == 1 && out.Daemons[0].WebURL != "" {
					daemonFields = " web_url=" + out.Daemons[0].WebURL
				}
				if len(out.Daemons) == 1 && out.Daemons[0].MCP != "" {
					daemonFields += " mcp=" + out.Daemons[0].MCP
				}
				if len(out.Daemons) == 1 && out.Daemons[0].AutoStarted {
					daemonFields += " auto_started=true"
				}
				if len(out.Daemons) == 1 && out.Daemons[0].SocketActivation != "" {
					daemonFields += " socket_activation=" + cli.AgentValue(out.Daemons[0].SocketActivation)
				}
				message := ""
				if selected.Message != "" {
					message = " message=" + cli.AgentValue(selected.Message)
				}
				if selected.RootSigning != nil {
					message += " root_signing=unavailable"
				}
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "OK daemon status=%s%s selected_state=%s selected_profile=%s%s\n", status, daemonFields, selected.State, cli.AgentValue(selected.Profile), message); err != nil {
					return err
				}
				return statusErr
			case cli.OutputJSON:
				if err := cli.EmitJSON(cmd.OutOrStdout(), out); err != nil {
					return err
				}
				return statusErr
			}
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "Selected daemon: %s (source: %s)\n", selected.State, selected.Source); err != nil {
				return err
			}
			// The selected state is already shown; stderr keeps the recovery hint.
			if cli, ok := errors.AsType[*cli.Error](statusErr); ok && selected.State == "local_unreachable" {
				cli.Message = ""
				cli.Hint = selected.NextAction
			}
			if selected.Message != "" {
				reason := selected.Message
				for _, d := range out.Daemons {
					if selected.StatusReason != "" && d.PID == selected.PID && d.Address == selected.Endpoint {
						reason = selected.StatusReason
						break
					}
				}
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "  reason: %s\n", reason); err != nil {
					return err
				}
			}
			if selected.RootSigning != nil {
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "  warning: %s\n", federationapi.RootSigningWarning(*selected.RootSigning)); err != nil {
					return err
				}
			}
			if len(out.Daemons) == 0 {
				_, _ = fmt.Fprintln(cmd.OutOrStdout(), "No kata daemon is running in the current KATA_HOME.")
				return statusErr
			}
			for _, d := range out.Daemons {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "kata running at %s\n", daemonStatusAddress(d.Address))
				if d.WebURL != "" {
					_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  web UI:  %s\n", d.WebURL)
				}
				if d.MCP != "" {
					_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  MCP:     %s\n", d.MCP)
				}
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  pid:     %d\n", d.PID)
				if d.AutoStarted {
					_, _ = fmt.Fprintln(cmd.OutOrStdout(), "  started: automatically by a kata command")
				}
				if d.SocketActivation != "" {
					_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  managed: %s socket activation\n", d.SocketActivation)
				}
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  version: %s\n", d.Version)
				if !d.StartedAt.IsZero() {
					uptime := time.Since(d.StartedAt).Round(time.Second)
					_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  uptime:  %s\n", uptime)
				}
			}
			return statusErr
		},
	}
}

func daemonStatusAddress(address string) string {
	if strings.Contains(address, "://") {
		return address
	}
	return "http://" + address
}

type daemonStatusOutput struct {
	Selected *cli.DaemonDiagnosis `json:"selected,omitempty"`
	Daemons  []daemonStatusEntry  `json:"daemons"`
}

type daemonStatusEntry struct {
	PID           int               `json:"pid"`
	Version       string            `json:"version"`
	Address       string            `json:"address"`
	WebURL        string            `json:"web_url,omitempty"`
	DBPath        string            `json:"db_path"`
	StartedAt     time.Time         `json:"started_at"`
	MCP           string            `json:"mcp,omitempty"` // "serving" or "unavailable" when [mcp] is enabled
	ConfigSources map[string]string `json:"config_sources,omitempty"`
	AutoStarted   bool              `json:"auto_started,omitzero"`
	// SocketActivation names the service manager that owns the listener.
	SocketActivation string `json:"socket_activation,omitempty"`
}

func runtimeConfigSources(metadata map[string]string) map[string]string {
	var sources map[string]string
	for key, value := range metadata {
		if strings.HasPrefix(key, "config_") && strings.HasSuffix(key, "_source") {
			if sources == nil {
				sources = make(map[string]string)
			}
			sources[strings.TrimSuffix(strings.TrimPrefix(key, "config_"), "_source")] = value
		}
	}
	return sources
}

func daemonRuntimeVersion(r kitdaemon.RuntimeRecord) string {
	if r.Version == "" {
		return "unknown"
	}
	return r.Version
}

func noteSkippedDaemons(stderr io.Writer, records []kitdaemon.RuntimeRecord) {
	for _, record := range records {
		switch kitdaemon.RuntimeProcessScope(record) {
		case kitdaemon.ProcessScopeForeign:
			_, _ = fmt.Fprintf(stderr, "skipping daemon pid=%d (another PID namespace)\n", record.PID)
		case kitdaemon.ProcessScopeUnknown:
			_, _ = fmt.Fprintf(stderr, "skipping daemon pid=%d (unverifiable identity)\n", record.PID)
		}
	}
}

func daemonStopCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "stop",
		Short: "gracefully stop the running daemon and wait until it stops serving",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := requireCurrentHomeDaemonCommand(); err != nil {
				return err
			}
			ns, err := daemonruntime.NewNamespace()
			if err != nil {
				return err
			}
			recs, err := daemonruntime.ListRuntimeRecords(ns.DataDir)
			if err != nil {
				return err
			}
			// Only a live managed record refuses. The home's setting alone must
			// not, so an ordinary daemon left over from before activation was
			// enabled can still be stopped instead of blocking the service.
			for _, record := range recs {
				if mode := record.Metadata[daemonruntime.RuntimeSocketActivationKey]; mode != "" && daemonruntime.RuntimeProcessAlive(record) {
					return config.SocketActivationControlError(mode)
				}
			}
			noteSkippedDaemons(cmd.ErrOrStderr(), recs)
			pids := make([]int, 0, len(recs))
			for _, r := range recs {
				if !daemonruntime.RuntimeProcessAlive(r) {
					continue
				}
				// SignalDaemonStop is platform-specific: SIGTERM on Unix,
				// a named stop event on Windows.
				if err := daemonruntime.SignalDaemonStop(r, ns.DBHash); err != nil {
					return &cli.Error{Kind: cli.KindInternal, ExitCode: cli.ExitInternal, Message: fmt.Sprintf("stop pid %d: %v", r.PID, err)}
				}
				pids = append(pids, r.PID)
			}
			if err := waitForDaemonProcesses(cmd.Context(), pids, daemonRestartProcessWaitTimeout, func(pid int) bool {
				_, ok := liveDaemonRecord(ns.DataDir, pid)
				return ok
			}); err != nil {
				return err
			}
			switch cli.CurrentOutputMode() {
			case cli.OutputHuman:
				for _, pid := range pids {
					_, _ = fmt.Fprintf(cmd.OutOrStdout(), "stopped pid=%d\n", pid)
				}
			case cli.OutputAgent:
				switch len(pids) {
				case 0:
					_, _ = fmt.Fprintln(cmd.OutOrStdout(), "OK daemon action=stop stopped=0")
				case 1:
					_, _ = fmt.Fprintf(cmd.OutOrStdout(), "OK daemon action=stop pid=%d\n", pids[0])
				default:
					_, _ = fmt.Fprintf(cmd.OutOrStdout(), "OK daemon action=stop stopped=%d pids=%s\n",
						len(pids), cli.AgentValue(joinInts(pids, ",")))
				}
			case cli.OutputJSON:
				return cli.EmitJSON(cmd.OutOrStdout(), daemonStopOutput{
					Action:  "stop",
					Stopped: len(pids),
					PIDs:    pids,
				})
			}
			return nil
		},
	}
}

type daemonStopOutput struct {
	Action  string `json:"action"`
	Stopped int    `json:"stopped"`
	PIDs    []int  `json:"pids"`
}

// unsupportedDaemonRestartError explains how to replace a daemon that cannot
// accept an installed-executable restart request.
func unsupportedDaemonRestartError(rec kitdaemon.RuntimeRecord) error {
	note := ""
	if endpoint := rec.Endpoint(); !endpoint.IsUnix() && endpoint.Address != "" {
		note = " (it was listening on " + endpoint.Address + ")"
	}
	reason := "is from an older kata release; as a one-time step,"
	if rec.Metadata[daemonruntime.RuntimeRestartExecutableKey] == "0" {
		reason = "could not identify its installed executable at startup, so it cannot restart itself;"
	}
	return fmt.Errorf("daemon pid %d %s run 'kata daemon stop', then 'kata daemon start' in its original host shell or service with its original startup options%s", rec.PID, reason, note)
}

func checkRestartHome(ctx context.Context) error {
	_, profile, err := client.InspectStorageSelection(ctx, cli.WorkspaceStartForRemote())
	if err != nil || profile == "" {
		return nil
	}
	home, err := config.KataHome()
	if err != nil {
		return err
	}
	current, err := os.Stat(home)
	selected, profileErr := os.Stat(profile)
	if err == nil && profileErr == nil && os.SameFile(current, selected) {
		return nil
	}
	message := "no daemon is running in the current home, and the selected profile uses a different one: " + profile +
		"; run kata daemon diagnose with the profile selected and follow its next step; restart in that home only if it reports ready: set KATA_HOME to that path and " + cli.ProfileEnvAdvice
	return &cli.Error{Message: message, Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
}

func daemonRestartCmd() *cobra.Command {
	var (
		listen           string
		insecureReadonly bool
		noAutoToken      bool
		generation       string
	)
	cmd := &cobra.Command{
		Use:   "restart",
		Short: "restart the daemon",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := requireCurrentHomeDaemonCommand(); err != nil {
				return err
			}
			if err := requireUnmanagedCurrentDaemon(cmd.Context()); err != nil {
				return err
			}
			ns, err := daemonruntime.NewNamespace()
			if err != nil {
				return err
			}
			lockCtx, cancel := restartLockContext(cmd.Context(), generation)
			defer cancel()
			running, release, err := lockLiveDaemons(lockCtx, ns, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			defer release()
			if generation != "" {
				record, err := selectRestartGeneration(running, generation)
				if err != nil {
					return err
				}
				running = []kitdaemon.RuntimeRecord{record}
			}
			if err := requireRestartable(running); err != nil {
				return err
			}
			pids := make([]int, 0, len(running))
			var out daemonStartOutput
			allowDevMigration := allowDevMigrationFromEnv(false)
			if len(running) == 0 {
				if err := checkRestartHome(cmd.Context()); err != nil {
					return err
				}
				if err := checkDaemonStartupAndMigration(cmd.Context(), listen, insecureReadonly, noAutoToken, allowDevMigration); err != nil {
					return fmt.Errorf("restart: validate replacement: %w", err)
				}
				out, err = startDetachedDaemon(cmd.Context(), listen, insecureReadonly, noAutoToken, allowDevMigration)
				if err != nil {
					return err
				}
			} else {
				var flags []string
				for _, name := range []string{"listen", "insecure-readonly", "no-auto-token"} {
					if f := cmd.Flags().Lookup(name); f.Changed {
						flags = append(flags, "--"+name+"="+f.Value.String())
					}
				}
				if allowDevMigration {
					flags = append(flags, "--allow-dev-migration")
				}
				pids, out, err = restartRunningDaemons(cmd.Context(), ns, running, flags)
				if err != nil {
					return err
				}
			}
			switch cli.CurrentOutputMode() {
			case cli.OutputJSON:
				return cli.EmitJSON(cmd.OutOrStdout(), daemonRestartOutput{
					Action:  "restart",
					Stopped: len(pids),
					PIDs:    pids,
					PID:     out.PID,
					Address: out.Address,
					DBPath:  out.DBPath,
					WebURL:  out.WebURL,
				})
			case cli.OutputAgent:
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "OK daemon action=restart pid=%d stopped=%d", out.PID, len(pids))
				if len(pids) > 0 {
					_, _ = fmt.Fprintf(cmd.OutOrStdout(), " pids=%s", cli.AgentValue(joinInts(pids, ",")))
				}
				if out.WebURL != "" {
					_, _ = fmt.Fprintf(cmd.OutOrStdout(), " web_url=%s", cli.AgentValue(out.WebURL))
				}
				_, _ = fmt.Fprintln(cmd.OutOrStdout())
			case cli.OutputHuman:
				if len(pids) == 0 {
					_, err = fmt.Fprintf(cmd.OutOrStdout(), "started pid=%d address=%s (was not running)\n", out.PID, out.Address)
				} else {
					_, err = fmt.Fprintf(cmd.OutOrStdout(), "restarted pid=%d address=%s\n", out.PID, out.Address)
				}
				if err == nil {
					err = writeDaemonWebURL(cmd.OutOrStdout(), out.WebURL)
				}
			}
			return err
		},
	}
	cmd.Flags().StringVar(&listen, "listen", "",
		"bind the replacement daemon to host:port (overrides config.toml)")
	cmd.Flags().BoolVar(&noAutoToken, "no-auto-token", false, "disable creating a persisted daemon token; eligible existing tokens are still reused")
	cmd.Flags().BoolVar(&insecureReadonly, "insecure-readonly", false,
		"permit unauthenticated reads on non-loopback TCP when no token is configured (DEV ONLY)")
	cmd.Flags().StringVar(&generation, "generation", "", "restart only this daemon generation")
	_ = cmd.Flags().MarkHidden("generation")
	return cmd
}

type daemonStartupPreflight struct {
	Listener       net.Listener
	Config         *config.DaemonConfig
	Web            config.WebConfig
	MCPToken       string
	AgentsView     *agentsview.Service
	UsageConfig    config.ResolvedAgentsView
	Listen         string
	Namespace      *daemonruntime.Namespace
	Endpoint       kitdaemon.Endpoint
	DBPath         string
	StoreConfig    storeopen.Config
	KataHome       string
	HookConfigPath string
	HookConfig     hooks.LoadedConfig
	Embedder       *embedding.Client
	VectorsPath    string
	SavedEmbedding config.EmbeddingsConfig
	ChoiceErr      error
}

func preflightDaemonStartup(ctx context.Context, listen string, insecureReadonly, noAutoToken bool) (_ daemonStartupPreflight, returnErr error) {
	var activated net.Listener
	defer func() {
		if returnErr != nil && activated != nil {
			_ = activated.Close()
		}
	}()
	dcfg, err := config.ReadDaemonConfig()
	if err != nil {
		return daemonStartupPreflight{}, err
	}
	if dcfg.SocketActivation != "" {
		if listen != "" || dcfg.Listen != "" {
			return daemonStartupPreflight{}, fmt.Errorf("socket_activation conflicts with effective listen configuration")
		}
		if _, ok := listenFromPortEnv(); ok {
			return daemonStartupPreflight{}, fmt.Errorf("socket_activation conflicts with eligible PORT listen configuration")
		}
		if os.Getenv(daemonruntime.AutoStartMarkerEnv) == "1" {
			return daemonStartupPreflight{}, config.SocketActivationControlError(dcfg.SocketActivation)
		}
	}
	if err := validateFederationStartupConfig(dcfg); err != nil {
		return daemonStartupPreflight{}, err
	}
	usageConfig, err := dcfg.AgentsView.Resolve(ctx, dcfg.Auth.TrustPrivateNetwork)
	if err != nil {
		return daemonStartupPreflight{}, err
	}
	usageService, err := agentsview.NewService(usageConfig, dcfg.Auth.TrustPrivateNetwork)
	if err != nil {
		return daemonStartupPreflight{}, errors.New("[agentsview] unable to initialize usage source")
	}
	if listen != "" {
		dcfg.Sources["listen"] = "--listen"
	} else if dcfg.Listen == "" {
		if _, ok := listenFromPortEnv(); ok {
			dcfg.Sources["listen"] = "PORT"
		}
	}
	listen, err = httpd.ResolveInterfaceListen(effectiveDaemonListenWithConfig(listen, dcfg))
	if err != nil {
		return daemonStartupPreflight{}, err
	}
	ns, err := daemonruntime.NewNamespace()
	if err != nil {
		return daemonStartupPreflight{}, err
	}
	endpoint, err := chooseEndpoint(ns, listen)
	if err != nil {
		return daemonStartupPreflight{}, err
	}
	activated, err = configuredActivatedListener(ctx, dcfg.SocketActivation)
	if err != nil {
		return daemonStartupPreflight{}, err
	}
	if activated != nil {
		endpoint = kitdaemon.Endpoint{Network: kitdaemon.NetworkUnix, Address: activated.Addr().String()}
		dcfg.Sources["listen"] = "socket_activation"
	}
	mcpToken, err := mcpcmd.ResolveDaemonMCPStartup(ctx, dcfg, endpoint)
	if err != nil {
		return daemonStartupPreflight{}, err
	}
	home, err := config.KataHome()
	if err != nil {
		return daemonStartupPreflight{}, err
	}
	if err := prepareDaemonAuth(dcfg, endpoint, insecureReadonly, noAutoToken, home); err != nil {
		return daemonStartupPreflight{}, err
	}
	if dcfg.Auth.Source == "generated_file" || dcfg.Auth.Source == "persisted_file" {
		dcfg.Sources["auth"] = dcfg.Auth.Source
	}
	if err := httpd.CheckAuthStartup(listen, dcfg.Auth, insecureReadonly); err != nil {
		return daemonStartupPreflight{}, err
	}
	if dcfg.Web.Listen != "" {
		trustedProxySession := trustedProxyBrowserSession(endpoint, dcfg.Web, dcfg.Auth)
		if err := httpd.CheckWebStartup(dcfg.Web.Listen, dcfg.Auth, insecureReadonly, trustedProxySession); err != nil {
			return daemonStartupPreflight{}, err
		}
	}
	dbPath, err := config.KataDSN(ctx)
	if err != nil {
		return daemonStartupPreflight{}, err
	}
	if err := storeopen.Validate(dbPath); err != nil {
		return daemonStartupPreflight{}, err
	}
	storeConfig := storeopen.DefaultConfig()
	backend, err := storeopen.BackendForDSN(dbPath)
	if err != nil {
		return daemonStartupPreflight{}, err
	}
	if backend == storeopen.BackendPostgres {
		storeConfig.Postgres = pgstore.ConfigFromValues(
			dcfg.Storage.Postgres.Schema,
			dcfg.Storage.Postgres.Mode,
			dcfg.Storage.Postgres.SchemaOwner,
			dcfg.Storage.Postgres.AllowInsecure,
		)
		if err := storeConfig.Postgres.Validate(); err != nil {
			return daemonStartupPreflight{}, err
		}
	}
	if backend == storeopen.BackendSQLite {
		storeConfig.SQLiteBusyTimeout, err = dcfg.Storage.SQLite.BusyTimeoutDuration()
		if err != nil {
			return daemonStartupPreflight{}, err
		}
	}

	hookCfgPath, err := config.HookConfigPath()
	if err != nil {
		return daemonStartupPreflight{}, err
	}
	loadedHooks, err := hooks.LoadStartup(hookCfgPath)
	if err != nil {
		return daemonStartupPreflight{}, fmt.Errorf("hooks: %w", err)
	}
	savedEmbeddings := dcfg.Search.Embeddings
	chosen, choiceErr := ApplySharedEmbeddingChoice(ctx, savedEmbeddings, dbPath)
	dcfg.Search.Embeddings = chosen
	embedder, vectorsPath, err := PreflightEmbeddingStartup(dcfg.Search.Embeddings, dbPath)
	if err != nil && chosen != savedEmbeddings {
		choiceErr = errors.Join(choiceErr, fmt.Errorf("preflight: %w", err))
		dcfg.Search.Embeddings = savedEmbeddings
		embedder, vectorsPath, err = PreflightEmbeddingStartup(savedEmbeddings, dbPath)
	}
	if err != nil {
		return daemonStartupPreflight{}, err
	}
	return daemonStartupPreflight{
		Listener:       activated,
		Config:         dcfg,
		Web:            dcfg.Web,
		MCPToken:       mcpToken,
		AgentsView:     usageService,
		UsageConfig:    usageConfig,
		Listen:         listen,
		Namespace:      ns,
		Endpoint:       endpoint,
		DBPath:         dbPath,
		StoreConfig:    storeConfig,
		KataHome:       home,
		HookConfigPath: hookCfgPath,
		HookConfig:     loadedHooks,
		Embedder:       embedder,
		VectorsPath:    vectorsPath,
		SavedEmbedding: savedEmbeddings,
		ChoiceErr:      choiceErr,
	}, nil
}

type daemonRestartOutput struct {
	Action  string `json:"action"`
	Stopped int    `json:"stopped"`
	PIDs    []int  `json:"pids"`
	PID     int    `json:"pid"`
	Address string `json:"address"`
	DBPath  string `json:"db_path,omitempty"`
	WebURL  string `json:"web_url,omitempty"`
}

func waitForDaemonProcesses(ctx context.Context, pids []int, timeout time.Duration, alive func(int) bool) error {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()

	for {
		allStopped := !slices.ContainsFunc(pids, alive)
		if allStopped {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return fmt.Errorf("daemon did not stop within %s", timeout)
		case <-tick.C:
		}
	}
}

func joinInts(values []int, sep string) string {
	parts := make([]string, 0, len(values))
	for _, value := range values {
		parts = append(parts, strconv.Itoa(value))
	}
	return strings.Join(parts, sep)
}

func daemonReloadCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "reload",
		Short: "ask a running daemon to reload hooks and embedding and AgentsView credentials",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := requireCurrentHomeDaemonCommand(); err != nil {
				return err
			}
			ns, err := daemonruntime.NewNamespace()
			if err != nil {
				return err
			}
			recs, err := daemonruntime.ListRuntimeRecords(ns.DataDir)
			if err != nil {
				return err
			}
			noteSkippedDaemons(cmd.ErrOrStderr(), recs)
			for _, r := range recs {
				if !daemonruntime.RuntimeProcessAlive(r) {
					continue
				}
				// SignalDaemonReload is platform-specific: SIGHUP on Unix,
				// a named reload event on Windows.
				if err := daemonruntime.SignalDaemonReload(r, ns.DBHash); err != nil {
					return &cli.Error{
						Kind: cli.KindInternal, ExitCode: cli.ExitInternal,
						Message: fmt.Sprintf("reload pid %d: %v", r.PID, err),
					}
				}
				switch cli.CurrentOutputMode() {
				case cli.OutputAgent:
					_, _ = fmt.Fprintf(cmd.OutOrStdout(), "OK daemon action=reload pid=%d\n", r.PID)
				case cli.OutputJSON:
					return cli.EmitJSON(cmd.OutOrStdout(), daemonReloadOutput{
						Action: "reload",
						PID:    r.PID,
					})
				default:
					_, _ = fmt.Fprintf(cmd.OutOrStdout(),
						"reload signal sent to pid=%d (check daemon log for result)\n", r.PID)
				}
				return nil
			}
			return &cli.Error{Kind: cli.KindUsage, ExitCode: cli.ExitUsage, Message: "no daemon running"}
		},
	}
}

type daemonReloadOutput struct {
	Action string `json:"action"`
	PID    int    `json:"pid"`
}

// runDaemon is the foreground daemon entry point. Used by `kata daemon start
// --foreground` with the platform default endpoint and by the auto-start child
// process spawned by EnsureDaemon.
func runDaemon(ctx context.Context) error {
	return runDaemonWithListen(ctx, "", false, false)
}

// redactRuntimeDSN returns dsn safe for inclusion in the runtime file and
// the `kata daemon status` output. Bare paths and sqlite DSNs pass through
// unchanged via config.RedactDSN; a postgres DSN has its password masked.
// The fallback to dsn handles the (defensive) ambiguous-credentials case
// where config.RedactDSN returns ""; in practice KataDSN validation has
// already rejected the bleed shape upstream, so this branch is unreachable
// through the normal startup path.
func redactRuntimeDSN(dsn string) string {
	if r := config.RedactDSN(dsn); r != "" {
		return r
	}
	return dsn
}

var autostartPathInterval = 5 * time.Second

func autostartPathCheck(paths []string) func() string {
	originals := make(map[string]os.FileInfo, len(paths))
	return func() string {
		for _, path := range paths {
			current, err := os.Stat(path)
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
				return path
			}
			if err != nil {
				continue
			}
			// A new SQLite connection can recreate a deleted database between checks.
			if original, ok := originals[path]; ok && !os.SameFile(original, current) {
				return path
			}
			originals[path] = current
		}
		return ""
	}
}

func watchAutostartPaths(ctx context.Context, check func() string, shutdown func(string)) {
	ticker := time.NewTicker(autostartPathInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if path := check(); path != "" {
				shutdown(path)
				return
			}
		}
	}
}

func newAutostartIdleController(
	dcfg config.DaemonConfig,
	autostart bool,
	daemonEndpoint kitdaemon.Endpoint,
	webEndpoint httpd.WebEndpoint,
	onIdle func(timeout time.Duration),
) (*httpd.IdleController, bool, error) {
	timeout, err := dcfg.AutostartIdleTimeoutDuration()
	if err != nil {
		return nil, false, err
	}
	if !autostart || timeout == 0 {
		return nil, false, nil
	}
	if !httpd.AutostartIdleShutdownEligible(daemonEndpoint, webEndpoint, dcfg) {
		return nil, true, nil
	}
	return newDaemonIdleController(timeout, func() { onIdle(timeout) }), false, nil
}

// newDaemonIdleController is a var so tests can wait less than the config floor.
var newDaemonIdleController = httpd.NewIdleController

// announceIdleShutdown records why an auto-started daemon is exiting. The
// detached daemon's stderr is its daemon.log, so this is the only trace of an
// idle exit an operator can find later.
func announceIdleShutdown(w io.Writer, timeout time.Duration) {
	_, _ = fmt.Fprintf(w, "kata daemon: idle shutdown after %s without client activity\n", timeout)
}

func allowDevMigrationFromEnv(flag bool) bool {
	return flag || os.Getenv("KATA_ALLOW_DEV_MIGRATION") == "1"
}

func checkDaemonStartupAndMigration(ctx context.Context, listen string, insecureReadonly, noAutoToken, allowDevMigration bool) error {
	startup, err := preflightDaemonStartup(ctx, listen, insecureReadonly, noAutoToken)
	if startup.Listener != nil {
		_ = startup.Listener.Close()
	}
	if err != nil {
		return err
	}
	if !version.IsDevelopment() || allowDevMigration {
		return nil
	}
	return daemonMigrationError(startup.KataHome, storeopen.CheckMigrationConsent(ctx, startup.DBPath))
}

func daemonMigrationError(home string, err error) error {
	if errors.Is(err, storeopen.ErrMigrationConsentRequired) {
		return fmt.Errorf("development build %s refuses to migrate in KATA_HOME %s: %w; use a temporary KATA_HOME and KATA_DB, or explicitly opt in with --allow-dev-migration or KATA_ALLOW_DEV_MIGRATION=1", version.Version, home, err)
	}
	return err
}

// runDaemonWithListen is the variant used by `kata daemon start --foreground --listen`.
// An empty listen string uses the platform default unless
// <KATA_HOME>/config.toml has a `listen = "..."` entry, in which case the
// config value is used. CLI flag always wins over config.
// insecureReadonly is the dev escape hatch from --insecure-readonly.
//
// When the daemon shuts down because it received the restart signal, it
// re-executes itself only after every listener and the runtime record have
// been released.
func runDaemonWithListen(ctx context.Context, listen string, insecureReadonly, noAutoToken bool) error {
	return runDaemonWithConsent(ctx, listen, insecureReadonly, noAutoToken, allowDevMigrationFromEnv(false))
}

func runDaemonWithConsent(ctx context.Context, listen string, insecureReadonly, noAutoToken, allowDevMigration bool) error {
	reapRestartHelper()
	diagnostics, errorFile, closeLog := startDaemonLogging(ctx)
	// Keep crash output alive during panic unwinding; close only on normal return.
	restart := newDaemonRestart(diagnostics)
	err := runDaemonProcess(ctx, listen, insecureReadonly, noAutoToken, allowDevMigration, restart, diagnostics)
	if err != nil {
		restart.reportShutdownFailure(err)
		err = reportRestartFailure(startedForRestartReply, err)
	} else {
		err = restart.exec(ctx)
	}
	if err != nil && errorFile != nil {
		_, _ = fmt.Fprintln(errorFile, err)
	}
	closeLog()
	return err
}

func runDaemonProcess(
	ctx context.Context, listen string, insecureReadonly, noAutoToken, allowDevMigration bool, restart *daemonRestart, diagnostics io.Writer,
) (returnErr error) {
	// A daemon lifetime is not the request that launched it.
	ctx = selection.WithRequest(ctx, "")
	startup, err := preflightDaemonStartup(ctx, listen, insecureReadonly, noAutoToken)
	if err != nil {
		return err
	}
	if startup.Listener != nil {
		defer func() { _ = startup.Listener.Close() }()
		restart = nil
	}
	dcfg := startup.Config
	listen = startup.Listen
	ns := startup.Namespace
	endpoint := startup.Endpoint
	if msg, ok := httpd.TrustPrivateNetworkWarning(listen, dcfg.Auth); ok {
		_, _ = fmt.Fprintln(diagnostics, msg)
	}
	if msg, ok := httpd.UnauthenticatedPrivateNetworkWritesWarning(listen, dcfg.Auth); ok {
		_, _ = fmt.Fprintln(diagnostics, msg)
	}
	if dcfg.SocketActivation != "" {
		if err := os.MkdirAll(ns.DataDir, 0o700); err != nil {
			return err
		}
	} else if err := ns.EnsureDirs(); err != nil {
		return err
	}

	// A foreground launch must reject an existing daemon before opening
	// storage: a cutover cannot replace a database still owned by its writer.
	runtimeStore := kitdaemon.RuntimeStore{Dir: ns.DataDir}
	records, err := daemonruntime.ListRuntimeRecords(ns.DataDir)
	if err != nil {
		return err
	}
	for _, record := range records {
		if daemonruntime.RuntimeRecordBlocksStart(record) {
			return fmt.Errorf("daemon already running pid=%d; wait for it to exit before starting another daemon; runtime record: %s; remove that file if no kata daemon owns that PID", record.PID, record.SourcePath)
		}
	}
	listener := startup.Listener
	if listener == nil {
		if endpoint.Network == kitdaemon.NetworkTCP && startup.Web.PublicOrigin == "" {
			if preferred := httpd.PreferredRestartAddress(endpoint.Address, startedForRestartPrimary); preferred != "" {
				preferredEndpoint := endpoint
				preferredEndpoint.Address = preferred
				listener, err = listenPrimaryDaemon(ctx, preferredEndpoint, kitdaemon.WithRuntimeStore(runtimeStore))
				if err != nil {
					slog.Warn("could not reuse daemon address after restart", "address", preferred, "error", err)
				}
			}
		}
		if listener == nil {
			listener, err = listenPrimaryDaemon(ctx, endpoint, kitdaemon.WithRuntimeStore(runtimeStore))
		}
		// The address structure holds the path and its terminating zero.
		if limit := len(syscall.RawSockaddrUnix{}.Path) - 1; endpoint.IsUnix() && len(endpoint.Address) > limit && errors.Is(err, syscall.EINVAL) {
			return fmt.Errorf("daemon socket path is too long for this operating system (%d bytes, limit %d): %s; set XDG_RUNTIME_DIR to a short directory",
				len(endpoint.Address), limit, endpoint.Address)
		}
		if err != nil {
			return err
		}
		if endpoint.IsUnix() {
			// The bind leaves the mode to the umask; clients require owner-only.
			if err := os.Chmod(endpoint.Address, 0o600); err != nil {
				_ = listener.Close()
				return fmt.Errorf("restrict daemon socket permissions: %w", err)
			}
		}
	}
	defer func() { _ = listener.Close() }()

	// Wrap ctx with a local cancel so platform-specific shutdown watchers
	// (e.g. the Windows named-event fired by `kata daemon stop`) can drive
	// a graceful exit. On Unix this is a no-op; SIGTERM delivered to the
	// process by main.go's signal.NotifyContext already cancels ctx.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	shutdownTrigger := newDaemonShutdownTrigger(cancel)
	workers := NewDaemonWorkerGroup()
	closeDependencies := true
	hooksClosed := false

	// A daemon in another PID namespace can share this store while its record
	// does not block startup and its socket sits under a different runtime dir.
	// The kernel file lock is visible across namespaces.
	ownerLocks := daemonruntime.StoreOwnerLockPaths(ns.DataDir, startup.DBPath)
	if err := daemonruntime.RefuseForeignStoreOwner(ctx, ns.DataDir, ownerLocks); err != nil {
		return err
	}
	ownerCtx, ownerCancel := context.WithTimeout(ctx, daemonOwnerLockWait)
	releaseOwner, err := daemonruntime.AcquireStoreOwnerLock(ownerCtx, ownerLocks)
	ownerCancel()
	if err != nil {
		if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("another kata daemon owns this store, possibly in another PID namespace; stop it before starting another daemon (owner lock %s)", strings.Join(ownerLocks, ", "))
		}
		return fmt.Errorf("acquire store owner lock %s: %w", strings.Join(ownerLocks, ", "), err)
	}
	defer func() {
		// Unjoined workers still use storage, so ownership lasts until exit.
		if closeDependencies {
			releaseOwner()
		}
	}()

	dbPath := startup.DBPath
	startup.StoreConfig.RequireMigrationConsent = version.IsDevelopment() && !allowDevMigration
	store, err := storeopen.OpenWithConfig(ctx, dbPath, startup.StoreConfig, db.Serving())
	if err != nil {
		return daemonMigrationError(startup.KataHome, err)
	}
	defer func() {
		if closeDependencies {
			_ = store.Close()
		}
	}()

	rootSigning, err := httpd.LoadRootSigning(ctx, store, filepath.Join(ns.DataDir, "federation-root.key"))
	if err != nil {
		return fmt.Errorf("load root attribution signing key: %w", err)
	}
	rootSigningHealth, err := rootSigning.Health(ctx, store)
	if err != nil {
		return fmt.Errorf("check root attribution signing key: %w", err)
	}
	if rootSigningHealth != nil {
		_, _ = fmt.Fprintln(diagnostics, "kata daemon: "+federationapi.RootSigningWarning(*rootSigningHealth))
	}

	runtimeEndpoint := runtimeEndpointForListener(endpoint, listener)
	webEndpoint, err := httpd.ResolveWebEndpoint(httpd.WebEndpointOptions{
		NamespaceID: ns.DBHash,
		ReuseAddr:   startedForRestartWeb,
		GOOS:        runtime.GOOS,
		Daemon:      runtimeEndpoint,
		Config:      startup.Web,
	})
	if err != nil {
		return err
	}
	if webEndpoint.Listener != nil {
		defer func() { _ = webEndpoint.Listener.Close() }()
	}
	if restart != nil && startup.Web.PublicOrigin == "" {
		if webEndpoint.Shared {
			if httpd.PreferredRestartAddress(endpoint.Address, runtimeEndpoint.Address) != "" {
				restart.primaryAddr = runtimeEndpoint.Address
			}
		} else if !webEndpoint.OriginStable {
			restart.webAddr = webEndpoint.Endpoint.Address
		}
	}
	autostarted := os.Getenv(daemonruntime.AutoStartMarkerEnv) == "1"
	idleController, idleIneligible, err := newAutostartIdleController(
		*dcfg,
		autostarted,
		runtimeEndpoint,
		webEndpoint,
		func(timeout time.Duration) {
			announceIdleShutdown(diagnostics, timeout)
			shutdownTrigger.Call()
		},
	)
	if err != nil {
		return err
	}
	if idleIneligible {
		_, _ = fmt.Fprintln(diagnostics,
			"kata daemon: auto-start idle shutdown disabled because the daemon is not owner-local")
	}
	var acquireHookDrain hooks.AcquireActivity
	var waitableDrainAdmission activity.WaitableAdmission
	var idleHealth func() httpd.IdleSnapshot
	var idleAdmission httpd.IdleForegroundAdmission
	if idleController != nil {
		acquireHookDrain = idleController.DrainAdmission()
		waitableDrainAdmission = idleController.WaitableDrainAdmission()
		idleHealth = idleController.Snapshot
		idleAdmission = idleController
	}

	disp, daemonLog, err := setupHooks(
		store, ns.DBHash, startup.KataHome, startup.HookConfig, acquireHookDrain,
		withoutEnvironmentKey(os.Environ(), daemonruntime.AutoStartMarkerEnv), diagnostics,
	)
	if err != nil {
		return err
	}
	defer func() {
		if closeDependencies && !hooksClosed {
			// ctx may already be canceled; shutdown still gets its own budget.
			fallbackCtx, fallbackCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer fallbackCancel()
			_ = disp.Shutdown(fallbackCtx)
		}
	}()
	if startup.UsageConfig.Enabled() {
		origin, _ := url.Parse(startup.UsageConfig.URL)
		host := ""
		if origin != nil {
			host = origin.Host
		}
		daemonLog.Printf("AgentsView usage: on (%s)", host)
	} else {
		daemonLog.Printf("AgentsView usage: off")
	}
	hookCfgPath := startup.HookConfigPath
	if dcfg.Auth.Source == "generated_file" {
		daemonLog.Printf("auth token persisted at %s", filepath.Join(startup.KataHome, "auth-token"))
	}

	telemetryReporter := newDaemonTelemetryReporter(ctx, store)
	defer func() {
		if !closeDependencies {
			return
		}
		_ = telemetryReporter.Close()
	}()
	closeThrottleWindow, err := dcfg.Close.Throttle.ThrottleWindow()
	if err != nil {
		return err
	}

	allowLocalSession := webEndpoint.AllowsLocalSession(dcfg.Auth)
	allowTrustedProxySession := webEndpoint.AllowsTrustedProxySession(dcfg.Auth)
	updates := "sse"
	if insecureReadonly {
		updates = "poll"
	}
	webAuthentication := webAuthenticationMode(
		insecureReadonly, allowLocalSession, allowTrustedProxySession, dcfg.Auth.Token,
	)
	webCapabilities := []string{webAuthentication, updates}
	webHandler, releaseAssets, err := kataweb.NewEmbeddedHandlerWithReleaseStatus()
	if err != nil {
		return fmt.Errorf("build embedded web handler: %w", err)
	}
	if !releaseAssets {
		webCapabilities = append(webCapabilities, daemonruntime.WebCapabilityPlaceholderAssets)
	}
	webRuntime, err := httpd.NewWebRuntime(httpd.WebRuntimeOptions{
		Origin:       webEndpoint.Origin,
		OriginStable: webEndpoint.OriginStable,
		Capabilities: webCapabilities,
	})
	if err != nil {
		return err
	}
	webSessions, err := httpd.NewWebSessionManager(httpd.WebSessionManagerConfig{
		Origin:       webEndpoint.Origin,
		OriginStable: webEndpoint.OriginStable,
		InstanceID:   ns.DBHash,
		Writable:     !insecureReadonly,
		Updates:      updates,
		Auth:         dcfg.Auth,
		DB:           store,
	})
	if err != nil {
		return err
	}
	rec := kitdaemon.NewRuntimeRecord("kata", version.Version, runtimeEndpoint)
	rec.Address = runtimeEndpoint.ConfigAddress()
	rec.Metadata = map[string]string{"db_path": redactRuntimeDSN(dbPath)}
	if autostarted {
		rec.Metadata[daemonruntime.RuntimeAutoStartKey] = "1"
	}
	for key, source := range dcfg.Sources {
		rec.Metadata["config_"+key+"_source"] = source
	}
	maps.Copy(rec.Metadata, webRuntime.Metadata())
	maps.Copy(rec.Metadata, restart.metadata())
	if dcfg.SocketActivation != "" {
		rec.Metadata[daemonruntime.RuntimeSocketActivationKey] = dcfg.SocketActivation
	}

	if startup.ChoiceErr != nil {
		daemonLog.Printf("shared embeddings choice: %v", startup.ChoiceErr)
	}

	// Complete fallible startup initialization before launching background
	// workers so an early error never closes the store or owner lock while
	// workers are still running.
	externalRootRegistry, err := rootbridge.NewRegistry(ctx, dcfg.Connectors, nil)
	if err != nil {
		return err
	}
	var signingVerifier *federationsigning.Verifier
	if dcfg.Federation.Signing.ExternalURL != "" {
		signingVerifier, err = federationsigning.NewVerifier(dcfg.Federation.Signing.ExternalURL, dcfg.Federation.Signing.Keys, dcfg.Federation.Signing.ReplayStateFile)
		if err != nil {
			return fmt.Errorf("initialize federation signing: %w", err)
		}
		defer func() { _ = signingVerifier.Close() }()
	}

	// Defer background workers (reconciler, telemetry, signal loops, polling,
	// sync, sweepers, hook pruner seeding, and backups) until onReady publishes
	// the listener so their initial work does not contend with building the HTTP
	// server or answering /api/v1/ping, and never starts on a failed startup.
	if fallback, client, path, use, err := sharedNomicFallback(ctx, store, dcfg.Search.Embeddings, dbPath); err != nil {
		return fmt.Errorf("select shared embedding model: %w", err)
	} else if use {
		dcfg.Search.Embeddings, startup.Embedder, startup.VectorsPath = fallback, client, path
		daemonLog.Printf("using Nomic until the shared project's embedding producer moves to Granite")
	}
	workers.Hold()
	if autostarted {
		paths := []string{startup.KataHome}
		if sqlite, ok := store.(*sqlitestore.Store); ok {
			paths = append(paths, sqlite.Path())
		}
		check := autostartPathCheck(paths)
		shutdown := func(path string) {
			daemonLog.Printf("%s was removed or replaced; shutting down", path)
			shutdownTrigger.Call()
		}
		if path := check(); path != "" {
			shutdown(path)
		} else {
			workers.Go(func() { watchAutostartPaths(ctx, check, shutdown) })
		}
	}
	workers.Go(func() { disp.SeedPruner(ctx) })
	broadcaster := httpd.NewEventBroadcaster()
	publisher := httpd.NewEventPublisher(broadcaster, disp)
	embedder, vectorIndex, reconcilerHealth, embeddingWake, err := startEmbeddingReconciler(
		ctx, workers, waitableDrainAdmission, dcfg.Search.Embeddings, startup.Embedder, startup.VectorsPath, store, broadcaster, daemonLog, publisher,
	)
	if err != nil {
		if dcfg.Search.Embeddings == startup.SavedEmbedding {
			return err
		}
		daemonLog.Printf("shared embeddings choice: %v", err)
		dcfg.Search.Embeddings = startup.SavedEmbedding
	}
	defer func() {
		if closeDependencies && vectorIndex != nil {
			_ = vectorIndex.Close()
		}
	}()

	if telemetryReporter != nil && telemetryReporter.Enabled() {
		workers.Go(func() {
			captureDaemonStartedTelemetry(ctx, store, telemetryReporter)
		})
	}
	startDaemonTelemetryHeartbeat(ctx, workers, store, telemetryReporter)
	startSetupFinished(ctx, workers, store, telemetryReporter)
	stopCleanup := installStopWatcher(ns.DBHash, shutdownTrigger.Call)
	backups := &daemonBackups{ctx: ctx, workers: workers, store: store, storageID: ns.DBHash, logger: daemonLog, idle: idleAdmission}
	settings := newDaemonSettings(*dcfg, ns.DBHash, backups.Apply)
	settings.backupError = backups.Error
	// installReloadSource is platform-specific: SIGHUP delivery on Unix,
	// a named reload event pumped onto the channel on Windows. See
	// daemon_signaling_{unix,windows}.go.
	sigs, reloadCleanup := installReloadSource(ctx, ns.DBHash)
	workers.Go(func() {
		runReloadLoop(ctx, sigs, hookCfgPath, disp, daemonLog, func() {
			if swapped, err := reloadAgentsView(ctx, startup.AgentsView, dcfg.Auth.TrustPrivateNetwork); err != nil {
				daemonLog.Printf("AgentsView credential reload failed: %v", err)
			} else if !swapped {
				daemonLog.Printf("AgentsView target or enabled state changed; restart required")
			}
			if err := reloadEmbeddingCredentials(ctx, dcfg.Search.Embeddings, startup.DBPath, embedder, embeddingWake); err != nil {
				daemonLog.Printf("embedding credential reload failed: %v", err)
			}
		})
	})
	restartCleanup := daemonPlatformCleanup(func(context.Context) bool { return true })
	if restart != nil {
		var restartSignals <-chan os.Signal
		restartSignals, restartCleanup = installRestartSource(ctx, ns.DBHash)
		workers.Go(func() {
			restart.watch(ctx, restartSignals, idleAdmission, func() error { return restart.accept(ctx, ns.DataDir, rec) }, daemonLog, shutdownTrigger.Call)
		})
	}
	syncOutcome := daemon.NewSyncOutcomeObserver(telemetryReporter)
	federationRetries := federation.NewSyncRetries()
	federationWakes := federation.NewWakeQueue()
	federationWake := federationWakes.WakeAll
	cronRecorder := httpd.NewCronDispatchRecorder()
	startDueNotificationSweeper(
		ctx, workers, waitableDrainAdmission, store, publisher, settings.Timezone, daemonLog, cronRecorder,
	)
	startAssignmentSweeper(ctx, workers, waitableDrainAdmission, store, publisher, daemonLog)
	federationConfigHealth, federationConfigProjectStatus, notifyProviderRefused := StartFederationConfigReconciler(
		ctx, workers, waitableDrainAdmission, dcfg, store, federationWake, func(event db.Event, fork activity.Admission) {
			publisher.EventFrom(event.ProjectID, event, fork)
		}, publisher.Reset, daemonLog,
	)
	startFederationRunner(
		ctx, workers, waitableDrainAdmission, store, publisher, daemonLog, federationRetries, federationWakes, notifyProviderRefused, syncOutcome, embeddingWake,
	)
	gitHubSyncFetcher := newConfiguredGitHubSyncFetcher(dcfg.GitHubSync)
	gitHubSyncProgress := githubsync.NewProgressTracker()
	gitHubSyncProgress.OnResult = syncOutcome
	gitHubSyncWake := startGitHubSyncRunner(
		ctx, workers, waitableDrainAdmission, store, gitHubSyncFetcher, publisher, daemonLog, gitHubSyncProgress,
	)
	notionSyncFetcher := newConfiguredNotionSyncFetcher(dcfg.NotionSync)
	notionSyncProgress := issuesync.NewProgressTracker()
	notionSyncProgress.OnResult = syncOutcome
	notionSyncWake := startNotionSyncRunner(
		ctx, workers, waitableDrainAdmission, store, notionSyncFetcher, publisher, daemonLog, notionSyncProgress,
	)

	planeSyncFetcher := newConfiguredPlaneSyncFetcher(dcfg.PlaneSync)
	planeSyncProgress := issuesync.NewProgressTracker()
	planeSyncProgress.OnResult = syncOutcome
	planeSyncWake := startPlaneSyncRunner(
		ctx, workers, waitableDrainAdmission, store, planeSyncFetcher, publisher, daemonLog, planeSyncProgress,
	)
	linearSyncFetcher := newConfiguredLinearSyncFetcher(dcfg.LinearSync)
	linearSyncProgress := issuesync.NewProgressTracker()
	linearSyncProgress.OnResult = syncOutcome
	linearSyncWake := startLinearSyncRunner(
		ctx, workers, waitableDrainAdmission, store, linearSyncFetcher, publisher, daemonLog, linearSyncProgress,
	)
	twentySyncFetcher := newConfiguredTwentySyncFetcher(dcfg.TwentySync)
	twentySyncProgress := issuesync.NewProgressTracker()
	twentySyncProgress.OnResult = syncOutcome
	twentySyncWake := startTwentySyncRunner(
		ctx, workers, waitableDrainAdmission, store, twentySyncFetcher, publisher, daemonLog, twentySyncProgress,
	)
	todoistSyncFetcher := newConfiguredTodoistSyncFetcher(dcfg.TodoistSync)
	todoistSyncProgress := issuesync.NewProgressTracker()
	todoistSyncProgress.OnResult = syncOutcome
	todoistSyncWake := startTodoistSyncRunner(
		ctx, workers, waitableDrainAdmission, store, todoistSyncFetcher, publisher, daemonLog, todoistSyncProgress,
	)
	tickTickSyncFetcher := newConfiguredTickTickSyncFetcher(dcfg.TickTickSync)
	tickTickSyncProgress := issuesync.NewProgressTracker()
	tickTickSyncProgress.OnResult = syncOutcome
	tickTickSyncWake := startTickTickSyncRunner(
		ctx, workers, waitableDrainAdmission, store, tickTickSyncFetcher, publisher, daemonLog, tickTickSyncProgress,
	)
	remindersSyncClient, remindersSyncFetcher := newConfiguredRemindersSyncFetchers(dcfg.RemindersSync)
	remindersSyncProgress := issuesync.NewProgressTracker()
	remindersSyncProgress.OnResult = syncOutcome
	remindersSyncWake := startRemindersSyncRunner(
		ctx, workers, waitableDrainAdmission, store, remindersSyncFetcher, publisher, daemonLog, remindersSyncProgress,
	)
	gitLabSyncFetcher := newConfiguredGitLabSyncFetcher(dcfg.GitLabSync)
	gitLabSyncProgress := issuesync.NewProgressTracker()
	gitLabSyncProgress.OnResult = syncOutcome
	gitLabSyncWake := startGitLabSyncRunner(
		ctx, workers, waitableDrainAdmission, store, gitLabSyncFetcher, publisher, daemonLog, gitLabSyncProgress,
	)

	externalRootReconciler := rootbridge.NewReconciler(store, externalRootRegistry, rootbridge.ReconcilerConfig{
		RetryAt:         rootbridge.ExternalRootRetryAt(nil),
		DefaultTimezone: settings.Timezone,
	})
	externalRootEventSinkFrom := func(event db.Event, fork activity.Admission) {
		broadcaster.Broadcast(httpd.StreamMsg{Kind: "event", Event: &event, ProjectID: event.ProjectID})
		hooks.EnqueueFrom(disp, event, fork)
	}
	externalRootEventSink := func(event db.Event) { externalRootEventSinkFrom(event, nil) }
	externalRootService := rootbridge.NewServiceWithEventSinkAndDefaultTimezone(
		store,
		externalRootRegistry,
		func(ctx context.Context, bindingID int64, claimToken string) ([]db.Event, error) {
			result, err := externalRootReconciler.Run(ctx, bindingID, rootbridge.RunOptions{
				ClaimToken: claimToken,
				EventSink:  externalRootEventSink,
			})
			return result.Events, err
		},
		externalRootEventSink,
		settings.Timezone,
	)
	externalRootRunner := &rootbridge.Runner{
		Store: store, Reconciler: externalRootReconciler,
		EventSinkFrom:  externalRootEventSinkFrom,
		DrainAdmission: waitableDrainAdmission,
		ErrorSink: func(err error) {
			daemonLog.Printf("external roots: %s", db.SafeExternalRootError(err.Error()))
		},
	}
	externalRootWake := externalRootRunner.Wake
	workers.Go(func() {
		if err := runExternalRootRunner(ctx, externalRootRunner); err != nil && !errors.Is(err, context.Canceled) {
			daemonLog.Printf("external roots: %s", db.SafeExternalRootError(err.Error()))
		}
	})
	startExternalRootEventWake(ctx, workers, store, broadcaster, externalRootWake)

	docbankClient := docbank.New(dcfg.Docbank)
	var mcpHandler http.Handler
	if dcfg.MCP.Enabled {
		mcpHandler, err = mcpcmd.NewDaemonMCPHandler(ctx, store, dcfg.MCP, startup.MCPToken, runtimeEndpoint, dcfg.Auth)
		rec.Metadata["mcp"] = "serving"
		if err != nil {
			mcpHandler = mcpcmd.DaemonMCPUnavailableHandler(err)
			rec.Metadata["mcp"] = "unavailable"
		}
	}
	cronWarnings, err := cronapi.CronExecutionWarnings(ctx, store, dcfg.Cron)
	if err != nil {
		slog.Warn("check cron execution overrides", "error", err)
	}
	for _, warning := range cronWarnings {
		slog.Warn(warning)
	}
	localSetup := &localEmbeddingsSetup{
		dataDir: ns.DataDir, dsn: dbPath, embeddings: dcfg.Search.Embeddings, embedder: embedder, idle: idleAdmission, bindings: store.ListFederationBindings,
		start: func(work func(context.Context)) bool { return workers.Go(func() { work(ctx) }) },
	}
	if restart != nil {
		startRestart := func(exited func(error)) error {
			var output bytes.Buffer
			// The helper acquires the start lock before replacing this daemon.
			return kitdaemon.StartDetached(context.WithoutCancel(ctx), kitdaemon.StartDetachedOptions{
				Executable: restart.executable,
				Args:       []string{"daemon", "restart", "--generation", restartGeneration(rec)},
				Env:        os.Environ(), Stdout: &output, Stderr: &output,
				AfterStart: func(cmd *exec.Cmd) { restart.helperPID.Store(int64(cmd.Process.Pid)) },
				Exited: func(err error) {
					restart.helperPID.Store(0)
					if err == nil {
						return
					}
					exited(commandError("restart failed", err, output.Bytes()))
				},
			})
		}
		settings.dataDir = ns.DataDir
		settings.generation = restartGeneration(rec)
		settings.startHelper = func(exited func(err error, output string), args ...string) error {
			var output bytes.Buffer
			return kitdaemon.StartDetached(context.WithoutCancel(ctx), kitdaemon.StartDetachedOptions{
				Executable: restart.executable, Args: args,
				Env: os.Environ(), Stdout: &output, Stderr: &output,
				AfterStart: func(cmd *exec.Cmd) { restart.helperPID.Store(int64(cmd.Process.Pid)) },
				Exited: func(err error) {
					restart.helperPID.Store(0)
					exited(err, output.String())
				},
			})
		}
		localSetup.restart = func() error { return startRestart(localSetup.restartExited) }
		settings.restart = func(requestCtx context.Context) error {
			if err := validateDaemonReplacement(requestCtx, restart.executable, nil); err != nil {
				return err
			}
			return startRestart(func(err error) {
				slog.Warn("restart for per-person tokens failed", "err", err)
				settings.revertTokenIdentity()
			})
		}
	}
	if pg, ok := store.(*pgstore.Store); ok {
		localSetup.vectorReady = func(ctx context.Context) error {
			idx, err := vector.OpenPostgres(ctx, pg.DB)
			if err != nil {
				return fmt.Errorf("install pgvector in this daemon's database, then try again: %w", err)
			}
			return idx.Close()
		}
	}

	// Start the Events worker only after the last fallible startup step, so an
	// earlier failure cannot leave it running past the store closing.
	mcpEvents, mcpEventsReason := mcpcmd.StartDaemonMCPEvents(ctx, workers, dcfg, ns.DBHash, store, broadcaster, daemonLog)
	srv := daemon.NewServer(httpd.Config{
		CronExecution:             dcfg.Cron,
		LocalEmbeddings:           localSetup,
		EmbeddingsOff:             dcfg.Search.Embeddings.Off,
		DaemonSettings:            settings,
		AgentsView:                startup.AgentsView,
		MCPHandler:                mcpHandler,
		FederationSigning:         signingVerifier,
		FederationSigningRequired: dcfg.Federation.Signing.Required,
		DB:                        store,
		RootSigning:               rootSigning,
		LiveDefaultTimezone:       settings.Timezone,
		StartedAt:                 time.Now().UTC(),
		Endpoint:                  &endpoint,
		Hooks:                     disp,
		Broadcaster:               broadcaster,
		MCPEvents:                 mcpEvents,
		MCPEventsDisabledReason:   mcpEventsReason,
		FederationWake:            federationWake,
		FederationWakeProject:     federationWakes.WakeProject,
		FederationSyncOnce: func(ctx context.Context, binding db.FederationBinding, credential config.FederationCredential) error {
			return federation.SyncFederationOnceWithPulledEvents(ctx, store, binding, credential, client.Opts{}, publisher.Events)
		},
		FederationPullOnce: func(ctx context.Context, binding db.FederationBinding, credential config.FederationCredential) error {
			return federation.SyncFederationPullOnlyOnceWithPulledEvents(ctx, store, binding, credential, client.Opts{}, publisher.Events)
		},
		EmbeddingWake:          embeddingWake,
		FederationCatalog:      append([]config.CatalogDaemonConfig(nil), dcfg.Daemons...),
		WebDaemons:             append([]config.CatalogDaemonConfig(nil), dcfg.Daemons...),
		WebSyncHubs:            dcfg.WebSyncHubs(),
		ActiveWebDaemon:        dcfg.ActiveDaemon,
		GitHubSyncFetcher:      gitHubSyncFetcher,
		GitHubSyncConfig:       dcfg.GitHubSync,
		GitHubSyncWake:         gitHubSyncWake,
		GitHubSyncProgress:     gitHubSyncProgress,
		NotionSyncFetcher:      notionSyncFetcher,
		NotionSyncConfig:       dcfg.NotionSync,
		NotionSyncWake:         notionSyncWake,
		NotionSyncProgress:     notionSyncProgress,
		TickTickSyncFetcher:    tickTickSyncFetcher,
		TickTickSyncConfig:     dcfg.TickTickSync,
		TickTickSyncWake:       tickTickSyncWake,
		TickTickSyncProgress:   tickTickSyncProgress,
		RemindersSyncFetcher:   remindersSyncClient,
		RemindersSyncConfig:    dcfg.RemindersSync,
		RemindersSyncWake:      remindersSyncWake,
		RemindersSyncProgress:  remindersSyncProgress,
		GitLabSyncFetcher:      gitLabSyncFetcher,
		GitLabSyncConfig:       dcfg.GitLabSync,
		GitLabSyncWake:         gitLabSyncWake,
		GitLabSyncProgress:     gitLabSyncProgress,
		PlaneSyncFetcher:       planeSyncFetcher,
		PlaneSyncConfig:        dcfg.PlaneSync,
		PlaneSyncWake:          planeSyncWake,
		PlaneSyncProgress:      planeSyncProgress,
		LinearSyncFetcher:      linearSyncFetcher,
		LinearSyncConfig:       dcfg.LinearSync,
		LinearSyncWake:         linearSyncWake,
		LinearSyncProgress:     linearSyncProgress,
		TwentySyncFetcher:      twentySyncFetcher,
		TwentySyncConfig:       dcfg.TwentySync,
		TwentySyncWake:         twentySyncWake,
		TwentySyncProgress:     twentySyncProgress,
		TodoistSyncFetcher:     todoistSyncFetcher,
		TodoistSyncConfig:      dcfg.TodoistSync,
		TodoistSyncWake:        todoistSyncWake,
		TodoistSyncProgress:    todoistSyncProgress,
		ExternalRootRegistry:   externalRootRegistry,
		ExternalRootService:    externalRootService,
		ExternalRootReconciler: externalRootReconciler,
		ExternalRootWake:       externalRootWake,
		FederationPushPending:  federation.DirectSpokePushPending(store, publisher.Events),
		FederationHubClient:    federation.CredentialHTTPClient,
		CloseThrottle: httpd.CloseThrottlePolicy{
			SiblingBurstEnabled: dcfg.Close.Throttle.ThrottleEnabled(),
			SiblingBurstWindow:  closeThrottleWindow,
		},
		FileEvidence:                  dcfg.FileEvidence,
		Auth:                          dcfg.Auth,
		WebSessions:                   webSessions,
		Telemetry:                     telemetryReporter,
		WebHandler:                    webHandler,
		InsecureReadonly:              insecureReadonly,
		Embedder:                      embedder,
		Docbank:                       docbankClient,
		DocbankFolder:                 dcfg.Docbank.Folder,
		VectorIndex:                   vectorIndex,
		ReconcilerHealth:              reconcilerHealth,
		CronRecorder:                  cronRecorder,
		FederationConfigHealth:        federationConfigHealth,
		FederationConfigProjectStatus: federationConfigProjectStatus,
		FederationSyncRetry:           federationRetries.FederationSyncRetry,
		IdleAdmission:                 idleAdmission,
		IdleShutdownHealth:            idleHealth,
	})
	defer func() { _ = srv.Close() }()
	var stopAdmission func()
	if idleController != nil {
		stopAdmission = idleController.Stop
	}
	shutdown := startDaemonShutdownCoordinator(
		ctx,
		cancel,
		workers,
		disp,
		stopAdmission,
		daemonShutdownDrainTimeout,
		stopCleanup,
		reloadCleanup,
		restartCleanup,
	)
	shutdownTrigger.Set(shutdown.Trigger)
	httpHandlersJoined := true
	defer func() {
		shutdown.HTTPHandlersDone(httpHandlersJoined)
		shutdown.Trigger()
		result := shutdown.Wait()
		if result.SafeToCloseDependencies() {
			hooksClosed = true
		} else {
			closeDependencies = false
		}
		returnErr = errors.Join(returnErr, result.Err())
	}()

	mainPolicy := httpd.ListenerPolicy{Kind: httpd.ListenerSocket}
	if err := backups.Start(dcfg.Backup); err != nil {
		return err
	}
	bindings := []httpd.ListenerBinding{{Listener: listener, Policy: mainPolicy}}
	if webEndpoint.Shared {
		bindings[0].Policy = httpd.ListenerPolicy{
			Kind:                  httpd.ListenerSharedTCP,
			Origin:                webEndpoint.Origin,
			BackendAuthority:      runtimeEndpoint.Address,
			AllowedHosts:          append([]string(nil), dcfg.Web.AllowedHosts...),
			RequireBrowserSession: true,
			AllowLocalSession:     allowLocalSession,
			WebAuthentication:     webAuthentication,
		}
	} else {
		bindings = append(bindings, httpd.ListenerBinding{
			Listener: webEndpoint.Listener,
			Policy: httpd.ListenerPolicy{
				Kind:                  httpd.ListenerBrowser,
				Origin:                webEndpoint.Origin,
				RequireBrowserSession: true,
				AllowLocalSession:     allowLocalSession,
				WebAuthentication:     webAuthentication,
			},
		})
	}

	var federationIngressAddress string
	if dcfg.Federation.Ingress.Enabled {
		ingress, err := new(net.ListenConfig).Listen(ctx, "tcp", dcfg.Federation.Ingress.Listen)
		if err != nil {
			return fmt.Errorf("listen for restricted federation: %w", err)
		}
		defer func() { _ = ingress.Close() }()
		federationIngressAddress = ingress.Addr().String()
		bindings = append(bindings, httpd.ListenerBinding{Listener: ingress, Policy: httpd.ListenerPolicy{Kind: httpd.ListenerFederation}})
	}
	var runtimeFiles []string
	removeRuntimeFiles := func() {
		for _, path := range runtimeFiles {
			_ = os.Remove(path)
		}
	}
	defer removeRuntimeFiles()
	onReady := func() error {
		return shutdown.PublishReady(ctx, func() error {
			// Apps built before links were followed look under the typed path.
			// This copy goes first so it exists once the main record does.
			if dir := daemonruntime.TypedDataDir(ns.DataDir, dbPath); dir != "" {
				path, err := writeTypedPathRecord(dir, rec, webRuntime.Metadata())
				if err != nil {
					daemonLog.Printf("older apps may not find this daemon: %v", err)
				} else {
					runtimeFiles = append(runtimeFiles, path)
				}
			}
			path, err := runtimeStore.Write(rec)
			if err != nil {
				return err
			}
			runtimeFiles = append(runtimeFiles, path)
			if federationIngressAddress != "" {
				_, _ = fmt.Fprintf(diagnostics, "federation ingress listening at %s\n", federationIngressAddress)
			}
			if idleController != nil {
				idleController.Start()
			}
			startDaemonLivenessWatchdog(ctx, workers, runtimeEndpoint, runtimeFiles, diagnostics)
			if listen != "" {
				_, _ = fmt.Fprintf(diagnostics, "kata daemon: listening on %s\n", rec.Endpoint().ConfigAddress())
			}
			workers.Start()
			return nil
		})
	}
	httpHandlersJoined = false
	serveErr := srv.ServeListenersWithLifecycle(ctx, onReady, shutdown.Trigger, bindings...)
	httpHandlersJoined = !errors.Is(serveErr, httpd.ErrHTTPHandlersUnjoined)
	shutdown.HTTPHandlersDone(httpHandlersJoined)
	shutdown.Trigger()
	removeRuntimeFiles()
	if errors.Is(serveErr, httpd.ErrHTTPHandlersUnjoined) {
		closeDependencies = false
	}
	if errors.Is(serveErr, errDaemonStoppingBeforeReady) {
		return nil
	}
	return serveErr
}

// writeTypedPathRecord writes rec to dir, marked as a copy and without its web
// keys. An app that reads every runtime folder would count two records with a web address as two
// running daemons.
func writeTypedPathRecord(dir string, rec kitdaemon.RuntimeRecord, web map[string]string) (string, error) {
	rec.Metadata = maps.Clone(rec.Metadata)
	maps.DeleteFunc(rec.Metadata, func(key, _ string) bool {
		_, ok := web[key]
		return ok
	})
	rec.Metadata[daemonruntime.RuntimeTypedPathKey] = "1"
	return (kitdaemon.RuntimeStore{Dir: dir}).Write(rec)
}

func startDueNotificationSweeper(
	ctx context.Context,
	workers *DaemonWorkerGroup,
	drainAdmission activity.WaitableAdmission,
	store db.Storage,
	publisher httpd.EventPublisher,
	defaultTimezone func() string,
	daemonLog *log.Logger,
	cronRecorder *httpd.CronDispatchRecorder,
) {
	sweeper := sweep.NewDueNotificationSweeper(store, publisher, "")
	sweeper.LiveDefaultTimezone = defaultTimezone
	sweeper.CronRecorder = cronRecorder
	sweeper.IdleAdmission = drainAdmission
	sweeper.OnError = func(err error) {
		daemonLog.Printf("due notification sweeper: %v", err)
	}
	workers.Go(func() {
		if err := sweeper.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
			daemonLog.Printf("due notification sweeper: %v", err)
		}
	})
}

func startAssignmentSweeper(
	ctx context.Context,
	workers *DaemonWorkerGroup,
	drainAdmission activity.WaitableAdmission,
	store db.Storage,
	publisher httpd.EventPublisher,
	daemonLog *log.Logger,
) {
	sweeper := sweep.NewAssignmentSweeper(store, publisher)
	sweeper.IdleAdmission = drainAdmission
	sweeper.OnError = func(err error) {
		daemonLog.Printf("assignment sweeper: %v", err)
	}
	workers.Go(func() {
		if err := sweeper.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
			daemonLog.Printf("assignment sweeper: %v", err)
		}
	})
}

func startExternalRootEventWake(
	ctx context.Context,
	workers *DaemonWorkerGroup,
	store db.Storage,
	bcast *httpd.EventBroadcaster,
	wake func(int64),
) {
	if workers == nil || store == nil || bcast == nil || wake == nil {
		return
	}
	wakeTypes := map[string]bool{
		"issue.commented": true, "issue.comment_edited": true, "issue.updated": true, db.RepeatedImportEventType: true,
		"issue.metadata_updated": true, "issue.closed": true, "issue.reopened": true,
	}
	sub := bcast.Subscribe(httpd.SubFilter{})
	workers.Go(func() {
		defer sub.Unsub()
		for ctx.Err() == nil {
			closed := false
			for !closed {
				select {
				case <-ctx.Done():
					sub.Unsub()
					return
				case msg, ok := <-sub.Ch:
					if !ok {
						closed = true
						continue
					}
					if msg.Kind == "reset" {
						closed = true
						continue
					}
					if msg.Kind != "event" || msg.Event == nil || msg.Event.IssueID == nil ||
						!wakeTypes[msg.Event.Type] {
						continue
					}
					binding, err := store.ExternalRootBindingByIssue(ctx, *msg.Event.IssueID)
					if err == nil && binding.Active && binding.Enabled &&
						!isExternalRootProjectionEvent(*msg.Event, binding) {
						wake(binding.ID)
					}
				}
			}
			sub.Unsub()
			if ctx.Err() == nil {
				sub = bcast.Subscribe(httpd.SubFilter{})
			}
		}
	})
}

func isExternalRootProjectionEvent(event db.Event, binding db.ExternalRootBinding) bool {
	var payload struct {
		Source struct {
			ConnectorInstance string `json:"connector_instance"`
		} `json:"source"`
	}
	if json.Unmarshal([]byte(event.Payload), &payload) != nil {
		return false
	}
	return payload.Source.ConnectorInstance == binding.ConnectorInstance
}

func webAuthenticationMode(
	insecureReadonly bool,
	allowLocalSession bool,
	allowTrustedProxySession bool,
	token string,
) string {
	switch {
	case insecureReadonly && strings.TrimSpace(token) == "":
		return "readonly"
	case allowLocalSession:
		return "loopback"
	case allowTrustedProxySession:
		return "proxy"
	case strings.TrimSpace(token) != "":
		return "login"
	default:
		return "unavailable"
	}
}

func newDaemonTelemetryReporter(ctx context.Context, store db.Storage) telemetry.Client {
	installedAt, err := store.InstanceCreatedAt(ctx)
	if err != nil {
		// Zero sends events without an install age instead of going silent.
		installedAt = time.Time{}
	}
	return newTelemetryReporter(telemetry.Options{
		DistinctID:  store.InstanceUID(),
		InstalledAt: installedAt,
		Version:     version.Version,
		Commit:      version.Commit,
	})
}

func captureDaemonStartedTelemetry(ctx context.Context, store db.Storage, reporter telemetry.Client) {
	captureDaemonTelemetryEvent(ctx, store, reporter, "daemon_started")
}

func startDaemonTelemetryHeartbeat(
	ctx context.Context,
	workers *DaemonWorkerGroup,
	store db.Storage,
	reporter telemetry.Client,
) {
	if reporter == nil || !reporter.Enabled() {
		return
	}
	workers.Go(func() {
		runDaemonTelemetryHeartbeat(ctx, func(ctx context.Context) {
			captureDaemonTelemetryEvent(ctx, store, reporter, "daemon_active")
		})
	})
}

func runDaemonTelemetryHeartbeat(ctx context.Context, capture func(context.Context)) {
	select {
	case <-ctx.Done():
		return
	default:
	}
	capture(ctx)
	timer := time.NewTimer(durationUntilNextUTCDay(time.Now()))
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			capture(ctx)
			timer.Reset(durationUntilNextUTCDay(time.Now()))
		}
	}
}

func durationUntilNextUTCDay(now time.Time) time.Duration {
	utc := now.UTC()
	next := time.Date(utc.Year(), utc.Month(), utc.Day()+1, 0, 0, 0, 0, time.UTC)
	return next.Sub(utc)
}

func captureDaemonTelemetryEvent(ctx context.Context, store db.Storage, reporter telemetry.Client, event string) {
	if reporter == nil || !reporter.Enabled() {
		return
	}
	properties := map[string]any{}
	if projects, err := store.ListProjects(ctx); err == nil {
		properties["project_count"] = telemetry.ProjectCountBucket(len(projects))
	}
	_ = reporter.Capture(event, properties)
}

func startFederationRunner(
	ctx context.Context,
	workers *DaemonWorkerGroup,
	drainAdmission activity.WaitableAdmission,
	store db.Storage,
	publisher httpd.EventPublisher,
	daemonLog *log.Logger,
	retries *federation.SyncRetries,
	wake *federation.WakeQueue,
	onProviderRefused func(string, uuid.UUID),
	onSpokeResult func(string, int64, error),
	onSyncComplete ...func(),
) {
	forwardWakes := httpd.SubscribeFederationWakes(publisher.Broadcaster, store, wake.WakeProject, wake.WakeAll)
	workers.Go(func() { forwardWakes(ctx) })
	runner := &federation.Runner{
		DB:                store,
		Interval:          federationRunnerInterval(),
		Wake:              wake,
		DrainAdmission:    drainAdmission,
		Retries:           retries,
		OnProviderRefused: onProviderRefused,
		OnError: func(err error) {
			daemonLog.Printf("federation: %v", err)
		},
		OnSpokeResult: func(projectID int64, err error) { onSpokeResult("federation", projectID, err) },
		OnPulledEventsFrom: func(projectID int64, events []db.Event, fork activity.Admission) {
			publisher.EventsFrom(projectID, events, fork)
		},
	}
	if len(onSyncComplete) > 0 {
		runner.OnSyncComplete = onSyncComplete[0]
	}
	workers.Go(func() {
		if err := runner.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
			daemonLog.Printf("federation: %v", err)
		}
	})
	sweeper := sweep.NewTimedClaimSweeper(store, publisher)
	sweeper.IdleAdmission = drainAdmission
	sweeper.OnError = func(err error) {
		daemonLog.Printf("claim sweeper: %v", err)
	}
	workers.Go(func() {
		if err := sweeper.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
			daemonLog.Printf("claim sweeper: %v", err)
		}
	})
}

// vectorsPathForDSN places the semantic-search sidecar next to the SQLite
// database file, deriving its name from the database filename
// (/x/kata.db -> /x/kata.vectors.db) so two databases in one directory never
// share sidecar state. The mapping must be injective: a filename ending in
// .db swaps that suffix for .vectors.db, any other filename appends .vectors
// — the outputs can never coincide (one ends in .vectors.db only when its
// input ended in .db), so /x/data and /x/data.db get distinct sidecars.
// SQLite keeps vectors in a derived sidecar. PostgreSQL stores them in its
// canonical pgvector tables and therefore has no sidecar path.
func vectorsPathForDSN(dsn string) (string, error) {
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		return "", nil
	}
	path := strings.TrimPrefix(dsn, "sqlite://")
	if strings.Contains(path, "://") {
		return "", fmt.Errorf("semantic search requires the sqlite backend, got dsn %s", config.RedactDSN(dsn))
	}
	if stem, ok := strings.CutSuffix(path, ".db"); ok {
		return stem + ".vectors.db", nil
	}
	return path + ".vectors", nil
}

// PreflightEmbeddingStartup checks the embedding settings before the daemon
// opens its database.
func PreflightEmbeddingStartup(
	ec config.EmbeddingsConfig,
	dbPath string,
) (*embedding.Client, string, error) {
	if !ec.Enabled() {
		return nil, "", nil
	}
	cfg := embedding.ClientConfig(ec)
	if ec.UsesLocal() {
		cfg.Endpoint = func(ctx context.Context) (string, error) {
			return resolveLocalEmbeddings(ctx, ec.Model, func(context.Context, int64) (bool, error) {
				backend, err := storeopen.BackendForDSN(dbPath)
				if err != nil {
					return false, err
				}
				if ec.BuiltInDefault && ec.Model == embedlocal.Granite30MModel {
					return true, nil
				}
				chosen := false
				if backend == storeopen.BackendSQLite {
					chosen, err = embedlocal.ChoiceRecorded()
				}
				if err == nil && !chosen {
					err = errors.New("run kata daemon local-embeddings to approve the download")
				}
				return chosen, err
			})
		}
	}
	embedder, err := embedding.New(cfg)
	if err != nil {
		return nil, "", fmt.Errorf("embedding client: %w", err)
	}
	if err := embedding.ValidateBatching(context.Background(), ec, embedder); err != nil {
		return nil, "", fmt.Errorf("embedding batching: %w", err)
	}
	vectorsPath, err := vectorsPathForDSN(dbPath)
	if err != nil {
		return nil, "", fmt.Errorf("embedding index: %w", err)
	}
	return embedder, vectorsPath, nil
}

// startEmbeddingReconciler opens the sidecar vector index for the embedding
// client validated during startup preflight, starts the reconciler goroutine,
// subscribes to the broadcaster so new/edited issues are embedded promptly,
// and triggers an initial backfill sweep. It returns the client, the index, and
// a health snapshot func to wire into ServerConfig. When embeddings are not
// configured it returns nils so the daemon behaves exactly as it did before
// semantic search existed. The caller owns the returned *vector.Index's
// lifetime and must close it on shutdown.
func startEmbeddingReconciler(
	ctx context.Context,
	workers *DaemonWorkerGroup,
	drainAdmission activity.WaitableAdmission,
	ec config.EmbeddingsConfig,
	embedder *embedding.Client,
	vectorsPath string,
	store db.Storage,
	bcast *httpd.EventBroadcaster,
	daemonLog *log.Logger,
	publishers ...httpd.EventPublisher,
) (*embedding.Client, *vector.Index, func() httpd.ReconcilerHealth, func(), error) {
	if embedder == nil {
		return nil, nil, nil, nil, nil
	}
	idx, err := openEmbeddingVectorIndex(ctx, store, vectorsPath)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("embedding index: %w", err)
	}
	publisher := httpd.NewEventPublisher(bcast, nil)
	if len(publishers) > 0 {
		publisher = publishers[0]
	}
	reconciler := search.NewConfiguredEmbeddingReconciler(store, idx, embedder, ec, publisher, drainAdmission, config.DefaultFederationCredentialStore(), federation.EmbeddingProducerConnected, federation.EmbeddingProducerAuthorized, nil)
	workers.Go(func() {
		if err := reconciler.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
			daemonLog.Printf("reconciler: %v", err)
		}
	})
	startEmbeddingNudge(ctx, workers, bcast, reconciler)
	reconciler.Wake() // initial backfill sweep
	return embedder, idx, reconciler.Health, reconciler.RetryNow, nil
}

// startEmbeddingNudge subscribes to the broadcaster and wakes the reconciler on
// every committed event so new/edited issues are embedded promptly. The
// goroutine exits when ctx is cancelled or the subscription channel closes, and
// always releases the subscription via Unsub.
func startEmbeddingNudge(
	ctx context.Context,
	workers *DaemonWorkerGroup,
	bcast *httpd.EventBroadcaster,
	r *search.Reconciler,
) {
	sub := bcast.Subscribe(httpd.SubFilter{})
	workers.Go(func() {
		defer sub.Unsub()
		for {
			select {
			case <-ctx.Done():
				return
			case msg, ok := <-sub.Ch:
				if !ok {
					return
				}
				if msg.Kind == "event" {
					r.Wake()
				}
			}
		}
	})
}

func federationRunnerInterval() time.Duration {
	raw := os.Getenv("KATA_FEDERATION_PULL_INTERVAL_MS")
	if raw == "" {
		return 30 * time.Second
	}
	ms, err := strconv.Atoi(raw)
	if err != nil || ms <= 0 {
		return 30 * time.Second
	}
	return time.Duration(ms) * time.Millisecond
}

func startGitHubSyncRunner(
	ctx context.Context,
	workers *DaemonWorkerGroup,
	drainAdmission activity.WaitableAdmission,
	store db.Storage,
	fetcher githubsync.Fetcher,
	publisher httpd.EventPublisher,
	daemonLog *log.Logger,
	progress *githubsync.ProgressTracker,
) func() {
	if fetcher == nil {
		fetcher = newConfiguredGitHubSyncFetcher(config.GitHubSyncConfig{})
	}
	return startIssueSyncRunner(ctx, workers, daemonLog, "github", func(wake <-chan struct{}, logger *slog.Logger) issueSyncDaemonRunner {
		return newGitHubSyncDaemonRunner(githubsync.RunnerConfig{
			Progress:       progress,
			Store:          store,
			Fetcher:        fetcher,
			Logger:         logger,
			Interval:       githubSyncRunnerInterval(),
			Wake:           wake,
			DrainAdmission: drainAdmission,
			EventSinkFrom: func(
				_ context.Context,
				projectID int64,
				events []db.Event,
				fork activity.Admission,
			) error {
				publisher.EventsFrom(projectID, events, fork)
				return nil
			},
		})
	})
}

func startNotionSyncRunner(
	ctx context.Context,
	workers *DaemonWorkerGroup,
	drainAdmission activity.WaitableAdmission,
	store db.Storage,
	fetcher notionsync.Fetcher,
	publisher httpd.EventPublisher,
	daemonLog *log.Logger,
	progress *issuesync.ProgressTracker,
) func() {
	if fetcher == nil {
		fetcher = newConfiguredNotionSyncFetcher(config.NotionSyncConfig{})
	}
	return startIssueSyncRunner(ctx, workers, daemonLog, "notion", func(wake <-chan struct{}, logger *slog.Logger) issueSyncDaemonRunner {
		return newNotionSyncDaemonRunner(notionsync.RunnerConfig{
			Store:          store,
			Fetcher:        fetcher,
			Progress:       progress,
			Logger:         logger,
			Interval:       30 * time.Second,
			Wake:           wake,
			DrainAdmission: drainAdmission,
			EventSinkFrom: func(_ context.Context, projectID int64, events []db.Event, fork activity.Admission) error {
				publisher.EventsFrom(projectID, events, fork)
				return nil
			},
		})
	})
}

func startPlaneSyncRunner(
	ctx context.Context,
	workers *DaemonWorkerGroup,
	drainAdmission activity.WaitableAdmission,
	store db.Storage,
	fetcher planesync.Fetcher,
	publisher httpd.EventPublisher,
	daemonLog *log.Logger,
	progress *issuesync.ProgressTracker,
) func() {
	if fetcher == nil {
		fetcher = newConfiguredPlaneSyncFetcher(config.PlaneSyncConfig{})
	}
	return startIssueSyncRunner(ctx, workers, daemonLog, "plane", func(wake <-chan struct{}, logger *slog.Logger) issueSyncDaemonRunner {
		return newPlaneSyncDaemonRunner(planesync.RunnerConfig{
			Store:          store,
			Fetcher:        fetcher,
			Progress:       progress,
			Logger:         logger,
			Interval:       30 * time.Second,
			Wake:           wake,
			DrainAdmission: drainAdmission,
			EventSinkFrom: func(_ context.Context, projectID int64, events []db.Event, fork activity.Admission) error {
				publisher.EventsFrom(projectID, events, fork)
				return nil
			},
		})
	})
}
func startTwentySyncRunner(
	ctx context.Context,
	workers *DaemonWorkerGroup,
	drainAdmission activity.WaitableAdmission,
	store db.Storage,
	fetcher twentysync.Fetcher,
	publisher httpd.EventPublisher,
	daemonLog *log.Logger,
	progress *issuesync.ProgressTracker,
) func() {
	if fetcher == nil {
		fetcher = newConfiguredTwentySyncFetcher(config.TwentySyncConfig{})
	}
	return startIssueSyncRunner(ctx, workers, daemonLog, "twenty", func(wake <-chan struct{}, logger *slog.Logger) issueSyncDaemonRunner {
		return newTwentySyncDaemonRunner(twentysync.RunnerConfig{
			Store:          store,
			Fetcher:        fetcher,
			Progress:       progress,
			Logger:         logger,
			Interval:       30 * time.Second,
			Wake:           wake,
			DrainAdmission: drainAdmission,
			EventSinkFrom: func(_ context.Context, projectID int64, events []db.Event, fork activity.Admission) error {
				publisher.EventsFrom(projectID, events, fork)
				return nil
			},
		})
	})
}

func startLinearSyncRunner(
	ctx context.Context,
	workers *DaemonWorkerGroup,
	drainAdmission activity.WaitableAdmission,
	store db.Storage,
	fetcher linearsync.Fetcher,
	publisher httpd.EventPublisher,
	daemonLog *log.Logger,
	progress *issuesync.ProgressTracker,
) func() {
	if fetcher == nil {
		fetcher = newConfiguredLinearSyncFetcher(config.LinearSyncConfig{})
	}
	return startIssueSyncRunner(ctx, workers, daemonLog, "linear", func(wake <-chan struct{}, logger *slog.Logger) issueSyncDaemonRunner {
		return newLinearSyncDaemonRunner(linearsync.RunnerConfig{
			Store:          store,
			Fetcher:        fetcher,
			Progress:       progress,
			Logger:         logger,
			Interval:       30 * time.Second,
			Wake:           wake,
			DrainAdmission: drainAdmission,
			EventSinkFrom: func(_ context.Context, projectID int64, events []db.Event, fork activity.Admission) error {
				publisher.EventsFrom(projectID, events, fork)
				return nil
			},
		})
	})
}

func startTodoistSyncRunner(
	ctx context.Context,
	workers *DaemonWorkerGroup,
	drainAdmission activity.WaitableAdmission,
	store db.Storage,
	fetcher todoistsync.Fetcher,
	publisher httpd.EventPublisher,
	daemonLog *log.Logger,
	progress *issuesync.ProgressTracker,
) func() {
	if fetcher == nil {
		fetcher = newConfiguredTodoistSyncFetcher(config.TodoistSyncConfig{})
	}
	return startIssueSyncRunner(ctx, workers, daemonLog, "todoist", func(wake <-chan struct{}, logger *slog.Logger) issueSyncDaemonRunner {
		return newTodoistSyncDaemonRunner(todoistsync.RunnerConfig{
			Store:          store,
			Fetcher:        fetcher,
			Progress:       progress,
			Logger:         logger,
			Interval:       30 * time.Second,
			Wake:           wake,
			DrainAdmission: drainAdmission,
			EventSinkFrom: func(_ context.Context, projectID int64, events []db.Event, fork activity.Admission) error {
				publisher.EventsFrom(projectID, events, fork)
				return nil
			},
		})
	})
}

func startRemindersSyncRunner(
	ctx context.Context,
	workers *DaemonWorkerGroup,
	drainAdmission activity.WaitableAdmission,
	store db.Storage,
	fetcher reminderssync.Fetcher,
	publisher httpd.EventPublisher,
	daemonLog *log.Logger,
	progress *issuesync.ProgressTracker,
) func() {
	if fetcher == nil {
		fetcher = newConfiguredRemindersSyncFetcher(config.RemindersSyncConfig{})
	}
	return startIssueSyncRunner(ctx, workers, daemonLog, "apple-reminders", func(wake <-chan struct{}, logger *slog.Logger) issueSyncDaemonRunner {
		return newRemindersSyncDaemonRunner(reminderssync.RunnerConfig{
			Store:          store,
			Fetcher:        fetcher,
			Progress:       progress,
			Logger:         logger,
			Interval:       30 * time.Second,
			Wake:           wake,
			DrainAdmission: drainAdmission,
			EventSinkFrom: func(_ context.Context, projectID int64, events []db.Event, fork activity.Admission) error {
				publisher.EventsFrom(projectID, events, fork)
				return nil
			},
		})
	})
}

// startIssueSyncRunner owns the shared wake channel and worker lifecycle.
func startIssueSyncRunner(ctx context.Context, workers *DaemonWorkerGroup, daemonLog *log.Logger, provider string, build func(<-chan struct{}, *slog.Logger) issueSyncDaemonRunner) func() {
	wake := make(chan struct{}, 1)
	logger := slog.Default()
	if daemonLog != nil {
		logger = slog.New(slog.NewTextHandler(daemonLog.Writer(), nil))
	}
	runner := build(wake, logger)
	workers.Go(func() {
		if err := runner.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
			logger.Warn(provider+" sync", "err", err)
		}
	})
	return func() {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
}

func githubSyncRunnerInterval() time.Duration {
	raw := os.Getenv("KATA_GITHUB_SYNC_INTERVAL_MS")
	if raw == "" {
		return 5 * time.Minute
	}
	ms, err := strconv.Atoi(raw)
	if err != nil || ms <= 0 {
		return 5 * time.Minute
	}
	return time.Duration(ms) * time.Millisecond
}

// chooseEndpoint picks the daemon's listener: the platform default when
// listen is empty (auto-start path) or a kit TCP endpoint otherwise. We
// pre-flight the address-rule check via ValidateNonPublicAddress so
// the CLI surfaces a clear error before the server starts, without
// the listen-then-close TOCTOU window where the validating bind could
// race with another process or, with port 0, lose the bound port.
// The actual bind happens once in runDaemonWithListen, before the runtime file
// is published, so port 0 can be recorded as its concrete bound port.
func chooseEndpoint(ns *daemonruntime.Namespace, listen string) (kitdaemon.Endpoint, error) {
	if listen == "" {
		return defaultEndpoint(ns), nil
	}
	if _, _, err := net.SplitHostPort(listen); err != nil {
		return kitdaemon.Endpoint{}, fmt.Errorf("kata daemon: invalid --listen value %q: %v", listen, err)
	}
	if err := daemonruntime.ValidateNonPublicAddress(listen); err != nil {
		return kitdaemon.Endpoint{}, fmt.Errorf("kata daemon: invalid --listen value %q: %v", listen, err)
	}
	return kitdaemon.Endpoint{Network: kitdaemon.NetworkTCP, Address: listen}, nil
}

func defaultEndpoint(ns *daemonruntime.Namespace) kitdaemon.Endpoint {
	return defaultEndpointForOS(ns, runtime.GOOS)
}

func defaultEndpointForOS(ns *daemonruntime.Namespace, goos string) kitdaemon.Endpoint {
	if goos == "windows" {
		return kitdaemon.Endpoint{Network: kitdaemon.NetworkTCP, Address: "127.0.0.1:0"}
	}
	socketPath := filepath.Join(ns.SocketDir, "daemon.sock")
	return kitdaemon.Endpoint{Network: kitdaemon.NetworkUnix, Address: socketPath}
}

func runtimeEndpointForListener(endpoint kitdaemon.Endpoint, listener net.Listener) kitdaemon.Endpoint {
	if endpoint.Network != "tcp" {
		return endpoint
	}
	host, port, err := net.SplitHostPort(endpoint.Address)
	if err != nil {
		return kitdaemon.Endpoint{Network: kitdaemon.NetworkTCP, Address: listener.Addr().String()}
	}
	if port != "0" {
		return endpoint
	}
	_, boundPort, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		return kitdaemon.Endpoint{Network: kitdaemon.NetworkTCP, Address: listener.Addr().String()}
	}
	return kitdaemon.Endpoint{Network: kitdaemon.NetworkTCP, Address: net.JoinHostPort(host, boundPort)}
}

// listenFromPortEnv reports the bind address to use when the daemon is
// hosted on a PaaS that follows the Heroku-style $PORT contract. Cloud
// Run, Render, Fly.io, Railway, and App Engine all work this way: the
// platform injects PORT into the environment and expects the process to
// bind every interface at 0.0.0.0:$PORT. Consulted only when neither
// --listen nor a config value was supplied.
//
// The auto-start child inherits the parent environment, so a stray PORT
// in a developer's shell would otherwise hijack every implicit daemon
// onto wildcard TCP. We refuse to act on PORT when the auto-start marker
// (daemonruntime.AutoStartMarkerEnv) is set on the process; daemonclient stamps
// it on the child to identify itself.
func listenFromPortEnv() (string, bool) {
	if os.Getenv(daemonruntime.AutoStartMarkerEnv) == "1" {
		return "", false
	}
	port := strings.TrimSpace(os.Getenv("PORT"))
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return "", false
	}
	return net.JoinHostPort("0.0.0.0", port), true
}

// setupHooks materializes $KATA_HOME and constructs the dispatcher from the
// hook configuration parsed during startup preflight.
func setupHooks(
	store db.Storage,
	dbHash string,
	home string,
	loaded hooks.LoadedConfig,
	acquireDrain hooks.AcquireActivity,
	environment []string,
	diagnostics io.Writer,
) (*hooks.Dispatcher, *log.Logger, error) {
	if err := os.MkdirAll(home, 0o700); err != nil {
		return nil, nil, err
	}
	daemonLog := log.New(diagnostics, "kata-daemon: ", log.LstdFlags)
	deps := hooks.DispatcherDeps{
		DBHash:          dbHash,
		KataHome:        home,
		DaemonLog:       daemonLog,
		AliasResolver:   makeAliasResolver(store),
		IssueResolver:   makeIssueResolver(store),
		CommentResolver: makeCommentResolver(store),
		ProjectResolver: makeProjectResolver(store),
		Now:             time.Now,
		GraceWindow:     5 * time.Second,
		AcquireDrain:    acquireDrain,
		Environment:     hookEnvironment(environment),
	}
	disp, err := hooks.New(loaded, deps)
	if err != nil {
		return nil, nil, fmt.Errorf("hooks: %w", err)
	}
	return disp, daemonLog, nil
}

func hookEnvironment(environment []string) []string {
	cfg, _ := config.ReadCloseTranscriptConfig()
	for _, key := range cfg.SessionIDEnv {
		environment = withoutEnvironmentKey(environment, key)
	}
	return environment
}

func withoutEnvironmentKey(environment []string, key string) []string {
	filtered := make([]string, 0, len(environment))
	for _, entry := range environment {
		name, _, hasValue := strings.Cut(entry, "=")
		if hasValue && strings.EqualFold(name, key) {
			continue
		}
		filtered = append(filtered, entry)
	}
	return filtered
}
