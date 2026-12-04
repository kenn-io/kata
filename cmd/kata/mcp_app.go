package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"go.uber.org/fx"

	"go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/lifecycle"
	mcpserver "go.kenn.io/kata/internal/mcp"
	"go.kenn.io/kata/internal/storageadmin"
	"go.kenn.io/kata/internal/version"
	kataclient "go.kenn.io/kata/pkg/client"
)

// `kata mcp serve` is an fx application. Each component below is a
// constructor that takes what it uses, and each one that owns a resource
// registers its release next to the acquisition, so fx releases a component
// before what it was built from.
//
// Building the components does everything that can fail, in the order the
// command has always reported failures: host-local storage, the daemon and
// its API version, the project scope, the agent-use reporter, the MCP
// servers, and for HTTP the listener and the discovery record. A failure
// releases what was built before it. Nothing starts serving and no keepalive
// reaches the daemon until all of it has succeeded: the start hooks then send
// the first keepalive and begin serving.
//
// The server stops when the command's context ends or when the transport
// ends on its own (stdin closed, listener lost). Shutdown runs under one
// deadline, mcpShutdownTimeout. It first ends the serving lifetime, so
// in-flight requests see cancellation, then waits for them, then releases
// the rest in reverse order. A request still running when the deadline passes
// keeps everything it might use open.

// mcpShutdownTimeout bounds the whole shutdown, including the wait for
// in-flight HTTP requests.
const mcpShutdownTimeout = 10 * time.Second

// mcpLaunch is what the command line decided before any component is built.
type mcpLaunch struct {
	runtimeDirectory string
	allProjects      bool
	projects         []string
	storageRoot      string
	storageTargets   []string
	enableTokenAdmin bool
	httpAddress      string
	httpToken        string
	teammate         string
	stdin            io.Reader
	stdout           io.Writer
	stderr           io.Writer
}

func (l mcpLaunch) servesHTTP() bool { return strings.TrimSpace(l.httpAddress) != "" }

// mcpLifetime is the context the server's requests and background work run
// under. Serving cancels it when shutdown begins.
type mcpLifetime struct {
	ctx    context.Context
	cancel context.CancelFunc
}

func runMCPServe(ctx context.Context, launch mcpLaunch) error {
	lifetime, cancel := context.WithCancel(ctx)
	defer cancel()
	serve := fx.Invoke(serveMCPStdio)
	if launch.servesHTTP() {
		serve = mcpHTTPComponents
	}
	// No fx event logger: stdout carries only protocol messages, and the
	// command reports every failure itself.
	app, err := lifecycle.New(ctx, nil,
		fx.StopTimeout(mcpShutdownTimeout),
		fx.Supply(launch, &mcpLifetime{ctx: lifetime, cancel: cancel}),
		mcpComponents,
		serve,
	)
	if err != nil {
		return err
	}
	return app.Run(ctx)
}

var mcpComponents = fx.Options(
	fx.Provide(
		provideMCPStorage,
		provideMCPDaemon,
		provideMCPAPIClients,
		provideMCPScope,
		provideMCPAgentUse,
		provideMCPServers,
	),
	fx.Invoke(keepMCPDaemonAwake),
)

// mcpStorage is the host-local storage administrator, nil without
// --storage-root.
type mcpStorage struct {
	admin *storageadmin.Admin
}

func provideMCPStorage(launch mcpLaunch, life *mcpLifetime, lc fx.Lifecycle) (mcpStorage, error) {
	if strings.TrimSpace(launch.storageRoot) == "" {
		return mcpStorage{}, nil
	}
	if err := requireHostLocalExport(life.ctx); err != nil {
		return mcpStorage{}, fmt.Errorf("enable MCP storage: %w", err)
	}
	targets, err := parseMCPStorageTargets(launch.storageTargets)
	if err != nil {
		return mcpStorage{}, err
	}
	sourceDSN, err := config.KataDSN(life.ctx)
	if err != nil {
		return mcpStorage{}, err
	}
	admin, err := storageadmin.New(storageadmin.Config{Root: launch.storageRoot, SourceDSN: sourceDSN, Targets: targets})
	if err != nil {
		return mcpStorage{}, fmt.Errorf("configure MCP storage: %w", err)
	}
	closeOnStop(lc, admin.Close)
	return mcpStorage{admin: admin}, nil
}

// mcpDaemon is the daemon the server forwards to, checked for a compatible
// API.
type mcpDaemon struct {
	resolved client.ResolvedDaemon
	// http keeps the CLI request timeout so a stalled daemon cannot consume
	// every MCP tool-call slot.
	http   *http.Client
	health daemonAPIHealth
}

// bind returns ctx carrying the resolved daemon, as dialDaemon does for
// every CLI command.
func (d mcpDaemon) bind(ctx context.Context) context.Context {
	return context.WithValue(ctx, resolvedDaemonContextKey{}, d.resolved)
}

// The storage parameter orders the steps: a storage selector the daemon
// cannot honor is rejected before any daemon is resolved or started.
func provideMCPDaemon(launch mcpLaunch, life *mcpLifetime, _ mcpStorage) (mcpDaemon, error) {
	resolved, err := resolveMCPRuntime(life.ctx, launch.runtimeDirectory)
	if err != nil {
		return mcpDaemon{}, err
	}
	d := mcpDaemon{resolved: resolved}
	ctx := d.bind(life.ctx)
	if d.http, err = httpClientForResolved(ctx, resolved); err != nil {
		return mcpDaemon{}, err
	}
	requiredAPI := apiVersionMCPServer
	if !launch.allProjects {
		requiredAPI = apiVersionMCPProjectScope
	}
	if d.health, err = requireDaemonAPIVersionHealth(
		ctx, d.http, resolved.BaseURL, requiredAPI, "kata mcp serve",
	); err != nil {
		return mcpDaemon{}, err
	}
	return d, nil
}

// keepMCPDaemonAwake renews an idle-stopping daemon for as long as the server
// runs.
func keepMCPDaemonAwake(lc fx.Lifecycle, life *mcpLifetime, d mcpDaemon) {
	stop := context.CancelFunc(func() {})
	lc.Append(fx.Hook{
		OnStart: func(context.Context) error {
			stop = startMCPIdleKeepalive(d.bind(life.ctx), d.http, d.resolved.BaseURL, d.health)
			return nil
		},
		OnStop: func(context.Context) error {
			stop()
			return nil
		},
	})
}

type mcpAPIClients struct {
	api         *kataclient.Client
	longRunning *kataclient.Client
}

func provideMCPAPIClients(life *mcpLifetime, d mcpDaemon) (mcpAPIClients, error) {
	api, longRunning, err := newMCPAPIClients(d.bind(life.ctx), d.resolved, d.http)
	if err != nil {
		return mcpAPIClients{}, err
	}
	return mcpAPIClients{api: api, longRunning: longRunning}, nil
}

// mcpScope is the set of projects the server exposes. projectID and
// projectName are set only for a single bound project.
type mcpScope struct {
	scope       *mcpserver.Scope
	projectID   int64
	projectName string
}

func provideMCPScope(launch mcpLaunch, life *mcpLifetime, d mcpDaemon, clients mcpAPIClients) (mcpScope, error) {
	ctx := d.bind(life.ctx)
	var result mcpScope
	var err error
	switch {
	case launch.allProjects:
		result.scope = mcpserver.NewAllScope()
	case len(launch.projects) > 0:
		result.scope, err = mcpserver.ResolveAllowlistScope(ctx, clients.api, launch.projects)
	default:
		start, startErr := resolveStartPath(flags.Workspace)
		if startErr != nil {
			return mcpScope{}, startErr
		}
		result.projectID, result.projectName, err = resolveProjectIDAndNameWithClient(
			daemonAPI{ctx: ctx, client: d.http, baseURL: d.resolved.BaseURL}, start)
		if err != nil && strings.TrimSpace(flags.Workspace) == "" && strings.TrimSpace(flags.Project) == "" {
			err = fmt.Errorf("%w (run inside a kata workspace, or pass --project, --workspace, --projects, or --all)", err)
		}
		if err == nil {
			result.scope, err = mcpserver.ResolveBoundScope(ctx, clients.api,
				mcpserver.ProjectIdentity{ID: result.projectID, Name: result.projectName})
		}
	}
	if err != nil {
		return mcpScope{}, fmt.Errorf("resolve MCP project scope: %w", err)
	}
	return result, nil
}

// mcpAgentUse observes tool calls for daily agent-activity telemetry. observe
// is nil when telemetry is off.
type mcpAgentUse struct {
	observe func()
}

// The scope parameter orders the steps: the reporter starts only for a
// server whose scope resolved.
func provideMCPAgentUse(life *mcpLifetime, d mcpDaemon, clients mcpAPIClients, _ mcpScope, lc fx.Lifecycle) mcpAgentUse {
	observe, stop := startMCPAgentUseReporter(d.bind(life.ctx), clients.api, d.resolved, false)
	lc.Append(fx.StopHook(stop))
	return mcpAgentUse{observe: observe}
}

// mcpServers are the MCP servers behind the transport. Events forwards to the
// daemon, which owns every subscription, and is served only on stdio and the
// 2026-07-28 HTTP path: legacy, the server for legacy HTTP sessions, never
// registers or advertises it. legacy is nil on stdio.
type mcpServers struct {
	current *sdkmcp.Server
	legacy  *sdkmcp.Server
}

func provideMCPServers(
	launch mcpLaunch, life *mcpLifetime, d mcpDaemon, clients mcpAPIClients,
	scope mcpScope, agentUse mcpAgentUse, storage mcpStorage,
) (mcpServers, error) {
	actor, _ := resolveActor(d.bind(life.ctx), flags.As, nil)
	admission := mcpserver.NewToolAdmission()
	newServer := func(events bool) (*sdkmcp.Server, error) {
		return mcpserver.New(mcpserver.Options{
			Events:            events,
			Admission:         admission,
			Client:            clients.api,
			ObserveToolCall:   agentUse.observe,
			LongRunningClient: clients.longRunning,
			Scope:             scope.scope,
			ProjectID:         scope.projectID,
			ProjectName:       scope.projectName,
			Actor:             actor,
			Teammate:          launch.teammate,
			Version:           version.Version,
			StorageAdmin:      storage.admin,
			EnableTokenAdmin:  launch.enableTokenAdmin,
		})
	}
	current, err := newServer(true)
	if err != nil {
		return mcpServers{}, err
	}
	if !launch.servesHTTP() {
		return mcpServers{current: current}, nil
	}
	legacy, err := newServer(false)
	if err != nil {
		return mcpServers{}, err
	}
	return mcpServers{current: current, legacy: legacy}, nil
}

// serveMCPStdio serves the current server on stdin and stdout. When the
// client closes the stream the server stops the application; when the
// application stops first, the stop hook ends the session and waits for it.
func serveMCPStdio(
	lc fx.Lifecycle, shutdown fx.Shutdowner, launch mcpLaunch, life *mcpLifetime, d mcpDaemon, servers mcpServers,
) {
	transport := mcpserver.NewStdioTransport(asReadCloser(launch.stdin), launch.stdout)
	workers := lifecycle.NewWorkers()
	var runErr error
	lc.Append(fx.Hook{
		OnStart: func(context.Context) error {
			workers.Go("MCP stdio session", func() {
				runErr = mcpStdioResult(life.ctx, servers.current.Run(d.bind(life.ctx), transport))
				_ = shutdown.Shutdown()
			})
			return nil
		},
		OnStop: func(ctx context.Context) error {
			life.cancel()
			if err := workers.Wait(ctx); err != nil {
				return err
			}
			return runErr
		},
	})
}

// mcpStdioResult reports how a stdio session ended. The client closing the
// stream is a clean exit, and so is a session canceled because shutdown
// began.
func mcpStdioResult(lifetime context.Context, err error) error {
	if err == nil || errors.Is(err, io.EOF) || errors.Is(err, sdkmcp.ErrConnectionClosed) {
		return nil
	}
	if errors.Is(err, context.Canceled) && lifetime.Err() != nil {
		return nil
	}
	return err
}
