package client

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemonruntime"
)

// DiscoverRequest selects a daemon the way the CLI does and says how far
// discovery may go to reach it.
type DiscoverRequest struct {
	// WorkspaceStart anchors the upward .kata.local.toml lookup. Empty uses
	// the process working directory.
	WorkspaceStart string
	// Name selects a daemon catalog entry, as --daemon does, and replaces
	// every other selection source.
	Name string
	// ProbeRemote checks that a selected configured remote answers before it
	// is returned.
	ProbeRemote bool
	// ReadOnly never creates or repairs local runtime metadata and leaves a
	// local profile's identity check to the caller's first request.
	ReadOnly bool
	// StartWith is a kata executable. When the selected local daemon has no
	// live runtime, it runs `daemon start`, or `daemon recover` for a pinned
	// local profile, and discovery looks again. With autostart disabled, it waits
	// for the supervisor instead. A remote is never started.
	StartWith string
	// OlderDaemons also looks for a local daemon from before links were
	// followed, under the database path as typed.
	OlderDaemons bool
}

// ErrDaemonStartFailed reports that DiscoverRequest.StartWith could not start
// the selected local daemon.
var ErrDaemonStartFailed = errors.New("start kata daemon")

// DiscoverSelected finds the live daemon a request selects without starting
// it unless StartWith is set. A configured remote is returned as selected,
// probed only when ProbeRemote is set. ok is false when the selected local
// daemon has no live runtime; a pinned local profile's selection is still
// returned so callers can diagnose it.
func DiscoverSelected(ctx context.Context, req DiscoverRequest) (ResolvedDaemon, bool, error) {
	selection, err := InspectSelection(ctx, req.WorkspaceStart, req.Name)
	if err != nil {
		return ResolvedDaemon{}, false, err
	}
	var up daemonBringUp = liveDiscovery{scan: liveDaemons, verify: verifyLocalProfileInstance, older: req.OlderDaemons}
	if req.ReadOnly {
		up = liveDiscovery{scan: liveDaemonsReadOnly, older: req.OlderDaemons}
	}
	if req.StartWith != "" {
		up = executableStart{discover: up, executable: req.StartWith, request: req}
	}
	return bringUpSelection(ctx, selection, req.WorkspaceStart, req.ProbeRemote, up)
}

// daemonBringUp reaches the local daemon a selection names. The adapter
// decides whether reaching it may start it: liveDiscovery never does,
// executableStart runs a kata executable, and inProcessStart starts it from
// this process.
type daemonBringUp interface {
	profile(context.Context, DaemonSelection) (ResolvedDaemon, bool, error)
	local(context.Context, DaemonSelection) (ResolvedDaemon, bool, error)
}

// bringUpSelection is the one place that decides how each kind of selection
// is reached: a pinned local profile and a local daemon through the adapter,
// a configured remote as selected and never started. It reports a catalog
// credential the selection could not read before reaching anything.
func bringUpSelection(
	ctx context.Context, selection DaemonSelection, workspaceStart string, probe bool, up daemonBringUp,
) (ResolvedDaemon, bool, error) {
	if selection.credentialErr != nil {
		return ResolvedDaemon{}, false, selection.credentialErr
	}
	switch {
	case selection.Profile != nil:
		return up.profile(ctx, selection)
	case selection.Resolved.ConfiguredRemote():
		if probe && !probeConfigured(ctx, selection.Resolved) {
			return ResolvedDaemon{}, false, remoteUnavailableError(ctx, selection.Resolved, workspaceStart)
		}
		return selection.Resolved, true, nil
	default:
		return up.local(ctx, selection)
	}
}

// selectsCurrentHomeDefault reports a local selection without a catalog
// credential of its own, which uses the default local daemon's auth.
func selectsCurrentHomeDefault(selection DaemonSelection) bool {
	return selection.Resolved.Source == DaemonSourceLocalRuntime && !selection.activeLocalCatalog
}

func remoteUnavailableError(ctx context.Context, d ResolvedDaemon, workspaceStart string) error {
	source := d.Source.String()
	switch d.Source {
	case DaemonSourceLocalConfig:
		if _, path, ok, err := config.FindLocalConfig(ctx, workspaceStart); err == nil && ok {
			source = path
		}
	case DaemonSourceActiveDaemon:
		source = fmt.Sprintf("%s active_daemon %q", daemonConfigSource(), d.Name)
	case DaemonSourceNamedCatalog:
		source = fmt.Sprintf("%s daemon %q", daemonConfigSource(), d.Name)
	}
	return fmt.Errorf("%w: %s (%s)", ErrRemoteUnavailable, d.Address, source)
}

// liveDiscovery finds a running daemon and never starts one.
type liveDiscovery struct {
	scan   liveDaemonScanner
	verify func(context.Context, ResolvedDaemon) error
	older  bool
}

func (d liveDiscovery) profile(ctx context.Context, selection DaemonSelection) (ResolvedDaemon, bool, error) {
	resolved, ok, err := discoverLocalProfileWithVerifier(ctx, selection, d.scan, d.verify)
	if err != nil || ok || !d.older {
		return resolved, ok, err
	}
	// A daemon from before links were followed publishes under the typed path.
	dir := daemonruntime.TypedDataDir(selection.Resolved.LocalProfile.DataDir, selection.Profile.DSN)
	if dir == "" {
		return resolved, false, nil
	}
	typed := *selection.Resolved.LocalProfile
	typed.DataDir = dir
	selection.Resolved.LocalProfile = &typed
	found, ok, err := discoverLocalProfileWithVerifier(ctx, selection, d.scan, d.verify)
	if err == nil && !ok {
		return resolved, false, nil
	}
	return found, ok, err
}

func (d liveDiscovery) local(ctx context.Context, selection DaemonSelection) (ResolvedDaemon, bool, error) {
	namespace, err := daemonruntime.NewNamespace()
	if err != nil {
		return ResolvedDaemon{}, false, err
	}
	found, ok, err := discoverResolved(ctx, namespace.DataDir, d.scan)
	if err == nil && !ok && d.older {
		found, ok, err = d.typedPath(ctx, namespace.DataDir)
	}
	if err != nil || !ok || selectsCurrentHomeDefault(selection) {
		return found, ok, err
	}
	resolved := selection.Resolved.WithRunning(found.Running())
	resolved.UnixSocket = found.UnixSocket
	return resolved, true, nil
}

// typedPath looks for a default daemon from before links were followed, which
// publishes under the hash of the database path as typed.
func (d liveDiscovery) typedPath(ctx context.Context, dataDir string) (ResolvedDaemon, bool, error) {
	dsn, err := config.KataDSN(ctx)
	if err != nil {
		return ResolvedDaemon{}, false, err
	}
	dir := daemonruntime.TypedDataDir(dataDir, dsn)
	if dir == "" {
		return ResolvedDaemon{}, false, nil
	}
	// Listing a missing folder would create it.
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		return ResolvedDaemon{}, false, nil
	} else if err != nil {
		return ResolvedDaemon{}, false, err
	}
	return discoverResolved(ctx, dir, d.scan)
}

// executableStart starts a stopped local daemon by running a kata
// executable, for programs that are not kata themselves. kata owns the
// start: `daemon recover` checks a pinned profile's existing storage and
// instance UID and never creates storage.
type executableStart struct {
	discover   daemonBringUp
	executable string
	request    DiscoverRequest
}

func (s executableStart) profile(ctx context.Context, selection DaemonSelection) (ResolvedDaemon, bool, error) {
	if !selection.Profile.Config.AutostartEnabled() {
		return supervisedDiscovery(ctx, filepath.Join(selection.Profile.Home, "config.toml"),
			dsnBackendLabel(selection.Profile.DSN), profileCutoverLocked(*selection.Profile), selection, s.discover.profile)
	}
	args := []string{"daemon", "recover"}
	switch {
	case s.request.Name != "":
		args = append([]string{"--daemon", s.request.Name}, args...)
	case s.request.WorkspaceStart != "":
		args = append([]string{"--workspace", s.request.WorkspaceStart}, args...)
	}
	return s.startIfStopped(ctx, selection, s.discover.profile, args)
}

func (s executableStart) local(ctx context.Context, selection DaemonSelection) (ResolvedDaemon, bool, error) {
	if enabled, configPath, err := config.ReadAutostartEnabled(); err != nil {
		return ResolvedDaemon{}, false, err
	} else if !enabled {
		return supervisedDiscovery(ctx, configPath, migrationBackendLabel(ctx), storageMigrationLocked, selection, s.discover.local)
	}
	return s.startIfStopped(ctx, selection, s.discover.local, []string{"daemon", "start"})
}

// supervisedDiscovery polls the selection's own discovery, which accepts any
// daemon version, through the supervised waiter's bound and error handling.
func supervisedDiscovery(
	ctx context.Context, configPath, backendLabel string, migrating func(context.Context) bool, selection DaemonSelection,
	discover func(context.Context, DaemonSelection) (ResolvedDaemon, bool, error),
) (resolved ResolvedDaemon, ok bool, err error) {
	_, err = waitForSupervisedDaemon(ctx, configPath, backendLabel, migrating, func(ctx context.Context) (ensureDiscovery, error) {
		if resolved, ok, err = discover(ctx, selection); ok {
			return ensureDiscovery{Outcome: daemonScanCompatible}, nil
		}
		return ensureDiscovery{}, err
	})
	return resolved, ok, err
}

func (s executableStart) startIfStopped(
	ctx context.Context, selection DaemonSelection,
	discover func(context.Context, DaemonSelection) (ResolvedDaemon, bool, error), args []string,
) (ResolvedDaemon, bool, error) {
	resolved, ok, err := discover(ctx, selection)
	if err != nil || ok {
		return resolved, ok, err
	}
	var home string
	if selection.Resolved.LocalProfile != nil {
		home = selection.Resolved.LocalProfile.Home
	} else {
		home, err = config.KataHome()
		if err != nil {
			return resolved, false, err
		}
	}
	if err := config.RequireUnmanagedDaemonHome(ctx, home); err != nil {
		return resolved, false, err
	}
	output, err := exec.CommandContext(ctx, s.executable, args...).CombinedOutput() //nolint:gosec // G204: the caller names its kata executable; arguments are fixed or caller-selected names.
	if err != nil {
		return resolved, false, fmt.Errorf("%w: %s %s: %w: %s",
			ErrDaemonStartFailed, s.executable, strings.Join(args, " "), err, bytes.TrimSpace(output))
	}
	return discover(ctx, selection)
}

// inProcessStart starts a stopped local daemon from this process, which is
// the kata binary: it verifies and starts a pinned profile, and starts or
// replaces the current home's daemon.
type inProcessStart struct{}

func (inProcessStart) profile(ctx context.Context, selection DaemonSelection) (ResolvedDaemon, bool, error) {
	resolved, err := EnsureLocalProfileSelection(ctx, selection)
	return resolved, err == nil, err
}

func (inProcessStart) local(ctx context.Context, selection DaemonSelection) (ResolvedDaemon, bool, error) {
	if selectsCurrentHomeDefault(selection) {
		resolved, err := EnsureResolvedDefaultLocal(ctx)
		return resolved, err == nil, err
	}
	running, err := EnsureLocalRunningTarget(ctx)
	return selection.Resolved.WithRunning(running), err == nil, err
}
