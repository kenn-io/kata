package commands

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/uid"
	"go.kenn.io/kata/internal/web"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

var (
	prepareWebUIForCommand   = client.PrepareWebUI
	openWebUIForCommand      = client.OpenWebUI
	openWebBrowserForCommand = func(ctx context.Context, launch client.WebUILaunch) error {
		return platformOpenTarget(ctx, launch.PublicURL)
	}
	validateWebUIAssetsForCommand = web.ValidateEmbeddedRelease
)

func newUICmd() *cobra.Command {
	return &cobra.Command{
		Use:   "ui [issue-ref]",
		Short: "open the Kata web UI",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if ctx == nil {
				ctx = context.Background()
			}
			assetsErr := validateWebUIAssetsForCommand()
			prepared, err := prepareWebUIForCommand(ctx, client.PrepareWebUIOptions{
				WorkspaceStart:   cli.WorkspaceStartForRemote(),
				DaemonName:       cli.Flags.Daemon,
				RequireWebAssets: assetsErr == nil,
			})
			if err != nil {
				if cli.Flags.Daemon != "" || errors.Is(err, client.ErrRemoteUnavailable) ||
					errors.Is(err, client.ErrNamedDaemonNotFound) {
					return cli.DaemonTargetError(err)
				}
				return err
			}
			if !prepared.ConfiguredRemote {
				if assetsErr != nil {
					return fmt.Errorf("kata ui is unavailable in this module-source build; install a release binary or build from a clone with `make install`: %w", assetsErr)
				}
			}
			returnPath := "/kata"
			if len(args) == 1 {
				returnPath, err = resolveUIIssuePath(cmd, prepared, args[0])
				if err != nil {
					return err
				}
			}
			return openWebUIForCommand(ctx, prepared, returnPath, func(ctx context.Context, launch client.WebUILaunch) error {
				var outputErr error
				switch cli.CurrentOutputMode() {
				case cli.OutputJSON:
					outputErr = cli.EmitJSON(cmd.OutOrStdout(), map[string]string{"url": launch.PublicURL})
				case cli.OutputAgent:
					outputErr = cli.WriteAgentOKLine(cmd.OutOrStdout(), "ui", cli.AgentRowField("url", launch.PublicURL))
				default:
					_, outputErr = fmt.Fprintf(cmd.OutOrStdout(), "Opening %s\n", launch.PublicURL)
				}
				if outputErr != nil {
					return outputErr
				}
				if err := openWebBrowserForCommand(ctx, launch); err != nil {
					if ctx.Err() != nil {
						return ctx.Err()
					}
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Could not open a browser: %v. Open the URL above.\n", err)
				}
				return nil
			})
		},
	}
}

func resolveUIIssuePath(cmd *cobra.Command, prepared client.PreparedWebUI, rawRef string) (string, error) {
	start, err := cli.ResolveStartPath(cli.Flags.Workspace)
	if err != nil {
		return "", err
	}
	parsed, workspaceBound, err := cli.ParseCommandRef(start, rawRef)
	if err != nil {
		return "", cli.RefError(err)
	}
	httpClient := prepared.Client
	if httpClient == nil {
		httpClient, err = cli.HTTPClientFor(cmd.Context(), prepared.BaseURL)
		if err != nil {
			return "", err
		}
	}
	resolutionBaseURL := strings.TrimRight(prepared.BaseURL, "/")
	var gatewayHeaders map[string]string
	if !prepared.ConfiguredRemote {
		resolutionBaseURL += "/api/v1/ui/proxy"
		if prepared.DaemonName != "" {
			gatewayHeaders = map[string]string{"X-Kata-Web-Daemon": prepared.DaemonName}
		}
	}
	a := cli.DaemonAPI{Ctx: cmd.Context(), Client: httpClient, BaseURL: resolutionBaseURL}
	projectID, err := resolveUIProject(a, start, parsed.ProjectName, workspaceBound, prepared.ConfiguredRemote, gatewayHeaders)
	if parsed.ProjectName == "" {
		err = cli.UnnamedRefError(err)
	}
	if err != nil {
		return "", err
	}
	apiClient, err := kataclient.NewWithHTTPClient(resolutionBaseURL, httpClient)
	if err != nil {
		return "", err
	}
	wire, callErr := apiClient.ResolveUIIssueReferenceWithResponse(cmd.Context(), &generated.ResolveUIIssueReferenceRequestOptions{
		Query: &generated.ResolveUIIssueReferenceQuery{ProjectID: &projectID, Ref: parsed.RefForAPI},
	}, func(_ context.Context, request *http.Request) error {
		for key, value := range gatewayHeaders {
			request.Header.Set(key, value)
		}
		return nil
	})
	if wire == nil {
		return "", cli.ExternalCLITransportError(wire, callErr)
	}
	if err := cli.ExternalCLIResponseError(wire.StatusCode, wire.Body, callErr); err != nil {
		return "", err
	}
	body := wire.Body
	var response struct {
		Issue struct {
			UID        string `json:"uid"`
			ProjectUID string `json:"project_uid"`
		} `json:"issue"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return "", errors.New("daemon returned an invalid issue response")
	}
	if !uid.Valid(response.Issue.UID) {
		return "", errors.New("daemon returned an invalid issue UID")
	}
	if !uid.Valid(response.Issue.ProjectUID) {
		return "", errors.New("daemon returned an invalid project UID")
	}
	return fmt.Sprintf("/kata?scope=%s&issue=%s", response.Issue.ProjectUID, response.Issue.UID), nil
}

func resolveUIProject(a cli.DaemonAPI, start, name string, workspaceBound, direct bool, headers map[string]string) (int64, error) {
	body := map[string]any{"name": name}
	if workspaceBound {
		full, _, err := cli.BuildResolveRequest(a.Ctx, start)
		if err != nil {
			return 0, err
		}
		alias := full["alias"]
		if name == "" && alias == nil {
			return 0, cli.RefError(cli.ErrNoWorkspaceProject)
		}
		if direct {
			body = full
		} else if alias != nil {
			id, _, err := cli.PostProjectResolve(a, map[string]any{"alias": alias}, headers)
			if !retryUIProjectByName(err) {
				return id, err
			}
			if name == "" {
				return 0, cli.RefError(cli.ErrNoWorkspaceProject)
			}
		}
	}
	id, _, err := cli.PostProjectResolve(a, body, headers)
	return id, err
}

func retryUIProjectByName(err error) bool {
	ce, ok := errors.AsType[*cli.Error](err)
	// Older daemons require a name for scoped tokens. The gateway masks upstream 403s.
	return ok && (ce.Code == "project_not_initialized" ||
		ce.HTTPStatus == http.StatusForbidden && ce.Code == "scoped_operation_forbidden" ||
		ce.HTTPStatus == http.StatusBadGateway && ce.Code == "daemon_auth_required")
}
