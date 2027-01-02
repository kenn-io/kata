package fedcmd

import (
	"encoding/json/v2"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/httpd"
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
	var preflight, serveDownstream bool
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
enrollment ID. Retrying after a lost response reuses the pending enrollment.`,
		Example: `  kata federation bridge connect --project example-project --hub-daemon hub --hub-project example-project --preflight --agent
  kata federation bridge connect --project example-project --hub-daemon hub --hub-project example-project --agent`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			projectName := strings.TrimSpace(cli.Flags.Project)
			if projectName == "" {
				return federationRebindSelectorError("bridge connect requires --project")
			}
			if err := config.ValidateProjectName(projectName); err != nil {
				return federationRebindSelectorError(err.Error())
			}
			actor, _ := cli.ResolveActor(cmd.Context(), cli.Flags.As, nil)
			a, err := cli.DialDaemonForHub(cmd.Context())
			if err != nil {
				return err
			}
			apiClient, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
			if err != nil {
				return err
			}
			response, callErr := apiClient.ConnectFederationBridgeWithResponse(a.Ctx, &generated.ConnectFederationBridgeRequestOptions{Body: &generated.ConnectFederationBridgeBody{
				HubCatalog: catalog, HubProject: hubProject, ProjectName: projectName, Actor: &actor, Preflight: &preflight, ServeDownstream: &serveDownstream,
				SigningKeyID: cli.OptionalString(signingKeyID), SigningKeyFile: cli.OptionalString(signingKeyFile), SigningKeyEnv: cli.OptionalString(signingKeyEnv),
			}})
			if err := cli.ExternalCLITransportError(response, callErr); err != nil {
				return err
			}
			if err := cli.ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
				return err
			}
			raw, emitted, err := cli.EmitPassthrough(cmd, response.Body)
			if err != nil || emitted {
				return err
			}
			var body api.FederationBridgeBody
			if err := json.Unmarshal(raw, &body); err != nil {
				return err
			}
			warning := ""
			if body.Status == "ready" && !body.HubLinksChecked {
				warning = "the hub did not check cross-project issue links; connect fails if the project has any"
			}
			if cli.CurrentOutputMode() == cli.OutputAgent {
				return cli.WriteAgentOKLine(cmd.OutOrStdout(), "federation-bridge-connect", cli.AgentRowField("project", body.ProjectName), cli.AgentRowField("status", body.Status), cli.AgentRowField("direction", body.Direction), cli.AgentRowField("hub", body.HubCatalog), cli.AgentRowField("upstream_account", body.UpstreamAccount), cli.AgentRowField("local_account", body.LocalAccount), agentMovedIssues(body.MovedIssues), cli.AgentOptionalRowField("warning", &warning))
			}
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "bridge %s: %s (%s)\nhub: %s — account: %s; local account: %s\n", textsafe.Line(body.ProjectName), textsafe.Line(body.Status), textsafe.Line(body.Direction), textsafe.Line(body.HubCatalog), textsafe.Line(body.UpstreamAccount), textsafe.Line(body.LocalAccount)); err != nil {
				return err
			}
			if err := printMovedIssues(cmd, body.MovedIssues); err != nil {
				return err
			}
			if warning != "" {
				_, err = fmt.Fprintf(cmd.ErrOrStderr(), "warning: %s\n", warning)
			}
			return err
		},
	}
	cmd.Flags().StringVar(&catalog, "hub-daemon", "", "configured hub daemon holding the upstream user credential")
	cmd.Flags().StringVar(&hubProject, "hub-project", "", "existing project on the selected hub")
	cmd.Flags().BoolVar(&preflight, "preflight", false, "preview the selected account and project without enrollment")
	cmd.Flags().BoolVar(&serveDownstream, "serve-downstream", false, "also relay the selected project to this daemon's own spokes")
	cmd.Flags().StringVar(&signingKeyID, "signing-key-id", "", "public signing key ID the hub registers for this bridge")
	cmd.Flags().StringVar(&signingKeyFile, "signing-key-file", "", "absolute or ~/ path of an owner-only signing secret file on the daemon")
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
		project := strings.TrimSpace(cli.Flags.Project)
		if project == "" {
			return federationRebindSelectorError("bridge status requires --project")
		}
		if err := config.ValidateProjectName(project); err != nil {
			return federationRebindSelectorError(err.Error())
		}
		a, err := cli.DialDaemon(cmd.Context())
		if err != nil {
			return err
		}
		apiClient, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
		if err != nil {
			return err
		}
		response, callErr := apiClient.GetFederationBridgeStatusWithResponse(a.Ctx, &generated.GetFederationBridgeStatusRequestOptions{PathParams: &generated.GetFederationBridgeStatusPath{ProjectName: project}})
		if err := cli.ExternalCLITransportError(response, callErr); err != nil {
			return err
		}
		if err := cli.ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
			return err
		}
		raw, emitted, err := cli.EmitPassthrough(cmd, response.Body)
		if err != nil || emitted {
			return err
		}
		var body api.FederationBridgeStatusBody
		if err := json.Unmarshal(raw, &body); err != nil {
			return err
		}
		var lastError string
		if body.Federation != nil && body.Federation.LastError != nil && *body.Federation.LastError != "" {
			lastError = formatFederationStatusError(body.Federation.LastErrorAt, body.Federation.LastError)
		}
		if cli.CurrentOutputMode() == cli.OutputAgent {
			return cli.WriteAgentOKLine(cmd.OutOrStdout(), "federation-bridge-status",
				cli.AgentRowField("project", body.ProjectName),
				cli.AgentRowField("state", body.State),
				cli.AgentRowField("direction", body.Direction),
				cli.AgentRowField("credential_status", body.CredentialStatus),
				cli.AgentRowField("hub", body.HubCatalog),
				cli.AgentRowField("upstream_account", body.UpstreamAccount),
				cli.AgentRowField("local_account", body.LocalAccount),
				cli.AgentOptionalRowField("last_error", &lastError),
			)
		}
		if _, err := fmt.Fprintf(cmd.OutOrStdout(), "bridge %s: %s (%s)\nhub: %s — account: %s; local account: %s\n", textsafe.Line(body.ProjectName), textsafe.Line(body.State), textsafe.Line(body.Direction), textsafe.Line(body.HubCatalog), textsafe.Line(body.UpstreamAccount), textsafe.Line(body.LocalAccount)); err != nil {
			return err
		}
		if lastError != "" {
			if _, err = fmt.Fprintf(cmd.OutOrStdout(), "last error: %s\n", lastError); err != nil {
				return err
			}
		}
		if body.State == "revoked" {
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "hint: %s\n", httpd.FederationAccessWithdrawnHint)
			return err
		}
		return nil
	}}
}

func federationBridgeDisconnectCmd() *cobra.Command {
	var preflight, localOnly bool
	cmd := &cobra.Command{Use: "disconnect", Short: "revoke one bridge grant and preserve the detached local project", Long: "Revoke the bridge grant for --project and keep the local project, detached.\nResolve pending deliveries and downstream enrollments first; --preflight\nchecks them without contacting the hub or changing state. Safe to retry\nafter an interruption. --local-only detaches from a hub that is gone for\ngood: it discards undelivered relay work and leaves the hub grant for the\nhub operator to revoke.", Example: "  kata federation bridge disconnect --project example-project --preflight --agent\n  kata federation bridge disconnect --project example-project --agent\n  kata federation bridge disconnect --project example-project --local-only --agent", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		project := strings.TrimSpace(cli.Flags.Project)
		if project == "" {
			return federationRebindSelectorError("bridge disconnect requires --project")
		}
		if err := config.ValidateProjectName(project); err != nil {
			return federationRebindSelectorError(err.Error())
		}
		a, err := cli.DialDaemonForHub(cmd.Context())
		if err != nil {
			return err
		}
		apiClient, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
		if err != nil {
			return err
		}
		response, callErr := apiClient.DisconnectFederationBridgeWithResponse(a.Ctx, &generated.DisconnectFederationBridgeRequestOptions{PathParams: &generated.DisconnectFederationBridgePath{ProjectName: project}, Body: &generated.DisconnectFederationBridgeBody{Preflight: &preflight, LocalOnly: &localOnly}})
		if err := cli.ExternalCLITransportError(response, callErr); err != nil {
			return err
		}
		if err := cli.ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
			return err
		}
		raw, emitted, err := cli.EmitPassthrough(cmd, response.Body)
		if err != nil || emitted {
			return err
		}
		var body api.FederationBridgeDisconnectResult
		if err := json.Unmarshal(raw, &body); err != nil {
			return err
		}
		if cli.CurrentOutputMode() == cli.OutputAgent {
			return cli.WriteAgentOKLine(cmd.OutOrStdout(), "federation-bridge-disconnect", cli.AgentRowField("project", body.ProjectName), cli.AgentRowField("status", body.Status), cli.AgentOptionalRowField("warning", &body.Warning))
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

// agentMovedIssues names the issues that connecting leaves in other local projects.
func agentMovedIssues(issues []api.FederationMovedIssueOut) cli.AgentField {
	refs := make([]string, 0, len(issues))
	for _, issue := range issues {
		refs = append(refs, issue.ProjectName+"#"+issue.ShortID)
	}
	joined := strings.Join(refs, ",")
	return cli.AgentOptionalRowField("moved_issues", &joined)
}

func printMovedIssues(cmd *cobra.Command, issues []api.FederationMovedIssueOut) error {
	if len(issues) == 0 {
		return nil
	}
	var out strings.Builder
	out.WriteString("not synced (now in another local project):\n")
	for _, issue := range issues {
		fmt.Fprintf(&out, "  %s#%s  %s\n", textsafe.Line(issue.ProjectName), textsafe.Line(issue.ShortID), textsafe.Line(issue.Title))
	}
	_, err := fmt.Fprint(cmd.OutOrStdout(), out.String())
	return err
}
