package client

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/doordash-oss/oapi-codegen-dd/v3/pkg/runtime"
	"github.com/oklog/ulid/v2"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemonruntime"
	"go.kenn.io/kata/pkg/client/generated"
	"go.kenn.io/kit/safefileio"
)

// LocalProfileStorageIdentity retains observed identity even on a pin mismatch.
type LocalProfileStorageIdentity struct {
	InstanceUID   string
	SchemaVersion int
}

// InspectLocalProfileStorage reads existing metadata without bootstrap,
// migration, or cutover. Callers must check the schema before starting a daemon.
func InspectLocalProfileStorage(ctx context.Context, profile config.LocalProfileConfig) (LocalProfileStorageIdentity, error) {
	inspector, err := installedStorageInspector()
	if err != nil {
		return LocalProfileStorageIdentity{}, fmt.Errorf("%w: %w", ErrProfileStorageUnavailable, err)
	}
	return inspectLocalProfileStorage(ctx, inspector, profile)
}

func inspectLocalProfileStorage(ctx context.Context, inspector StorageInspector, profile config.LocalProfileConfig) (LocalProfileStorageIdentity, error) {
	timeout, _ := ParseHTTPTimeout(os.Getenv(HTTPTimeoutEnvVar), DefaultHTTPTimeout)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	uid, version, err := inspector.ReadProfileIdentity(ctx, profile)
	identity := LocalProfileStorageIdentity{InstanceUID: uid, SchemaVersion: version}
	if err != nil {
		return identity, fmt.Errorf("%w: %w", ErrProfileStorageUnavailable, err)
	}
	if identity.InstanceUID != profile.InstanceUID {
		return identity, &LocalProfileIdentityError{Expected: profile.InstanceUID, Observed: identity.InstanceUID}
	}
	return identity, nil
}

var (
	// ErrProfileStorageUnavailable means existing profile storage cannot be inspected.
	ErrProfileStorageUnavailable = errors.New("local profile storage unavailable")
	// ErrProfileIdentityMismatch means the observed database differs from its pin.
	ErrProfileIdentityMismatch = errors.New("local profile database identity mismatch")
	// ErrProfileSchemaMismatch prevents startup against unsupported storage.
	ErrProfileSchemaMismatch = errors.New("local profile schema is incompatible")
)

// LocalProfileIdentityError exposes only validated identity metadata.
type LocalProfileIdentityError struct{ Expected, Observed string }

func (e *LocalProfileIdentityError) Error() string {
	return "local profile database identity differs from its configured instance_uid"
}
func (e *LocalProfileIdentityError) Unwrap() error { return ErrProfileIdentityMismatch }

// LocalProfileDirError reports a local profile data directory that failed
// private-directory validation. Unlike the default runtime directory, ordinary
// commands reject it without repair. Its message is the validation error's
// message.
type LocalProfileDirError struct {
	Err error
}

func (e *LocalProfileDirError) Error() string { return e.Err.Error() }

func (e *LocalProfileDirError) Unwrap() error { return e.Err }

func discoverLocalProfileWithVerifier(
	ctx context.Context,
	selection DaemonSelection,
	scan liveDaemonScanner,
	verify func(context.Context, ResolvedDaemon) error,
) (ResolvedDaemon, bool, error) {
	resolved := selection.Resolved
	if _, err := os.Stat(resolved.LocalProfile.DataDir); errors.Is(err, os.ErrNotExist) {
		return resolved, false, nil
	} else if err != nil {
		return resolved, false, err
	}
	if err := safefileio.ValidatePrivateDir(resolved.LocalProfile.DataDir); err != nil {
		return resolved, false, &LocalProfileDirError{Err: err}
	}
	var unreachable error
	for candidate, err := range scan(ctx, resolved.LocalProfile.DataDir) {
		if err != nil {
			if e, ok := errors.AsType[*LocalDaemonUnreachableError](err); ok {
				e.Profile = resolved.Name
				e.ProfileAutostart = selection.Profile.Config.AutostartEnabled()
				e.ManagedExternally = !e.ProfileAutostart
			}
			if errors.Is(err, ErrLocalDaemonUnreachable) {
				unreachable = err
				continue
			}
			return resolved, false, err
		}
		resolved = resolved.WithRunning(runningDaemonForLive(candidate))
		resolved.UnixSocket = candidate.UnixSocket
		resolved.runtime = &candidate.Record
		if verify != nil {
			if err := verify(ctx, resolved); err != nil {
				return resolved, false, err
			}
		}
		return resolved, true, nil
	}
	return resolved, false, unreachable
}

type profileIdentityTimeout struct{ profile string }

func (e *profileIdentityTimeout) Error() string {
	return e.Summary()
}

func (e *profileIdentityTimeout) Unwrap() error { return ErrLocalDaemonUnreachable }

func (e *profileIdentityTimeout) Summary() string {
	return "local profile identity check timed out"
}

func (e *profileIdentityTimeout) RecoveryAdvice() string {
	return "To inspect the selected profile, " + profileCommandAdvice(e.profile, "diagnose")
}

func verifyLocalProfileInstance(ctx context.Context, resolved ResolvedDaemon) error {
	timeout, _ := ParseHTTPTimeout(os.Getenv(HTTPTimeoutEnvVar), DefaultHTTPTimeout)
	hc, err := NewHTTPClientForResolved(ctx, resolved, Opts{Timeout: timeout})
	if err != nil {
		return err
	}
	apiClient, err := generated.NewDefaultClient(resolved.BaseURL, runtime.WithHTTPClient(probeRequestDoer{hc}))
	if err != nil {
		return err
	}
	resp, err := apiClient.InstanceWithResponse(ctx)
	if resp == nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return &profileIdentityTimeout{profile: resolved.Name}
		}
		return fmt.Errorf("local profile instance is unavailable: %w", ErrLocalDaemonUnreachable)
	}
	if resp.StatusCode != 200 {
		if resp.StatusCode == 401 || resp.StatusCode == 403 {
			return fmt.Errorf("local profile instance authentication failed (HTTP %d); configure its client credential", resp.StatusCode)
		}
		return fmt.Errorf("local profile instance identity unavailable (HTTP %d)", resp.StatusCode)
	}
	if err != nil || resp.JSON200 == nil {
		return fmt.Errorf("local profile returned an unreadable instance identity")
	}
	if _, err := ulid.ParseStrict(resp.JSON200.InstanceUID); err != nil {
		return fmt.Errorf("local profile returned an unreadable instance identity")
	}
	if resp.JSON200.InstanceUID != resolved.LocalProfile.InstanceUID {
		return &LocalProfileIdentityError{Expected: resolved.LocalProfile.InstanceUID, Observed: resp.JSON200.InstanceUID}
	}
	return nil
}

func ensureLocalProfile(ctx context.Context, selection DaemonSelection) (ResolvedDaemon, error) {
	profile := *selection.Profile
	if !profile.Config.AutostartEnabled() {
		return waitForSupervisedProfile(ctx, selection.Resolved, profile)
	}
	inspector, err := installedStorageInspector()
	if err != nil {
		return selection.Resolved, fmt.Errorf("%w: %w", ErrProfileStorageUnavailable, err)
	}
	identity, err := inspectLocalProfileStorage(ctx, inspector, profile)
	if err != nil {
		return selection.Resolved, err
	}
	// A process is never stopped or started against unsupported storage. This
	// check precedes version replacement, including a newer live daemon.
	if identity.SchemaVersion != inspector.CurrentSchemaVersion() {
		return selection.Resolved, ErrProfileSchemaMismatch
	}
	resolved := selection.Resolved
	if err := safefileio.ValidatePrivateDir(resolved.LocalProfile.DataDir); err != nil && !errors.Is(err, os.ErrNotExist) {
		return resolved, err
	}
	found, release, err := discoverForStart(ctx, resolved.LocalProfile.DataDir)
	if err != nil {
		return resolved, err
	}
	defer release()
	if found.Outcome != daemonScanNone {
		resolved = resolved.WithRunning(runningDaemonForLive(found.Daemon))
		resolved.UnixSocket = found.Daemon.UnixSocket
		if err := verifyLocalProfileInstance(ctx, resolved); err != nil {
			return resolved, err
		}
		if found.Outcome == daemonScanCompatible {
			return resolved, nil
		}
		if mode := found.Daemon.Record.Metadata[daemonruntime.RuntimeSocketActivationKey]; mode != "" {
			return resolved, config.SocketActivationControlError(mode)
		}
		if err := config.RequireUnmanagedDaemonHome(ctx, profile.Home); err != nil {
			return resolved, err
		}
		if err := refuseDaemonDowngrade(found.Daemon.Info); err != nil {
			return resolved, err
		}
		if canRestartLocalDaemon(found.Daemon.Record) {
			ns, err := daemonruntime.NewNamespaceForHome(profile.Home, profile.StorageID)
			if err != nil {
				return resolved, err
			}
			running, err := restartLocalDaemon(ctx, ns, found.Daemon.Record)
			if err != nil {
				return resolved, err
			}
			resolved = resolved.WithRunning(running)
			return resolved, verifyLocalProfileInstance(ctx, resolved)
		}
		if err := stopRunningDaemonsForEnsure(ctx, resolved.LocalProfile.DataDir, profile.StorageID); err != nil {
			return resolved, err
		}
	}
	if err := config.RequireUnmanagedDaemonHome(ctx, profile.Home); err != nil {
		return resolved, err
	}
	env, err := config.LocalProfileEnvironment(profile, true)
	if err != nil {
		return resolved, err
	}
	ownerLocks := daemonruntime.StoreOwnerLockPaths(resolved.LocalProfile.DataDir, profile.DSN)
	running, err := autoStartWithEnvironment(ctx, resolved.LocalProfile.DataDir, ownerLocks, env)
	if err != nil {
		return resolved, err
	}
	resolved = resolved.WithRunning(running)
	if err := verifyLocalProfileInstance(ctx, resolved); err != nil {
		return resolved, err
	}
	return resolved, nil
}

// DiscoverLocalProfileSelection probes the selected runtime and its pinned
// instance identity without opening storage or re-reading workspace routing.
func DiscoverLocalProfileSelection(ctx context.Context, selection DaemonSelection) (ResolvedDaemon, bool, error) {
	if selection.Profile == nil || selection.Resolved.LocalProfile == nil {
		return selection.Resolved, false, errors.New("selection is not a registered local profile")
	}
	return liveDiscovery{scan: liveDaemons, verify: verifyLocalProfileInstance}.profile(ctx, selection)
}

// DiscoverLocalSelection finds the running daemon of a local selection that
// pins no profile, as DiscoverSelected does.
func DiscoverLocalSelection(ctx context.Context, selection DaemonSelection) (ResolvedDaemon, bool, error) {
	return liveDiscovery{scan: liveDaemons}.local(ctx, selection)
}

// EnsureLocalProfileSelection starts only the home pinned by this snapshot.
func EnsureLocalProfileSelection(ctx context.Context, selection DaemonSelection) (ResolvedDaemon, error) {
	if selection.Profile == nil || selection.Resolved.LocalProfile == nil {
		return selection.Resolved, errors.New("selection is not a registered local profile")
	}
	resolved, err := ensureLocalProfile(ctx, selection)
	if e, ok := errors.AsType[*LocalDaemonUnreachableError](err); ok {
		e.Profile = resolved.Name
		e.ProfileAutostart = selection.Profile.Config.AutostartEnabled()
		e.ManagedExternally = !e.ProfileAutostart
	}
	return resolved, err
}

// EnsureSameLocalProfile refreshes the original profile snapshot without reading
// a changed workspace or catalog. Incomplete snapshots fail closed.
func EnsureSameLocalProfile(ctx context.Context, resolved ResolvedDaemon) (ResolvedDaemon, error) {
	if resolved.profileConfig == nil || resolved.LocalProfile == nil {
		return resolved, errors.New("local profile snapshot is unavailable")
	}
	return EnsureLocalProfileSelection(ctx, DaemonSelection{Resolved: resolved, Profile: resolved.profileConfig})
}

func waitForSupervisedProfile(ctx context.Context, resolved ResolvedDaemon, profile config.LocalProfileConfig) (ResolvedDaemon, error) {
	dir := resolved.LocalProfile.DataDir
	scan := func(ctx context.Context) (ensureDiscovery, error) {
		if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
			return ensureDiscovery{}, nil
		} else if err != nil {
			return ensureDiscovery{}, err
		}
		if err := safefileio.ValidatePrivateDir(dir); err != nil {
			return ensureDiscovery{}, &LocalProfileDirError{Err: err}
		}
		found, err := discoverForEnsure(ctx, dir)
		if err != nil || found.Outcome == daemonScanNone {
			return found, err
		}
		resolved = resolved.WithRunning(runningDaemonForLive(found.Daemon))
		resolved.UnixSocket = found.Daemon.UnixSocket
		if err := verifyLocalProfileInstance(ctx, resolved); err != nil {
			return ensureDiscovery{}, err
		}
		return found, nil
	}
	_, err := waitForSupervisedDaemon(ctx, filepath.Join(profile.Home, "config.toml"), dsnBackendLabel(profile.DSN), profileCutoverLocked(profile), scan)
	return resolved, err
}

func profileCutoverLocked(profile config.LocalProfileConfig) func(context.Context) bool {
	return func(ctx context.Context) bool {
		if config.IsPostgresDSN(profile.DSN) {
			if profile.Config.Storage.Postgres.IsValidateMode() {
				return false
			}
			return profilePostgresMigrationLocked(ctx, profile)
		}
		return SQLiteCutoverLockedForDSN(profile.DSN)
	}
}
