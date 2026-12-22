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
	parsed, workspaceBound, err := parseCommandRef(start, rawRef)
	if err != nil {
		return "", refError(err)
	}
	httpClient := prepared.Client
	if httpClient == nil {
		httpClient, err = cli.HTTPClientFor(cmd.Context(), prepared.BaseURL)
		if err != nil {
			return "", err
		}
	}
	resolutionBaseURL := strings.TrimRight(prepared.BaseURL, "/")
	a := daemonAPI{ctx: cmd.Context(), client: httpClient, baseURL: prepared.BaseURL}
	var gatewayHeaders map[string]string
	directWorkspace := workspaceBound
	if !prepared.ConfiguredRemote {
		resolutionBaseURL += "/api/v1/ui/proxy"
		name := prepared.DaemonName
		if workspaceBound {
			name, directWorkspace, err = uiWorkspaceDaemon(a, name)
			if err != nil {
				return "", err
			}
		}
		if name != "" {
			gatewayHeaders = map[string]string{"X-Kata-Web-Daemon": name}
		}
	}
	// The gateway accepts only names. Resolve local workspace aliases directly.
	projectHeaders := gatewayHeaders
	if directWorkspace {
		parsed.ProjectName = ""
		projectHeaders = nil
	} else {
		a.baseURL = resolutionBaseURL
	}
	saved := flags.Project
	flags.Project = parsed.ProjectName
	projectID, _, err := resolveProjectIDAndNameWithDaemonHeaders(a, start, projectHeaders)
	flags.Project = saved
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

func uiWorkspaceDaemon(a daemonAPI, name string) (string, bool, error) {
	req, err := http.NewRequestWithContext(a.ctx, http.MethodGet, strings.TrimRight(a.baseURL, "/")+"/api/v1/ui/daemons", nil)
	if err != nil {
		return "", false, err
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return "", false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", false, fmt.Errorf("list web daemons: %s", resp.Status)
	}
	var roster struct {
		Daemons []struct {
			ID      string `json:"id"`
			Default bool   `json:"default"`
			Local   bool   `json:"local"`
		} `json:"daemons"`
	}
	if err := json.UnmarshalRead(resp.Body, &roster); err != nil {
		return "", false, err
	}
	for _, d := range roster.Daemons {
		if d.ID != "" && (d.ID == name || (name == "" && d.Default)) {
			return d.ID, d.Local, nil
		}
	}
	return "", false, errors.New("selected web daemon is unavailable")
}
