package main

import (
	"encoding/json/v2"
	"fmt"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/textsafe"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

func federationBridgeCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "bridge",
		Short: "relay selected projects through a configured hub",
		Long:  "Relay one local project through a hub from the daemon catalog. Not the same as the root bridge command, which binds issues to external roots.",
	}
	cmd.AddCommand(federationBridgeConnectCmd(), federationBridgeStatusCmd(), federationBridgeDisconnectCmd())
	return cmd
}

func federationBridgeConnectCmd() *cobra.Command {
	var catalog, hubProject, signingKeyID, signingKeyFile, signingKeyEnv string
	var preflight, serveDownstream, adoptExisting bool
	cmd := &cobra.Command{
		Use:   "connect",
		Short: "connect one project bidirectionally using the hub's saved account",
		Long: `Enroll the --project project with an existing project on a hub from the
daemon catalog (--hub-daemon, --hub-project; both required), using the hub
account saved in that daemon. --preflight shows the accounts and project
without enrolling. The bridge is a leaf unless --serve-downstream also relays
the project to this daemon's own spokes. A hub that requires request signing
needs --signing-key-id with --signing-key-env or --signing-key-file; the daemon
reads that source, and the hub operator registers the key for the bridge's
enrollment ID. Retrying after a lost response reuses the pending enrollment.

--adopt-existing publishes a standalone local project to a new hub project
with the same name, preserving its IDs and supported history. It uses the saved
ordinary hub account. --preflight previews visibility and counts without saving
anything. Source writes pause until the first relay synchronization drains.
Retry the identical command after interruptions or a pending result.`,
		Example: `  kata federation bridge connect --project example-project --hub-daemon hub --hub-project example-project --preflight --agent
  kata federation bridge connect --project example-project --hub-daemon hub --hub-project example-project --agent`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			projectName := strings.TrimSpace(flags.Project)
			if projectName == "" {
				return federationRebindSelectorError("bridge connect requires --project")
			}
			if err := config.ValidateProjectName(projectName); err != nil {
				return federationRebindSelectorError(err.Error())
			}
			actor, _ := resolveActor(cmd.Context(), flags.As, nil)
			a, err := dialDaemon(cmd.Context())
			if err != nil {
				return err
			}
			apiClient, err := kataclient.NewWithHTTPClient(a.baseURL, a.client)
			if err != nil {
				return err
			}
			response, callErr := apiClient.ConnectFederationBridgeWithResponse(a.ctx, &generated.ConnectFederationBridgeRequestOptions{Body: &generated.ConnectFederationBridgeBody{
				HubCatalog: catalog, HubProject: hubProject, ProjectName: projectName, Actor: &actor, Preflight: &preflight, ServeDownstream: &serveDownstream, AdoptExisting: &adoptExisting,
				SigningKeyID: optionalString(signingKeyID), SigningKeyFile: optionalString(signingKeyFile), SigningKeyEnv: optionalString(signingKeyEnv),
			}})
			if err := externalCLITransportError(response, callErr); err != nil {
				return err
			}
			if err := externalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
				return err
			}
			raw, emitted, err := emitPassthrough(cmd, response.Body)
			if err != nil || emitted {
				return err
			}
			var body api.FederationBridgeBody
			if err := json.Unmarshal(raw, &body); err != nil {
				return err
			}
			warning := ""
			if body.Status == "ready" && !adoptExisting && !body.HubLinksChecked {
				warning = "the hub did not check cross-project issue links; connect fails if the project has any"
			}
			if currentOutputMode() == outputAgent {
				if adoptExisting {
					fields := []agentField{agentRowField("project", body.ProjectName), agentRowField("status", body.Status), agentRowField("phase", body.Phase), agentRowField("operation_uid", body.OperationUID), agentRowField("source_paused", fmt.Sprint(body.SourcePaused)), agentRowField("visibility", body.Visibility), agentRowField("hub", body.HubCatalog), agentRowField("upstream_account", body.UpstreamAccount), agentRowField("local_account", body.LocalAccount)}
					if body.Counts != nil {
						fields = append(fields, agentRowField("issues", fmt.Sprint(body.Counts.Issues)), agentRowField("comments", fmt.Sprint(body.Counts.Comments)), agentRowField("events", fmt.Sprint(body.Counts.Events)))
					}
					fields = append(fields, agentOptionalRowField("warning", &body.Warning))
					return writeAgentOKLine(cmd.OutOrStdout(), "federation-bridge-connect", fields...)
				}
				return writeAgentOKLine(cmd.OutOrStdout(), "federation-bridge-connect", agentRowField("project", body.ProjectName), agentRowField("status", body.Status), agentRowField("direction", body.Direction), agentRowField("hub", body.HubCatalog), agentRowField("upstream_account", body.UpstreamAccount), agentRowField("local_account", body.LocalAccount), agentOptionalRowField("warning", &warning))
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "bridge %s: %s (%s)\nhub: %s — account: %s; local account: %s\n", textsafe.Line(body.ProjectName), textsafe.Line(body.Status), textsafe.Line(body.Direction), textsafe.Line(body.HubCatalog), textsafe.Line(body.UpstreamAccount), textsafe.Line(body.LocalAccount))
			if err == nil && body.Visibility != "" {
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "visibility: %s\n", textsafe.Line(body.Visibility))
			}
			if err == nil && body.Counts != nil {
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "issues: %d; comments: %d; events: %d\n", body.Counts.Issues, body.Counts.Comments, body.Counts.Events)
			}
			if err == nil && body.Warning != "" {
				_, err = fmt.Fprintln(cmd.OutOrStdout(), textsafe.Line(body.Warning))
			}
			if err == nil && warning != "" {
				_, err = fmt.Fprintf(cmd.ErrOrStderr(), "warning: %s\n", warning)
			}
			return err
		},
	}
	cmd.Flags().StringVar(&catalog, "hub-daemon", "", "configured hub daemon holding the upstream user credential")
	cmd.Flags().StringVar(&hubProject, "hub-project", "", "hub project name (must match --project for adoption)")
	cmd.Flags().BoolVar(&preflight, "preflight", false, "preview the selected account and project without enrollment")
	cmd.Flags().BoolVar(&adoptExisting, "adopt-existing", false, "publish the populated standalone source, pausing writes until initial relay sync drains")
	cmd.Flags().BoolVar(&serveDownstream, "serve-downstream", false, "also relay the selected project to this daemon's own spokes")
	cmd.Flags().StringVar(&signingKeyID, "signing-key-id", "", "public signing key ID the hub registers for this bridge")
	cmd.Flags().StringVar(&signingKeyFile, "signing-key-file", "", "absolute path of an owner-only signing secret file on the daemon")
	cmd.Flags().StringVar(&signingKeyEnv, "signing-key-env", "", "daemon environment variable holding the signing secret")
	for _, flag := range []string{"hub-daemon", "hub-project"} {
		if err := cmd.MarkFlagRequired(flag); err != nil {
			panic(err)
		}
	}
	return cmd
}

func federationBridgeStatusCmd() *cobra.Command {
	return &cobra.Command{Use: "status", Short: "show one local bridge's recorded connection state", Long: "Show the bridge state recorded locally for --project, without contacting the hub. A pending enrollment shows before the local replica exists.", Example: "  kata federation bridge status --project example-project --agent", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		project := strings.TrimSpace(flags.Project)
		if project == "" {
			return federationRebindSelectorError("bridge status requires --project")
		}
		if err := config.ValidateProjectName(project); err != nil {
			return federationRebindSelectorError(err.Error())
		}
		a, err := dialDaemon(cmd.Context())
		if err != nil {
			return err
		}
		apiClient, err := kataclient.NewWithHTTPClient(a.baseURL, a.client)
		if err != nil {
			return err
		}
		response, callErr := apiClient.GetFederationBridgeStatusWithResponse(a.ctx, &generated.GetFederationBridgeStatusRequestOptions{PathParams: &generated.GetFederationBridgeStatusPath{ProjectName: project}})
		if err := externalCLITransportError(response, callErr); err != nil {
			return err
		}
		if err := externalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
			return err
		}
		raw, emitted, err := emitPassthrough(cmd, response.Body)
		if err != nil || emitted {
			return err
		}
		var body api.FederationBridgeStatusBody
		if err := json.Unmarshal(raw, &body); err != nil {
			return err
		}
		if currentOutputMode() == outputAgent {
			return writeAgentOKLine(cmd.OutOrStdout(), "federation-bridge-status", agentRowField("project", body.ProjectName), agentRowField("state", body.State), agentRowField("direction", body.Direction), agentRowField("credential_status", body.CredentialStatus), agentRowField("hub", body.HubCatalog), agentRowField("upstream_account", body.UpstreamAccount), agentRowField("local_account", body.LocalAccount))
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "bridge %s: %s (%s)\nhub: %s — account: %s; local account: %s\n", textsafe.Line(body.ProjectName), textsafe.Line(body.State), textsafe.Line(body.Direction), textsafe.Line(body.HubCatalog), textsafe.Line(body.UpstreamAccount), textsafe.Line(body.LocalAccount))
		return err
	}}
}

func federationBridgeDisconnectCmd() *cobra.Command {
	var preflight, localOnly bool
	cmd := &cobra.Command{Use: "disconnect", Short: "revoke one bridge grant and preserve the detached local project", Long: "Revoke the bridge grant for --project and keep the local project, detached.\nResolve pending deliveries and downstream enrollments first; --preflight\nchecks them without contacting the hub or changing state. Safe to retry\nafter an interruption. --local-only detaches from a hub that is gone for\ngood: it discards undelivered relay work and leaves the hub grant for the\nhub operator to revoke.", Example: "  kata federation bridge disconnect --project example-project --preflight --agent\n  kata federation bridge disconnect --project example-project --agent\n  kata federation bridge disconnect --project example-project --local-only --agent", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		project := strings.TrimSpace(flags.Project)
		if project == "" {
			return federationRebindSelectorError("bridge disconnect requires --project")
		}
		if err := config.ValidateProjectName(project); err != nil {
			return federationRebindSelectorError(err.Error())
		}
		a, err := dialDaemon(cmd.Context())
		if err != nil {
			return err
		}
		apiClient, err := kataclient.NewWithHTTPClient(a.baseURL, a.client)
		if err != nil {
			return err
		}
		response, callErr := apiClient.DisconnectFederationBridgeWithResponse(a.ctx, &generated.DisconnectFederationBridgeRequestOptions{PathParams: &generated.DisconnectFederationBridgePath{ProjectName: project}, Body: &generated.DisconnectFederationBridgeBody{Preflight: &preflight, LocalOnly: &localOnly}})
		if err := externalCLITransportError(response, callErr); err != nil {
			return err
		}
		if err := externalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
			return err
		}
		raw, emitted, err := emitPassthrough(cmd, response.Body)
		if err != nil || emitted {
			return err
		}
		var body api.FederationBridgeDisconnectResult
		if err := json.Unmarshal(raw, &body); err != nil {
			return err
		}
		if currentOutputMode() == outputAgent {
			return writeAgentOKLine(cmd.OutOrStdout(), "federation-bridge-disconnect", agentRowField("project", body.ProjectName), agentRowField("status", body.Status), agentOptionalRowField("warning", &body.Warning))
		}
		if _, err := fmt.Fprintf(cmd.OutOrStdout(), "bridge %s: %s\n", textsafe.Line(body.ProjectName), textsafe.Line(body.Status)); err != nil {
			return err
		}
		if body.Warning != "" {
			_, err = fmt.Fprintf(cmd.ErrOrStderr(), "warning: %s\n", textsafe.Line(body.Warning))
		}
		return err
	}}
	cmd.Flags().BoolVar(&preflight, "preflight", false, "check local detach safety without contacting the hub or changing state")
	cmd.Flags().BoolVar(&localOnly, "local-only", false, "detach without contacting a hub that is gone for good; discards undelivered relay work and leaves the hub grant for its operator to revoke")
	return cmd
}

// optionalString omits an empty flag from the request body.
func optionalString(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}
