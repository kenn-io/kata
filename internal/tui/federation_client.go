package tui

import (
	"context"
	"fmt"
	"strings"

	clientpkg "go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/config"
	hubfederation "go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/tui/tuiclient"
)

func newHubAdminClient(ctx context.Context, target daemonTarget) (*tuiclient.Client, daemonTarget, error) {
	hubToken, err := federationHubTargetToken(target)
	if err != nil {
		return nil, daemonTarget{}, err
	}
	resolved := target.resolved
	if resolved.Source == clientpkg.DaemonSourceUnknown && target.Name != "" {
		resolved, err = resolveDaemonTarget(ctx, target)
		if err == nil && !target.Local {
			var selectedBaseURL string
			selectedBaseURL, err = normalizeRemoteURLForTUI(
				target.URL, target.resolved.AllowInsecure,
			)
			if err == nil && selectedBaseURL != resolved.BaseURL {
				err = fmt.Errorf("daemon %q url changed from %q to %q",
					target.Name, selectedBaseURL, resolved.BaseURL)
			}
			resolved.AllowInsecure = resolved.AllowInsecure || target.resolved.AllowInsecure
		}
	} else if resolved.BaseURL == "" {
		resolved.BaseURL, err = normalizeRemoteURLForTUI(target.URL, resolved.AllowInsecure)
		resolved.Source = clientpkg.DaemonSourceInjected
	}
	if err != nil {
		return nil, daemonTarget{}, err
	}
	if !target.Local {
		// Federation hub credentials are an origin-specific trust boundary.
		// Named resolution supplies exact endpoint metadata, but its ordinary
		// global auth override belongs to daemon switching and must never replace
		// the catalog credential sent to a hub. Injected credential-free targets
		// retain only the global transport trust decision, never its token.
		resolved.Token = hubToken
		if resolved.Source == clientpkg.DaemonSourceInjected {
			resolved.TrustPrivateNetwork = resolved.TrustPrivateNetwork ||
				config.ResolvedBearerTrustPrivateNetwork()
		}
		resolved.BaseURL, err = normalizeRemoteURLForTUI(resolved.BaseURL, resolved.AllowInsecure)
		if err != nil {
			return nil, daemonTarget{}, err
		}
	}
	target.resolved = resolved
	endpoint := resolved.BaseURL
	if target.Local {
		target.URL = ""
	} else {
		target.URL = endpoint
	}
	hc, err := newHTTPClientForTUI(ctx, endpoint, target, clientOptsNormal)
	if err != nil {
		return nil, daemonTarget{}, err
	}
	c := tuiclient.NewClient(endpoint, hc)
	if target.Local && endpoint == clientpkg.UnixBase {
		c.SetReconnect(localHTTPClientRefreshForTarget(endpoint, target))
	} else {
		c.SetReconnect(nil)
	}
	return c, target, nil
}

// federationHubTargetToken resolves only the credential attached to the
// selected hub target. In particular, KATA_AUTH_TOKEN authenticates the local
// daemon and is never a fallback or override for a catalog hub.
func federationHubTargetToken(target daemonTarget) (string, error) {
	return (config.CatalogDaemonConfig{
		Name: daemonTargetDisplay(target), Token: target.Token,
		TokenFile: target.TokenFile, TokenEnv: target.TokenEnv,
	}).ClientToken()
}

func validateFederationHubTargetCredential(target daemonTarget) error {
	_, err := federationHubTargetToken(target)
	return err
}

func newHubEnrollmentClient(
	ctx context.Context,
	hubURL string,
	token string,
	allowInsecure bool,
	certificates ...string,
) (federationEnrollmentAPI, error) {
	endpoint, err := normalizeRemoteURLForTUI(hubURL, allowInsecure)
	if err != nil {
		return nil, err
	}
	return hubfederation.NewClient(ctx, endpoint, token, clientpkg.Opts{
		Timeout: tuiclient.HTTPTimeout(), AllowInsecure: allowInsecure,
		FederationCertificate: strings.Join(certificates, "\n"),
	})
}
