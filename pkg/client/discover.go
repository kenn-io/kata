package client

import (
	"context"
	"errors"
	"fmt"
	"strings"

	internalclient "go.kenn.io/kata/internal/client"
)

// ErrDaemonUnavailable reports that Discover found no configured remote and no
// reachable local daemon, or could not start a stopped one with StartWith.
var ErrDaemonUnavailable = errors.New("no reachable kata daemon")

// ErrDaemonNotInCatalog reports that DiscoverOptions.Daemon names no
// [[daemon]] entry in <KATA_HOME>/config.toml.
var ErrDaemonNotInCatalog = internalclient.ErrNamedDaemonNotFound

// DiscoverOptions controls how Discover selects a daemon.
type DiscoverOptions struct {
	// Workspace is the directory where the upward .kata.local.toml lookup
	// starts. Empty uses the process working directory.
	Workspace string
	// Daemon names a daemon catalog entry, as the CLI's global --daemon flag
	// does. A non-blank name replaces every other selection source, so
	// Workspace is ignored. A blank name counts as no name. DaemonCatalog lists
	// the names.
	Daemon string
	// StartWith is the path of a kata executable. When it is set and the
	// selected local daemon has no runtime, Discover runs `kata daemon start`,
	// or `kata daemon recover` for a pinned local profile, then connects. Empty
	// never starts a daemon. Explicit HTTP(S) and Unix endpoints are never
	// started. When the selected home disables autostart, Discover waits for
	// its supervisor instead.
	StartWith string
}

// DiscoverySource names the kind of input that selected a daemon, using the
// source labels of `kata daemon locate`. See the daemon discovery reference for
// the selection order.
type DiscoverySource string

// DiscoverySource values.
const (
	// SourceDaemonFlag is an explicit DiscoverOptions.Daemon catalog name.
	SourceDaemonFlag DiscoverySource = internalclient.DiscoveryLabelDaemonFlag
	// SourceConfigured is KATA_SERVER, .kata.local.toml, or active_daemon
	// naming a remote or a pinned local profile.
	SourceConfigured DiscoverySource = internalclient.DiscoveryLabelConfigured
	// SourceLocalDefault is the default local daemon, including a legacy local
	// active_daemon entry.
	SourceLocalDefault DiscoverySource = internalclient.DiscoveryLabelLocalDefault
)

// DiscoveredDaemon describes the daemon Discover selected. It carries no
// credentials or endpoint details.
type DiscoveredDaemon struct {
	// Name is the catalog entry that selected the daemon. It is empty for
	// KATA_SERVER, a workspace [server].url, the default local daemon, and a
	// legacy local active_daemon entry.
	Name string
	// Source is the kind of input that selected the daemon, matching
	// `kata daemon locate`'s source for a non-blank name (a blank
	// DiscoverOptions.Daemon counts as no name).
	Source DiscoverySource
	// Remote reports a configured endpoint, matching `kata daemon locate`'s
	// kind=remote. This includes an explicit Unix socket: clients must not
	// assume it can read the caller's files or belongs to the current home.
	// A pinned local profile is not remote.
	Remote bool
}

// Discover returns a client for the daemon the kata CLI would use: KATA_SERVER,
// then .kata.local.toml [server].url or [server].daemon, then active_daemon,
// then the running default local daemon. The workspace [server].daemon source
// selects a pinned local profile. Discover also finds a local daemon from before
// links were followed, which kata commands don't. Credentials follow the same
// source: a configured remote uses its catalog or global token, the default
// local daemon uses KATA_AUTH_TOKEN or the current home's [auth].token, and a
// local profile uses its own auth configuration and any catalog client
// credential.
//
// DiscoverOptions.Daemon selects one catalog entry instead, as the CLI's
// global --daemon flag does. The entry uses its certificate roots and either
// a credential_provider or token > token_file > token_env. KATA_AUTH_TOKEN
// overrides remote credentials without changing certificate trust. Otherwise a
// failed selected file or an unset or empty token_env variable is an error.
// An unknown name returns an error matching ErrDaemonNotInCatalog.
//
// Like `kata daemon locate`, Discover never starts the selected daemon unless
// DiscoverOptions.StartWith is set. Use `kata daemon diagnose` and `kata
// daemon recover` to inspect and recover an eligible stopped local profile
// yourself. A selected local daemon without a reachable runtime returns an
// error matching ErrDaemonUnavailable; profile storage and identity validation
// failures keep their profile-specific errors. Configured remotes are not
// probed; the first request establishes reachability. Use Client.Discovered to
// check whether the selected daemon is remote.
func Discover(ctx context.Context, discover DiscoverOptions, opts ...Option) (*Client, error) {
	discover.Daemon = strings.TrimSpace(discover.Daemon)
	resolved, ok, err := internalclient.DiscoverSelected(ctx, internalclient.DiscoverRequest{
		WorkspaceStart: discover.Workspace,
		Name:           discover.Daemon,
		StartWith:      discover.StartWith,
		OlderDaemons:   true,
	})
	if errors.Is(err, internalclient.ErrLocalDaemonUnreachable) || errors.Is(err, internalclient.ErrDaemonStartFailed) || errors.Is(err, internalclient.ErrDaemonManagedExternally) {
		return nil, fmt.Errorf("%w: %w", ErrDaemonUnavailable, err)
	}
	if err != nil {
		return nil, fmt.Errorf("discover kata daemon: %w", err)
	}
	if !ok {
		return nil, ErrDaemonUnavailable
	}
	merged := collectOptions(opts...)
	httpClient, err := internalclient.NewHTTPClientForResolved(ctx, resolved, internalOpts(merged.transport))
	if err != nil {
		return nil, err
	}
	merged.httpClient = httpClient
	api, err := newGeneratedClient(resolved.BaseURL, merged)
	if err != nil {
		return nil, err
	}
	api.discovered = &DiscoveredDaemon{
		Name:   resolved.Name,
		Source: DiscoverySource(resolved.DiscoveryLabel()),
		Remote: resolved.ConfiguredRemote(),
	}
	return api, nil
}
