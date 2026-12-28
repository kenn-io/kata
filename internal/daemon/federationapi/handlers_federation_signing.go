package federationapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/daemon/replica"
	"go.kenn.io/kata/internal/federationsigning/signingpolicy"
	"go.kenn.io/kata/internal/httpurl"
)

// requireSigningSourceAuthority admits only the daemon owner to select
// daemon filesystem or environment secrets as signing sources.
func requireSigningSourceAuthority(ctx context.Context) error {
	_, attributed := httpd.PrincipalFromContext(ctx)
	if httpd.WebSessionAuthenticated(ctx) || httpd.InsecureReadonlyRequest(ctx) ||
		httpd.UnauthenticatedPrivateNetworkRequest(ctx) ||
		(!attributed && !httpd.OwnerLocalTransport(ctx)) || httpd.EnsureTokenAdminAllowed(ctx) != nil {
		return api.NewError(http.StatusForbidden, "federation_signing_admin_forbidden",
			"signing configuration requires daemon owner authority", "", nil)
	}
	return nil
}

func registerFederationSigningHandlers(humaAPI huma.API, cfg httpd.Config) {
	huma.Register(humaAPI, huma.Operation{
		OperationID: "configureFederationSigning",
		Method:      http.MethodPost,
		Path:        "/api/v1/federation/replicas/{project_uid}/actions/configure-signing",
	}, func(ctx context.Context, in *api.ConfigureFederationSigningRequest) (*struct{}, error) {
		if err := requireSigningSourceAuthority(ctx); err != nil {
			return nil, err
		}
		// Rejoin rewrites the whole credential under this lock; holding it keeps
		// a concurrent rejoin from restoring the previous signing selection.
		replica.EnsureFederationReplicaMu.Lock()
		defer replica.EnsureFederationReplicaMu.Unlock()
		store := cfg.FederationCredentialStore()
		current, found, err := store.FederationCredential(ctx, in.ProjectUID)
		if err != nil {
			return nil, httpd.InternalAPIError(err)
		}
		if !found {
			return nil, api.NewError(http.StatusNotFound, "federation_credential_not_found",
				"active federation credential not found", "", nil)
		}
		if current.LeavePending {
			return nil, api.NewError(http.StatusConflict, "federation_leave_pending",
				"federation leave is pending", "", nil)
		}
		hubURL := in.Body.HubURL
		if hubURL == "" {
			hubURL = current.HubURL
		}
		canonical, err := httpurl.CanonicalHTTPBaseURL(hubURL)
		if err != nil {
			return nil, api.NewError(http.StatusBadRequest, "validation", "invalid signing hub URL", "", nil)
		}
		if in.Body.KeyFile != "" && !daemonKeyPath(in.Body.KeyFile) {
			return nil, api.NewError(http.StatusBadRequest, "validation",
				"key_file must be an absolute or ~/ path on the daemon", "", nil)
		}
		source := signingpolicy.Source{
			KeyID: in.Body.KeyID, KeyFile: in.Body.KeyFile, KeyEnv: in.Body.KeyEnv, HubURL: canonical,
		}
		if err := signingpolicy.ValidatePolicy(canonical,
			[]signingpolicy.Key{{Source: source, EnrollmentID: 1}}); err != nil {
			return nil, api.NewError(http.StatusBadRequest, "validation",
				"invalid or unavailable federation signing source on the daemon", "", nil)
		}
		replacer, ok := store.(config.FederationCredentialReplacer)
		if !ok {
			return nil, httpd.InternalAPIError(fmt.Errorf("credential store does not support exact replacement"))
		}
		replacement := current
		replacement.Signing = &source
		err = replacer.ReplaceFederationCredential(ctx, config.FederationCredentialReplacement{
			ProjectUID: in.ProjectUID, Expected: current, Replacement: replacement,
		})
		if errors.Is(err, config.ErrFederationCredentialConflict) {
			return nil, api.NewError(http.StatusConflict, "federation_credential_conflict",
				"federation credential changed; retry signing configuration", "", nil)
		}
		if err != nil {
			return nil, httpd.InternalAPIError(err)
		}
		if cfg.FederationWake != nil {
			cfg.FederationWake()
		}
		return nil, nil
	})
}

// daemonKeyPath reports whether a request names a key file independently of
// the daemon's working directory. ~/ is the daemon user's home.
func daemonKeyPath(path string) bool {
	return path == "~" || strings.HasPrefix(path, "~/") || filepath.IsAbs(path)
}
