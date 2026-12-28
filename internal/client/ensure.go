package client

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/clipperhouse/uax29/v2/graphemes"
	kitdaemon "go.kenn.io/kit/daemon"
	"golang.org/x/mod/semver"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemonruntime"
	"go.kenn.io/kata/internal/version"
)

// DiscoveredWebRuntime is the validated browser launch metadata for one live
// daemon record.
type DiscoveredWebRuntime struct {
	Origin       string
	OriginStable bool
	Capabilities []string
}

// DiscoverWebRuntime validates browser metadata from a live runtime record.
func DiscoverWebRuntime(record kitdaemon.RuntimeRecord) (DiscoveredWebRuntime, error) {
	origin := record.Metadata["web_origin"]
	parsedOrigin, err := url.Parse(origin)
	if err != nil || (parsedOrigin.Scheme != "http" && parsedOrigin.Scheme != "https") ||
		parsedOrigin.Host == "" || parsedOrigin.User != nil || parsedOrigin.Path != "" ||
		parsedOrigin.RawQuery != "" || parsedOrigin.Fragment != "" {
		return DiscoveredWebRuntime{}, errors.New("web runtime origin is invalid")
	}
	stable, err := strconv.ParseBool(record.Metadata["web_origin_stable"])
	if err != nil {
		return DiscoveredWebRuntime{}, errors.New("web runtime origin stability is invalid")
	}
	capabilities := strings.Split(record.Metadata["web_capabilities"], ",")
	if len(capabilities) == 1 && capabilities[0] == "" {
		return DiscoveredWebRuntime{}, errors.New("web runtime capabilities are missing")
	}
	for _, capability := range capabilities {
		if capability == "" || strings.TrimSpace(capability) != capability {
			return DiscoveredWebRuntime{}, errors.New("web runtime capabilities are invalid")
		}
	}

	return DiscoveredWebRuntime{
		Origin:       origin,
		OriginStable: stable,
		Capabilities: capabilities,
	}, nil
}

// BaseURLKey is the context key for injecting a daemon base URL during
// tests, bypassing both Discover and the auto-start path. CLI and TUI
// callers honor it via EnsureRunning.
type BaseURLKey struct{}

// RunningDaemon identifies the endpoint selected by EnsureRunningTarget and
// whether it came from configured remote resolution. Callers that need to
// decide whether client-local filesystem paths are valid must use
// ConfiguredRemote instead of inferring locality from the endpoint address:
// a configured remote may be reached through a loopback SSH tunnel.
type RunningDaemon struct {
	BaseURL          string
	Address          string
	Network          string
	Scheme           string
	ConfiguredRemote bool
	PersistedAuth    bool
}

const (
	daemonServiceName       = "kata"
	skipDaemonVersionEnvVar = "KATA_SKIP_DAEMON_VERSION_CHECK"
	daemonStartupWait       = 30 * time.Second
)

// ErrDaemonManagedExternally means the home's supervisor owns implicit startup.
var ErrDaemonManagedExternally = errors.New("kata daemon is not ready; it is managed externally (autostart = false)")

// ErrDaemonNotReplaceable means this binary left a live daemon of another
// version running because it cannot open that daemon's storage or is an older
// release than the daemon.
var ErrDaemonNotReplaceable = errors.New("left the running daemon in place")

// RestartLocalDaemon is installed by the CLI to replace a capable daemon in
// its own environment. The caller holds the start lock through readiness.
var RestartLocalDaemon func(context.Context, *daemonruntime.Namespace, kitdaemon.RuntimeRecord) (kitdaemon.RuntimeRecord, error)

type requireWebAssetsKey struct{}

var (
	currentVersionForEnsure      = func() string { return version.Version }
	startDaemonForEnsure         = autoStart
	startDetachedDaemonForEnsure = kitdaemon.StartDetached
	stopRunningDaemonsForEnsure  = stopRunningDaemons
	signalDaemonStopForEnsure    = daemonruntime.SignalDaemonStop
	discoverDaemonForAutoStart   = discoverForEnsure
	checkDaemonStateForEnsure    = func(dataDir string) error {
		return (kitdaemon.RuntimeStore{Dir: dataDir}).CheckWritable()
	}
)

// EnsureRunning returns a live daemon's base URL, auto-starting the daemon
// if no live record is found. Callers that should never spawn a daemon
// (health probes, list commands that should fail loudly) should call
// Discover directly instead.
//
// Test callers can short-circuit discovery by stashing a base URL on ctx
// under BaseURLKey{}.
//
// .kata.local.toml discovery walks upward from CWD. Commands that
// target a specific workspace via --workspace should call
// EnsureRunningInWorkspace instead so the walk anchors to the
// targeted workspace.
func EnsureRunning(ctx context.Context) (string, error) {
	target, err := EnsureRunningTarget(ctx)
	return target.BaseURL, err
}

// EnsureRunningTarget is EnsureRunning with endpoint-source metadata for
// callers that must distinguish configured remotes from local discovery.
func EnsureRunningTarget(ctx context.Context) (RunningDaemon, error) {
	return ensureRunningTargetInWorkspace(ctx, "")
}

// EnsureRunningTargetInWorkspace is the workspace-aware form of
// EnsureRunningTarget. It preserves endpoint-source metadata while anchoring
// .kata.local.toml discovery to workspaceStart.
func EnsureRunningTargetInWorkspace(
	ctx context.Context, workspaceStart string,
) (RunningDaemon, error) {
	return ensureRunningTargetInWorkspace(ctx, workspaceStart)
}

// EnsureRunningInWorkspace is the workspace-aware variant of
// EnsureRunning. workspaceStart is the absolute path to begin the
// .kata.local.toml walk from; pass "" to fall back to CWD. Empty is
// the right value when no --workspace flag is in play; non-empty is
// required so that running `kata --workspace /repo create ...` from
// outside the repo still picks up /repo/.kata.local.toml's [server]
// override instead of falling through to local auto-start.
func EnsureRunningInWorkspace(ctx context.Context, workspaceStart string) (string, error) {
	resolved, err := EnsureResolvedInWorkspace(ctx, workspaceStart)
	return resolved.BaseURL, err
}

func ensureRunningTargetInWorkspace(ctx context.Context, workspaceStart string) (RunningDaemon, error) {
	resolved, err := EnsureResolvedInWorkspace(ctx, workspaceStart)
	return resolved.Running(), err
}

// EnsureLocalRunning returns a live local daemon's base URL, ignoring
// KATA_SERVER and .kata.local.toml remote overrides. Named "local" TUI
// daemon entries use this so selecting local never silently resolves to
// a configured shared daemon.
func EnsureLocalRunning(ctx context.Context) (string, error) {
	if v, ok := ctx.Value(BaseURLKey{}).(string); ok && v != "" {
		return v, nil
	}
	return ensureLocalRunning(ctx)
}

// EnsureLocalRunningTarget is EnsureLocalRunning with the exact selected
// runtime endpoint retained for callers that must publish or reuse it.
func EnsureLocalRunningTarget(ctx context.Context) (RunningDaemon, error) {
	if v, ok := ctx.Value(BaseURLKey{}).(string); ok && v != "" {
		return remoteRunningDaemon(v, false), nil
	}
	return ensureLocalRunningTarget(ctx)
}

func ensureLocalRunning(ctx context.Context) (string, error) {
	target, err := ensureLocalRunningTarget(ctx)
	return target.BaseURL, err
}

func ensureLocalRunningTarget(ctx context.Context) (RunningDaemon, error) {
	ns, err := daemonruntime.NewNamespace()
	if err != nil {
		return RunningDaemon{}, err
	}
	enabled, configPath, err := config.ReadAutostartEnabled()
	if err != nil {
		return RunningDaemon{}, err
	}
	if !enabled {
		return waitForSupervisedDaemon(ctx, configPath, migrationBackendLabel(ctx), storageMigrationLocked, func(ctx context.Context) (ensureDiscovery, error) {
			return discoverForEnsure(ctx, ns.DataDir)
		})
	}
	found, release, err := discoverForStart(ctx, ns.DataDir)
	if err != nil {
		return RunningDaemon{}, err
	}
	defer release()
	switch found.Outcome {
	case daemonScanCompatible:
		return runningDaemonForLive(found.Daemon), nil
	case daemonScanStale:
		if err := requireUnmanagedEnsureHome(ctx, found.Daemon.Record); err != nil {
			return RunningDaemon{}, err
		}
		if err := checkDaemonReplaceable(ctx, found.Daemon.Info); err != nil {
			return RunningDaemon{}, err
		}
		if canRestartLocalDaemon(found.Daemon.Record) {
			return restartLocalDaemon(ctx, ns, found.Daemon.Record)
		}
		if err := stopRunningDaemonsForEnsure(ctx, ns.DataDir, ns.DBHash); err != nil {
			return RunningDaemon{}, err
		}
	}
	if err := requireUnmanagedEnsureHome(ctx, kitdaemon.RuntimeRecord{}); err != nil {
		return RunningDaemon{}, err
	}
	return startDaemonForEnsure(ctx, ns.DataDir)
}

func externallyManagedVersionError(info PingInfo) error {
	if err := refuseDaemonDowngrade(info); err != nil {
		return err
	}
	return fmt.Errorf("%w: running kata daemon %s differs from this kata binary %s; restart it with your service manager (autostart = false)", ErrDaemonNotReplaceable, daemonVersionLabel(info), currentVersionForEnsure())
}

// waitForSupervisedDaemon polls scan for the supervisor's daemon within the
// startup limit. migrating reports a storage migration on the selected storage,
// so a timeout or cancellation during migration warns not to interrupt the
// daemon instead of advising a restart.
func waitForSupervisedDaemon(
	ctx context.Context, configPath, backendLabel string, migrating func(context.Context) bool,
	scan func(context.Context) (ensureDiscovery, error),
) (RunningDaemon, error) {
	caller := ctx
	ctx, cancel := context.WithTimeout(ctx, daemonStartupWait)
	defer cancel()
	var running RunningDaemon
	var unreachable error
	err := waitForDaemonStartup(ctx, nil, daemonStartupWait, nil, func(ctx context.Context) (bool, error) {
		// A pending tick can win after expiry. Preserve the last probe failure.
		if ctx.Err() != nil {
			return false, nil
		}
		found, err := scan(ctx)
		if err != nil && !errors.Is(err, ErrLocalDaemonUnreachable) {
			return false, err
		}
		unreachable = err
		switch found.Outcome {
		case daemonScanNone:
			// Only the manager's socket can wake a stopped activated home, and a
			// plain local selection never connects to it.
			if err == nil {
				return false, stoppedActivatedHomeError(ctx, filepath.Dir(configPath))
			}
		case daemonScanCompatible:
			running = runningDaemonForLive(found.Daemon)
			return true, nil
		case daemonScanStale:
			if (daemonVersionCheckSkipped() || daemonVersionCompatible(found.Daemon.Info)) && placeholderDaemon(ctx, found.Daemon) {
				if err := refuseDaemonDowngrade(found.Daemon.Info); err != nil {
					return false, err
				}
				return false, fmt.Errorf("%w: the daemon has no web UI; restart it with your service manager (autostart = false)", ErrDaemonNotReplaceable)
			}
			return false, externallyManagedVersionError(found.Daemon.Info)
		}
		return false, nil
	}, false)
	if err == nil {
		return running, nil
	}
	if !errors.Is(err, ErrLocalDaemonUnreachable) && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
		return RunningDaemon{}, err
	}
	message := fmt.Errorf("%w; did not become ready (limit %s or the caller's deadline) (%s)", ErrDaemonManagedExternally, daemonStartupWait, configPath)
	advice := ""
	// ctx is already done on timeout or caller cancellation; probe with a fresh
	// bounded context so active migrations still warn not to interrupt the daemon.
	probeCtx, probeCancel := context.WithTimeout(context.WithoutCancel(caller), postgresMigrationProbeTimeout)
	isMigrating := migrating(probeCtx)
	probeCancel()
	if isMigrating {
		message = fmt.Errorf("%w; a %s migration is in progress; retry when it finishes and do not interrupt the daemon (%s)", ErrDaemonManagedExternally, backendLabel, configPath)
	} else if !errors.Is(caller.Err(), context.Canceled) {
		advice = "start or restart it with your service manager"
	}
	if unreachable != nil {
		if e, ok := errors.AsType[*LocalDaemonUnreachableError](unreachable); ok {
			if advice != "" {
				e.ManagedExternally = true
				advice = e.RecoveryAdvice()
			} else if !errors.Is(caller.Err(), context.Canceled) {
				advice = strings.TrimSpace(e.profilingAdvice())
			}
			message = &supervisedWaitError{message: message.Error() + ": " + e.Summary(), cause: errors.Join(message, unreachable)}
		} else {
			if timeout, ok := errors.AsType[*profileIdentityTimeout](unreachable); ok && !errors.Is(caller.Err(), context.Canceled) {
				if advice != "" {
					advice += ". "
				}
				advice += timeout.RecoveryAdvice()
			}
			message = fmt.Errorf("%w: %w", message, unreachable)
		}
	}
	if ctx.Err() != nil && !errors.Is(message, ctx.Err()) {
		message = fmt.Errorf("%w: %w", message, ctx.Err())
	}
	return RunningDaemon{}, &supervisedWaitError{message: message.Error(), cause: message, advice: advice}
}

type supervisedWaitError struct {
	message string
	cause   error
	advice  string
}

func (e *supervisedWaitError) Error() string {
	if e.advice == "" {
		return e.message
	}
	return e.message + "; " + e.advice
}
func (e *supervisedWaitError) Summary() string        { return e.message }
func (e *supervisedWaitError) Unwrap() error          { return e.cause }
func (e *supervisedWaitError) RecoveryAdvice() string { return e.advice }

func canRestartLocalDaemon(record kitdaemon.RuntimeRecord) bool {
	return record.Metadata[daemonruntime.RuntimeSocketActivationKey] == "" && record.Metadata[daemonruntime.RuntimeRestartExecutableKey] == "1" && daemonruntime.RuntimeProcessAlive(record)
}

func restartLocalDaemon(ctx context.Context, ns *daemonruntime.Namespace, previous kitdaemon.RuntimeRecord) (RunningDaemon, error) {
	if RestartLocalDaemon == nil {
		return RunningDaemon{}, errors.New("in-place daemon restart is unavailable in this client")
	}
	record, err := RestartLocalDaemon(ctx, ns, previous)
	if err != nil {
		return RunningDaemon{}, err
	}
	_, baseURL := LocalHTTPClient(record.Endpoint().ConfigAddress())
	return runningDaemonForLive(liveDaemon{Record: record, BaseURL: baseURL}), nil
}

// StoppedSocketAdvice explains how to start a stopped systemd-managed home. It
// names the service as well as the socket so the daemon is discovered without
// KATA_SERVER, which would override a selected profile.
const StoppedSocketAdvice = "systemd starts this home's daemon; start its socket and service units, for example `systemctl --user start kata-managed.socket kata-managed.service`"

func stoppedActivatedHomeError(ctx context.Context, home string) error {
	mode, err := config.ReadSocketActivationForHome(ctx, home)
	if err != nil || mode == "" {
		return err
	}
	return fmt.Errorf("%w; socket_activation=%q and no daemon is running: %s", ErrDaemonManagedExternally, mode, StoppedSocketAdvice)
}

func requireUnmanagedEnsureHome(ctx context.Context, record kitdaemon.RuntimeRecord) error {
	if mode := record.Metadata[daemonruntime.RuntimeSocketActivationKey]; mode != "" {
		return config.SocketActivationControlError(mode)
	}
	home, err := config.KataHome()
	if err != nil {
		return err
	}
	return config.RequireUnmanagedDaemonHome(ctx, home)
}

// discoverForStart returns a compatible daemon without locking. Any other
// outcome is discovered again under the runtime store's start lock, which an
// in-place restart holds until its replacement is ready, so the caller's stop,
// replace, and start decisions follow that restart. The caller holds the lock
// until it calls release.
func discoverForStart(ctx context.Context, dataDir string) (ensureDiscovery, func(), error) {
	found, err := discoverForEnsure(ctx, dataDir)
	if (err != nil && !errors.Is(err, ErrLocalDaemonUnreachable)) || found.Outcome == daemonScanCompatible {
		return found, func() {}, err
	}
	release, lockErr := (kitdaemon.RuntimeStore{Dir: dataDir}).AcquireStartLock(ctx)
	if lockErr != nil {
		if errors.Is(lockErr, context.DeadlineExceeded) && err != nil {
			lockErr = errors.Join(err, lockErr)
		}
		return ensureDiscovery{}, nil, fmt.Errorf("auto-start daemon: %w", lockErr)
	}
	found, err = discoverForEnsure(ctx, dataDir)
	if err != nil {
		release()
		return ensureDiscovery{}, nil, err
	}
	return found, release, nil
}

// checkDaemonReplaceable refuses to stop a live daemon that this binary could
// not replace: a newer release, or one serving storage whose schema is newer
// than this binary supports. Older storage stays replaceable because the
// replacement daemon upgrades it on open, unless PostgreSQL runs in validate
// mode, where the daemon performs no DDL and starts only on its exact schema.
func checkDaemonReplaceable(ctx context.Context, live PingInfo) error {
	if err := refuseDaemonDowngrade(live); err != nil {
		return err
	}
	inspector, err := installedStorageInspector()
	if err != nil {
		return fmt.Errorf("inspect storage before replacing kata daemon %s: %w", daemonVersionLabel(live), err)
	}
	storage, err := peekStorageSchemaForEnsure(ctx, inspector)
	if err != nil {
		return fmt.Errorf("inspect storage before replacing kata daemon %s: %w", daemonVersionLabel(live), err)
	}
	binarySchema := inspector.CurrentSchemaVersion()
	switch {
	case storage.Version > binarySchema:
		return fmt.Errorf("%w: kata daemon %s uses storage schema_version %d, which is newer than binary schema %d of this kata binary %s; use a newer kata binary",
			ErrDaemonNotReplaceable, daemonVersionLabel(live), storage.Version, binarySchema, currentVersionForEnsure())
	case storage.ValidateOnly && storage.Version != binarySchema:
		return fmt.Errorf("%w: kata daemon %s uses PostgreSQL schema_version %d, but validate mode starts only on binary schema %d of this kata binary %s; stop the daemon and run this binary's kata storage postgres migrate first",
			ErrDaemonNotReplaceable, daemonVersionLabel(live), storage.Version, binarySchema, currentVersionForEnsure())
	case storage.Version > 0 && storage.Version < binarySchema && version.IsDevelopmentVersion(currentVersionForEnsure()) && os.Getenv("KATA_ALLOW_DEV_MIGRATION") != "1":
		if dsn, err := config.KataDSN(ctx); err == nil && !config.IsPostgresDSN(dsn) {
			home, _ := config.KataHome()
			return fmt.Errorf("%w: development build %s refuses to migrate SQLite database %s (schema %d -> %d) in KATA_HOME %s; use a temporary KATA_HOME and KATA_DB, or explicitly opt in with --allow-dev-migration or KATA_ALLOW_DEV_MIGRATION=1",
				ErrDaemonNotReplaceable, currentVersionForEnsure(), strings.TrimPrefix(dsn, "sqlite://"), storage.Version, binarySchema, home)
		}
	}
	return nil
}

func daemonVersionLabel(live PingInfo) string {
	if live.Version == "" {
		return "(version not reported)"
	}
	return live.Version
}

// refuseDaemonDowngrade keeps a live release daemon that is newer than this
// release binary. Only plain release versions (vX.Y.Z) have a defined order:
// development builds report a commit (gabc1234) or a git-describe suffix
// (v0.19.0-3-gabc1234) that semver would misorder.
func refuseDaemonDowngrade(live PingInfo) error {
	running, binary := live.Version, currentVersionForEnsure()
	if !isReleaseVersion(running) || !isReleaseVersion(binary) || semver.Compare(running, binary) <= 0 {
		return nil
	}
	return fmt.Errorf("%w: kata daemon %s is newer than this kata binary %s; use a newer kata binary",
		ErrDaemonNotReplaceable, running, binary)
}

func isReleaseVersion(v string) bool {
	return semver.IsValid(v) && semver.Canonical(v) == v && semver.Prerelease(v) == ""
}

// ensureStorageSchema is the schema of the storage a replacement daemon would
// open. ValidateOnly means that daemon cannot migrate it: PostgreSQL storage
// configured with mode "validate".
type ensureStorageSchema struct {
	Version      int
	ValidateOnly bool
}

// peekStorageSchemaForEnsure reads, without migrating, the schema version of
// the storage a replacement daemon would open, using the same storage settings
// that daemon reads. The read shares the HTTP timeout budget so unreachable
// PostgreSQL storage cannot stall the command.
func peekStorageSchemaForEnsure(ctx context.Context, inspector StorageInspector) (ensureStorageSchema, error) {
	timeout, _ := ParseHTTPTimeout(os.Getenv(HTTPTimeoutEnvVar), DefaultHTTPTimeout)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	version, validateOnly, err := inspector.PeekCurrentSchema(ctx)
	return ensureStorageSchema{Version: version, ValidateOnly: validateOnly}, err
}

// daemonScanOutcome is the three-case answer to whether a local daemon is
// usable: none answered, one is version-compatible, or one is live but stale.
// The previous (compatible, found) booleans also admitted the meaningless
// compatible-but-not-found combination.
type daemonScanOutcome int

const (
	daemonScanNone daemonScanOutcome = iota
	daemonScanCompatible
	daemonScanStale
)

// ensureDiscovery retains the exact runtime record behind a scan result so
// callers can construct a RunningDaemon without re-deriving its endpoint.
// Daemon is the zero value when Outcome is daemonScanNone.
type ensureDiscovery struct {
	Outcome daemonScanOutcome
	Daemon  liveDaemon
}

func discoverForEnsure(ctx context.Context, dataDir string) (ensureDiscovery, error) {
	return discoverForEnsureUsing(ctx, dataDir, liveDaemons)
}

func discoverForEnsureUsing(ctx context.Context, dataDir string, scan liveDaemonScanner) (ensureDiscovery, error) {
	var stale ensureDiscovery
	var unreachable error
	for candidate, err := range scan(ctx, dataDir) {
		if err != nil {
			if errors.Is(err, ErrLocalDaemonUnreachable) {
				if unreachable == nil {
					unreachable = err
				}
				continue
			}
			return ensureDiscovery{}, err
		}
		if daemonCompatible(ctx, candidate) {
			return ensureDiscovery{Outcome: daemonScanCompatible, Daemon: candidate}, nil
		}
		if stale.Outcome == daemonScanNone {
			stale = ensureDiscovery{Outcome: daemonScanStale, Daemon: candidate}
		}
	}
	if unreachable != nil {
		return ensureDiscovery{}, unreachable
	}
	return stale, nil
}

func runningDaemonForLive(candidate liveDaemon) RunningDaemon {
	running := localRunningDaemon(candidate.BaseURL, candidate.Record.Endpoint().ConfigAddress())
	source := candidate.Record.Metadata["config_auth_source"]
	running.PersistedAuth = source == "generated_file" || source == "persisted_file"
	return running
}

func daemonVersionCheckSkipped() bool {
	return os.Getenv(skipDaemonVersionEnvVar) == "1"
}

func daemonVersionCompatible(info PingInfo) bool {
	return info.Service == daemonServiceName && info.Version == currentVersionForEnsure()
}

func placeholderDaemon(ctx context.Context, candidate liveDaemon) bool {
	required, _ := ctx.Value(requireWebAssetsKey{}).(bool)
	return required && slices.Contains(strings.Split(candidate.Record.Metadata["web_capabilities"], ","), daemonruntime.WebCapabilityPlaceholderAssets)
}

func daemonCompatible(ctx context.Context, candidate liveDaemon) bool {
	return (daemonVersionCheckSkipped() || daemonVersionCompatible(candidate.Info)) && !placeholderDaemon(ctx, candidate)
}

func stopRunningDaemons(ctx context.Context, dataDir, dbhash string) error {
	var targets []kitdaemon.RuntimeRecord
	var unreachable error
	for candidate, err := range liveDaemons(ctx, dataDir) {
		if err != nil {
			if errors.Is(err, ErrLocalDaemonUnreachable) {
				unreachable = err
				continue
			}
			return err
		}
		if candidate.Info.Service != daemonServiceName || daemonCompatible(ctx, candidate) {
			continue
		}
		address := candidate.Record.Endpoint().ConfigAddress()
		if candidate.Info.PID == 0 || candidate.Info.PID != candidate.Record.PID {
			return fmt.Errorf("daemon at %s is running but its PID could not be verified; stop it manually", address)
		}
		// Discovery also returns records whose process identity cannot be
		// checked. Never signal one, and never wait on it with a liveness check
		// that already reports it gone.
		if !daemonruntime.RuntimeProcessAlive(candidate.Record) {
			return fmt.Errorf("daemon at %s (pid %d) runs an incompatible version, but its process identity cannot be verified; stop it manually", address, candidate.Record.PID)
		}
		targets = append(targets, candidate.Record)
	}
	if ctx.Err() != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) && unreachable != nil {
			return unreachable
		}
		return ctx.Err()
	}
	if len(targets) == 0 {
		return unreachable
	}
	// Finish discovery before signaling: a stale record may share a target's
	// endpoint, and its mismatch is only observable while that endpoint is up.
	for _, record := range targets {
		if err := signalDaemonStopForEnsure(record, dbhash); err != nil {
			return fmt.Errorf("stop old daemon pid %d: %w", record.PID, err)
		}
	}
	if unreachable != nil {
		return unreachable
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		// Wait only for verified targets. Reprobing every runtime file here
		// would turn ignored stale records into unreachable-daemon errors as
		// soon as the real daemon closes its listener.
		running := false
		for _, record := range targets {
			if !daemonruntime.RuntimeProcessAlive(record) {
				continue
			}
			if _, err := os.Stat(record.SourcePath); errors.Is(err, os.ErrNotExist) {
				continue
			} else if err != nil {
				return fmt.Errorf("check stopping daemon pid %d: %w", record.PID, err)
			}
			running = true
		}
		if !running {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	return errors.New("old daemon did not stop within 3s")
}

func autoStart(ctx context.Context, dataDir string) (RunningDaemon, error) {
	var ownerLocks []string
	if dsn, err := config.KataDSN(ctx); err == nil {
		ownerLocks = daemonruntime.StoreOwnerLockPaths(dataDir, dsn)
	}
	return autoStartWithMigration(ctx, dataDir, ownerLocks, append(os.Environ(), daemonruntime.AutoStartMarkerEnv+"=1"), true)
}

// Registered profiles require the current schema before startup and must not
// consult migration state from the caller's unrelated default home.
func autoStartWithEnvironment(ctx context.Context, dataDir string, ownerLocks, env []string) (RunningDaemon, error) {
	return autoStartWithMigration(ctx, dataDir, ownerLocks, env, false)
}

func autoStartWithMigration(ctx context.Context, dataDir string, ownerLocks, env []string, migrationAllowed bool) (RunningDaemon, error) {
	exited := make(chan error, 1)
	var childExited atomic.Bool
	opts := kitdaemon.StartDetachedOptions{
		Args:            []string{"daemon", "start", "--foreground"},
		Env:             env,
		RefuseEphemeral: true,
		Exited: func(err error) {
			childExited.Store(true)
			exited <- err
		},
	}
	// The auto-started daemon outlives this process, so it must not inherit
	// our stdio. Inheriting the caller's stderr keeps that handle open after
	// the daemon detaches, which hangs any parent that captures our output
	// (command substitution, CI, pipelines). Send the daemon's stdout/stderr
	// to a daemon.log file under the data dir; if that can't be opened, leave
	// them nil so exec connects the child to the null device. Either way we
	// never hand the daemon the caller's stderr.
	if err := checkDaemonStateForEnsure(dataDir); err != nil {
		if errors.Is(err, os.ErrPermission) {
			return RunningDaemon{}, fmt.Errorf(
				"auto-start daemon: cannot write Kata state directory %s: %w; "+
					"check filesystem permissions or sandbox access and retry",
				dataDir, err,
			)
		}
		return RunningDaemon{}, fmt.Errorf("auto-start daemon: cannot write Kata state directory %s: %w", dataDir, err)
	}
	logStart := int64(-1)
	if logw := daemonLogWriter(dataDir); logw != nil {
		defer func() { _ = logw.Close() }() // child keeps its own handle after Start
		if info, err := logw.Stat(); err == nil {
			logStart = info.Size()
		}
		opts.Stdout = logw
		opts.Stderr = logw
	}
	if err := daemonruntime.RefuseForeignStoreOwner(ctx, dataDir, ownerLocks); err != nil {
		return RunningDaemon{}, fmt.Errorf("auto-start daemon: %w", err)
	}
	if err := startDetachedDaemonForEnsure(ctx, opts); err != nil {
		return RunningDaemon{}, fmt.Errorf("auto-start daemon: %w", err)
	}
	var running RunningDaemon
	var unreachable error
	err := waitForDaemonStartup(ctx, ownerLocks, daemonStartupWait, exited, func(ctx context.Context) (bool, error) {
		found, err := discoverDaemonForAutoStart(ctx, dataDir)
		if err != nil && !errors.Is(err, ErrLocalDaemonUnreachable) {
			return false, err
		}
		if errors.Is(err, ErrLocalDaemonUnreachable) {
			unreachable = err
		}
		if found.Outcome == daemonScanCompatible {
			running = runningDaemonForLive(found.Daemon)
			return true, nil
		}
		return false, nil
	}, migrationAllowed)
	if err != nil && errors.Is(err, ErrLocalDaemonUnreachable) && unreachable != nil {
		return RunningDaemon{}, unreachable
	}
	if err != nil {
		if !childExited.Load() {
			logStart = -1
		}
		err = WithDaemonLog(err, dataDir, logStart)
	}
	return running, err
}

func localRunningDaemon(baseURL, address string) RunningDaemon {
	network := "tcp"
	if strings.HasPrefix(address, "unix://") {
		network = "unix"
	}
	return RunningDaemon{
		BaseURL: baseURL, Address: address, Network: network, Scheme: "http",
	}
}

func remoteRunningDaemon(baseURL string, configured bool) RunningDaemon {
	scheme := "http"
	if parsed, err := url.Parse(baseURL); err == nil && parsed.Scheme != "" {
		scheme = parsed.Scheme
	}
	return RunningDaemon{
		BaseURL: baseURL, Address: baseURL, Network: "tcp", Scheme: scheme,
		ConfiguredRemote: configured,
	}
}

// daemonLogWriter opens <dataDir>/daemon.log for the auto-started daemon's
// stdout+stderr. Returns nil (so exec falls back to the null device) if the
// directory or file cannot be created — the caller must never substitute its
// own stderr, which a detached daemon would hold open and hang the caller.
func daemonLogWriter(dataDir string) *os.File {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil
	}
	//nolint:gosec // G304: dataDir is the daemon's own data dir; filename is the fixed constant "daemon.log".
	f, err := os.OpenFile(filepath.Join(dataDir, "daemon.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil
	}
	return f
}

// DaemonLogWriter opens the shared daemon.log file for daemon subprocess
// stdout/stderr. It returns nil when the log cannot be opened.
func DaemonLogWriter(dataDir string) *os.File {
	return daemonLogWriter(dataDir)
}

// logNamedError names the daemon log at the end of the error's first line,
// ahead of any hint.
type logNamedError struct {
	err  error
	path string
}

func (e logNamedError) Error() string {
	first, rest, more := strings.Cut(e.err.Error(), "\n")
	first += "; inspect " + e.path
	if more {
		first += "\n" + rest
	}
	return first
}

func (e logNamedError) Unwrap() error { return e.err }

// WithDaemonLog names dataDir's daemon.log, if there is one, on a failed or
// unfinished start and adds what the daemon wrote there after byte offset
// start, so output from earlier runs is left out. The last line, normally the
// daemon's own error, moves to err's first line because agent output shows
// only that. A negative start adds no output: the daemon could not write to the log
// or has not exited.
func WithDaemonLog(err error, dataDir string, start int64) error {
	path := filepath.Join(dataDir, "daemon.log")
	unexplained := logNamedError{err, path}
	if start < 0 {
		if _, statErr := os.Stat(path); statErr != nil {
			return err
		}
		return unexplained
	}
	body, readErr := os.ReadFile(path) //nolint:gosec // G304: dataDir is the daemon namespace, filename is fixed.
	if readErr != nil {
		return err
	}
	if start > int64(len(body)) {
		return unexplained
	}
	body = body[start:]
	const maxTail = 4096
	if len(body) > maxTail {
		// Start at the first whole character within the last maxTail bytes.
		cut, head := len(body)-maxTail, 0
		for chars := graphemes.FromBytes(body); head < cut && chars.Next(); {
			head = chars.End()
		}
		body = body[head:]
	}
	tail := strings.TrimSpace(string(body))
	if tail == "" {
		return unexplained
	}
	newline := strings.LastIndexByte(tail, '\n')
	last := strings.TrimPrefix(strings.TrimSpace(tail[newline+1:]), "kata: ")
	if newline < 0 {
		return fmt.Errorf("%w: %s; inspect %s", err, last, path)
	}
	return fmt.Errorf("%w: %s; inspect %s\n%s", err, last, path, tail[:newline])
}
