package fedcmd

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/authorname"
	"go.kenn.io/kata/internal/cli"
	clientpkg "go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	hubclient "go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/federation/joincommand"
	"go.kenn.io/kata/internal/federationsigning/signingpolicy"
	"go.kenn.io/kata/internal/httpurl"
	"go.kenn.io/kata/internal/textsafe"
	katauid "go.kenn.io/kata/internal/uid"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
	"go.kenn.io/kata/pkg/federationprovider"
)

// NewFederationCmd builds the `kata federation` command.
func NewFederationCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "federation",
		Short: "manage federation operations",
	}
	cmd.AddCommand(
		federationIdentityCmd(),
		federationSigningCmd(),
		federationEmbeddingRecipeCmd(),
		federationBridgeCmd(),
		federationEnableCmd(),
		federationEnrollCmd(),
		federationEnrollmentsCmd(),
		federationJoinCmd(),
		federationLeaveCmd(),
		federationRebindCmd(),
		federationRevokeCmd(),
		federationRootKeyCmd(),
		federationStatusCmd(),
		federationQuarantineCmd(),
		newFederationLeaseCmd(),
	)
	return cmd
}

func federationIdentityCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "identity",
		Short: "show this daemon's federation identity",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			a, err := cli.DialDaemon(ctx)
			if err != nil {
				return err
			}
			apiClient, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
			if err != nil {
				return err
			}
			callResp, callErr := apiClient.InstanceWithResponse(a.Ctx)
			if err := cli.ExternalCLITransportError(callResp, callErr); err != nil {
				return err
			}
			if err := cli.ExternalCLIResponseError(callResp.StatusCode, callResp.Body, callErr); err != nil {
				return err
			}
			bs, emitted, err := cli.EmitPassthrough(cmd, callResp.Body)
			if err != nil || emitted {
				return err
			}
			mode := cli.CurrentOutputMode()
			var body struct {
				InstanceUID   string `json:"instance_uid"`
				Version       string `json:"version"`
				SchemaVersion int64  `json:"schema_version"`
			}
			if err := json.Unmarshal(bs, &body); err != nil {
				return err
			}
			if mode == cli.OutputAgent {
				return cli.WriteAgentKVRow(cmd.OutOrStdout(),
					cli.AgentRowField("instance_uid", body.InstanceUID),
					cli.AgentRowField("version", body.Version),
					cli.AgentRowField("schema_version", strconv.FormatInt(body.SchemaVersion, 10)),
				)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "instance: %s\n", textsafe.Line(body.InstanceUID))
			return err
		},
	}
}

func federationEnableCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "enable [project]",
		Short: "enable federation on a hub project",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			a, err := cli.DialDaemon(ctx)
			if err != nil {
				return err
			}
			project, err := resolveFederationProject(cmd, a, args, false, "")
			if err != nil {
				return err
			}
			actor, _ := cli.ResolveActor(ctx, cli.Flags.As, nil)
			// Enabling federation snapshots the project baseline and reconciles
			// group links, which can outlast the default CLI request budget.
			a.Client, err = cli.LongRunningClientForResolved(ctx, a.Resolved)
			if err != nil {
				return err
			}
			metadata, err := enableAndReadFederationMetadata(a, project.ID, actor)
			if err != nil {
				return err
			}
			return printFederationEnable(cmd, metadata)
		},
	}
	return cmd
}

func federationEnrollCmd() *cobra.Command {
	var spokeName string
	var spokeInstance string
	var hubURL string
	var capabilities string
	var token string
	var hubTokenEnv string
	var actor string
	var allowInsecure bool
	var adoptExistingFlag bool
	cmd := &cobra.Command{
		Use:   "enroll [project]",
		Short: "create a hub enrollment for a spoke",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if strings.TrimSpace(spokeInstance) == "" {
				return &cli.Error{Message: "--spoke-instance is required", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
			}
			var requestedSpokeName *string
			if cmd.Flags().Changed("spoke-name") {
				requestedSpokeName = &spokeName
				if err := db.ValidateFederationSpokeName(spokeInstance, spokeName); err != nil {
					return &cli.Error{Message: err.Error(), Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
				}
			}
			if strings.TrimSpace(hubURL) == "" {
				return &cli.Error{Message: "--hub-url is required", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
			}
			internalCaps, externalCaps, err := normalizeFederationCapabilities(capabilities)
			if err != nil {
				return err
			}
			pushCapable := federationCapabilitiesContain(internalCaps, "push")
			if adoptExistingFlag && !pushCapable {
				return &cli.Error{Message: "--adopt-existing requires push capability", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
			}
			if err := validateFederationJoinCapabilities(internalCaps, pushCapable); err != nil {
				return err
			}
			ctx := cmd.Context()
			if !adoptExistingFlag && pushCapable {
				if err := federationSpokeProbePreflight(ctx, spokeInstance); err != nil {
					return err
				}
			}
			hubBaseURL := strings.TrimRight(hubURL, "/")
			hubClient, policy, err := federationEnrollHTTPClientPolicy(ctx, hubBaseURL, allowInsecure, hubTokenEnv)
			if err != nil {
				return federationEnrollHTTPClientError(err)
			}
			hub := cli.HubAPI(ctx, hubBaseURL, hubClient)
			requestActor := strings.TrimSpace(actor)
			if requestActor == "" {
				requestActor, _ = cli.ResolveActor(ctx, cli.Flags.As, nil)
			}
			project, err := resolveFederationProject(nil, hub, args, true, requestActor)
			if err != nil {
				return federationEnrollHTTPClientError(err)
			}
			metadata, err := enableAndReadFederationMetadata(hub, project.ID, requestActor)
			if err != nil {
				return federationEnrollHTTPClientError(err)
			}
			adoptExisting := adoptExistingFlag
			if !adoptExisting && pushCapable {
				spokeUID, ok, err := federationSpokeProjectUID(ctx, metadata.ProjectName, spokeInstance)
				if err != nil {
					return err
				}
				if ok {
					// A same-name spoke project is normally adopted — unless it
					// already shares the hub project's UID (it previously left
					// this federation). Then the join is a plain rejoin and
					// adoption would needlessly rewrite its event history.
					adoptExisting = spokeUID == "" || spokeUID != metadata.ProjectUID
				}
			}
			apiClient, err := kataclient.NewWithHTTPClient(hub.BaseURL, hub.Client)
			if err != nil {
				return err
			}
			callResp, callErr := apiClient.CreateFederationEnrollmentWithResponse(hub.Ctx, &generated.CreateFederationEnrollmentRequestOptions{Body: &generated.CreateFederationEnrollmentBody{SpokeInstanceUID: spokeInstance, SpokeName: requestedSpokeName, ProjectID: project.ID, Capabilities: internalCaps, Token: &token, Actor: &requestActor, AllowAdoptionSnapshotAuthors: &adoptExisting}})
			if err := cli.ExternalCLITransportError(callResp, callErr); err != nil {
				return federationEnrollHTTPClientError(err)
			}
			if err := cli.ExternalCLIResponseError(callResp.StatusCode, callResp.Body, callErr); err != nil {
				return federationEnrollHTTPClientError(err)
			}
			bs := callResp.Body
			var enrollment api.FederationEnrollmentOut
			if err := json.Unmarshal(bs, &enrollment); err != nil {
				return err
			}
			bundle := federationJoinBundle{
				HubURL:                 hubBaseURL,
				Certificate:            policy.CertificatePEM(),
				HubProjectID:           metadata.ProjectID,
				HubProjectUID:          metadata.ProjectUID,
				ProjectName:            metadata.ProjectName,
				ReplayHorizonEventID:   metadata.ReplayHorizonEventID,
				BaselineThroughEventID: metadata.BaselineThroughEventID,
				Token:                  enrollment.Token,
				Capabilities:           internalCaps,
				DisplayCapabilities:    externalCaps,
				Actor:                  enrollment.Actor,
				PushEnabled:            pushCapable,
				AllowInsecure:          policy.AllowInsecurePlaintext,
			}
			bundle.AdoptExisting = adoptExisting
			return printFederationEnrollment(cmd, project.Name, spokeInstance, enrollment, bundle)
		},
	}
	cmd.Flags().StringVar(&spokeName, "spoke-name", "", "unique hub-local name for this spoke instance")
	cmd.Flags().StringVar(&spokeInstance, "spoke-instance", "", "spoke instance UID from `kata federation identity`")
	cmd.Flags().StringVar(&hubURL, "hub-url", "", "hub API URL for enrollment; signing hubs use external_url for join")
	cmd.Flags().StringVar(&capabilities, "capabilities", "pull,push,lease", "comma-separated capabilities: pull,push,lease (claim is the API name for lease)")
	cmd.Flags().StringVar(&token, "token", "", "explicit enrollment token (default: generated)")
	cmd.Flags().StringVar(&hubTokenEnv, "hub-token-env", "", "environment variable containing the hub admin token (highest precedence)")
	cmd.Flags().StringVar(&actor, "actor", "", "actor bound to this spoke enrollment")
	cmd.Flags().BoolVar(&allowInsecure, "allow-insecure", false, "allow plaintext HTTP hub URL for enrollment and later spoke transport")
	cmd.Flags().BoolVar(&adoptExistingFlag, "adopt-existing", false, "mark enrollment for adopting an existing spoke project")
	return cmd
}

func federationEnrollHTTPClient(ctx context.Context, hubBaseURL string, allowInsecure bool) (*http.Client, error) {
	client, _, err := federationEnrollHTTPClientPolicy(ctx, hubBaseURL, allowInsecure, "")
	return client, err
}

func federationEnrollHTTPClientPolicy(ctx context.Context, hubBaseURL string, allowInsecure bool, hubTokenEnv string) (*http.Client, config.BearerPolicy, error) {
	var policy config.BearerPolicy
	// Hub credentials come only from hub-specific catalog entries whose origin
	// matches this target. The local daemon's global token never authorizes a hub.
	cat, err := config.ReadDaemonCatalogAndAuthPolicy()
	if err != nil {
		return nil, policy, err
	}
	in := hubAuthInputs{hubURL: hubBaseURL, hubTokenEnv: hubTokenEnv, allowInsecure: allowInsecure}
	if selected := catalogByName(cat, cli.Flags.Daemon); selected != nil {
		// --daemon selects the spoke; reuse its credential only for the same hub endpoint.
		selectedBaseURL, selectedErr := canonicalHubBaseURL(selected.URL)
		targetBaseURL, hubErr := canonicalHubBaseURL(hubBaseURL)
		if selectedErr == nil && hubErr == nil && selectedBaseURL == targetBaseURL {
			in.hubName = selected.Name
		}
	}
	auth, err := resolveHubAdminAuth(cat, in)
	if err != nil {
		return nil, policy, err
	}
	httpClient, err := hubAdminClient(ctx, auth)
	if err != nil {
		return nil, policy, err
	}
	if err := clientpkg.ConfigureOriginPinnedRedirects(httpClient, hubBaseURL); err != nil {
		return nil, policy, err
	}
	policy.AllowInsecurePlaintext, err = httpurl.EffectiveHTTPAllowInsecure(hubBaseURL, auth.allowInsecure)
	if err != nil {
		return nil, policy, err
	}
	policy.CatalogTransport = auth.transport.Anonymous()
	return httpClient, policy, nil
}

func federationEnrollHTTPClientError(err error) error {
	if err == nil {
		return nil
	}
	if cli, ok := errors.AsType[*cli.Error](err); ok && cli.HTTPStatus == http.StatusUnauthorized {
		hint := *cli
		hint.Message += "; pass --hub-token-env or configure a daemon catalog entry matching --hub-url; KATA_AUTH_TOKEN is for the selected daemon and is not sent to the hub"
		return &hint
	}
	if strings.Contains(err.Error(), "refusing to attach bearer token to plaintext non-loopback URL") {
		return fmt.Errorf("%w; for a trusted private/plain HTTP federation hub, rerun `kata federation enroll` with --allow-insecure", err)
	}
	return err
}

func federationSpokeProjectExists(ctx context.Context, projectName, spokeInstance string) bool {
	_, ok, _ := federationSpokeProjectUID(ctx, projectName, spokeInstance)
	return ok
}

// federationSpokeProjectUID reports whether the default/spoke daemon (when its
// instance matches spokeInstance) has a project named projectName, returning
// that project's UID. The UID is "" when the daemon's list payload predates
// uid, in which case callers should fall back to the adoption default. This
// probe deliberately keeps its spoke-specific client instead of DialDaemon:
// during federation enroll, spoke and hub credentials are resolved separately.
// Requests still use DaemonAPI once that client is built.
func federationSpokeProjectUID(ctx context.Context, projectName, spokeInstance string) (string, bool, error) {
	explicitDaemon, err := federationSpokeProbeExplicit(ctx)
	if err != nil {
		return "", false, err
	}
	ctx, spokeURL, err := ensureSpokeDaemonContext(ctx)
	if err != nil {
		if explicitDaemon {
			return "", false, err
		}
		return "", false, nil
	}
	spokeClient, err := federationSpokeHTTPClient(ctx, spokeURL)
	if err != nil {
		if explicitDaemon {
			return "", false, err
		}
		return "", false, nil
	}
	a := cli.DaemonAPI{Ctx: ctx, BaseURL: spokeURL, Client: spokeClient}
	if strings.TrimSpace(spokeInstance) != "" {
		uid, err := federationSpokeInstanceUID(a)
		if err != nil || uid != strings.TrimSpace(spokeInstance) {
			if err != nil && explicitDaemon {
				return "", false, err
			}
			return "", false, nil
		}
	}
	uid, ok, err := federationSpokeProjectNameExists(a, projectName)
	if err != nil && explicitDaemon {
		return "", false, err
	}
	if err != nil {
		return "", false, nil
	}
	return uid, ok, nil
}

func federationSpokeProbeExplicit(ctx context.Context) (bool, error) {
	selection, err := clientpkg.InspectSelection(ctx, cli.WorkspaceStartForRemote(), cli.Flags.Daemon)
	if err != nil {
		return false, err
	}
	return selection.Profile != nil || selection.Resolved.Source != clientpkg.DaemonSourceLocalRuntime || selection.Resolved.Name != "", nil
}

func federationSpokeProbePreflight(ctx context.Context, spokeInstance string) error {
	explicitDaemon, err := federationSpokeProbeExplicit(ctx)
	if err != nil {
		return err
	}
	if !explicitDaemon {
		return nil
	}
	ctx, spokeURL, err := ensureSpokeDaemonContext(ctx)
	if err != nil {
		return err
	}
	spokeClient, err := federationSpokeHTTPClient(ctx, spokeURL)
	if err != nil {
		return err
	}
	if strings.TrimSpace(spokeInstance) == "" {
		return nil
	}
	a := cli.DaemonAPI{Ctx: ctx, BaseURL: spokeURL, Client: spokeClient}
	_, err = federationSpokeInstanceUID(a)
	return err
}

// Spoke requests retain the selected transport, but ambient credentials may
// belong to the hub. Only selected profiles and catalog credentials belong to
// the spoke; environment/workspace URL selections deliberately remain anonymous.
func ensureSpokeDaemonContext(ctx context.Context) (context.Context, string, error) {
	resolved, err := cli.EnsureDaemonResolved(ctx)
	if err != nil {
		return ctx, "", err
	}
	if resolved.LocalProfile == nil {
		auth, err := federationSpokeTargetAuth(ctx, resolved)
		if err != nil {
			return ctx, "", err
		}
		resolved = resolved.WithTargetAuth(auth)
	}
	ctx = context.WithValue(ctx, cli.ResolvedDaemonContextKey{}, resolved)
	return ctx, resolved.BaseURL, nil
}

func federationSpokeTargetAuth(ctx context.Context, resolved clientpkg.ResolvedDaemon) (clientpkg.TargetAuth, error) {
	auth := clientpkg.TargetAuth{
		AllowInsecure:       resolved.AllowInsecure,
		TrustPrivateNetwork: resolved.TrustPrivateNetwork,
	}
	if resolved.Name != "" {
		cfg, err := config.ReadDaemonCatalogAndAuthPolicy()
		if err != nil {
			return auth, err
		}
		entry := catalogByName(cfg, resolved.Name)
		if entry == nil {
			return auth, nil
		}
		// The catalog can change after resolution. Its token goes only to
		// the endpoint the entry still names.
		same, err := catalogEntryNamesEndpoint(entry, resolved)
		if err != nil || !same {
			return auth, err
		}
		auth.Transport = entry.Transport
		auth.Token, err = selectedCatalogToken(entry)
		return auth, err
	}
	if resolved.Source == clientpkg.DaemonSourceLocalRuntime {
		// Active legacy local entries lose their catalog name during
		// resolution, but their credential still belongs to this home,
		// whether its runtime uses TCP or a Unix socket.
		return federationImplicitSpokeTargetAuth(ctx, resolved.BaseURL)
	}
	return auth, nil
}

func catalogEntryNamesEndpoint(entry *config.CatalogDaemonConfig, resolved clientpkg.ResolvedDaemon) (bool, error) {
	if entry.Local || !resolved.ConfiguredRemote() {
		// Without a profile home, a local entry names the current home's daemon.
		return entry.Local && entry.Home == "" && !resolved.ConfiguredRemote(), nil
	}
	if socket, unix, err := clientpkg.UnixSocketPath(entry.URL); err != nil || unix {
		return err == nil && socket == resolved.UnixSocket, err
	}
	entryURL, err := clientpkg.NormalizeRemoteURL(entry.URL, entry.AllowInsecure)
	if err != nil {
		return false, err
	}
	return resolved.UnixSocket == "" && strings.TrimRight(entryURL, "/") == strings.TrimRight(resolved.BaseURL, "/"), nil
}

func federationSpokeHTTPClient(ctx context.Context, spokeURL string) (*http.Client, error) {
	hc, err := federationSpokeHTTPClientForTarget(ctx, spokeURL)
	if err != nil {
		return nil, err
	}
	return cli.RetryingDaemonHTTPClient(spokeURL, hc, false)
}

func federationSpokeHTTPClientForTarget(ctx context.Context, spokeURL string) (*http.Client, error) {
	if resolved, ok := ctx.Value(cli.ResolvedDaemonContextKey{}).(clientpkg.ResolvedDaemon); ok && resolved.BaseURL == spokeURL {
		return clientpkg.NewHTTPClientForResolved(ctx, resolved, clientpkg.Opts{Timeout: cli.EnvHTTPTimeout(cli.DefaultHTTPTimeout)})
	}
	opts := clientpkg.Opts{Timeout: cli.EnvHTTPTimeout(cli.DefaultHTTPTimeout)}
	if strings.TrimSpace(cli.Flags.Daemon) == "" {
		auth, err := federationImplicitSpokeTargetAuth(ctx, spokeURL)
		if err != nil {
			return nil, err
		}
		return clientpkg.NewHTTPClientForTarget(ctx, spokeURL, auth, opts)
	}
	cfg, err := config.ReadDaemonCatalogAndAuthPolicy()
	if err != nil {
		return nil, err
	}
	entry := catalogByName(cfg, cli.Flags.Daemon)
	if entry == nil {
		return clientpkg.NewHTTPClientForTarget(ctx, spokeURL, clientpkg.TargetAuth{}, opts)
	}
	if !entry.Local {
		entryURL, err := clientpkg.NormalizeRemoteURL(entry.URL, entry.AllowInsecure)
		if err != nil {
			return nil, err
		}
		if strings.TrimRight(entryURL, "/") != strings.TrimRight(spokeURL, "/") {
			return clientpkg.NewHTTPClientForTarget(ctx, spokeURL, clientpkg.TargetAuth{}, opts)
		}
	}
	token, err := selectedCatalogToken(entry)
	if err != nil {
		return nil, err
	}
	return clientpkg.NewHTTPClientForTarget(ctx, spokeURL,
		clientpkg.TargetAuth{
			Token:               token,
			AllowInsecure:       entry.AllowInsecure,
			Transport:           entry.Transport,
			TrustPrivateNetwork: config.ResolvedBearerTrustPrivateNetwork(),
		}, opts)
}

func federationImplicitSpokeTargetAuth(ctx context.Context, spokeURL string) (clientpkg.TargetAuth, error) {
	workspaceStart := cli.WorkspaceStartForRemote()
	targetAuth := clientpkg.TargetAuth{
		TrustPrivateNetwork: config.ResolvedBearerTrustPrivateNetwork(),
	}
	remoteURL, ok, err := clientpkg.ResolveRemote(ctx, workspaceStart)
	if err != nil {
		return clientpkg.TargetAuth{}, err
	}
	targetAuth.AllowInsecure = clientpkg.RemoteAllowInsecureForBaseURL(ctx, spokeURL, workspaceStart) //nolint:staticcheck // URL-only compatibility caller awaits resolved-target migration.
	if os.Getenv("KATA_SERVER") != "" {
		return targetAuth, nil
	}
	cfg, err := config.ReadDaemonCatalogAndAuthPolicy()
	if err != nil {
		return clientpkg.TargetAuth{}, err
	}
	if strings.TrimSpace(cfg.ActiveDaemon) == "" {
		return targetAuth, nil
	}
	entry := catalogByName(cfg, cfg.ActiveDaemon)
	if entry == nil {
		return targetAuth, nil
	}
	if entry.Local {
		// A local catalog entry may be the selected legacy daemon even though
		// it has no profile home. In that case ResolveRemote reports no URL,
		// but the entry's own credential still belongs on the spoke request.
		// Do not fall back to KATA_AUTH_TOKEN here: enrollment uses that token
		// for the hub.
		if ok {
			return targetAuth, nil
		}
		token, err := selectedCatalogToken(entry)
		if err != nil {
			return clientpkg.TargetAuth{}, err
		}
		targetAuth.Token = token
		return targetAuth, nil
	}
	if !ok || strings.TrimRight(remoteURL, "/") != strings.TrimRight(spokeURL, "/") {
		return targetAuth, nil
	}
	entryURL, err := clientpkg.NormalizeRemoteURL(entry.URL, entry.AllowInsecure)
	if err != nil {
		return clientpkg.TargetAuth{}, err
	}
	if strings.TrimRight(entryURL, "/") != strings.TrimRight(spokeURL, "/") {
		return targetAuth, nil
	}
	targetAuth.AllowInsecure = entry.AllowInsecure
	targetAuth.Transport = entry.Transport
	token, err := selectedCatalogToken(entry)
	if err != nil {
		return clientpkg.TargetAuth{}, err
	}
	targetAuth.Token = token
	return targetAuth, nil
}

func federationSpokeInstanceUID(a cli.DaemonAPI) (string, error) {
	var body struct {
		InstanceUID string `json:"instance_uid"`
	}
	apiClient, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
	if err != nil {
		return "", err
	}
	callResp, callErr := apiClient.InstanceWithResponse(a.Ctx)
	if callResp == nil {
		return "", cli.ExternalCLITransportError(callResp, callErr)
	}
	if err := cli.ExternalCLIResponseError(callResp.StatusCode, callResp.Body, callErr); err != nil {
		return "", err
	}
	if err := json.Unmarshal(callResp.Body, &body); err != nil {
		return "", err
	}
	return strings.TrimSpace(body.InstanceUID), nil
}

func federationSpokeProjectNameExists(a cli.DaemonAPI, projectName string) (string, bool, error) {
	projectName = strings.TrimSpace(projectName)
	if projectName == "" {
		return "", false, nil
	}
	var body struct {
		Projects []struct {
			Name string `json:"name"`
			UID  string `json:"uid"`
		} `json:"projects"`
	}
	apiClient, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
	if err != nil {
		return "", false, err
	}
	callResp, callErr := apiClient.ListProjectsWithResponse(a.Ctx, &generated.ListProjectsRequestOptions{})
	if callResp == nil {
		return "", false, cli.ExternalCLITransportError(callResp, callErr)
	}
	if err := cli.ExternalCLIResponseError(callResp.StatusCode, callResp.Body, callErr); err != nil {
		return "", false, err
	}
	if err := json.Unmarshal(callResp.Body, &body); err != nil {
		return "", false, err
	}
	for _, project := range body.Projects {
		if project.Name == projectName {
			return project.UID, true, nil
		}
	}
	return "", false, nil
}

func federationEnrollmentsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "enrollments",
		Short: "audit hub federation enrollments",
	}
	cmd.AddCommand(federationSpokeNameCmd())
	cmd.AddCommand(&cobra.Command{
		Use:   "list",
		Short: "list hub federation enrollments",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			a, err := cli.DialDaemon(cmd.Context())
			if err != nil {
				return err
			}
			apiClient, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
			if err != nil {
				return err
			}
			callResp, callErr := apiClient.ListFederationEnrollmentsWithResponse(a.Ctx)
			if err := cli.ExternalCLITransportError(callResp, callErr); err != nil {
				return err
			}
			if err := cli.ExternalCLIResponseError(callResp.StatusCode, callResp.Body, callErr); err != nil {
				return err
			}
			bs, emitted, err := cli.EmitPassthrough(cmd, callResp.Body)
			if err != nil || emitted {
				return err
			}
			return printFederationEnrollments(cmd, bs)
		},
	})
	return cmd
}

func federationSpokeNameCmd() *cobra.Command {
	var clearName bool
	cmd := &cobra.Command{
		Use: "name <spoke-instance-uid> [name]", Short: "set or clear a spoke's hub-local name",
		Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if clearName && len(args) != 1 {
				return &cli.Error{Message: "--clear does not take a name", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
			}
			if !clearName && len(args) != 2 {
				return &cli.Error{Message: "provide a name or --clear", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
			}
			name := ""
			if !clearName {
				name = args[1]
			}
			if !katauid.Valid(args[0]) {
				return &cli.Error{Message: "spoke-instance-uid must be a valid instance UID", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
			}
			if !clearName {
				if err := db.ValidateFederationSpokeName(args[0], name); err != nil {
					return &cli.Error{Message: err.Error(), Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
				}
			}
			a, err := cli.DialDaemon(cmd.Context())
			if err != nil {
				return err
			}
			apiClient, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
			if err != nil {
				return err
			}
			var body []byte
			if clearName {
				resp, callErr := apiClient.ClearFederationSpokeNameWithResponse(a.Ctx, &generated.ClearFederationSpokeNameRequestOptions{PathParams: &generated.ClearFederationSpokeNamePath{SpokeInstanceUID: args[0]}})
				if err := cli.ExternalCLITransportError(resp, callErr); err != nil {
					return err
				}
				body = resp.Body
				err = cli.ExternalCLIResponseError(resp.StatusCode, body, callErr)
			} else {
				resp, callErr := apiClient.SetFederationSpokeNameWithResponse(a.Ctx, &generated.SetFederationSpokeNameRequestOptions{PathParams: &generated.SetFederationSpokeNamePath{SpokeInstanceUID: args[0]}, Body: &generated.SetFederationSpokeNameBody{Name: name}})
				if err := cli.ExternalCLITransportError(resp, callErr); err != nil {
					return err
				}
				body = resp.Body
				err = cli.ExternalCLIResponseError(resp.StatusCode, body, callErr)
			}
			if err != nil {
				return err
			}
			_, emitted, err := cli.EmitPassthrough(cmd, body)
			if err != nil || emitted {
				return err
			}
			if cli.CurrentOutputMode() == cli.OutputAgent {
				return cli.WriteAgentKVRow(cmd.OutOrStdout(), cli.AgentRowField("spoke_instance", args[0]), cli.AgentRowField("spoke_name", name))
			}
			if cli.Flags.Quiet {
				return nil
			}
			if clearName {
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "cleared name for spoke %s\n", args[0])
			} else {
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "spoke %s name: %s\n", args[0], name)
			}
			return err
		},
	}
	cmd.Flags().BoolVar(&clearName, "clear", false, "clear this spoke's hub-local name")
	return cmd
}

func federationRevokeCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "revoke <enrollment-id>",
		Short: "revoke a hub federation enrollment",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := strconv.ParseInt(args[0], 10, 64)
			if err != nil || id <= 0 {
				return &cli.Error{Message: "enrollment-id must be a positive integer", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
			}
			a, err := cli.DialDaemon(cmd.Context())
			if err != nil {
				return err
			}
			apiClient, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
			if err != nil {
				return err
			}
			callResp, callErr := apiClient.RevokeFederationEnrollmentWithResponse(a.Ctx, &generated.RevokeFederationEnrollmentRequestOptions{PathParams: &generated.RevokeFederationEnrollmentPath{EnrollmentID: id}})
			if err := cli.ExternalCLITransportError(callResp, callErr); err != nil {
				return err
			}
			if err := cli.ExternalCLIResponseError(callResp.StatusCode, callResp.Body, callErr); err != nil {
				return err
			}
			bs, emitted, err := cli.EmitPassthrough(cmd, callResp.Body)
			if err != nil || emitted {
				return err
			}
			return printFederationRevoke(cmd, bs)
		},
	}
}

func federationJoinCmd() *cobra.Command {
	var bundle federationJoinBundle
	var certificatePEM []byte
	var signingID, signingFile, signingEnv string
	cmd := &cobra.Command{
		Use:   "join",
		Short: "join a hub project as a spoke",
		Long:  "Join a hub project as a spoke.\n\n--project <name> is the local project name to bind on this spoke.\nRun the complete join command returned by federation enroll on the spoke.\n\nWithout --push, the project only receives and refuses local edits. This also applies when you join\nagain for another reason, such as a new token. Edits the hub has not received stay on this\ncomputer until you join with --push.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			projectName := strings.TrimSpace(cli.Flags.Project)
			if projectName == "" {
				return &cli.Error{Message: "--project <local project name> is required to bind the hub project on this spoke", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
			}
			bundle.ProjectName = projectName
			if bundle.HubURL == "" || bundle.HubProjectID <= 0 || bundle.Token == "" {
				return &cli.Error{
					Message:  "--hub-url, --hub-project-id, --token, and --project are required",
					Kind:     cli.KindValidation,
					ExitCode: cli.ExitValidation,
				}
			}
			if strings.TrimSpace(bundle.Actor) == "" {
				return &cli.Error{Message: "--actor is required", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
			}
			internalCaps, _, err := normalizeFederationCapabilities(bundle.DisplayCapabilities)
			if err != nil {
				return err
			}
			if bundle.AdoptExisting && !bundle.PushEnabled {
				return &cli.Error{
					Message:  "--adopt-existing requires --push",
					Kind:     cli.KindValidation,
					ExitCode: cli.ExitValidation,
				}
			}
			if err := validateFederationJoinCapabilities(internalCaps, bundle.PushEnabled); err != nil {
				return err
			}
			source, err := signingSource(bundle.HubURL, signingID, signingFile, signingEnv)
			if err != nil {
				return err
			}
			bundle.Signing = source
			var certificate *string
			if cmd.Flags().Changed("hub-certificate-base64") {
				bundle.Certificate = string(certificatePEM)
				if _, err := config.CertificateTransport(bundle.HubURL, bundle.Certificate); err != nil {
					return &cli.Error{Message: err.Error(), Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
				}
				certificate = &bundle.Certificate
			}
			ctx := cmd.Context()
			if err := hydrateFederationJoinMetadata(ctx, &bundle); err != nil {
				return err
			}
			if bundle.HubProjectUID == "" || bundle.ReplayHorizonEventID <= 0 {
				return &cli.Error{
					Message:  "hub metadata did not include hub_project_uid and replay_horizon_event_id",
					Kind:     cli.KindValidation,
					ExitCode: cli.ExitValidation,
				}
			}
			// Joining (especially with --adopt-existing) can snapshot an entire
			// project and reconcile group links; use the long-running client so
			// the default CLI timeout does not cancel an in-flight adoption.
			a, err := cli.DialResolved(ctx, cli.LongRunningClientForResolved)
			if err != nil {
				return err
			}
			if err := clientpkg.ConfigureOriginPinnedRedirects(a.Client, a.BaseURL); err != nil {
				return err
			}
			apiClient, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
			if err != nil {
				return err
			}
			var signingKeyID, signingKeyFile, signingKeyEnv *string
			if bundle.Signing != nil {
				signingKeyID = &bundle.Signing.KeyID
				signingKeyFile = &bundle.Signing.KeyFile
				signingKeyEnv = &bundle.Signing.KeyEnv
			}
			callResp, callErr := apiClient.CreateFederationReplicaWithResponse(a.Ctx, &generated.CreateFederationReplicaRequestOptions{Body: &generated.CreateFederationReplicaBody{
				HubURL: strings.TrimRight(bundle.HubURL, "/"), Certificate: certificate,
				HubProjectID: bundle.HubProjectID, HubProjectUID: bundle.HubProjectUID, ProjectName: bundle.ProjectName,
				ReplayHorizonEventID: bundle.ReplayHorizonEventID, BaselineThroughEventID: &bundle.BaselineThroughEventID,
				Token: &bundle.Token, Capabilities: &internalCaps, Actor: new(strings.TrimSpace(bundle.Actor)),
				AllowInsecure: &bundle.AllowInsecure, PushEnabled: &bundle.PushEnabled, AdoptExisting: &bundle.AdoptExisting,
				SigningKeyID: signingKeyID, SigningKeyFile: signingKeyFile, SigningKeyEnv: signingKeyEnv,
			}})
			if err := cli.ExternalCLITransportError(callResp, callErr); err != nil {
				return err
			}
			if err := cli.ExternalCLIResponseError(callResp.StatusCode, callResp.Body, callErr); err != nil {
				return err
			}
			bs, emitted, err := cli.EmitPassthrough(cmd, callResp.Body)
			if err != nil || emitted {
				return err
			}
			if cli.CurrentOutputMode() == cli.OutputHuman && !bundle.PushEnabled {
				if err := warnFederationJoinPush(cmd.ErrOrStderr(), bs, federationCapabilitiesContain(internalCaps, "push")); err != nil {
					return err
				}
			}
			return printFederationJoin(cmd, bs)
		},
	}
	cmd.Flags().StringVar(&signingID, "signing-key-id", "", "public signing key ID")
	cmd.Flags().StringVar(&signingFile, "signing-key-file", "", "owner-only signing secret file on the spoke (absolute, relative, or ~/ path)")
	cmd.Flags().StringVar(&signingEnv, "signing-key-env", "", "signing secret environment variable on the spoke")
	cmd.Flags().StringVar(&bundle.HubURL, "hub-url", "", "hub URL")
	cmd.Flags().BytesBase64Var(&certificatePEM, "hub-certificate-base64", nil, "base64-encoded PEM certificate bundle for this HTTPS hub")
	cmd.Flags().Int64Var(&bundle.HubProjectID, "hub-project-id", 0, "hub project ID")
	cmd.Flags().StringVar(&bundle.HubProjectUID, "hub-project-uid", "", "hub project UID")
	cmd.Flags().Int64Var(&bundle.ReplayHorizonEventID, "replay-horizon", 0, "hub replay horizon event ID")
	cmd.Flags().Int64Var(&bundle.BaselineThroughEventID, "baseline-through", 0, "baseline-through event ID")
	cmd.Flags().StringVar(&bundle.Token, "token", "", "enrollment token")
	cmd.Flags().StringVar(&bundle.DisplayCapabilities, "capabilities", "pull,push,lease", "comma-separated capabilities: pull,push,lease (claim is the API name for lease)")
	cmd.Flags().StringVar(&bundle.Actor, "actor", "", "actor bound to this spoke")
	cmd.Flags().BoolVar(&bundle.AllowInsecure, "allow-insecure", false, "allow plaintext HTTP hub hostnames for private overlay networks")
	cmd.Flags().BoolVar(&bundle.PushEnabled, "push", false, "send local edits to the hub; joining again without it turns push off")
	cmd.Flags().BoolVar(&bundle.AdoptExisting, "adopt-existing", false, "adopt matching existing local data into the federation")
	return cmd
}

// resolveLeaveProject resolves the leave target like resolveFederationProject
// but includes archived projects for the explicit argument and --project
// forms: an archive-leave retry whose archive already committed must reach
// the daemon's idempotent resume, and active-only resolution would report
// the project as not found while detach/credential cleanup is pending. A
// surviving binding on the archived project is surfaced via the
// include=archived status fetch in resolveSpokeForLeave, so such a retry
// runs the normal bound path (idempotent hub revoke + teardown). The cwd
// workspace form keeps active-only resolution: its alias surface treats
// archived projects as gone.
func resolveLeaveProject(cmd *cobra.Command, a cli.DaemonAPI, args []string) (cli.ProjectRef, error) {
	if len(args) > 0 {
		return cli.ResolveProjectSelectorIncludingArchived(a, args[0])
	}
	if projectName := strings.TrimSpace(cli.Flags.Project); projectName != "" {
		return cli.ResolveProjectSelectorIncludingArchived(a, projectName)
	}
	return resolveFederationProject(cmd, a, args, false, "")
}

// spokeLeaveTarget captures the resolved local spoke a leave will tear down.
// When standalone is true, the project has no federation binding; leave skips
// hub revoke and confirmation for plain detach (the daemon call still runs to
// clean up a stale credential) and proceeds to archive-only for --delete.
// A standalone project can still carry pendingEnrollment when reconciliation
// committed a hub enrollment before local adoption. In that case the
// non-secret hub coordinates come from the daemon's leave preflight.
type spokeLeaveTarget struct {
	projectID         int64
	projectName       string
	hubURL            string
	hubProjectID      int64
	instanceUID       string
	allowInsecure     bool
	standalone        bool
	pendingEnrollment bool
	providerManaged   bool
}

func federationLeaveCmd() *cobra.Command {
	var (
		deleteFlag    bool
		force         bool
		localOnly     bool
		hubName       string
		hubTokenEnv   string
		allowInsecure bool
		yes           bool
	)
	cmd := &cobra.Command{
		Use:   "leave [project]",
		Short: "leave a hub federation as a spoke (revoke + local teardown)",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) (runErr error) {
			if force && !deleteFlag {
				return &cli.Error{Message: "--force requires --delete", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
			}
			ctx := cmd.Context()
			a, err := cli.DialDaemon(ctx)
			if err != nil {
				return err
			}
			// releasePrepared is set while this command holds a prepared leave
			// that has not reached local teardown. Any failure in that window,
			// such as an unreachable hub, releases it so rebind and join keep
			// working without a daemon restart.
			var releasePrepared func()
			defer func() {
				if runErr != nil && releasePrepared != nil {
					releasePrepared()
				}
			}()
			target, err := resolveSpokeForLeave(cmd, a, args)
			if err != nil {
				return err
			}
			a.Client, err = cli.LongRunningClientForResolved(ctx, a.Resolved)
			if err != nil {
				return err
			}
			disposition := "detach"
			if deleteFlag {
				disposition = "archive"
			}
			// Daemon preflight BEFORE the irreversible hub revoke, for every
			// leave that will contact the hub: the route can refuse a detach
			// too (role drift, vanished project, actor validation), and the
			// archive disposition adds the open-issue refusal. A refusal
			// discovered only after the revoke would strand the spoke locally
			// bound with the hub side gone. Advisory only — the authoritative
			// checks stay inside the daemon's transactions.
			{
				actor, _ := cli.ResolveActor(ctx, cli.Flags.As, nil)
				var preflight api.LeaveFederationReplicaResultBody
				apiClient, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
				if err != nil {
					return err
				}
				callResp, callErr := apiClient.LeaveFederationReplicaWithResponse(a.Ctx, &generated.LeaveFederationReplicaRequestOptions{PathParams: &generated.LeaveFederationReplicaPath{ProjectID: target.projectID}, Body: &generated.LeaveFederationReplicaBody{Disposition: &disposition, Force: &force, Actor: &actor, Preflight: new(true)}})
				if err := cli.ExternalCLITransportError(callResp, callErr); err != nil {
					return err
				}
				if err := cli.ExternalCLIResponseError(callResp.StatusCode, callResp.Body, callErr); err != nil {
					return err
				}
				if err := json.Unmarshal(callResp.Body, &preflight); err != nil {
					return err
				}
				if target.standalone && preflight.PendingEnrollment != nil {
					target.hubURL = strings.TrimRight(preflight.PendingEnrollment.HubURL, "/")
					target.hubProjectID = preflight.PendingEnrollment.HubProjectID
					target.allowInsecure = preflight.PendingEnrollment.AllowInsecure
					target.instanceUID, err = federationSpokeInstanceUID(a)
					if err != nil {
						return err
					}
					target.pendingEnrollment = true
				}
				if preflight.PendingEnrollment != nil {
					target.providerManaged = preflight.PendingEnrollment.ProviderManaged
				}
				if target.providerManaged && localOnly {
					return &cli.Error{Message: "--local-only cannot discard a provider-managed connection; use federation leave without it to retain and retry offline cleanup", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
				}
			}
			// A truly standalone project has no hub contact. A standalone
			// project with a pending managed enrollment follows the revoke path
			// before the daemon removes its reservation. Plain standalone leave
			// still calls the daemon: that idempotent resume deletes stale local
			// credentials left by a partial leave. --delete gates an archive on
			// the same confirmation as the bound path.
			if target.standalone && !target.pendingEnrollment {
				if deleteFlag {
					if err := confirmFederationLeave(cmd, target, "archive", true, yes); err != nil {
						return err
					}
				}
			} else if err := confirmFederationLeave(cmd, target, disposition, localOnly, yes); err != nil {
				return err
			}
			if !localOnly {
				actor, _ := cli.ResolveActor(ctx, cli.Flags.As, nil)
				var prepared api.LeaveFederationReplicaResultBody
				apiClient, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
				if err != nil {
					return err
				}
				// Name the preparation before asking for it, so a failure
				// after the daemon prepared, such as a lost response, still
				// releases it. Aborting a preparation the daemon never made
				// changes nothing.
				preparationID := rand.Text()
				releasePrepared = func() {
					abortFederationLeave(cmd, a, target.projectID, disposition, actor, preparationID)
				}
				callResp, callErr := apiClient.LeaveFederationReplicaWithResponse(a.Ctx, &generated.LeaveFederationReplicaRequestOptions{PathParams: &generated.LeaveFederationReplicaPath{ProjectID: target.projectID}, Body: &generated.LeaveFederationReplicaBody{Disposition: &disposition, Force: &force, Actor: &actor, Prepare: new(true), PreparationID: &preparationID}})
				if err := cli.ExternalCLITransportError(callResp, callErr); err != nil {
					return err
				}
				if err := cli.ExternalCLIResponseError(callResp.StatusCode, callResp.Body, callErr); err != nil {
					return err
				}
				if err := json.Unmarshal(callResp.Body, &prepared); err != nil {
					return err
				}
				if prepared.PendingEnrollment != nil {
					target.providerManaged = prepared.PendingEnrollment.ProviderManaged
					target.hubURL = strings.TrimRight(prepared.PendingEnrollment.HubURL, "/")
					target.hubProjectID = prepared.PendingEnrollment.HubProjectID
					target.allowInsecure = prepared.PendingEnrollment.AllowInsecure
					if target.instanceUID == "" {
						target.instanceUID, err = federationSpokeInstanceUID(a)
						if err != nil {
							return err
						}
					}
					target.pendingEnrollment = true
				}
			}
			hasHubEnrollment := !target.standalone || target.pendingEnrollment
			if hasHubEnrollment && !target.providerManaged {
				if localOnly {
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
						"warning: --local-only skips hub revoke; the enrollment token remains valid until you run `kata federation revoke <id>` on the hub %s\n",
						textsafe.Line(target.hubURL))
				} else {
					globals, err := revokeSpokeEnrollmentsOnHub(ctx, target, hubAuthInputs{
						hubURL:      target.hubURL,
						hubName:     hubName,
						hubTokenEnv: hubTokenEnv,
						// Union of opt-ins: the binding/status flag (which can be
						// lost with the credential during a partial-leave
						// recovery) and the explicit leave-time flag.
						allowInsecure: target.allowInsecure || allowInsecure,
					})
					if err != nil {
						return err
					}
					if len(globals) > 0 {
						_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
							"warning: global enrollment(s) %s for this spoke remain active on the hub and still authorize this project; revoke with `kata federation revoke <id>` if intended\n",
							formatEnrollmentIDList(globals))
					}
				}
			}
			actor, _ := cli.ResolveActor(ctx, cli.Flags.As, nil)
			apiClient, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
			if err != nil {
				return err
			}
			// The teardown call may archive or detach before it fails; from
			// here only finishing the leave clears its pending state.
			releasePrepared = nil
			callResp, callErr := apiClient.LeaveFederationReplicaWithResponse(a.Ctx, &generated.LeaveFederationReplicaRequestOptions{PathParams: &generated.LeaveFederationReplicaPath{ProjectID: target.projectID}, Body: &generated.LeaveFederationReplicaBody{Disposition: &disposition, Force: &force, Actor: &actor}})
			if err := cli.ExternalCLITransportError(callResp, callErr); err != nil {
				return err
			}
			if err := cli.ExternalCLIResponseError(callResp.StatusCode, callResp.Body, callErr); err != nil {
				return err
			}
			bs, emitted, err := cli.EmitPassthrough(cmd, callResp.Body)
			if err != nil || emitted {
				return err
			}
			return printFederationLeave(cmd, bs)
		},
	}
	cmd.Flags().BoolVar(&deleteFlag, "delete", false, "archive the local replica after detaching (reversible via kata projects restore)")
	cmd.Flags().BoolVar(&force, "force", false, "with --delete, override the open-issue refusal")
	cmd.Flags().BoolVar(&localOnly, "local-only", false, "skip the hub revoke when the hub is unreachable (leaves the token valid)")
	cmd.Flags().StringVar(&hubName, "hub", "", "named daemon catalog entry for hub admin auth (its URL must match the binding's hub URL)")
	cmd.Flags().StringVar(&hubTokenEnv, "hub-token-env", "", "environment variable containing the hub admin token (highest precedence)")
	cmd.Flags().BoolVar(&allowInsecure, "allow-insecure", false, "allow the hub revoke to send a bearer token to a plaintext HTTP hub hostname (private overlay networks); restores the join-time opt-in when it was lost with the credential")
	cmd.Flags().BoolVar(&yes, "yes", false, "skip the interactive confirmation")
	return cmd
}

// resolveSpokeForLeave resolves the target project and its federation status:
//   - spoke binding → returns a full spokeLeaveTarget (normal leave path).
//   - no binding     → returns spokeLeaveTarget{standalone: true} (idempotent
//     resume for plain leave; archive-only path for --delete).
//   - hub binding    → hard error "not_a_spoke" (this command does not disband
//     hubs).
func resolveSpokeForLeave(cmd *cobra.Command, a cli.DaemonAPI, args []string) (spokeLeaveTarget, error) {
	project, err := resolveLeaveProject(cmd, a, args)
	if err != nil {
		return spokeLeaveTarget{}, err
	}
	// include=archived: an archived spoke can still hold a binding — either a
	// partial archive-leave (detach failed after the archive committed) or a
	// `kata projects remove` on a federated project, which archives without
	// revoking. Both must take the bound path below; the hub revoke is
	// idempotent, so the already-revoked retry is a no-op while the
	// never-revoked remove case gets its enrollment revoked instead of
	// silently stranded.
	var body api.FederationStatusBody
	apiClient, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
	if err != nil {
		return spokeLeaveTarget{}, err
	}
	callResp, callErr := apiClient.GetFederationStatusWithResponse(a.Ctx, &generated.GetFederationStatusRequestOptions{Query: &generated.GetFederationStatusQuery{Include: new("archived")}})
	if callResp == nil {
		return spokeLeaveTarget{}, cli.ExternalCLITransportError(callResp, callErr)
	}
	if err := cli.ExternalCLIResponseError(callResp.StatusCode, callResp.Body, callErr); err != nil {
		return spokeLeaveTarget{}, err
	}
	if err := json.Unmarshal(callResp.Body, &body); err != nil {
		return spokeLeaveTarget{}, err
	}
	var match *api.FederationProjectStatus
	for i := range body.Statuses {
		if body.Statuses[i].ProjectID == project.ID {
			match = &body.Statuses[i]
			break
		}
	}
	// No binding at all → project is already standalone. Return the standalone
	// signal so the caller skips hub contact; the daemon leave call still runs
	// to finish any stale-credential cleanup (plain leave) or archive (--delete).
	if match == nil || match.Role == "standalone" {
		return spokeLeaveTarget{
			projectID:   project.ID,
			projectName: project.Name,
			standalone:  true,
		}, nil
	}
	// Hub-role binding → refuse with not_a_spoke (this command only handles
	// spoke teardown; hub disbanding is out of scope).
	if match.Role != string(db.FederationRoleSpoke) {
		return spokeLeaveTarget{}, &cli.Error{
			Message:  fmt.Sprintf("project %s is not a spoke", project.Name),
			Code:     "not_a_spoke",
			Kind:     cli.KindValidation,
			ExitCode: cli.ExitValidation,
		}
	}
	instanceUID, err := federationSpokeInstanceUID(a)
	if err != nil {
		return spokeLeaveTarget{}, err
	}
	return spokeLeaveTarget{
		projectID:     project.ID,
		projectName:   project.Name,
		hubURL:        strings.TrimRight(match.HubURL, "/"),
		hubProjectID:  match.HubProjectID,
		instanceUID:   instanceUID,
		allowInsecure: match.AllowInsecure,
	}, nil
}

// revokeSpokeEnrollmentsOnHub lists the hub's enrollments and revokes every
// active project-scoped one bound to this spoke instance and hub project.
// Zero active matches is success (already revoked) ONLY when no other active
// project-scoped enrollment authorizes the hub project: the spoke's instance
// UID can drift from the enrollment's (clone/import refresh, or an enroll
// created with an explicit --spoke-instance), and silently proceeding would
// strand a live token with hub access. That case aborts with the surviving
// enrollment IDs; --local-only is the explicit local-teardown escape. The
// surviving IDs may also be other spokes of a shared hub project — the abort
// names them so the operator decides. Matching GLOBAL enrollments
// (project_id NULL) are returned, not revoked: they may authorize the spoke's
// other projects on the hub, but they do keep authorizing the left project, so
// the caller warns about them. Any hub transport/auth failure aborts before
// local teardown and instructs the operator to retry with --local-only.
func revokeSpokeEnrollmentsOnHub(ctx context.Context, target spokeLeaveTarget, in hubAuthInputs) ([]int64, error) {
	cat, err := config.ReadDaemonCatalogAndAuthPolicy()
	if err != nil {
		return nil, err
	}
	auth, err := resolveHubAdminAuth(cat, in)
	if err != nil {
		return nil, err
	}
	hubClient, err := hubAdminClient(ctx, auth)
	if err != nil {
		return nil, federationLeaveHubError(err)
	}
	hub := cli.HubAPI(ctx, auth.url, hubClient)
	var list api.ListFederationEnrollmentsBody
	apiClient, err := kataclient.NewWithHTTPClient(hub.BaseURL, hub.Client)
	if err != nil {
		return nil, federationLeaveHubError(err)
	}
	callResp, callErr := apiClient.ListFederationEnrollmentsWithResponse(hub.Ctx)
	if callResp == nil {
		return nil, federationLeaveHubError(cli.ExternalCLITransportError(callResp, callErr))
	}
	if err := cli.ExternalCLIResponseError(callResp.StatusCode, callResp.Body, callErr); err != nil {
		if callResp.StatusCode == http.StatusUnauthorized || callResp.StatusCode == http.StatusForbidden || callResp.StatusCode == http.StatusNotFound {
			cli, ok := errors.AsType[*cli.Error](err)
			if !ok {
				return nil, federationLeaveHubError(err)
			}
			cli.Message = fmt.Sprintf("hub refused the enrollment list (%d): %s", callResp.StatusCode, cli.Message)
			hint := "the hub may require its administrator token"
			if strings.TrimSpace(in.hubTokenEnv) == "" {
				hint += "; pass --hub-token-env with that token"
			}
			if existing := strings.TrimSpace(cli.Hint); existing != "" {
				hint += "; " + existing
			}
			cli.Hint = hint
		}
		return nil, federationLeaveHubError(err)
	}
	if err := json.Unmarshal(callResp.Body, &list); err != nil {
		return nil, federationLeaveHubError(err)
	}
	var globals, matched, foreignScoped []int64
	for _, enrollment := range list.Enrollments {
		if enrollment.RevokedAt != nil {
			continue
		}
		if enrollment.ProjectID == nil {
			if enrollment.SpokeInstanceUID == target.instanceUID {
				globals = append(globals, enrollment.ID)
			}
			continue
		}
		if *enrollment.ProjectID != target.hubProjectID {
			continue
		}
		if enrollment.SpokeInstanceUID == target.instanceUID {
			matched = append(matched, enrollment.ID)
			continue
		}
		foreignScoped = append(foreignScoped, enrollment.ID)
	}
	if len(matched) == 0 && len(foreignScoped) > 0 {
		return nil, &cli.Error{
			Message: fmt.Sprintf(
				"no active enrollment matches this spoke's instance UID, but enrollment(s) %s still authorize hub project %d — the instance UID can change after a clone/import, or the enrollment may belong to another spoke instance; revoke the right one with `kata federation revoke <id>` on the hub, or rerun with --local-only to tear down locally without revoking",
				formatEnrollmentIDList(foreignScoped), target.hubProjectID),
			Code:     "leave_enrollment_uid_mismatch",
			Kind:     cli.KindConflict,
			ExitCode: cli.ExitConflict,
		}
	}
	for _, id := range matched {
		callResp, callErr := apiClient.RevokeFederationEnrollmentWithResponse(hub.Ctx, &generated.RevokeFederationEnrollmentRequestOptions{PathParams: &generated.RevokeFederationEnrollmentPath{EnrollmentID: id}})
		if callResp == nil {
			return nil, federationLeaveHubError(cli.ExternalCLITransportError(callResp, callErr))
		}
		if err := cli.ExternalCLIResponseError(callResp.StatusCode, callResp.Body, callErr); err != nil {
			return nil, federationLeaveHubError(err)
		}
	}
	return globals, nil
}

func formatEnrollmentIDList(ids []int64) string {
	parts := make([]string, 0, len(ids))
	for _, id := range ids {
		parts = append(parts, fmt.Sprintf("#%d", id))
	}
	return strings.Join(parts, ", ")
}

// abortFederationLeave releases a leave this command prepared and then could
// not carry to local teardown. It reports a failed release as a warning so the
// original error stays the command's result. The release runs even after an
// interrupt, under its own short deadline.
func abortFederationLeave(cmd *cobra.Command, a cli.DaemonAPI, projectID int64, disposition, actor, preparationID string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(a.Ctx), 10*time.Second)
	defer cancel()
	err := func() error {
		apiClient, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
		if err != nil {
			return err
		}
		callResp, callErr := apiClient.LeaveFederationReplicaWithResponse(ctx, &generated.LeaveFederationReplicaRequestOptions{PathParams: &generated.LeaveFederationReplicaPath{ProjectID: projectID}, Body: &generated.LeaveFederationReplicaBody{Disposition: &disposition, Actor: &actor, Abort: new(true), PreparationID: &preparationID}})
		if err := cli.ExternalCLITransportError(callResp, callErr); err != nil {
			return err
		}
		return cli.ExternalCLIResponseError(callResp.StatusCode, callResp.Body, callErr)
	}()
	if err != nil {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
			"warning: the daemon kept this leave pending, so rebind and join stay blocked until the leave finishes: %s\n",
			textsafe.Line(err.Error()))
	}
}

// federationLeaveHubError wraps a hub-side failure with guidance to retry the
// leave with --local-only, since the local teardown is intentionally not
// attempted when the hub revoke cannot complete.
func federationLeaveHubError(err error) error {
	if err == nil {
		return nil
	}
	if cli, ok := errors.AsType[*cli.Error](err); ok {
		hint := "rerun the same command with `--local-only` to tear down locally, then revoke on the hub later"
		if existing := strings.TrimSpace(cli.Hint); existing != "" {
			hint += "; " + existing
		}
		cli.Hint = hint
		return err
	}
	return fmt.Errorf("hub revoke failed: %w; rerun the same command with `--local-only` to tear down locally, then revoke on the hub later", err)
}

func confirmFederationLeave(cmd *cobra.Command, target spokeLeaveTarget, disposition string, localOnly, yes bool) error {
	if yes {
		return nil
	}
	action := "detach"
	if disposition == "archive" {
		action = "archive"
	}
	revokeNote := fmt.Sprintf("revoke the hub enrollment on %s, then ", textsafe.Line(target.hubURL))
	if localOnly {
		revokeNote = ""
	}
	prompt := fmt.Sprintf("This will %sleave federation for %q (%s). Continue? [y/N]: ",
		revokeNote, textsafe.Line(target.projectName), action)
	return cli.ResolveYesNo(cmd, prompt)
}

func printFederationLeave(cmd *cobra.Command, bs []byte) error {
	if cli.CurrentOutputMode() == cli.OutputJSON {
		var buf bytes.Buffer
		if err := cli.EmitJSON(&buf, jsontext.Value(bs)); err != nil {
			return err
		}
		_, err := fmt.Fprint(cmd.OutOrStdout(), buf.String())
		return err
	}
	var body api.LeaveFederationReplicaResultBody
	if err := json.Unmarshal(bs, &body); err != nil {
		return err
	}
	if cli.CurrentOutputMode() == cli.OutputAgent {
		return cli.WriteAgentKVRow(cmd.OutOrStdout(),
			cli.AgentRowField("project", body.Project.Name),
			cli.AgentRowField("disposition", body.Disposition),
			cli.AgentRowField("detached", strconv.FormatBool(body.Detached)),
			cli.AgentRowField("archived", strconv.FormatBool(body.Archived)),
		)
	}
	if cli.Flags.Quiet {
		return nil
	}
	if body.Archived {
		_, err := fmt.Fprintf(cmd.OutOrStdout(),
			"left federation and archived %s (restore with `kata projects restore id:%d`)\n",
			textsafe.Line(body.Project.Name), body.Project.ID)
		return err
	}
	if !body.Detached {
		// Idempotent resume: the daemon found no binding (it still cleans up
		// any stale hub credential), so nothing was left this time.
		_, err := fmt.Fprintf(cmd.OutOrStdout(),
			"project %s is already standalone\n", textsafe.Line(body.Project.Name))
		return err
	}
	_, err := fmt.Fprintf(cmd.OutOrStdout(),
		"left federation: %s is now a standalone local project\n", textsafe.Line(body.Project.Name))
	return err
}

func federationStatusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "show federation status",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			a, err := cli.DialDaemon(cmd.Context())
			if err != nil {
				return err
			}
			apiClient, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
			if err != nil {
				return err
			}
			var callResp *generated.GetFederationStatusResp
			var callErr error
			var versionErr error
			if cli.Flags.Project != "" {
				err := cli.RequireDaemonAPIVersion(a.Ctx, a.Client, a.BaseURL, cli.APIVersionFederationProjectLookup, "project federation status")
				if err != nil {
					var cliErr *cli.Error
					if errors.As(err, &cliErr) && cliErr.Code == "daemon_api_too_old" {
						versionErr = err
					} else {
						return err
					}
				}
				if versionErr == nil {
					project, err := readFederationProjectByName(a, cli.Flags.Project)
					if err != nil {
						return err
					}
					resp, err := apiClient.GetProjectFederationStatusWithResponse(a.Ctx, &generated.GetProjectFederationStatusRequestOptions{PathParams: &generated.GetProjectFederationStatusPath{ProjectID: project.ID}})
					callErr = err
					if resp != nil {
						callResp = &generated.GetFederationStatusResp{HTTPResponse: resp.HTTPResponse, StatusCode: resp.StatusCode, Body: resp.Body}
					}
				}
			}
			// Remove the old-daemon branch and its dedicated tests when the CLI's
			// documented minimum daemon API reaches 0.49.0.
			if cli.Flags.Project == "" || versionErr != nil {
				callResp, callErr = apiClient.GetFederationStatusWithResponse(a.Ctx, &generated.GetFederationStatusRequestOptions{})
			}
			if err := cli.ExternalCLITransportError(callResp, callErr); err != nil {
				return err
			}
			if err := cli.ExternalCLIResponseError(callResp.StatusCode, callResp.Body, callErr); err != nil {
				if versionErr != nil && (callResp.StatusCode == http.StatusForbidden || callResp.StatusCode == http.StatusNotFound) {
					return versionErr
				}
				return err
			}
			if cli.Flags.Project != "" {
				callResp.Body, err = filterFederationStatusProject(callResp.Body, cli.Flags.Project, versionErr != nil)
				if err != nil {
					return err
				}
			}
			bs, emitted, err := cli.EmitPassthrough(cmd, callResp.Body)
			if err != nil || emitted {
				return err
			}
			mode := cli.CurrentOutputMode()
			var body api.FederationStatusBody
			if err := json.Unmarshal(bs, &body); err != nil {
				return err
			}
			if mode == cli.OutputAgent {
				return printFederationStatusAgent(cmd, body)
			}
			return printFederationStatus(cmd, body)
		},
	}
}

func filterFederationStatusProject(body []byte, name string, filterByName bool) ([]byte, error) {
	response := make(map[string]jsontext.Value)
	if err := json.Unmarshal(body, &response); err != nil {
		return nil, err
	}
	var statuses []jsontext.Value
	if err := json.Unmarshal(response["statuses"], &statuses); err != nil {
		return nil, err
	}
	filtered := make([]jsontext.Value, 0, 1)
	for _, status := range statuses {
		var project struct {
			Name string `json:"project_name"`
		}
		if err := json.Unmarshal(status, &project); err != nil {
			return nil, err
		}
		if !filterByName || project.Name == name {
			filtered = append(filtered, status)
		}
	}
	if len(filtered) == 0 {
		return nil, &cli.Error{Message: fmt.Sprintf("no federation status for project %q", name), Kind: cli.KindNotFound, ExitCode: cli.ExitNotFound}
	}
	var err error
	response["statuses"], err = json.Marshal(filtered)
	if err != nil {
		return nil, err
	}
	return json.Marshal(response)
}

type federationJoinBundle struct {
	HubURL                 string                `json:"hub_url"`
	Certificate            string                `json:"certificate,omitempty"`
	HubProjectID           int64                 `json:"hub_project_id"`
	HubProjectUID          string                `json:"hub_project_uid"`
	ProjectName            string                `json:"project_name"`
	ReplayHorizonEventID   int64                 `json:"replay_horizon_event_id"`
	BaselineThroughEventID int64                 `json:"baseline_through_event_id"`
	Token                  string                `json:"token"`
	Capabilities           string                `json:"capabilities,omitempty"`
	DisplayCapabilities    string                `json:"-"`
	JoinCommand            string                `json:"join_command"`
	Actor                  string                `json:"actor,omitempty"`
	AllowInsecure          bool                  `json:"allow_insecure,omitzero"`
	PushEnabled            bool                  `json:"push_enabled,omitzero"`
	AdoptExisting          bool                  `json:"adopt_existing,omitzero"`
	Signing                *signingpolicy.Source `json:"-"`
}

var fetchFederationJoinMetadata = func(ctx context.Context, bundle federationJoinBundle) (api.ProjectFederationBody, error) {
	client, err := hubclient.NewClient(ctx, bundle.HubURL, bundle.Token,
		clientpkg.Opts{Timeout: cli.EnvHTTPTimeout(cli.BusyRetryBudget), AllowInsecure: bundle.AllowInsecure, FederationSigning: bundle.Signing, FederationCertificate: bundle.Certificate})
	if err != nil {
		return api.ProjectFederationBody{}, err
	}
	cli.ConfigureBusy(client.HTTPClient(), cli.EnvHTTPTimeout(cli.BusyRetryBudget), false)
	metadata, err := client.ProjectFederation(ctx, bundle.HubProjectID)
	if status, ok := errors.AsType[*hubclient.HubStatusError](err); ok && status.StatusCode == http.StatusTooManyRequests {
		return api.ProjectFederationBody{}, cli.APIErrFromBody(status.StatusCode, []byte(status.Body))
	}
	return metadata, err
}

func hydrateFederationJoinMetadata(ctx context.Context, bundle *federationJoinBundle) error {
	if bundle.HubProjectUID != "" && bundle.ReplayHorizonEventID > 0 {
		return nil
	}
	metadata, err := fetchFederationJoinMetadata(ctx, *bundle)
	if err != nil {
		return err
	}
	if bundle.HubProjectUID == "" {
		bundle.HubProjectUID = metadata.ProjectUID
	}
	if bundle.ReplayHorizonEventID <= 0 {
		bundle.ReplayHorizonEventID = metadata.ReplayHorizonEventID
	}
	if bundle.BaselineThroughEventID <= 0 {
		bundle.BaselineThroughEventID = metadata.BaselineThroughEventID
	}
	return nil
}

// resolveFederationProject offers kata init for a workspace with no project
// when cmd is set.
func resolveFederationProject(
	cmd *cobra.Command,
	a cli.DaemonAPI,
	args []string,
	createMissing bool,
	actor string,
) (cli.ProjectRef, error) {
	if len(args) > 0 {
		return cli.ResolveProjectSelector(a, args[0])
	}
	if projectName := strings.TrimSpace(cli.Flags.Project); projectName != "" {
		project, err := resolveFederationProjectByName(a, projectName)
		var cliErr *cli.Error
		if !createMissing || !errors.As(err, &cliErr) || cliErr.HTTPStatus != http.StatusNotFound || cliErr.Code != "project_not_initialized" {
			return project, err
		}
		return ensureFederationProjectByName(a, projectName, actor)
	}
	start, err := cli.ResolveStartPath(cli.Flags.Workspace)
	if err != nil {
		return cli.ProjectRef{}, err
	}
	return cli.OfferInit(cmd, a, start, cmd != nil, func() (cli.ProjectRef, error) {
		id, name, err := cli.ResolveProjectIDAndNameWithClient(a, start)
		return cli.ProjectRef{ID: id, Name: name}, err
	})
}

func resolveFederationProjectByName(a cli.DaemonAPI, name string) (cli.ProjectRef, error) {
	var resp struct {
		Project struct {
			ID   int64  `json:"id"`
			Name string `json:"name"`
		} `json:"project"`
	}
	apiClient, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
	if err != nil {
		return cli.ProjectRef{}, err
	}
	callResp, callErr := apiClient.ResolveProjectWithResponse(a.Ctx, &generated.ResolveProjectRequestOptions{Body: &generated.ResolveProjectBody{Name: &name}})
	if callResp == nil {
		return cli.ProjectRef{}, cli.ExternalCLITransportError(callResp, callErr)
	}
	if err := cli.ExternalCLIResponseError(callResp.StatusCode, callResp.Body, callErr); err != nil {
		return cli.ProjectRef{}, err
	}
	if err := json.Unmarshal(callResp.Body, &resp); err != nil {
		return cli.ProjectRef{}, err
	}
	return cli.ProjectRef{ID: resp.Project.ID, Name: resp.Project.Name}, nil
}

func readFederationProjectByName(a cli.DaemonAPI, name string) (cli.ProjectRef, error) {
	apiClient, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
	if err != nil {
		return cli.ProjectRef{}, err
	}
	callResp, callErr := apiClient.ReadProjectByNameWithResponse(a.Ctx, &generated.ReadProjectByNameRequestOptions{Query: &generated.ReadProjectByNameQuery{Name: name}})
	if callResp == nil {
		return cli.ProjectRef{}, cli.ExternalCLITransportError(callResp, callErr)
	}
	if err := cli.ExternalCLIResponseError(callResp.StatusCode, callResp.Body, callErr); err != nil {
		return cli.ProjectRef{}, err
	}
	if callResp.JSON200 == nil {
		return cli.ProjectRef{}, errors.New("missing project lookup response")
	}
	return cli.ProjectRef{ID: callResp.JSON200.Project.ID, Name: callResp.JSON200.Project.Name}, nil
}

func ensureFederationProjectByName(
	a cli.DaemonAPI, name, actor string,
) (cli.ProjectRef, error) {
	apiClient, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
	if err != nil {
		return cli.ProjectRef{}, err
	}
	callResp, callErr := apiClient.InitProjectWithResponse(a.Ctx, &generated.InitProjectRequestOptions{Body: &generated.InitProjectBody{Name: &name, Actor: &actor}})
	if callResp == nil {
		return cli.ProjectRef{}, cli.ExternalCLITransportError(callResp, callErr)
	}
	bs := callResp.Body
	if callResp.StatusCode >= 300 {
		return cli.ProjectRef{}, cli.APIErrFromBody(callResp.StatusCode, bs)
	}
	var resp struct {
		Project struct {
			ID   int64  `json:"id"`
			Name string `json:"name"`
		} `json:"project"`
	}
	if err := json.Unmarshal(bs, &resp); err != nil {
		return cli.ProjectRef{}, err
	}
	return cli.ProjectRef{ID: resp.Project.ID, Name: resp.Project.Name}, nil
}

func enableAndReadFederationMetadata(a cli.DaemonAPI, projectID int64, actor string) (api.ProjectFederationBody, error) {
	var metadata api.ProjectFederationBody
	apiClient, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
	if err != nil {
		return api.ProjectFederationBody{}, err
	}
	callResp, callErr := apiClient.EnableProjectFederationWithResponse(a.Ctx, &generated.EnableProjectFederationRequestOptions{PathParams: &generated.EnableProjectFederationPath{ProjectID: projectID}, Body: &generated.EnableProjectFederationBody{Actor: &actor}})
	if callResp == nil {
		return api.ProjectFederationBody{}, cli.ExternalCLITransportError(callResp, callErr)
	}
	if err := cli.ExternalCLIResponseError(callResp.StatusCode, callResp.Body, callErr); err != nil {
		return api.ProjectFederationBody{}, err
	}
	if err := json.Unmarshal(callResp.Body, &metadata); err != nil {
		return api.ProjectFederationBody{}, err
	}
	return metadata, nil
}

func printFederationEnable(cmd *cobra.Command, metadata api.ProjectFederationBody) error {
	if cli.CurrentOutputMode() == cli.OutputJSON {
		return cli.EmitJSON(cmd.OutOrStdout(), metadata)
	}
	if cli.CurrentOutputMode() == cli.OutputAgent {
		return cli.WriteAgentKVRow(cmd.OutOrStdout(),
			cli.AgentRowField("project", metadata.ProjectName),
			cli.AgentRowField("project_id", strconv.FormatInt(metadata.ProjectID, 10)),
			cli.AgentRowField("replay_horizon", strconv.FormatInt(metadata.ReplayHorizonEventID, 10)),
			cli.AgentRowField("baseline_through", strconv.FormatInt(metadata.BaselineThroughEventID, 10)),
		)
	}
	if cli.Flags.Quiet {
		return nil
	}
	_, err := fmt.Fprintf(cmd.OutOrStdout(), "enabled federation for %s\n", textsafe.Line(metadata.ProjectName))
	return err
}

func printFederationEnrollment(
	cmd *cobra.Command,
	projectName string,
	spokeInstance string,
	enrollment api.FederationEnrollmentOut,
	bundle federationJoinBundle,
) error {
	if enrollment.Join != nil && enrollment.Join.JoinCommand != "" {
		// A signing hub can advertise a different external origin. The
		// operator's pin only applies to the origin selected for enrollment.
		origin, err := httpurl.CanonicalHTTPOrigin(bundle.HubURL)
		joinOrigin, joinErr := httpurl.CanonicalHTTPOrigin(enrollment.Join.HubURL)
		if err != nil || joinErr != nil || origin != joinOrigin {
			bundle.Certificate = ""
		}
		bundle.HubURL = enrollment.Join.HubURL
		bundle.AllowInsecure = enrollment.Join.AllowInsecure
		bundle.JoinCommand = joinCommandWithInvokedBinary(enrollment.Join.JoinCommand)
	} else {
		bundle.JoinCommand = federationJoinCommand(bundle)
	}
	bundle.JoinCommand = joincommand.WithCertificate(bundle.JoinCommand, bundle.Certificate)
	enrollment.Join = nil // The CLI exposes its own join bundle with the invoked binary name.
	if cli.CurrentOutputMode() == cli.OutputJSON {
		return cli.EmitJSON(cmd.OutOrStdout(), struct {
			Enrollment api.FederationEnrollmentOut `json:"enrollment"`
			Join       federationJoinBundle        `json:"join"`
		}{Enrollment: enrollment, Join: bundle})
	}
	if cli.CurrentOutputMode() == cli.OutputAgent {
		if err := cli.WriteAgentKVRow(cmd.OutOrStdout(),
			cli.AgentRowField("project", projectName),
			cli.AgentRowField("spoke_instance", spokeInstance),
			cli.AgentRowField("enrollment_id", strconv.FormatInt(enrollment.ID, 10)),
		); err != nil {
			return err
		}
		if bundle.JoinCommand == "" {
			if err := cli.WriteAgentKVRow(cmd.OutOrStdout(), cli.AgentRowField("join_command", "")); err != nil {
				return err
			}
			return cli.WriteAgentKVRow(cmd.OutOrStdout(), cli.AgentRowField(
				"note", "join command unavailable: incomplete or invalid enrollment data; use --json to inspect join details",
			))
		}
		return cli.WriteAgentKVRow(cmd.OutOrStdout(), cli.AgentRowField("join_command", bundle.JoinCommand))
	}
	if bundle.JoinCommand == "" {
		// Preserve the issued credential so the operator can finish joining manually.
		if _, err := fmt.Fprintln(cmd.OutOrStdout(), "join command unavailable: incomplete or invalid enrollment data; use the details below to join manually"); err != nil {
			return err
		}
		return cli.EmitJSON(cmd.OutOrStdout(), bundle)
	}

	if cli.Flags.Quiet {
		return nil
	}
	_, err := fmt.Fprintf(cmd.OutOrStdout(), "enrolled %s for %s\njoin: %s\n",
		textsafe.Line(spokeInstance), textsafe.Line(projectName), bundle.JoinCommand)
	return err
}

func printFederationEnrollments(cmd *cobra.Command, bs []byte) error {
	if cli.CurrentOutputMode() == cli.OutputJSON {
		var buf bytes.Buffer
		if err := cli.EmitJSON(&buf, jsontext.Value(bs)); err != nil {
			return err
		}
		_, err := fmt.Fprint(cmd.OutOrStdout(), buf.String())
		return err
	}
	var body api.ListFederationEnrollmentsBody
	if err := json.Unmarshal(bs, &body); err != nil {
		return err
	}
	if cli.CurrentOutputMode() == cli.OutputAgent {
		for _, enrollment := range body.Enrollments {
			state := "active"
			if enrollment.RevokedAt != nil {
				state = "revoked"
			}
			project := "*"
			if enrollment.ProjectID != nil {
				project = strconv.FormatInt(*enrollment.ProjectID, 10)
			}
			_, displayCaps, err := normalizeFederationCapabilities(enrollment.Capabilities)
			if err != nil {
				return err
			}
			if err := cli.WriteAgentKVRow(cmd.OutOrStdout(),
				cli.AgentRowField("id", strconv.FormatInt(enrollment.ID, 10)),
				cli.AgentRowField("spoke_instance", enrollment.SpokeInstanceUID),
				cli.AgentRowField("spoke_name", enrollment.SpokeName),
				cli.AgentRowField("project", project),
				cli.AgentRowField("capabilities", displayCaps),
				cli.AgentRowField("state", state),
			); err != nil {
				return err
			}
		}
		return nil
	}
	if cli.Flags.Quiet {
		return nil
	}
	for _, enrollment := range body.Enrollments {
		state := "active"
		if enrollment.RevokedAt != nil {
			state = "revoked"
		}
		project := "*"
		if enrollment.ProjectID != nil {
			project = strconv.FormatInt(*enrollment.ProjectID, 10)
		}
		_, displayCaps, err := normalizeFederationCapabilities(enrollment.Capabilities)
		if err != nil {
			return err
		}
		spoke := textsafe.Line(enrollment.SpokeInstanceUID)
		if enrollment.SpokeName != "" {
			spoke += " (" + textsafe.Line(enrollment.SpokeName) + ")"
		}
		if _, err := fmt.Fprintf(cmd.OutOrStdout(), "#%d %s project: %s capabilities: %s %s\n",
			enrollment.ID, spoke, project, displayCaps, state); err != nil {
			return err
		}
	}
	return nil
}

func printFederationRevoke(cmd *cobra.Command, bs []byte) error {
	if cli.CurrentOutputMode() == cli.OutputJSON {
		var buf bytes.Buffer
		if err := cli.EmitJSON(&buf, jsontext.Value(bs)); err != nil {
			return err
		}
		_, err := fmt.Fprint(cmd.OutOrStdout(), buf.String())
		return err
	}
	var body api.RevokeFederationEnrollmentBody
	if err := json.Unmarshal(bs, &body); err != nil {
		return err
	}
	if cli.CurrentOutputMode() == cli.OutputAgent {
		return cli.WriteAgentKVRow(cmd.OutOrStdout(),
			cli.AgentRowField("id", strconv.FormatInt(body.ID, 10)),
			cli.AgentRowField("revoked", strconv.FormatBool(body.Revoked)),
		)
	}
	if cli.Flags.Quiet {
		return nil
	}
	_, err := fmt.Fprintf(cmd.OutOrStdout(), "revoked federation enrollment #%d\n", body.ID)
	return err
}

// warnFederationJoinPush says what a join without --push left in effect. It
// reads the daemon's answer, because an older daemon leaves push on.
func warnFederationJoinPush(w io.Writer, bs []byte, tokenCanPush bool) error {
	var body api.CreateFederationReplicaResponseBody
	if err := json.Unmarshal(bs, &body); err != nil {
		return err
	}
	name := textsafe.Line(body.Project.Name)
	if body.Binding.PushEnabled {
		_, err := fmt.Fprintf(w, "warning: push is still ON for %s and local edits go to the hub; upgrade and restart this daemon, then join again without --push\n", name)
		return err
	}
	switch {
	case body.PushTurnedOff:
		if _, err := fmt.Fprintf(w, "warning: push was on for %s and is now OFF; the project only receives and refuses local edits. Join again with --push to turn it back on\n", name); err != nil {
			return err
		}
	case tokenCanPush:
		if _, err := fmt.Fprintf(w, "warning: push is off for %s; the project only receives and refuses local edits. Join again with --push to send edits to the hub\n", name); err != nil {
			return err
		}
	}
	if body.UnsentChangeCount == 0 {
		return nil
	}
	_, err := fmt.Fprintf(w, "unsent changes: %d; they stay on this computer and go to the hub when you join with --push\n", body.UnsentChangeCount)
	return err
}

func printFederationJoin(cmd *cobra.Command, bs []byte) error {
	if cli.CurrentOutputMode() == cli.OutputJSON {
		var buf bytes.Buffer
		if err := cli.EmitJSON(&buf, jsontext.Value(bs)); err != nil {
			return err
		}
		_, err := fmt.Fprint(cmd.OutOrStdout(), buf.String())
		return err
	}
	var body api.CreateFederationReplicaResponseBody
	if err := json.Unmarshal(bs, &body); err != nil {
		return err
	}
	if cli.CurrentOutputMode() == cli.OutputAgent {
		return cli.WriteAgentKVRow(cmd.OutOrStdout(),
			cli.AgentRowField("project", body.Project.Name),
			cli.AgentRowField("project_id", strconv.FormatInt(body.Project.ID, 10)),
			cli.AgentRowField("push_enabled", strconv.FormatBool(body.Binding.PushEnabled)),
			cli.AgentRowField("push_turned_off", strconv.FormatBool(body.PushTurnedOff)),
			cli.AgentRowField("unsent_changes", strconv.FormatInt(body.UnsentChangeCount, 10)),
			cli.AgentRowField("adopted", strconv.FormatBool(body.Adopted)),
			cli.AgentRowField("adoption_snapshots", strconv.FormatInt(body.AdoptionSnapshotCount, 10)),
			agentMovedIssues(body.MovedIssues),
		)
	}
	if cli.Flags.Quiet {
		return nil
	}
	if body.Adopted {
		_, err := fmt.Fprintf(cmd.OutOrStdout(),
			"adopted existing project %s into federation\nqueued %d issue snapshots for hub push; closing records were kept; other local history from before the join was removed\nfuture edits remain local-first; acquire leases only for exclusive coordination\n",
			textsafe.Line(body.Project.Name), body.AdoptionSnapshotCount)
		if err != nil {
			return err
		}
		return printMovedIssues(cmd, body.MovedIssues)
	}
	if _, err := fmt.Fprintf(cmd.OutOrStdout(), "joined federation project %s (push-enabled: %t)\n",
		textsafe.Line(body.Project.Name), body.Binding.PushEnabled); err != nil {
		return err
	}
	return printMovedIssues(cmd, body.MovedIssues)
}

func normalizeFederationCapabilities(raw string) (internalCaps, displayCaps string, err error) {
	capabilities, err := hubclient.NormalizeCapabilities(raw)
	if err != nil {
		return "", "", &cli.Error{
			Message:  err.Error(),
			Kind:     cli.KindValidation,
			ExitCode: cli.ExitValidation,
		}
	}
	return capabilities.API, capabilities.Display, nil
}

func federationCapabilitiesContain(capabilities, want string) bool {
	for part := range strings.SplitSeq(capabilities, ",") {
		if strings.TrimSpace(part) == want {
			return true
		}
	}
	return false
}

func validateFederationJoinCapabilities(capabilities string, pushEnabled bool) error {
	if !federationCapabilitiesContain(capabilities, "pull") {
		return &cli.Error{
			Message:  "federation join requires pull capability",
			Kind:     cli.KindValidation,
			ExitCode: cli.ExitValidation,
		}
	}
	if pushEnabled && !federationCapabilitiesContain(capabilities, "push") {
		return &cli.Error{
			Message:  "federation join --push requires push capability",
			Kind:     cli.KindValidation,
			ExitCode: cli.ExitValidation,
		}
	}
	return nil
}

func federationJoinCommand(bundle federationJoinBundle) string {
	command := joincommand.Build(api.FederationJoinInstructions{
		HubURL: bundle.HubURL, HubProjectID: bundle.HubProjectID, HubProjectUID: bundle.HubProjectUID,
		ProjectName: bundle.ProjectName, ReplayHorizonEventID: bundle.ReplayHorizonEventID,
		BaselineThroughEventID: bundle.BaselineThroughEventID, Token: bundle.Token, Actor: bundle.Actor,
		Capabilities: bundle.Capabilities, PushEnabled: bundle.PushEnabled,
		AdoptExisting: bundle.AdoptExisting, AllowInsecure: bundle.AllowInsecure,
	}, false)
	if command == "" {
		return ""
	}
	return joinCommandWithInvokedBinary(command)
}

func joinCommandWithInvokedBinary(command string) string {
	return cli.ShellQuote(invokedKataCommand()) + strings.TrimPrefix(command, "kata")
}

func invokedKataCommand() string {
	if len(os.Args) == 0 || strings.TrimSpace(os.Args[0]) == "" {
		return "kata"
	}
	return filepath.Base(os.Args[0])
}

func federationQuarantineCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "quarantine",
		Short: "manage federation quarantines",
	}
	cmd.AddCommand(
		federationQuarantineListCmd(),
		federationQuarantineShowCmd(),
		federationQuarantineSkipCmd(),
		federationQuarantineRetryCmd(),
	)
	return cmd
}

type federationQuarantineView struct {
	ProjectID   int64  `json:"project_id"`
	ProjectUID  string `json:"project_uid"`
	ProjectName string `json:"project_name"`
	api.FederationQuarantineSummary
}

func federationQuarantineListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "list active federation quarantines",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			body, err := loadFederationStatus(cmd.Context())
			if err != nil {
				return err
			}
			rows := federationQuarantineViews(body)
			if cli.Flags.Quiet {
				return nil
			}
			switch cli.CurrentOutputMode() {
			case cli.OutputJSON:
				return cli.EmitJSON(cmd.OutOrStdout(), struct {
					Quarantines []federationQuarantineView `json:"quarantines"`
				}{Quarantines: rows})
			case cli.OutputAgent:
				return printFederationQuarantineListAgent(cmd, rows)
			default:
				return printFederationQuarantineList(cmd, rows)
			}
		},
	}
}

func federationQuarantineShowCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "show <id>",
		Short: "show one active federation quarantine",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := parseFederationQuarantineID(args[0])
			if err != nil {
				return err
			}
			body, err := loadFederationStatus(cmd.Context())
			if err != nil {
				return err
			}
			row, err := federationQuarantineViewByID(body, id)
			if err != nil {
				return err
			}
			if cli.Flags.Quiet {
				return nil
			}
			switch cli.CurrentOutputMode() {
			case cli.OutputJSON:
				return cli.EmitJSON(cmd.OutOrStdout(), row)
			case cli.OutputAgent:
				return printFederationQuarantineShowAgent(cmd, row)
			default:
				return printFederationQuarantineShow(cmd, row)
			}
		},
	}
}

func parseFederationQuarantineID(raw string) (int64, error) {
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return 0, &cli.Error{
			Message:  "quarantine id must be a positive integer",
			Kind:     cli.KindValidation,
			ExitCode: cli.ExitValidation,
		}
	}
	return id, nil
}

func loadFederationStatus(ctx context.Context) (api.FederationStatusBody, error) {
	a, err := cli.DialDaemon(ctx)
	if err != nil {
		return api.FederationStatusBody{}, err
	}
	var body api.FederationStatusBody
	apiClient, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
	if err != nil {
		return api.FederationStatusBody{}, err
	}
	callResp, callErr := apiClient.GetFederationStatusWithResponse(a.Ctx, &generated.GetFederationStatusRequestOptions{})
	if callResp == nil {
		return api.FederationStatusBody{}, cli.ExternalCLITransportError(callResp, callErr)
	}
	if err := cli.ExternalCLIResponseError(callResp.StatusCode, callResp.Body, callErr); err != nil {
		return api.FederationStatusBody{}, err
	}
	if err := json.Unmarshal(callResp.Body, &body); err != nil {
		return api.FederationStatusBody{}, err
	}
	return body, nil
}

func federationQuarantineViews(body api.FederationStatusBody) []federationQuarantineView {
	rows := make([]federationQuarantineView, 0)
	for _, status := range body.Statuses {
		if cli.Flags.Project != "" && status.ProjectName != cli.Flags.Project {
			continue
		}
		for _, quarantine := range status.ActiveQuarantines {
			rows = append(rows, federationQuarantineView{
				ProjectID:                   status.ProjectID,
				ProjectUID:                  status.ProjectUID,
				ProjectName:                 status.ProjectName,
				FederationQuarantineSummary: quarantine,
			})
		}
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].ProjectName != rows[j].ProjectName {
			return rows[i].ProjectName < rows[j].ProjectName
		}
		return rows[i].ID < rows[j].ID
	})
	return rows
}

func federationQuarantineViewByID(body api.FederationStatusBody, id int64) (federationQuarantineView, error) {
	for _, row := range federationQuarantineViews(body) {
		if row.ID == id {
			return row, nil
		}
	}
	return federationQuarantineView{}, &cli.Error{
		Message:  fmt.Sprintf("federation quarantine %d not found", id),
		Code:     "federation_quarantine_not_found",
		Kind:     cli.KindNotFound,
		ExitCode: cli.ExitNotFound,
	}
}

func printFederationQuarantineList(cmd *cobra.Command, rows []federationQuarantineView) error {
	if len(rows) == 0 {
		_, err := fmt.Fprintln(cmd.OutOrStdout(), "no active federation quarantines")
		return err
	}
	for _, row := range rows {
		if _, err := fmt.Fprintf(cmd.OutOrStdout(),
			"%s: quarantine #%d %s events %d-%d (%d events) at %s (%s)\n",
			textsafe.Line(row.ProjectName),
			row.ID,
			textsafe.Line(row.Direction),
			row.FirstEventID,
			row.LastEventID,
			len(row.EventUIDs),
			row.CreatedAt.UTC().Format(time.RFC3339),
			textsafe.Line(row.Error)); err != nil {
			return err
		}
	}
	return nil
}

func printFederationQuarantineListAgent(cmd *cobra.Command, rows []federationQuarantineView) error {
	if _, err := fmt.Fprintf(cmd.OutOrStdout(), "OK federation-quarantine-list count=%d\n", len(rows)); err != nil {
		return err
	}
	for _, row := range rows {
		if err := cli.WriteAgentKVRow(cmd.OutOrStdout(),
			cli.AgentRowField("project", row.ProjectName),
			cli.AgentRowField("project_id", strconv.FormatInt(row.ProjectID, 10)),
			cli.AgentRowField("quarantine_id", strconv.FormatInt(row.ID, 10)),
			cli.AgentRowField("direction", row.Direction),
			cli.AgentRowField("first_event", strconv.FormatInt(row.FirstEventID, 10)),
			cli.AgentRowField("last_event", strconv.FormatInt(row.LastEventID, 10)),
			cli.AgentRowField("event_count", strconv.Itoa(len(row.EventUIDs))),
			cli.AgentRowField("created_at", row.CreatedAt.UTC().Format(time.RFC3339)),
			cli.AgentRowField("error", row.Error),
		); err != nil {
			return err
		}
	}
	return nil
}

func printFederationQuarantineShow(cmd *cobra.Command, row federationQuarantineView) error {
	if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%s\nquarantine #%d\n", textsafe.Line(row.ProjectName), row.ID); err != nil {
		return err
	}
	lines := []string{
		"direction: " + textsafe.Line(row.Direction),
		fmt.Sprintf("events: %d-%d (%d events)", row.FirstEventID, row.LastEventID, len(row.EventUIDs)),
		"created at: " + row.CreatedAt.UTC().Format(time.RFC3339),
		"error: " + textsafe.Line(row.Error),
	}
	for _, line := range lines {
		if _, err := fmt.Fprintf(cmd.OutOrStdout(), "  %s\n", line); err != nil {
			return err
		}
	}
	for _, uid := range row.EventUIDs {
		if _, err := fmt.Fprintf(cmd.OutOrStdout(), "  event uid: %s\n", textsafe.Line(uid)); err != nil {
			return err
		}
	}
	return nil
}

func printFederationQuarantineShowAgent(cmd *cobra.Command, row federationQuarantineView) error {
	if _, err := fmt.Fprintf(cmd.OutOrStdout(), "OK federation-quarantine-show quarantine_id=%d\n", row.ID); err != nil {
		return err
	}
	if err := cli.WriteAgentKVRow(cmd.OutOrStdout(),
		cli.AgentRowField("project", row.ProjectName),
		cli.AgentRowField("project_id", strconv.FormatInt(row.ProjectID, 10)),
		cli.AgentRowField("direction", row.Direction),
		cli.AgentRowField("first_event", strconv.FormatInt(row.FirstEventID, 10)),
		cli.AgentRowField("last_event", strconv.FormatInt(row.LastEventID, 10)),
		cli.AgentRowField("event_count", strconv.Itoa(len(row.EventUIDs))),
		cli.AgentRowField("created_at", row.CreatedAt.UTC().Format(time.RFC3339)),
		cli.AgentRowField("error", row.Error),
	); err != nil {
		return err
	}
	for _, uid := range row.EventUIDs {
		if err := cli.WriteAgentKVRow(cmd.OutOrStdout(), cli.AgentRowField("event_uid", uid)); err != nil {
			return err
		}
	}
	return nil
}

func federationQuarantineSkipCmd() *cobra.Command {
	var confirm string
	var reason string
	cmd := &cobra.Command{
		Use:   "skip <id>",
		Short: "skip a quarantined federation batch",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := parseFederationQuarantineID(args[0])
			if err != nil {
				return err
			}
			expected := fmt.Sprintf("SKIP FEDERATION BATCH %d", id)
			confirm, err := cli.ResolveConfirm(cmd, confirm, expected,
				fmt.Sprintf("Type %q to skip this federation batch: ", expected))
			if err != nil {
				return err
			}
			return runFederationQuarantineAction(cmd.Context(), cmd, id, "skip", confirm, reason)
		},
	}
	cmd.Flags().StringVar(&confirm, "confirm", "", "exact confirmation string")
	cmd.Flags().StringVar(&reason, "reason", "", "skip reason")
	return cmd
}

func federationQuarantineRetryCmd() *cobra.Command {
	var confirm string
	var reason string
	cmd := &cobra.Command{
		Use:   "retry <id>",
		Short: "release a quarantined federation push batch for retry",
		Long: "Release a quarantined push batch without advancing the push cursor.\n" +
			"The same local events remain pending and are sent again on the next sync.\n" +
			"Inspect active batches first with `kata federation quarantine list` and " +
			"`kata federation quarantine show <id>`.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := parseFederationQuarantineID(args[0])
			if err != nil {
				return err
			}
			expected := fmt.Sprintf("RETRY FEDERATION BATCH %d", id)
			confirm, err := cli.ResolveConfirm(cmd, confirm, expected,
				fmt.Sprintf("Type %q to retry this federation batch: ", expected))
			if err != nil {
				return err
			}
			return runFederationQuarantineAction(cmd.Context(), cmd, id, "retry", confirm, reason)
		},
	}
	cmd.Flags().StringVar(&confirm, "confirm", "", "exact confirmation string")
	cmd.Flags().StringVar(&reason, "reason", "", "retry reason")
	return cmd
}

// runFederationQuarantineAction applies one of the two operator decisions for
// an active push quarantine. Skip advances past the rejected batch; retry
// releases the batch without advancing the cursor so the events can be sent
// again on the next sync.
func runFederationQuarantineAction(ctx context.Context, cmd *cobra.Command, id int64, action, confirm, reason string) error {
	a, err := cli.DialDaemon(ctx)
	if err != nil {
		return err
	}
	var body api.FederationStatusBody
	apiClient, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
	if err != nil {
		return err
	}
	callResp, callErr := apiClient.GetFederationStatusWithResponse(a.Ctx, &generated.GetFederationStatusRequestOptions{})
	if callResp == nil {
		return cli.ExternalCLITransportError(callResp, callErr)
	}
	if err := cli.ExternalCLIResponseError(callResp.StatusCode, callResp.Body, callErr); err != nil {
		return err
	}
	if err := json.Unmarshal(callResp.Body, &body); err != nil {
		return err
	}
	projectID, err := federationProjectForQuarantine(body, id)
	if err != nil {
		return err
	}
	actor, _ := cli.ResolveActor(ctx, cli.Flags.As, nil)
	var bs []byte
	if action == "retry" {
		callResp, callErr := apiClient.RetryFederationQuarantineWithResponse(a.Ctx, &generated.RetryFederationQuarantineRequestOptions{PathParams: &generated.RetryFederationQuarantinePath{ProjectID: projectID, QuarantineID: id}, Header: &generated.RetryFederationQuarantineHeaders{XKataConfirm: &confirm}, Body: &generated.RetryFederationQuarantineBody{Actor: actor, Reason: &reason}})
		if callResp == nil {
			return cli.ExternalCLITransportError(callResp, callErr)
		}
		if err := cli.ExternalCLIResponseError(callResp.StatusCode, callResp.Body, callErr); err != nil {
			return err
		}
		bs = callResp.Body
	} else {
		callResp, callErr := apiClient.SkipFederationQuarantineWithResponse(a.Ctx, &generated.SkipFederationQuarantineRequestOptions{PathParams: &generated.SkipFederationQuarantinePath{ProjectID: projectID, QuarantineID: id}, Header: &generated.SkipFederationQuarantineHeaders{XKataConfirm: &confirm}, Body: &generated.SkipFederationQuarantineBody{Actor: actor, Reason: &reason}})
		if callResp == nil {
			return cli.ExternalCLITransportError(callResp, callErr)
		}
		if err := cli.ExternalCLIResponseError(callResp.StatusCode, callResp.Body, callErr); err != nil {
			return err
		}
		bs = callResp.Body
	}
	mode := cli.CurrentOutputMode()
	if mode == cli.OutputJSON {
		var buf bytes.Buffer
		if err := cli.EmitJSON(&buf, jsontext.Value(bs)); err != nil {
			return err
		}
		_, err := fmt.Fprint(cmd.OutOrStdout(), buf.String())
		return err
	}
	if cli.Flags.Quiet {
		return nil
	}
	if mode == cli.OutputAgent {
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "OK federation-quarantine-%s id=%d\n", action, id)
		return err
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "quarantine #%d %s\n", id, federationQuarantineActionResult(action))
	return err
}

func federationQuarantineActionResult(action string) string {
	if action == "retry" {
		return "released for retry"
	}
	return "skipped"
}

func federationProjectForQuarantine(body api.FederationStatusBody, id int64) (int64, error) {
	row, err := federationQuarantineViewByID(body, id)
	if err != nil {
		return 0, err
	}
	return row.ProjectID, nil
}

func printFederationStatus(cmd *cobra.Command, body api.FederationStatusBody) error {
	out := cmd.OutOrStdout()
	if len(body.Statuses) == 0 {
		_, err := fmt.Fprintln(out, "no federation bindings")
		return err
	}
	for i, status := range body.Statuses {
		if i > 0 {
			if _, err := fmt.Fprintln(out); err != nil {
				return err
			}
		}
		if _, err := fmt.Fprintf(out, "%s\n", textsafe.Line(status.ProjectName)); err != nil {
			return err
		}
		lines := []string{
			fmt.Sprintf("role: %s", textsafe.Line(status.Role)),
			fmt.Sprintf("enabled: %t", status.Enabled),
			fmt.Sprintf("push-enabled: %t", status.PushEnabled),
			fmt.Sprintf("pull cursor: %d", status.PullCursorEventID),
			fmt.Sprintf("push cursor: %d", status.PushCursorEventID),
			fmt.Sprintf("pending push: %d", status.PendingPushCount),
			fmt.Sprintf("last successful sync: %s", formatFederationStatusTime(status.LastSuccessfulSyncAt)),
			fmt.Sprintf("last error: %s", formatFederationStatusError(status.LastErrorAt, status.LastError)),
			fmt.Sprintf("live leases: %d", status.LiveClaimCount),
			fmt.Sprintf("pending leases: %d", status.PendingClaimCount),
			fmt.Sprintf("enrollments: %d", status.EnrollmentCount),
			fmt.Sprintf("active quarantine: %d", status.ActiveQuarantineCount),
			fmt.Sprintf("reset blocker: %s", formatFederationResetBlocker(status.ResetBlocker)),
			fmt.Sprintf("unresolved violations: %d", status.UnresolvedViolationCount),
			fmt.Sprintf("recent violations: %d", status.RecentViolationCount),
		}
		if status.HubURL != "" {
			lines = append(lines, "hub: "+textsafe.Line(status.HubURL))
		}
		if status.HubCatalog != "" {
			lines = append(lines, "hub catalog: "+textsafe.Line(status.HubCatalog))
		}
		if status.ProviderStatus != "" {
			provider := formatProviderStatus(status.ProviderStatus)
			if federationprovider.Status(status.ProviderStatus) == federationprovider.StatusReleased && status.Role == "spoke" {
				provider = "released; retry federation leave to finish local teardown"
			}
			lines = append(lines, "provider: "+provider)
		}
		if status.RootSigningKey != "" {
			lines = append(lines, "root signing key: "+formatRootSigningKeyStatus(status))
		}
		if status.RelayCheckpointError != "" {
			lines = append(lines, "relay checkpoint: not measured; "+textsafe.Line(status.RelayCheckpointError))
		}
		if status.RelayCheckpointCapacity > 0 {
			lines = append(lines, federationRelayCapacityLines(status)...)
		}
		if status.Embedding != nil {
			lines = append(lines, federationEmbeddingLines(status.Embedding)...)
		}
		if status.CredentialExpiresAt != nil {
			lines = append(lines, "access expires: "+formatFederationStatusTime(status.CredentialExpiresAt))
		}
		if status.HistoryStartsAt != nil {
			lines = append(lines, "history on this spoke starts on "+status.HistoryStartsAt.UTC().Format(time.DateOnly)+" UTC")
		}
		if status.SyncRetry != nil {
			lines = append(lines, "sync retry: "+formatFederationSyncRetry(*status.SyncRetry, status.ProviderStatus != ""))
		}
		if status.Reconciliation != nil {
			lines = append(lines, "reconciliation: "+formatFederationReconciliation(*status.Reconciliation))
		}
		for _, line := range lines {
			if _, err := fmt.Fprintf(out, "  %s\n", line); err != nil {
				return err
			}
		}
		for _, violation := range status.RecentViolations {
			if _, err := fmt.Fprintf(out, "  recent violation: %s %s by %s on spoke %s at %s (%s)\n",
				textsafe.Line(violation.ShortID),
				textsafe.Line(violation.OffendingEventType),
				textsafe.Line(authorname.Display(violation.Actor)),
				textsafe.Line(violation.OffendingOriginInstanceUID),
				violation.At.UTC().Format(time.RFC3339),
				textsafe.Line(violation.Reason)); err != nil {
				return err
			}
		}
		for _, quarantine := range status.ActiveQuarantines {
			if _, err := fmt.Fprintf(out, "  quarantine #%d: %s events %d-%d at %s (%s)\n",
				quarantine.ID,
				textsafe.Line(quarantine.Direction),
				quarantine.FirstEventID,
				quarantine.LastEventID,
				quarantine.CreatedAt.UTC().Format(time.RFC3339),
				textsafe.Line(quarantine.Error)); err != nil {
				return err
			}
		}
	}
	return nil
}

// formatFederationSyncRetry describes a binding's retry schedule. A refused
// manually joined spoke also learns how to retry at once; a provider-managed
// spoke's provider line already says what to do.
func formatFederationReconciliation(rec api.FederationConfigReconciliationStatus) string {
	parts := []string{textsafe.Line(rec.State)}
	if category := strings.TrimSpace(rec.LastErrorCategory); category != "" {
		if rec.LastErrorStatus != 0 {
			parts = append(parts, fmt.Sprintf("%s (%d)", textsafe.Line(category), rec.LastErrorStatus))
		} else {
			parts = append(parts, textsafe.Line(category))
		}
	}
	if rec.NextAttemptAt != nil {
		parts = append(parts, "next attempt "+rec.NextAttemptAt.UTC().Format(time.RFC3339))
	}
	return strings.Join(parts, "; ")
}

func formatFederationSyncRetry(retry api.FederationSyncRetry, providerManaged bool) string {
	reason := textsafe.Line(retry.Reason)
	switch retry.Reason {
	case "refused":
		reason = "hub refused the credential"
	case "unavailable":
		reason = "hub unavailable"
		if retry.HTTPStatus == 0 {
			reason = "no answer from hub"
		}
	case "relay_cross_project_links":
		reason = "relay hub refused cross-project links"
	}
	attempts := "attempts"
	if retry.Failures == 1 {
		attempts = "attempt"
	}
	if retry.HTTPStatus != 0 {
		reason = fmt.Sprintf("%s (%d)", reason, retry.HTTPStatus)
	}
	// A project held only by its hub's cooldown has made no attempt of its
	// own, and that cooldown holds only its downloads.
	next := "next attempt"
	if retry.Failures > 0 {
		reason = fmt.Sprintf("%s on %d %s", reason, retry.Failures, attempts)
	} else {
		next = "next download attempt"
	}
	line := fmt.Sprintf("%s; %s %s", reason, next, retry.NextAttemptAt.UTC().Format(time.RFC3339))
	if retry.Reason == "refused" && !providerManaged {
		// A new credential resets the schedule; a hub-side grant waits for
		// the next attempt.
		line += "; to retry now, enroll again on the hub and run the join command it prints"
	}
	return line
}

func formatProviderStatus(status string) string {
	switch federationprovider.Status(status) {
	case federationprovider.StatusApprovalRequired:
		return "waiting for project approval"
	case federationprovider.StatusSignInRequired:
		return "sign in through the configured credential provider"
	case federationprovider.StatusDenied:
		return "denied by the credential provider; retrying automatically; grant access on the hub to resume"
	case "pending":
		return "waiting for the credential provider to approve the request; sync resumes automatically"
	case "cleanup_pending":
		return "cleanup pending; retry federation leave when the provider is available"
	case federationprovider.StatusReleased:
		return "released; remove the federation mapping from config.toml"
	default:
		return textsafe.Line(status)
	}
}

func formatFederationStatusTime(t *time.Time) string {
	if t == nil {
		return "never"
	}
	return t.UTC().Format(time.RFC3339)
}

func formatFederationStatusError(at *time.Time, msg *string) string {
	if msg == nil || *msg == "" {
		return "none"
	}
	if at == nil {
		return textsafe.Line(*msg)
	}
	return at.UTC().Format(time.RFC3339) + " " + textsafe.Line(*msg)
}

func formatRootSigningKeyStatus(status api.FederationProjectStatus) string {
	if status.RootSigningKey != "unavailable" {
		return textsafe.Line(status.RootSigningKey)
	}
	return fmt.Sprintf("unavailable; restore federation-root.key and restart the daemon, or run kata federation root-key repin --project id:%d", status.ProjectID)
}

// federationRelayCapacityLines reports how close a root hub project is to the
// relay checkpoint capacity that bounds new relay enrollments and resets.
func federationRelayCapacityLines(status api.FederationProjectStatus) []string {
	lines := []string{fmt.Sprintf("relay checkpoint: %s of %s", formatMiB(status.RelayCheckpointBytes), formatMiB(status.RelayCheckpointCapacity))}
	switch {
	case status.RelayCheckpointBytes > status.RelayCheckpointCapacity:
		lines = append(lines, "warning: relay checkpoint exceeds capacity; new relay enrollments and resets are refused until issues are purged")
	case status.RelayCheckpointBytes*10 >= status.RelayCheckpointCapacity*9:
		lines = append(lines, "warning: relay checkpoint is within 10% of capacity; purge issues the project no longer needs before new relays are refused")
	}
	return lines
}

func formatMiB(bytes int64) string {
	return fmt.Sprintf("%.1f MiB", float64(bytes)/float64(1<<20))
}

func formatFederationResetBlocker(blocker string) string {
	if blocker == "" {
		return "none"
	}
	return textsafe.Line(blocker)
}

func federationReconciliationAgentFields(rec *api.FederationConfigReconciliationStatus) (state, errCategory, errStatus, nextAttempt string) {
	if rec == nil {
		return "", "", "", ""
	}
	state = rec.State
	errCategory = strings.TrimSpace(rec.LastErrorCategory)
	if rec.LastErrorStatus != 0 {
		errStatus = strconv.Itoa(rec.LastErrorStatus)
	}
	if rec.NextAttemptAt != nil {
		nextAttempt = rec.NextAttemptAt.UTC().Format(time.RFC3339)
	}
	return state, errCategory, errStatus, nextAttempt
}

func printFederationStatusAgent(cmd *cobra.Command, body api.FederationStatusBody) error {
	out := cmd.OutOrStdout()
	if _, err := fmt.Fprintf(out, "OK federation-status count=%d\n", len(body.Statuses)); err != nil {
		return err
	}
	for _, status := range body.Statuses {
		var checkpointBytes, checkpointCapacity string
		if status.RelayCheckpointCapacity > 0 {
			checkpointBytes = strconv.FormatInt(status.RelayCheckpointBytes, 10)
			checkpointCapacity = strconv.FormatInt(status.RelayCheckpointCapacity, 10)
		}
		checkpointError := status.RelayCheckpointError
		var historyStartsAt string
		if status.HistoryStartsAt != nil {
			historyStartsAt = formatFederationStatusTime(status.HistoryStartsAt)
		}
		var retryReason, retryStatus, retryFailures, retryNext string
		if retry := status.SyncRetry; retry != nil {
			retryReason, retryStatus, retryFailures = retry.Reason, strconv.Itoa(retry.HTTPStatus), strconv.Itoa(retry.Failures)
			retryNext = retry.NextAttemptAt.UTC().Format(time.RFC3339)
		}
		recState, recError, recStatus, recNext := federationReconciliationAgentFields(status.Reconciliation)
		if err := cli.WriteAgentKVRow(out,
			cli.AgentRowField("project", status.ProjectName),
			cli.AgentRowField("role", status.Role),
			cli.AgentRowField("provider", status.ProviderStatus),
			cli.AgentRowField("access_expires", formatFederationStatusTime(status.CredentialExpiresAt)),
			cli.AgentRowField("enabled", strconv.FormatBool(status.Enabled)),
			cli.AgentRowField("push_enabled", strconv.FormatBool(status.PushEnabled)),
			cli.AgentRowField("pull_cursor", strconv.FormatInt(status.PullCursorEventID, 10)),
			cli.AgentRowField("push_cursor", strconv.FormatInt(status.PushCursorEventID, 10)),
			cli.AgentRowField("pending_push", strconv.FormatInt(status.PendingPushCount, 10)),
			cli.AgentRowField("last_sync", formatFederationStatusTime(status.LastSuccessfulSyncAt)),
			cli.AgentRowField("last_error", formatFederationStatusError(status.LastErrorAt, status.LastError)),
			cli.AgentRowField("live_leases", strconv.FormatInt(status.LiveClaimCount, 10)),
			cli.AgentRowField("pending_leases", strconv.FormatInt(status.PendingClaimCount, 10)),
			cli.AgentRowField("enrollments", strconv.FormatInt(status.EnrollmentCount, 10)),
			cli.AgentRowField("active_quarantine", strconv.FormatInt(status.ActiveQuarantineCount, 10)),
			cli.AgentRowField("reset_blocker", formatFederationResetBlocker(status.ResetBlocker)),
			cli.AgentOptionalRowField("history_starts_at", &historyStartsAt),
			cli.AgentOptionalRowField("reconciliation", &recState),
			cli.AgentOptionalRowField("reconciliation_error", &recError),
			cli.AgentOptionalRowField("reconciliation_status", &recStatus),
			cli.AgentOptionalRowField("reconciliation_next_attempt", &recNext),
			cli.AgentOptionalRowField("sync_retry", &retryReason),
			cli.AgentOptionalRowField("sync_retry_status", &retryStatus),
			cli.AgentOptionalRowField("sync_retry_failures", &retryFailures),
			cli.AgentOptionalRowField("sync_retry_next_attempt", &retryNext),
			cli.AgentOptionalRowField("root_signing_key", &status.RootSigningKey),
			cli.AgentOptionalRowField("relay_checkpoint_bytes", &checkpointBytes),
			cli.AgentOptionalRowField("relay_checkpoint_capacity_bytes", &checkpointCapacity),
			cli.AgentOptionalRowField("relay_checkpoint_error", &checkpointError),
			cli.AgentRowField("unresolved_violations", strconv.FormatInt(status.UnresolvedViolationCount, 10)),
			cli.AgentRowField("recent_violations", strconv.FormatInt(status.RecentViolationCount, 10)),
			cli.AgentOptionalRowField("hub_url", &status.HubURL),
			cli.AgentOptionalRowField("hub_catalog", &status.HubCatalog),
		); err != nil {
			return err
		}
		if status.Embedding != nil {
			e := status.Embedding
			counts := e.ArtifactCounts()
			producer := "none"
			if e.Producer != nil {
				producer = e.Producer.ProducerInstanceUID
			}
			if err := cli.WriteAgentKVRow(out,
				cli.AgentRowField("embedding_project", status.ProjectName),
				cli.AgentRowField("state", e.State),
				cli.AgentRowField("reason", formatFederationStatusError(nil, &e.Reason)),
				cli.AgentRowField("last_error", formatFederationStatusError(nil, &e.LastError)),
				cli.AgentRowField("producer", producer),
				cli.AgentRowField("generated", strconv.Itoa(counts["generated"])),
				cli.AgentRowField("reused", strconv.Itoa(counts["reused"])),
				cli.AgentRowField("incompatible", strconv.Itoa(counts["incompatible"])),
				cli.AgentRowField("stored_unindexed", strconv.Itoa(counts["stored_unindexed"])),
				cli.AgentRowField("retained", strconv.Itoa(len(e.Artifacts))),
				cli.AgentRowField("limit", strconv.Itoa(e.ArtifactLimit)),
				cli.AgentRowField("limited", strconv.FormatBool(e.Limited)),
			); err != nil {
				return err
			}
		}
		for _, violation := range status.RecentViolations {
			if err := cli.WriteAgentKVRow(out,
				cli.AgentRowField("violation_issue", violation.ShortID),
				cli.AgentRowField("event", violation.OffendingEventType),
				cli.AgentRowField("actor", authorname.Display(violation.Actor)),
				cli.AgentRowField("offending_instance", violation.OffendingOriginInstanceUID),
				cli.AgentRowField("at", violation.At.UTC().Format(time.RFC3339)),
				cli.AgentRowField("reason", violation.Reason),
			); err != nil {
				return err
			}
		}
		for _, quarantine := range status.ActiveQuarantines {
			if err := cli.WriteAgentKVRow(out,
				cli.AgentRowField("quarantine_id", strconv.FormatInt(quarantine.ID, 10)),
				cli.AgentRowField("direction", quarantine.Direction),
				cli.AgentRowField("first_event", strconv.FormatInt(quarantine.FirstEventID, 10)),
				cli.AgentRowField("last_event", strconv.FormatInt(quarantine.LastEventID, 10)),
				cli.AgentRowField("created_at", quarantine.CreatedAt.UTC().Format(time.RFC3339)),
				cli.AgentRowField("error", quarantine.Error),
			); err != nil {
				return err
			}
		}
	}
	return nil
}
