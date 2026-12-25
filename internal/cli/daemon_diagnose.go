package cli

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.kenn.io/kit/safefileio"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemonruntime"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/storeopen"
	"go.kenn.io/kata/internal/httpurl"
	"go.kenn.io/kata/internal/storageinspect"
	"go.kenn.io/kata/internal/version"
	kataapi "go.kenn.io/kata/pkg/client"
)

// DaemonDiagnosis contains operational identity, never authentication secrets.
type DaemonDiagnosis struct {
	StatusReason        string `json:"-"`
	Postgres            bool   `json:"-"`
	State               string `json:"state"`
	Message             string `json:"message,omitempty"`
	ProjectState        string `json:"project_state,omitempty"`
	Source              string `json:"source"`
	SourcePath          string `json:"source_path,omitempty"`
	Kind                string `json:"kind"`
	Profile             string `json:"profile,omitempty"`
	Home                string `json:"home,omitempty"`
	StorageID           string `json:"storage_id,omitempty"`
	ExpectedInstanceUID string `json:"expected_instance_uid,omitempty"`
	ObservedInstanceUID string `json:"observed_instance_uid,omitempty"`
	SchemaVersion       int    `json:"schema_version,omitzero"`
	BinaryVersion       string `json:"binary_version"`
	RuntimeVersion      string `json:"runtime_version,omitempty"`
	PID                 int    `json:"pid,omitzero"`
	Endpoint            string `json:"endpoint,omitempty"`
	Project             string `json:"project,omitempty"`
	ProjectUID          string `json:"project_uid,omitempty"`
	ExpectedProjectUID  string `json:"expected_project_uid,omitempty"`
	FederationRole      string `json:"federation_role,omitempty"`
	HubOrigin           string `json:"hub_origin,omitempty"`
	Writable            *bool  `json:"writable,omitempty"`
	ActorPolicy         string `json:"actor_policy,omitempty"`
	// RootSigning is present when the live daemon cannot sign for a root project.
	RootSigning *api.RootSigningHealth `json:"root_signing,omitempty"`
	NextAction  string                 `json:"next_action"`
}

// DiagnoseDaemon retains selection errors alongside their diagnostic report.
func DiagnoseDaemon(ctx context.Context, expectedProject string) (DaemonDiagnosis, client.DaemonSelection, error) {
	selection, err := client.InspectSelection(ctx, WorkspaceStartForRemote(), Flags.Daemon)
	if err != nil {
		return selectionErrorDiagnosis(ctx, err), selection, err
	}
	result, selection, err := DiagnoseDaemonSelection(ctx, expectedProject, selection)
	if err != nil {
		result.State = "selection_error"
		result.Message = err.Error()
		result = WithDiagnosisAction(ctx, result)
	}
	return result, selection, err
}

func selectionErrorDiagnosis(ctx context.Context, err error) DaemonDiagnosis {
	return WithDiagnosisAction(ctx, DaemonDiagnosis{
		State: "selection_error", Source: "unknown", Kind: "unresolved",
		BinaryVersion: version.Version, Message: err.Error(),
	})
}

// SelectedDaemonDiagnosis describes a daemon selection before anything
// contacts it.
func SelectedDaemonDiagnosis(selection client.DaemonSelection, expectedProject string) DaemonDiagnosis {
	result := DaemonDiagnosis{
		State: "local_stopped", Source: selection.Resolved.Source.String(),
		SourcePath: selection.Resolved.SourcePath, Kind: "local",
		BinaryVersion: version.Version, ExpectedProjectUID: expectedProject,
	}
	if Flags.Daemon != "" {
		result.Source = "daemon_flag"
	}
	if profile := selection.Profile; profile != nil {
		result.State = "stopped_local_profile"
		result.Kind = "local_profile"
		result.Profile = profile.Name
		result.Home = profile.Home
		result.StorageID = profile.StorageID
		result.ExpectedInstanceUID = profile.InstanceUID
	} else if selection.Resolved.ConfiguredRemote() {
		result.Kind = "remote"
		result.Endpoint = SafeResolvedDaemonEndpoint(selection.Resolved)
	}
	return result
}

func currentHomeSQLiteAbsent(dsn string) bool {
	backend, err := storeopen.BackendForDSN(dsn)
	if err != nil || backend == storeopen.BackendPostgres {
		return false
	}
	path := strings.TrimPrefix(dsn, "sqlite://")
	_, err = os.Stat(path)
	return errors.Is(err, os.ErrNotExist)
}

func currentHomeStorageIsAbsent(dsn string, openErr error) bool {
	if errors.Is(openErr, os.ErrNotExist) {
		return true
	}
	return currentHomeSQLiteAbsent(dsn)
}

// currentHomeStorageInitializing reports whether another kata daemon holds the
// SQLite store owner lock while creating and bootstrapping the database.
func currentHomeStorageInitializing(dsn string, ownerLocks []string) bool {
	backend, err := storeopen.BackendForDSN(dsn)
	if err != nil || backend == storeopen.BackendPostgres {
		return false
	}
	return daemonruntime.StoreOwnerLocked(ownerLocks)
}

const (
	sqliteStorageLockMessage         = "another kata process holds the SQLite storage lock, usually a daemon upgrading the database"
	postgresDiagnoseLockProbeTimeout = 2 * time.Second
)

func storageMigrationLockMessage(ctx context.Context, dsn string, profile *config.LocalProfileConfig) (string, bool) {
	if dsn == "" {
		return "", false
	}
	backend, err := storeopen.BackendForDSN(dsn)
	if err != nil || backend != storeopen.BackendPostgres {
		return "", false
	}
	var locked bool
	if profile != nil {
		locked, err = storageinspect.Inspector{}.ProfilePostgresMigrationLocked(ctx, *profile)
	} else {
		locked, err = storeopen.PostgresMigrationLockHeld(ctx, dsn)
	}
	if err == nil && locked {
		return "another kata process holds the PostgreSQL migration lock, usually a daemon upgrading the database", true
	}
	return "", false
}

// DiagnoseDaemonSelection checks the storage and the daemon behind a selection
// without starting it.
func DiagnoseDaemonSelection(
	ctx context.Context, expectedProject string, selection client.DaemonSelection,
) (DaemonDiagnosis, client.DaemonSelection, error) {
	caller := ctx
	budget := httpurl.TimeoutFor(selection.Resolved.BaseURL, EnvHTTPTimeout(DefaultHTTPTimeout))
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	var err error
	result := SelectedDaemonDiagnosis(selection, expectedProject)
	var dsn string
	if selection.Profile != nil {
		dsn = selection.Profile.DSN
	} else if selection.Resolved.BaseURL == "" {
		dsn, err = config.KataDSN(ctx)
		if err != nil {
			return result, selection, err
		}
	}
	backend, _ := storeopen.BackendForDSN(dsn)
	result.Postgres = backend == storeopen.BackendPostgres
	postgresLockCanAnnotate := func(state string) bool {
		switch state {
		case "ready", "wrong_database", "wrong_project", "missing_project":
			return false
		case "version_mismatch":
			if selection.Profile != nil {
				return !selection.Profile.Config.Storage.Postgres.IsValidateMode()
			}
			pg, pgErr := config.KataPostgresStorageConfig(ctx)
			return pgErr != nil || !pg.IsValidateMode()
		default:
			return true
		}
	}
	report := func() DaemonDiagnosis {
		if dsn != "" && result.State != "ready" {
			if client.SQLiteCutoverLockedForDSN(dsn) {
				result.State = "storage_busy"
				result.Message = sqliteStorageLockMessage
			} else if postgresLockCanAnnotate(result.State) {
				probeCtx := ctx
				if !errors.Is(caller.Err(), context.Canceled) {
					// Metadata reads can block on PostgreSQL ACCESS EXCLUSIVE import
					// locks until ctx expires; probe the advisory lock with a fresh
					// context capped at min(budget, 2s) so active imports still report
					// storage_busy without holding diagnosis past a short budget.
					var probeCancel context.CancelFunc
					probeCtx, probeCancel = context.WithTimeout(context.WithoutCancel(caller), min(budget, postgresDiagnoseLockProbeTimeout))
					defer probeCancel()
				}
				if msg, locked := storageMigrationLockMessage(probeCtx, dsn, selection.Profile); locked {
					result.State = "storage_busy"
					result.Message = msg
				}
			}
		}
		return WithDiagnosisAction(caller, result)
	}
	sqliteBusy := func() (DaemonDiagnosis, client.DaemonSelection, error) {
		result.State = "storage_busy"
		result.Message = sqliteStorageLockMessage
		return WithDiagnosisAction(ctx, result), selection, nil
	}
	var workspace string
	result.Project = strings.TrimSpace(Flags.Project)
	if result.Project == "" {
		start, err := ResolveStartPath(Flags.Workspace)
		if err != nil {
			return result, selection, err
		}
		workspace = start
		result.Project = WorkspaceProjectName(start)
	}
	var store db.Storage
	if selection.Profile != nil {
		profile := *selection.Profile
		if client.SQLiteCutoverLockedForDSN(dsn) {
			return sqliteBusy()
		}
		identity, err := client.InspectLocalProfileStorage(ctx, profile)
		result.ObservedInstanceUID = identity.InstanceUID
		result.SchemaVersion = identity.SchemaVersion
		if err != nil {
			result.State = "missing_profile_storage"
			result.Message = err.Error()
			if errors.Is(err, client.ErrProfileIdentityMismatch) {
				result.State = "wrong_database"
			}
			return report(), selection, nil
		}
		if result.SchemaVersion != db.CurrentSchemaVersion() {
			result.State = "version_mismatch"
			if live, _, err := ProbeDaemonSelection(ctx, result, selection); err == nil {
				switch live.State {
				case "wrong_database":
					result = live
				case "ready":
					result.PID, result.RuntimeVersion, result.Endpoint = live.PID, live.RuntimeVersion, live.Endpoint
				}
			}
			return report(), selection, nil
		}
		store, err = storageinspect.OpenProfileReadOnly(ctx, profile)
		if err != nil {
			result.State = "missing_profile_storage"
			result.Message = err.Error()
			return report(), selection, nil
		}
		result.State = "stopped_local_profile"
	} else if selection.Resolved.BaseURL == "" {
		result.Home, _ = config.KataHome()
		ns, err := daemonruntime.NewNamespace()
		if err != nil {
			return result, selection, err
		}
		result.StorageID = ns.DBHash
		if client.SQLiteCutoverLockedForDSN(dsn) {
			return sqliteBusy()
		}
		// Snapshot absence before opening read-only so a starting daemon that
		// creates the file mid-probe is not reported as unreadable_storage.
		absentBeforeOpen := currentHomeSQLiteAbsent(dsn)
		ownerLocks := daemonruntime.StoreOwnerLockPaths(ns.DataDir, dsn)
		store, err = storeopen.OpenReadOnly(ctx, dsn)
		if err != nil || store == nil {
			if err != nil && !absentBeforeOpen && !currentHomeStorageIsAbsent(dsn, err) &&
				!currentHomeStorageInitializing(dsn, ownerLocks) {
				if ctx.Err() == nil {
					if result.Postgres {
						if version, peekErr := storeopen.PeekSchemaVersion(ctx, dsn); peekErr == nil && version > 0 && version != db.CurrentSchemaVersion() {
							result.SchemaVersion = version
							result.State = "version_mismatch"
							return report(), selection, nil
						}
					}
				}
				result.State = "unreadable_storage"
				result.Message = err.Error()
				return report(), selection, nil
			}
			store = nil
		} else if err = store.RefreshInstanceUID(ctx); err != nil {
			_ = store.Close()
			if currentHomeStorageInitializing(dsn, ownerLocks) {
				store = nil
			} else {
				result.State = "unreadable_storage"
				result.Message = err.Error()
				return report(), selection, nil
			}
		} else {
			result.ObservedInstanceUID = store.InstanceUID()
			result.SchemaVersion, err = store.SchemaVersion(ctx)
			if err != nil {
				_ = store.Close()
				if currentHomeStorageInitializing(dsn, ownerLocks) {
					store = nil
				} else {
					result.State = "unreadable_storage"
					result.Message = err.Error()
					return report(), selection, nil
				}
			}
		}
	}
	if store == nil && expectedProject != "" {
		result.State = "project_unverifiable"
		return report(), selection, nil
	}
	if store != nil {
		defer func() { _ = store.Close() }()
		if result.SchemaVersion != db.CurrentSchemaVersion() {
			result.State = "version_mismatch"
			return report(), selection, nil
		}
		if !inspectDiagnosisProject(ctx, store, workspace, &result) {
			return report(), selection, nil
		}
	}
	result, selection, err = ProbeDaemonSelection(ctx, result, selection)
	if err == nil && result.State != "ready" {
		result = report()
	}
	if result.State == "ready" {
		result.Writable, result.ActorPolicy = liveDaemonCapabilities(ctx, selection.Resolved)
		result.RootSigning = liveRootSigningHealth(ctx, selection.Resolved)
	}
	if err == nil && result.State == "ready" && selection.Profile != nil &&
		result.RuntimeVersion != version.Version {
		result.State = "version_mismatch"
	}
	return WithDiagnosisAction(caller, result), selection, err
}

// Look up the binding without attaching a first-seen alias or repairing .kata.toml.
func diagnosisProject(ctx context.Context, store db.Storage, workspace, name string) (db.Project, error) {
	if workspace != "" {
		disc, err := config.DiscoverPaths(workspace)
		if err != nil {
			return db.Project{}, err
		}
		if info, err := config.ComputeAliasIdentity(ctx, disc); err == nil {
			alias, err := store.AliasByIdentity(ctx, info.Identity)
			if err == nil {
				return store.ProjectByID(ctx, alias.ProjectID)
			}
			if !errors.Is(err, db.ErrNotFound) {
				return db.Project{}, err
			}
		}
	}
	return store.ProjectByName(ctx, name)
}

func inspectDiagnosisProject(ctx context.Context, store db.Storage, workspace string, result *DaemonDiagnosis) bool {
	project, err := diagnosisProject(ctx, store, workspace, result.Project)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			if result.Project != "" {
				result.ProjectState = "missing_project"
			}
			if result.ExpectedProjectUID == "" {
				return true
			}
			result.State = "missing_project"
		} else {
			result.State = "unreadable_storage"
			result.Message = err.Error()
		}
		return false
	}
	result.Project = project.Name
	result.ProjectUID = project.UID
	if result.ExpectedProjectUID != "" && project.UID != result.ExpectedProjectUID {
		result.State = "wrong_project"
		return false
	}
	binding, err := store.FederationBindingByProject(ctx, project.ID)
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		result.State = "unreadable_storage"
		result.Message = err.Error()
		return false
	}
	result.FederationRole = string(binding.Role)
	result.HubOrigin = safeDaemonOrigin(binding.HubURL)
	return true
}

// ProbeDaemonSelection contacts the selected daemon and adds what it reports.
func ProbeDaemonSelection(
	ctx context.Context, result DaemonDiagnosis, selection client.DaemonSelection,
) (DaemonDiagnosis, client.DaemonSelection, error) {
	var err error
	var resolved client.ResolvedDaemon
	var found bool
	if selection.Profile != nil {
		resolved, found, err = client.DiscoverLocalProfileSelection(ctx, selection)
	} else if result.Kind == "remote" {
		resolved = selection.Resolved
		found = true
	} else {
		ns, namespaceErr := daemonruntime.NewNamespace()
		if namespaceErr != nil {
			return result, selection, namespaceErr
		}
		if _, err = os.Stat(ns.DataDir); errors.Is(err, os.ErrNotExist) {
			return WithDiagnosisAction(ctx, result), selection, nil
		} else if err != nil {
			return result, selection, err
		}
		if err := safefileio.ValidatePrivateDir(ns.DataDir); err != nil {
			result.State = "local_unreachable"
			result.Message = err.Error()
			return WithDiagnosisAction(ctx, result), selection, nil
		}
		resolved, found, err = client.DiscoverResolved(ctx, ns.DataDir)
		if found && selection.Resolved.Name != "" {
			resolved = selection.Resolved.WithDiscovered(resolved)
		}
	}
	if err != nil {
		result.Message = err.Error()
		result = diagnosisUnreachable(result, err)
		if errors.Is(err, client.ErrProfileIdentityMismatch) {
			result.State = "wrong_database"
			if mismatch, ok := errors.AsType[*client.LocalProfileIdentityError](err); ok {
				result.ObservedInstanceUID = mismatch.Observed
			}
		} else {
			result.State = "local_unreachable"
		}
		if result.Kind == "remote" {
			result.State = unavailableRemoteState(result.Endpoint)
		}
		return WithDiagnosisAction(ctx, result), selection, nil
	}
	if !found {
		return WithDiagnosisAction(ctx, result), selection, nil
	}
	result.Endpoint = resolved.Address
	if resolved.ConfiguredRemote() {
		result.Endpoint = SafeResolvedDaemonEndpoint(resolved)
	}
	probeTarget := resolved
	if result.Kind == "remote" {
		probeTarget.Token = ""
	}
	hc, err := client.NewHTTPClientForResolved(ctx, probeTarget, client.Opts{Timeout: EnvHTTPTimeout(DefaultHTTPTimeout)})
	if err != nil {
		return result, selection, err
	}
	apiClient, err := kataapi.NewWithHTTPClient(resolved.BaseURL, hc)
	if err != nil {
		return result, selection, err
	}
	ping, err := apiClient.Ping(ctx)
	if err != nil || ping == nil || !ping.Ok || ping.Service != "kata" {
		result = diagnosisUnreachable(result, resolved.Unreachable(ctx, err))
		result.State = "local_unreachable"
		if result.Kind == "remote" {
			result.State = unavailableRemoteState(result.Endpoint)
		}
		return WithDiagnosisAction(ctx, result), selection, nil
	}
	selection.Resolved = resolved
	result.RuntimeVersion = ping.Version
	if ping.Pid != nil {
		result.PID = int(*ping.Pid)
	}
	result.State = "ready"
	return WithDiagnosisAction(ctx, result), selection, nil
}

// Capabilities describe the selected live principal, not the presence of a
// credential. Unavailable/older instance responses leave authority unknown.
func liveDaemonCapabilities(ctx context.Context, resolved client.ResolvedDaemon) (*bool, string) {
	hc, err := client.NewHTTPClientForResolved(ctx, resolved, client.Opts{Timeout: EnvHTTPTimeout(DefaultHTTPTimeout)})
	if err != nil {
		return nil, ""
	}
	apiClient, err := kataapi.NewWithHTTPClient(resolved.BaseURL, hc)
	if err != nil {
		return nil, ""
	}
	resp, err := apiClient.InstanceWithResponse(ctx)
	if err != nil || resp == nil || resp.JSON200 == nil {
		return nil, ""
	}
	var instance struct {
		Capabilities struct {
			Writable    *bool  `json:"writable"`
			ActorPolicy string `json:"actor_policy"`
		} `json:"web_ui_capabilities"`
	}
	if json.Unmarshal(resp.Body, &instance) != nil {
		return nil, ""
	}
	return instance.Capabilities.Writable, instance.Capabilities.ActorPolicy
}

// liveRootSigningHealth reads the owner diagnostics block from health. Other
// principals and older daemons omit it, leaving the condition unreported.
func liveRootSigningHealth(ctx context.Context, resolved client.ResolvedDaemon) *api.RootSigningHealth {
	hc, err := client.NewHTTPClientForResolved(ctx, resolved, client.Opts{Timeout: EnvHTTPTimeout(DefaultHTTPTimeout)})
	if err != nil {
		return nil
	}
	apiClient, err := kataapi.NewWithHTTPClient(resolved.BaseURL, hc)
	if err != nil {
		return nil
	}
	resp, err := apiClient.HealthWithResponse(ctx)
	if err != nil || resp == nil || resp.JSON200 == nil {
		return nil
	}
	var health struct {
		RootSigning *api.RootSigningHealth `json:"root_signing"`
	}
	if json.Unmarshal(resp.Body, &health) != nil {
		return nil
	}
	return health.RootSigning
}

func unavailableRemoteState(endpoint string) string {
	parsed, err := url.Parse(endpoint)
	if err == nil {
		host := parsed.Hostname()
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() || strings.EqualFold(host, "localhost") {
			return "unknown_loopback_endpoint"
		}
	}
	return "unavailable_remote"
}

// SafeResolvedDaemonEndpoint retains socket identity without exposing HTTP URL
// credentials, paths, or queries in diagnostic output.
func SafeResolvedDaemonEndpoint(resolved client.ResolvedDaemon) string {
	if resolved.UnixSocket != "" {
		return "unix://" + resolved.UnixSocket
	}
	return safeDaemonOrigin(resolved.BaseURL)
}

func safeDaemonOrigin(value string) string {
	parsed, err := url.Parse(value)
	if err != nil || parsed.Host == "" {
		return ""
	}
	return parsed.Scheme + "://" + parsed.Host
}

func diagnosisUnreachable(result DaemonDiagnosis, err error) DaemonDiagnosis {
	if e, ok := errors.AsType[*client.LocalDaemonUnreachableError](err); ok {
		result.Message, result.NextAction, result.PID, result.Endpoint = e.Summary(), e.RecoveryAdvice(), e.PID, e.Address
		result.StatusReason = e.Reason()
	}
	return result
}

// StoppedHomeAdvice returns socket activation instructions for home, defaulting to KATA_HOME.
func StoppedHomeAdvice(ctx context.Context, home, fallback string) string {
	if home == "" {
		home, _ = config.KataHome()
	}
	if home != "" {
		if mode, _ := config.ReadSocketActivationForHome(ctx, home); mode == "systemd" {
			return client.StoppedSocketAdvice
		}
	}
	return fallback
}

// ProfileEnvAdvice names the inherited variables to clear before administering a profile's home.
const ProfileEnvAdvice = "unset every KATA_* variable except KATA_HOME and the credential variables the profile's config.toml and credentials.toml use"

const postgresUpgradeAdvice = "stop every other daemon and import using this database; in PostgreSQL validate mode, run kata storage postgres migrate (if the daemon uses a separate runtime role, set KATA_DSN to the schema-owner URL for this command only)"

// sqliteKeyAdvice covers upgrades that rename the runtime folder, such as when
// the database path goes through a link. Kata never moves the keys itself.
func sqliteKeyAdvice(result DaemonDiagnosis) string {
	runtimeDir := filepath.Join(result.Home, "runtime")
	return "; before that, if the old daemon kept mcp-events.key or federation-root.key in another folder under " + runtimeDir +
		", copy them to " + filepath.Join(runtimeDir, result.StorageID) + ", creating it if needed and keeping it and the keys readable only by you"
}

// WithDiagnosisAction adds the next step for the diagnosed state.
func WithDiagnosisAction(ctx context.Context, result DaemonDiagnosis) DaemonDiagnosis {
	switch result.State {
	case "ready":
		result.NextAction = "selected daemon is ready"
	case "unhealthy":
		result.NextAction = "inspect the selected daemon's health report and logs"
	case "stopped_local_profile":
		result.NextAction = StoppedHomeAdvice(ctx, result.Home, "run kata daemon recover to check and reach this existing profile; if autostart is disabled, start it through its service manager")
	case "local_stopped":
		result.NextAction = StoppedHomeAdvice(ctx, "", "start the current home with kata daemon start")
	case "unknown_loopback_endpoint":
		result.NextAction = "start the configured server or tunnel; retain the workspace URL"
	case "unavailable_remote":
		result.NextAction = "restore the configured server connection; retain the selected target"
	case "missing_profile_storage":
		result.NextAction = "restore access to this profile's existing storage; recovery never initializes it"
	case "storage_busy":
		result.NextAction = "wait for the storage migration or import to finish, then rerun kata daemon diagnose"
	case "unreadable_storage":
		result.NextAction = "restore access to the current home's existing storage metadata before starting its daemon"
	case "wrong_database":
		result.NextAction = "check the profile home and pinned instance_uid; do not substitute another database"
	case "missing_project":
		result.NextAction = "check the bound project in this database; recovery never creates it"
	case "wrong_project":
		result.NextAction = "check the bound project UID; a same-named project cannot satisfy recovery"
	case "project_unverifiable":
		result.NextAction = "project UID assertion requires readable local storage; restore it or select its pinned local profile"
	case "version_mismatch":
		profile := result.Kind == "local_profile"
		if (profile || result.Kind == "local") && result.SchemaVersion > 0 && result.SchemaVersion < db.CurrentSchemaVersion() {
			if profile {
				result.NextAction = "this profile's database has an older schema; to upgrade it, set KATA_HOME to " + result.Home + " and " + ProfileEnvAdvice + ", then "
			} else {
				result.NextAction = "your database still has the schema of an older kata version; to upgrade it, "
			}
			if mode, _ := config.ReadSocketActivationForHome(ctx, result.Home); mode == "systemd" {
				result.NextAction += "stop the systemd socket and service units that run this home's daemon"
				if result.Postgres {
					result.NextAction += ", " + postgresUpgradeAdvice + "; then set the service unit to run this kata binary, reload systemd (systemctl daemon-reload, with --user for user units), start both units again, and restart the other daemons with this binary"
					break
				}
				result.NextAction += ", set the service unit to run this kata binary, reload systemd (systemctl daemon-reload, with --user for user units), and start both units again" + sqliteKeyAdvice(result)
				break
			}
			if !profile && !result.Postgres {
				result.NextAction += "run kata daemon restart with this binary" + sqliteKeyAdvice(result) + "; if a service manager runs this daemon, use it to restart the daemon instead; if the restart fails because another kata daemon owns this store, the old daemon is still running where kata daemon stop can't find it, so end its process yourself, then run kata daemon restart again"
				break
			}
			result.NextAction += "run kata daemon stop"
			if result.Postgres {
				result.NextAction += ", " + postgresUpgradeAdvice + "; then run kata daemon start with this binary, and restart the other daemons with it too"
			} else {
				result.NextAction += " and kata daemon start with this binary" + sqliteKeyAdvice(result)
			}
			result.NextAction += "; if a service manager runs this daemon, use it to stop and start the daemon instead"
			break
		}
		result.NextAction = "use a binary compatible with the storage schema"
		if profile {
			result.NextAction += "; recover may replace a compatible profile process"
		}
	case "selection_error":
		result.NextAction = "repair the selected routing configuration; current-home processes are listed separately"
	default:
		if result.State != "local_unreachable" || (result.NextAction == "" && (result.Message == "" || result.PID == 0)) {
			result.NextAction = "inspect the selected process and its credentials; do not switch databases"
		}
	}
	return result
}

// DiagnosisError returns the diagnosis as a command error.
func DiagnosisError(result DaemonDiagnosis) error {
	data, _ := json.Marshal(result)
	message, hint := result.State+": "+result.NextAction, ""
	if result.State == "local_unreachable" && result.Message != "" {
		message, hint = result.Message, result.NextAction
	}
	return &Error{Message: message, Hint: hint, Code: result.State, Kind: KindDaemonUnavail, ExitCode: ExitDaemonUnavail, Data: data}
}
