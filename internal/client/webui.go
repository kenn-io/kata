package client

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"

	"github.com/doordash-oss/oapi-codegen-dd/v3/pkg/runtime"
	"go.kenn.io/kata/pkg/client/generated"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemonruntime"
	kitdaemon "go.kenn.io/kit/daemon"
)

var errRemoteWebUILoginRequired = errors.New("remote web UI login required")

// PrepareWebUIOptions selects the browser gateway or an explicitly named
// daemon target.
type PrepareWebUIOptions struct {
	WorkspaceStart   string
	DaemonName       string
	RequireWebAssets bool
}

// PreparedWebUI is a validated daemon target ready for resolution and launch.
// Runtime is populated only for a local target; configured remotes use login.
type PreparedWebUI struct {
	HostCatalog         *config.DaemonConfig
	BaseURL             string
	ConfiguredRemote    bool
	DaemonName          string
	AllowInsecure       bool
	TrustPrivateNetwork bool
	Client              *http.Client
	AnonymousClient     *http.Client
	Runtime             DiscoveredWebRuntime
}

// WebUILaunch is the validated browser target selected by OpenWebUI.
type WebUILaunch struct {
	PublicURL string
}

// WebUIOpener hands a credential-safe launch request to the platform browser
// launcher.
type WebUIOpener func(context.Context, WebUILaunch) error

// PrepareWebUI resolves and probes the selected daemon and validates local
// browser runtime metadata.
func PrepareWebUI(ctx context.Context, opts PrepareWebUIOptions) (PreparedWebUI, error) {
	if opts.RequireWebAssets {
		ctx = context.WithValue(ctx, requireWebAssetsKey{}, true)
	}
	resolved, err := resolveWebUIHostTarget(ctx, opts)
	if err != nil {
		return PreparedWebUI{}, err
	}
	baseURL := resolved.BaseURL
	configuredRemote := resolved.ConfiguredRemote()
	allowInsecure := resolved.AllowInsecure
	httpClient, err := NewHTTPClientForResolved(ctx, resolved, Opts{Timeout: DefaultHTTPTimeout})
	if err != nil {
		return PreparedWebUI{}, err
	}
	prepared := PreparedWebUI{
		BaseURL: baseURL, ConfiguredRemote: configuredRemote, AllowInsecure: allowInsecure,
		DaemonName:          strings.TrimSpace(opts.DaemonName),
		TrustPrivateNetwork: resolved.TrustPrivateNetwork, Client: httpClient,
	}
	if configuredRemote {
		if err := validateWebLoginTarget(baseURL, prepared.TrustPrivateNetwork, allowInsecure); err != nil {
			return PreparedWebUI{}, err
		}
		if _, err := validatedWebBaseURL(baseURL, true); err != nil {
			return PreparedWebUI{}, err
		}
		anonymousClient, err := NewHTTPClientForTarget(ctx, baseURL, TargetAuth{
			TrustPrivateNetwork: prepared.TrustPrivateNetwork,
			AllowInsecure:       allowInsecure,
		}, Opts{
			Timeout: DefaultHTTPTimeout,
		})
		if err != nil {
			return PreparedWebUI{}, err
		}
		prepared.AnonymousClient = anonymousClient
		return prepared, nil
	}

	if resolved.LocalProfile != nil {
		prepared.DaemonName = ""
		if resolved.profileConfig != nil {
			prepared.HostCatalog = resolved.profileConfig.Config
		}
	}
	var dataDir string
	if resolved.LocalProfile != nil {
		dataDir = resolved.LocalProfile.DataDir
	} else {
		namespace, err := daemonruntime.NewNamespace()
		if err != nil {
			return PreparedWebUI{}, err
		}
		dataDir = namespace.DataDir
	}
	runtimeInfo, err := discoverWebRuntimeForBaseURL(ctx, dataDir, baseURL, resolved.Address)
	if err != nil {
		return PreparedWebUI{}, err
	}
	prepared.Runtime = runtimeInfo
	return prepared, nil
}

func resolveWebUIHostTarget(
	ctx context.Context, opts PrepareWebUIOptions,
) (ResolvedDaemon, error) {
	selection, err := InspectSelection(ctx, opts.WorkspaceStart, opts.DaemonName)
	if err != nil {
		return ResolvedDaemon{}, err
	}
	if selection.Resolved.ConfiguredRemote() && selection.Resolved.UnixSocket != "" {
		return ResolvedDaemon{}, errors.New("browser access to a configured Unix API socket is not supported; open the daemon's web UI address (kata daemon status on its host shows it) in a browser, or run kata ui --daemon NAME for a catalog entry whose url is HTTP(S)")
	}
	if opts.DaemonName != "" {
		return EnsureResolvedNamed(ctx, opts.DaemonName)
	}
	if selection.Profile != nil {
		return EnsureLocalProfileSelection(ctx, selection)
	}
	running, err := EnsureLocalRunningTarget(ctx)
	if err != nil {
		return ResolvedDaemon{}, err
	}
	source := DaemonSourceLocalRuntime
	if value, ok := ctx.Value(BaseURLKey{}).(string); ok && value != "" {
		source = DaemonSourceInjected
	}
	return resolvedForRunning(source, "", running).withGlobalAuth(), nil
}

func discoverWebRuntimeForBaseURL(ctx context.Context, dataDir, baseURL, address string) (DiscoveredWebRuntime, error) {
	records, err := (kitdaemon.RuntimeStore{Dir: dataDir}).List()
	if err != nil {
		return DiscoveredWebRuntime{}, fmt.Errorf("list daemon runtime records: %w", err)
	}
	for _, record := range records {
		if address != "" && record.Endpoint().ConfigAddress() != address {
			continue
		}
		if !daemonruntime.RuntimeRecordWorthProbing(record) {
			continue
		}
		candidate, info, ok := probeAddress(ctx, record.Endpoint().ConfigAddress())
		if !ok || candidate != baseURL {
			continue
		}
		// A stale record can share an endpoint another daemon now owns. An
		// unverifiable record must prove it is that daemon by its PID.
		if info.PID != record.PID && (info.PID != 0 || !daemonruntime.RuntimeProcessAlive(record)) {
			continue
		}
		discovered, err := DiscoverWebRuntime(record)
		if err != nil {
			return DiscoveredWebRuntime{}, fmt.Errorf("validate browser runtime metadata: %w", err)
		}
		return discovered, nil
	}
	return DiscoveredWebRuntime{}, errors.New("live daemon did not publish matching browser runtime metadata")
}

// OpenWebUI opens owner-local loopback targets directly and selects login for
// authenticated browser listeners.
func OpenWebUI(
	ctx context.Context,
	prepared PreparedWebUI,
	returnPath string,
	opener WebUIOpener,
) error {
	if opener == nil {
		return errors.New("web UI opener is required")
	}
	normalized, err := normalizeWebUIReturnPath(returnPath)
	if err != nil {
		return err
	}
	if prepared.ConfiguredRemote {
		if err := validateWebLoginTarget(
			prepared.BaseURL, prepared.TrustPrivateNetwork, prepared.AllowInsecure,
		); err != nil {
			return err
		}
		base, err := validatedWebBaseURL(prepared.BaseURL, false)
		if err != nil {
			return err
		}
		anonymousOrigin, err := probeAnonymousReadonlyWebUI(
			ctx, prepared.AnonymousClient, base, prepared.TrustPrivateNetwork, prepared.AllowInsecure,
		)
		if errors.Is(err, errRemoteWebUILoginRequired) {
			if anonymousOrigin == nil {
				return errors.New("remote daemon did not advertise a usable canonical browser origin")
			}
			target := webLaunchURL(anonymousOrigin)
			fragment := url.Values{"login": {"1"}, "return_path": {normalized}}
			if prepared.DaemonName != "" {
				fragment.Set("direct", "1")
			}
			target += "#" + fragment.Encode()
			return opener(ctx, WebUILaunch{PublicURL: target})
		}
		if err != nil {
			return err
		}
		if anonymousOrigin == nil {
			return errors.New("remote daemon did not advertise a usable browser origin")
		}
		target := webLaunchURLAt(anonymousOrigin, normalized)
		if prepared.DaemonName != "" {
			target += "#direct=1"
		}
		return opener(ctx, WebUILaunch{PublicURL: target})
	}
	if err := validateLocalWebRuntime(prepared.Runtime); err != nil {
		return err
	}
	base, err := validatedWebBaseURL(prepared.Runtime.Origin, false)
	if err != nil {
		return err
	}
	if runtimeHasCapability(prepared.Runtime, "loopback") ||
		runtimeHasCapability(prepared.Runtime, "readonly") ||
		runtimeHasCapability(prepared.Runtime, "proxy") {
		target := webLaunchURLAt(base, normalized)
		if prepared.DaemonName != "" {
			target += "#" + url.Values{"daemon": {prepared.DaemonName}}.Encode()
		}
		return opener(ctx, WebUILaunch{PublicURL: target})
	}
	target := webLaunchURL(base)
	fragment := url.Values{"login": {"1"}, "return_path": {normalized}}
	if prepared.DaemonName != "" {
		fragment.Set("daemon", prepared.DaemonName)
	}
	target += "#" + fragment.Encode()
	return opener(ctx, WebUILaunch{PublicURL: target})
}

func probeAnonymousReadonlyWebUI(
	ctx context.Context,
	client *http.Client,
	base *url.URL,
	trustPrivateNetwork, allowInsecure bool,
) (*url.URL, error) {
	if client == nil {
		return nil, errors.New("remote web UI probe requires an anonymous HTTP client")
	}
	probeClient := *client
	probeClient.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}
	apiClient, err := generated.NewDefaultClient(base.Scheme+"://"+base.Host, runtime.WithHTTPClient(webUIProbeDoer{client: &probeClient}))
	if err != nil {
		return nil, fmt.Errorf("build anonymous web UI probe: %w", err)
	}
	result, callErr := apiClient.ReadUISnapshotWithResponse(ctx, &generated.ReadUISnapshotRequestOptions{Query: &generated.ReadUISnapshotQuery{View: new("all-open"), IncludeGraph: new(false), IncludeHistory: new(false), Limit: new(int64(1))}}, func(_ context.Context, request *http.Request) error {
		request.Header.Set("Accept", "application/json")
		return nil
	})
	if result == nil {
		return nil, fmt.Errorf("probe anonymous web UI: %w", callErr)
	}
	response := result.HTTPResponse
	if response.StatusCode == http.StatusUnauthorized {
		canonicalOrigin := response.Header.Get(daemonruntime.WebOriginHeader)
		if canonicalOrigin == "" {
			return nil, errors.New("remote daemon did not advertise its canonical browser origin")
		}
		if err := validateWebLoginTarget(canonicalOrigin, trustPrivateNetwork, allowInsecure); err != nil {
			return nil, err
		}
		origin, err := validatedWebBaseURL(canonicalOrigin, false)
		if err != nil {
			return nil, err
		}
		switch response.Header.Get(daemonruntime.WebAuthenticationHeader) {
		case "loopback":
			if !isLoopbackWebOrigin(origin) {
				return nil, errors.New("remote daemon advertised loopback authentication on a non-loopback origin")
			}
			return origin, nil
		case "proxy":
			return origin, nil
		case "login":
			return origin, errRemoteWebUILoginRequired
		default:
			return nil, errors.New("remote daemon did not advertise a usable browser authentication mode")
		}
	}
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("probe anonymous web UI returned HTTP %d", response.StatusCode)
	}
	var snapshot struct {
		Capabilities struct {
			Writable bool   `json:"writable"`
			Updates  string `json:"updates"`
		} `json:"capabilities"`
		Origin string `json:"origin"`
	}
	if err := json.Unmarshal(result.Body, &snapshot); err != nil {
		return nil, errors.New("anonymous web UI snapshot was invalid")
	}
	if snapshot.Capabilities.Writable || snapshot.Capabilities.Updates != "poll" {
		return nil, errors.New("remote daemon does not advertise anonymous read-only web access")
	}
	if err := validateWebLoginTarget(snapshot.Origin, trustPrivateNetwork, allowInsecure); err != nil {
		return nil, err
	}
	origin, err := validatedWebBaseURL(snapshot.Origin, false)
	if err != nil {
		return nil, err
	}
	return origin, nil
}

func validateWebLoginTarget(baseURL string, trustPrivateNetwork, allowInsecure bool) error {
	_, err := bearerPolicyFor(trustPrivateNetwork, allowInsecure).OriginForBaseURL(baseURL)
	return err
}

func isLoopbackWebOrigin(origin *url.URL) bool {
	host := origin.Hostname()
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func runtimeHasCapability(runtimeInfo DiscoveredWebRuntime, wanted string) bool {
	return slices.Contains(runtimeInfo.Capabilities, wanted)
}

func validateLocalWebRuntime(runtimeInfo DiscoveredWebRuntime) error {
	if _, err := validatedWebBaseURL(runtimeInfo.Origin, false); err != nil {
		return err
	}
	if runtimeHasCapability(runtimeInfo, "loopback") ||
		runtimeHasCapability(runtimeInfo, "readonly") ||
		runtimeHasCapability(runtimeInfo, "proxy") ||
		runtimeHasCapability(runtimeInfo, "login") {
		return nil
	}
	return errors.New("browser runtime does not advertise a supported authentication mode")
}

func validatedWebBaseURL(value string, allowPath bool) (*url.URL, error) {
	parsed, err := url.Parse(value)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") ||
		parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, errors.New("browser origin metadata is invalid")
	}
	if !allowPath && parsed.Path != "" {
		return nil, errors.New("browser target URL path prefixes are unsupported")
	}
	if allowPath && parsed.Path != "" &&
		(strings.Contains(parsed.Path, `\`) || path.Clean(parsed.Path) != parsed.Path) {
		return nil, errors.New("browser target URL is invalid")
	}
	return parsed, nil
}

func normalizeWebUIReturnPath(value string) (string, error) {
	if value == "" {
		return "/kata", nil
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.IsAbs() || parsed.Host != "" || parsed.User != nil ||
		parsed.Fragment != "" || !strings.HasPrefix(parsed.Path, "/") || strings.HasPrefix(parsed.Path, "//") {
		return "", errors.New("web UI return path must be a same-origin absolute path")
	}
	return parsed.RequestURI(), nil
}

func webLaunchURL(base *url.URL) string {
	return webLaunchURLAt(base, "/kata")
}

func webLaunchURLAt(base *url.URL, returnPath string) string {
	launchURL := *base
	targetPath, rawQuery, _ := strings.Cut(returnPath, "?")
	launchURL.Path = strings.TrimRight(launchURL.Path, "/") + targetPath
	launchURL.RawPath = ""
	launchURL.RawQuery = rawQuery
	launchURL.Fragment = ""
	launchURL.RawFragment = ""
	return launchURL.String()
}

type webUIProbeDoer struct{ client *http.Client }

func (d webUIProbeDoer) Do(ctx context.Context, request *http.Request) (*http.Response, error) {
	response, err := d.client.Do(request.WithContext(ctx)) //nolint:gosec // G704: generated snapshot route uses the validated operator-configured daemon origin.
	if err != nil {
		return nil, err
	}
	limit := int64(1 << 20)
	if response.StatusCode != http.StatusOK {
		limit = 16 << 10
	}
	response.Body = webUIProbeBody{Reader: io.LimitReader(response.Body, limit), Closer: response.Body}
	return response, nil
}

type webUIProbeBody struct {
	io.Reader
	io.Closer
}
