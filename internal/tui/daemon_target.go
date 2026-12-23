package tui

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"

	"go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/config"
)

type daemonTarget struct {
	Name             string
	Local            bool
	Home             string
	URL              string
	Token            string // Configured inline selector, distinct from the cached resolved token.
	TokenFile        string
	TokenEnv         string
	Implicit         bool
	resolved         client.ResolvedDaemon
	workspaceStart   string
	skipInitialScope bool
}

type daemonConnection struct {
	api      *Client
	sseHC    *http.Client
	endpoint string
	target   daemonTarget
	catalog  []daemonTarget
	init     bootInit
}

type clientOptsKind int

const (
	clientOptsNormal clientOptsKind = iota
	clientOptsSSE
)

var (
	readDaemonConfigForTUI         = config.ReadDaemonCatalogAndAuthPolicy
	ensureResolvedForTUI           = client.EnsureResolvedInWorkspaceForTUI
	ensureLocalRunningTargetForTUI = client.EnsureLocalRunningTarget
	ensureResolvedNamedForTUI      = client.EnsureResolvedNamed
	ensureDefaultLocalForTUI       = client.EnsureResolvedDefaultLocal
	normalizeRemoteURLForTUI       = func(v string, allowInsecure bool) (string, error) {
		return client.NormalizeRemoteURL(v, allowInsecure)
	}
	newHTTPClientForTUI = func(
		ctx context.Context,
		_ string,
		target daemonTarget,
		kind clientOptsKind,
	) (*http.Client, error) {
		opts := optsForKind(kind)
		opts.WorkspaceStart = target.workspaceStart
		return client.NewHTTPClientForResolved(ctx, target.resolved, opts)
	}
	bootResolveScopeForTUI         = bootResolveScope
	bootResolveScopePathFreeForTUI = bootResolveScopePathFree
	connectDaemonTargetForTUI      = connectDaemonTarget
)

func daemonTargetsFromConfig(daemons []config.CatalogDaemonConfig) []daemonTarget {
	out := make([]daemonTarget, 0, len(daemons))
	for _, d := range daemons {
		out = append(out, daemonTarget{
			Name:      d.Name,
			Local:     d.Local,
			Home:      d.Home,
			URL:       d.URL,
			Token:     d.Token,
			TokenFile: d.TokenFile,
			TokenEnv:  d.TokenEnv,
			resolved: client.ResolvedDaemon{
				Token: d.Token, AllowInsecure: d.AllowInsecure,
			},
		})
	}
	return out
}

// withDefaultLocalTarget keeps the default local daemon in the picker when the
// TUI starts on it implicitly and no catalog entry leads back to it. The added
// target is Implicit and Local: it has no catalog entry to resolve by name.
func withDefaultLocalTarget(targets []daemonTarget, cfg *config.DaemonConfig) []daemonTarget {
	if cfg.ActiveDaemon != "" || len(targets) == 0 ||
		slices.ContainsFunc(targets, func(t daemonTarget) bool { return t.Local && t.Home == "" }) {
		return targets
	}
	name := config.LocalFallbackDaemon(cfg.Daemons).Name
	return append(targets, daemonTarget{Name: name, Local: true, Implicit: true})
}

func activeDaemonTarget(targets []daemonTarget, active string) (daemonTarget, bool) {
	if active == "" {
		return daemonTarget{}, false
	}
	for _, target := range targets {
		if target.Name == active {
			return target, true
		}
	}
	return daemonTarget{}, false
}

func bootDaemonConnection(ctx context.Context, opts Options) (daemonConnection, error) {
	workspaceStart, skipInitialScope, err := initialScopeDirective(opts)
	if err != nil {
		return daemonConnection{}, err
	}
	cfg, err := readDaemonConfigForTUI()
	if err != nil {
		return daemonConnection{}, err
	}
	catalog := daemonTargetsWithLaunchSelectors(
		withDefaultLocalTarget(daemonTargetsFromConfig(cfg.Daemons), cfg), opts,
	)
	targetName := ""
	if strings.TrimSpace(opts.DaemonName) != "" {
		targetName = strings.TrimSpace(opts.DaemonName)
	}
	// The added local row is picker-only; --daemon names configured entries.
	target, ok := activeDaemonTarget(catalog[:len(cfg.Daemons)], targetName)
	if !ok {
		if targetName != "" {
			return daemonConnection{}, fmt.Errorf("daemon %q is not in daemon catalog", targetName)
		}
		conn, err := connectImplicitDaemonTarget(ctx, workspaceStart, skipInitialScope)
		if err != nil {
			return daemonConnection{}, err
		}
		conn.catalog = catalog
		// Name a local connection after its row; remotes keep matching by URL.
		if i := slices.IndexFunc(catalog, func(t daemonTarget) bool {
			return conn.target.Local && daemonTargetsMatch(t, conn.target)
		}); i >= 0 {
			conn.target.Name = catalog[i].Name
		}
		return conn, nil
	}
	target.workspaceStart = workspaceStart
	target.skipInitialScope = skipInitialScope
	conn, err := connectDaemonTargetForTUI(ctx, target)
	if err != nil {
		return daemonConnection{}, err
	}
	conn.catalog = catalog
	return conn, nil
}

func daemonTargetsWithLaunchSelectors(
	targets []daemonTarget, opts Options,
) []daemonTarget {
	out := make([]daemonTarget, 0, len(targets))
	for _, target := range targets {
		out = append(out, daemonTargetWithLaunchSelectors(target, opts))
	}
	return out
}

func daemonTargetWithLaunchSelectors(target daemonTarget, opts Options) daemonTarget {
	target.workspaceStart = strings.TrimSpace(opts.Workspace)
	target.skipInitialScope = strings.TrimSpace(opts.ProjectName) != ""
	return target
}

func connectImplicitDaemonTarget(
	ctx context.Context, workspaceStart string, skipInitialScope bool,
) (daemonConnection, error) {
	resolved, err := ensureResolvedForTUI(ctx, workspaceStart)
	if err != nil {
		return daemonConnection{}, err
	}
	target := implicitDaemonTarget(resolved.BaseURL)
	target.resolved = resolved
	if resolved.ConfiguredRemote() {
		target.Local = false
		target.URL = resolvedDaemonTargetURL(resolved)
	}
	if resolved.Name != "" {
		target.Name = resolved.Name
		target.Implicit = false
	}
	if resolved.LocalProfile != nil {
		target.Home = resolved.LocalProfile.Home
	}
	if resolved.LocalProfile != nil || resolved.Source == client.DaemonSourceLocalRuntime {
		target.Local, target.URL = true, ""
	}
	target.workspaceStart, target.skipInitialScope = workspaceStart, skipInitialScope
	return connectResolvedDaemonTarget(ctx, target, resolved.BaseURL)
}

func initialScopeDirective(opts Options) (string, bool, error) {
	qualified, err := initialIssueRefIsQualified(opts.InitialIssueRef)
	if err != nil {
		return "", false, err
	}
	skipInitialScope := qualified || strings.TrimSpace(opts.ProjectName) != ""
	return strings.TrimSpace(opts.Workspace), skipInitialScope, nil
}

func connectDaemonTarget(ctx context.Context, target daemonTarget) (daemonConnection, error) {
	resolved, err := resolveDaemonTarget(ctx, target)
	if err != nil {
		return daemonConnection{}, err
	}
	target.resolved = resolved
	if target.Local {
		target.URL = ""
	} else {
		target.URL = resolvedDaemonTargetURL(resolved)
	}
	return connectResolvedDaemonTarget(ctx, target, resolved.BaseURL)
}

// resolveDaemonTarget reaches a picker entry. The added local entry is not in
// the catalog, so it resolves to the current home's default daemon.
func resolveDaemonTarget(ctx context.Context, target daemonTarget) (client.ResolvedDaemon, error) {
	if target.Local && target.Implicit {
		return ensureDefaultLocalForTUI(ctx)
	}
	return ensureResolvedNamedForTUI(ctx, target.Name)
}

func connectResolvedDaemonTarget(ctx context.Context, target daemonTarget, endpoint string) (daemonConnection, error) {
	hc, err := newHTTPClientForTUI(ctx, endpoint, target, clientOptsNormal)
	if err != nil {
		return daemonConnection{}, err
	}
	sseHC, err := newHTTPClientForTUI(ctx, endpoint, target, clientOptsSSE)
	if err != nil {
		return daemonConnection{}, err
	}
	c := NewClient(endpoint, hc)
	if key := client.TelemetryTargetKey(target.resolved); key != "" {
		c.telemetryTarget = key
	}
	if target.resolved.ConfiguredRemote() {
		// A configured socket shares UnixBase with local discovery, but never
		// authorizes recovery against the current home's daemon.
		c.setLocalHTTPClientRefresh(nil)
	} else if target.resolved.LocalProfile != nil {
		transports := shareLocalProfileTransports(target, hc, sseHC)
		c.setLocalHTTPClientRefresh(transports.refreshAPI)
	} else if endpoint == client.UnixBase {
		c.setLocalHTTPClientRefresh(localHTTPClientRefreshForTarget(endpoint, target))
	}
	// Scope resolution can read project counts. Replay edits from before
	// that read, including when switching to another daemon.
	eventID := c.currentEventID(ctx)
	var bi bootInit
	if !target.skipInitialScope {
		startPath := target.workspaceStart
		if startPath == "" {
			startPath, _ = os.Getwd()
		}
		resolveScope := bootResolveScopeForTUI
		if daemonTargetUsesRemoteFilesystem(target, endpoint) {
			resolveScope = bootResolveScopePathFreeForTUI
		}
		bi, err = resolveScope(ctx, c, startPath)
		if err != nil {
			return daemonConnection{}, err
		}
	}
	bi.eventID = eventID
	return daemonConnection{
		api:      c,
		sseHC:    sseHC,
		endpoint: endpoint,
		target:   target,
		init:     bi,
	}, nil
}

func daemonTargetUsesRemoteFilesystem(target daemonTarget, endpoint string) bool {
	if target.resolved.ConfiguredRemote() {
		return true
	}
	if target.Local || endpoint == client.UnixBase {
		return false
	}
	if !target.Implicit {
		return true
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return true
	}
	ip := net.ParseIP(u.Hostname())
	return ip == nil || !ip.IsLoopback()
}

func localHTTPClientRefreshForTarget(
	endpoint string, target daemonTarget,
) func(context.Context) (*http.Client, error) {
	return func(ctx context.Context) (*http.Client, error) {
		refreshedTarget := target
		if target.resolved.LocalProfile != nil {
			resolved, err := client.EnsureSameLocalProfile(ctx, target.resolved)
			if err != nil {
				return nil, err
			}
			refreshedTarget.resolved = resolved
		} else if !target.resolved.ConfiguredRemote() && (target.Local || endpoint == client.UnixBase) {
			running, err := ensureLocalRunningTargetForTUI(ctx)
			if err != nil {
				return nil, err
			}
			refreshedTarget.resolved = target.resolved.WithRunning(running)
		}
		return newHTTPClientForTUI(ctx, refreshedTarget.resolved.BaseURL, refreshedTarget, clientOptsNormal)
	}
}

// resolvedDaemonTargetURL is display/switch identity, not an HTTP request base.
// All Unix transports share the latter, so it cannot identify a socket.
func resolvedDaemonTargetURL(resolved client.ResolvedDaemon) string {
	if resolved.UnixSocket != "" {
		return "unix://" + resolved.UnixSocket
	}
	return resolved.BaseURL
}

func implicitDaemonTarget(endpoint string) daemonTarget {
	if endpoint == client.UnixBase {
		return daemonTarget{Local: true, Implicit: true}
	}
	return daemonTarget{URL: endpoint, Implicit: true}
}

func daemonTargetDisplay(target daemonTarget) string {
	if target.Name != "" {
		return target.Name
	}
	if target.Local {
		return "local"
	}
	u, err := url.Parse(target.URL)
	if err == nil && u.Host != "" {
		return u.Host
	}
	if target.URL != "" {
		return target.URL
	}
	return "local"
}

func optsForKind(kind clientOptsKind) client.Opts {
	if kind == clientOptsSSE {
		return client.Opts{ResponseHeaderTimeout: client.SSEHandshakeTimeout}
	}
	return client.Opts{Timeout: defaultHTTPTimeout}
}
