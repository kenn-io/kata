package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/telemetry"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

func newMCPCmd() *cobra.Command {
	command := &cobra.Command{
		Use:   "mcp",
		Short: "serve Kata tools through Model Context Protocol",
	}
	command.AddCommand(newMCPServeCmd(), newMCPStatusCmd())
	return command
}

func newMCPServeCmd() *cobra.Command {
	var runtimeDirectory string
	var allProjects bool
	var projects []string
	var storageRoot string
	var storageTargets []string
	var enableTokenAdmin bool
	var httpAddress string
	var httpTokenEnv string
	var httpTokenFile string
	var trustPrivateNetwork bool
	command := &cobra.Command{
		Use:   "serve",
		Short: "serve Kata tools over stdio or streamable HTTP",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			if strings.TrimSpace(storageRoot) == "" && len(storageTargets) > 0 {
				return errors.New("--storage-target requires --storage-root")
			}
			if allProjects && (len(projects) > 0 || strings.TrimSpace(flags.Workspace) != "" || strings.TrimSpace(flags.Project) != "") {
				return errors.New("--all cannot be combined with --projects, --project, or --workspace")
			}
			if len(projects) > 0 && strings.TrimSpace(flags.Workspace) != "" {
				return errors.New("--projects cannot be combined with --workspace")
			}
			if len(projects) > 0 && strings.TrimSpace(flags.Project) != "" {
				return errors.New("--projects cannot be combined with --project")
			}
			if enableTokenAdmin && !allProjects {
				return errors.New("--enable-token-admin requires --all")
			}
			httpToken, err := resolveMCPHTTPToken(httpAddress, httpTokenFile, httpTokenEnv, trustPrivateNetwork)
			if err != nil {
				return err
			}
			handle, err := resolveTeammate(command)
			if err != nil {
				return err
			}
			return runMCPServe(command.Context(), mcpLaunch{
				runtimeDirectory: runtimeDirectory,
				allProjects:      allProjects,
				projects:         projects,
				storageRoot:      storageRoot,
				storageTargets:   storageTargets,
				enableTokenAdmin: enableTokenAdmin,
				httpAddress:      httpAddress,
				httpToken:        httpToken,
				teammate:         handle,
				stdin:            command.InOrStdin(),
				stdout:           command.OutOrStdout(),
				stderr:           command.ErrOrStderr(),
			})
		},
	}
	command.Flags().StringVar(&runtimeDirectory, "runtime-dir", "", "use an existing daemon runtime directory without starting a daemon")
	command.Flags().BoolVar(&allProjects, "all", false, "serve every project visible to the selected daemon")
	command.Flags().StringSliceVar(&projects, "projects", nil, "serve only these project names")
	command.Flags().StringVar(&storageRoot, "storage-root", "", "enable host-local JSONL artifacts under this directory")
	command.Flags().StringArrayVar(&storageTargets, "storage-target", nil, "approved import target alias=path-or-DSN (repeatable)")
	command.Flags().BoolVar(&enableTokenAdmin, "enable-token-admin", false, "enable daemon token administration tools")
	command.Flags().StringVar(&httpAddress, "http", "", "serve streamable HTTP on host:port instead of stdio")
	command.Flags().StringVar(&httpTokenEnv, "http-token-env", "", "require an inbound bearer read from this environment variable")
	command.Flags().StringVar(&httpTokenFile, "http-token-file", "", "require an inbound bearer read from this owner-only secret file (wins over --http-token-env)")
	command.Flags().BoolVar(&trustPrivateNetwork, "trust-private-network", false, "trust plaintext MCP HTTP on a non-loopback private network")
	return command
}

func newMCPAPIClients(ctx context.Context, resolved client.ResolvedDaemon, httpClient *http.Client) (*kataclient.Client, *kataclient.Client, error) {
	apiClient, err := kataclient.NewWithHTTPClient(resolved.BaseURL, httpClient)
	if err != nil {
		return nil, nil, err
	}
	// Sync passes, bounded waits, and SSE streams use their own request contexts.
	longRunningHTTPClient, err := longRunningClientForResolved(ctx, resolved)
	if err != nil {
		return nil, nil, err
	}
	longRunningAPIClient, err := kataclient.NewWithHTTPClient(resolved.BaseURL, longRunningHTTPClient)
	return apiClient, longRunningAPIClient, err
}

// drainOnStop lets modern request cleanup finish queued observations within one second.
func startMCPAgentUseReporter(ctx context.Context, apiClient *kataclient.Client, target client.ResolvedDaemon, drainOnStop bool) (func(), context.CancelFunc) {
	if !telemetry.Eligible() {
		return nil, func() {}
	}
	reportCtx, cancel := context.WithCancel(ctx)
	queue := make(chan struct{}, 128)
	var queueMu sync.Mutex
	queueStopped := false
	marker := client.TelemetryDayMarkerPath(target, "agent-full-")
	var gate client.TelemetryGate
	done := make(chan struct{})
	go func() {
		defer close(done)
		fullDay := ""
		for {
			select {
			case <-reportCtx.Done():
				return
			case _, ok := <-queue:
				if !ok || reportCtx.Err() != nil {
					return
				}
				day := cliUseNow().UTC().Format(time.DateOnly)
				if fullDay == day {
					continue
				}
				callCtx, stop := context.WithTimeout(reportCtx, time.Second)
				stopped, err := gate.Report(callCtx, client.TelemetryTargetKey(target), marker, day, true, func(ctx context.Context) (*generated.CaptureTelemetryEventResponse, error) {
					return apiClient.CaptureTelemetryEvent(ctx, &generated.CaptureTelemetryEventRequestOptions{
						Body: &generated.CaptureTelemetryEventBody{Event: "agent_active"},
					})
				})
				stop()
				if err == nil && stopped {
					fullDay = day
				}
			}
		}
	}()
	observe := func() {
		queueMu.Lock()
		defer queueMu.Unlock()
		if queueStopped {
			return
		}
		select {
		case queue <- struct{}{}:
		default:
		}
	}
	return observe, func() {
		queueMu.Lock()
		if !queueStopped {
			queueStopped = true
			if drainOnStop {
				close(queue)
			} else {
				cancel()
			}
		}
		queueMu.Unlock()
		if drainOnStop {
			// One deadline bounds the entire queue, including an in-flight report.
			timer := time.AfterFunc(time.Second, cancel)
			defer timer.Stop()
		}
		<-done
		cancel()
	}
}

func startMCPIdleKeepalive(
	ctx context.Context,
	client *http.Client,
	baseURL string,
	health daemonAPIHealth,
) context.CancelFunc {
	if health.IdleShutdown == nil {
		return func() {}
	}
	timeout, err := time.ParseDuration(strings.TrimSpace(health.IdleShutdown.Timeout))
	if err != nil || timeout < config.MinAutostartIdleTimeout {
		return func() {}
	}
	return startMCPIdleKeepaliveLoop(ctx, client, baseURL, timeout/2)
}

func startMCPIdleKeepaliveLoop(
	ctx context.Context,
	client *http.Client,
	baseURL string,
	interval time.Duration,
) context.CancelFunc {
	if interval <= 0 {
		return func() {}
	}
	keepaliveCtx, cancel := context.WithCancel(ctx)
	sendMCPIdleKeepalive(keepaliveCtx, client, baseURL)
	go func() {
		timer := time.NewTimer(interval)
		defer timer.Stop()
		for {
			select {
			case <-keepaliveCtx.Done():
				return
			case <-timer.C:
				sendMCPIdleKeepalive(keepaliveCtx, client, baseURL)
				timer.Reset(interval)
			}
		}
	}()
	return cancel
}

func sendMCPIdleKeepalive(ctx context.Context, client *http.Client, baseURL string) {
	apiClient, err := kataclient.NewWithHTTPClient(baseURL, client)
	if err != nil {
		return
	}
	_, _ = apiClient.PingWithResponse(ctx, func(_ context.Context, request *http.Request) error {
		request.Header.Set(daemon.IdleKeepaliveHeader, "1")
		return nil
	})
}

func parseMCPStorageTargets(values []string) (map[string]string, error) {
	targets := make(map[string]string, len(values))
	for index, value := range values {
		parts := strings.SplitN(value, "=", 2)
		if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[1]) == "" {
			// Never echo the raw value: a malformed DSN can carry credentials.
			return nil, fmt.Errorf("invalid --storage-target at position %d; expected alias=path-or-DSN", index+1)
		}
		alias, target := strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
		if _, exists := targets[alias]; exists {
			return nil, fmt.Errorf("duplicate --storage-target alias %q", alias)
		}
		targets[alias] = target
	}
	return targets, nil
}

func asReadCloser(reader io.Reader) io.ReadCloser {
	if readCloser, ok := reader.(io.ReadCloser); ok {
		return readCloser
	}
	return io.NopCloser(reader)
}

// resolveMCPRuntime lets an embedding client pin the daemon it has already
// discovered, including a Unix socket behind a separate browser listener.
func resolveMCPRuntime(ctx context.Context, directory string) (client.ResolvedDaemon, error) {
	if directory == "" {
		return ensureDaemonResolved(ctx)
	}
	resolved, found, err := client.DiscoverResolved(ctx, directory)
	if err != nil {
		return client.ResolvedDaemon{}, err
	}
	if !found {
		return client.ResolvedDaemon{}, fmt.Errorf("no running daemon in runtime directory %q", directory)
	}
	return resolved, nil
}
