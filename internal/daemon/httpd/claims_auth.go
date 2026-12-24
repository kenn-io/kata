package httpd

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"net/http"
	"strings"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/teammate"
	"go.kenn.io/kata/internal/teammate/selection"
)

// ClaimPrincipal is who a claim request acts for, and how the daemon
// authenticated them.
type ClaimPrincipal struct {
	db.ClaimPrincipal
	IdentityToken    bool
	Enrollment       bool
	Federation       *FederationPrincipal
	OwnerAuthority   bool
	RequestPrincipal *Principal
}

const hostClaimClientKind = "host:v1"

// ResolveClaimPrincipal authenticates a claim action from the request identity
// or, when allowEnrollment is set, a federation enrollment.
func ResolveClaimPrincipal(
	ctx context.Context,
	cfg Config,
	projectID int64,
	authz string,
	body api.ClaimActionBody,
	operation HostFederationOperation,
	allowEnrollment bool,
) (context.Context, ClaimPrincipal, error) {
	ctx, principal, err := ResolveCapabilityPrincipal(ctx, cfg, projectID, authz, body, operation, allowEnrollment, "claim", operation.ID != "claimNextReadyIssue")
	if err != nil {
		return ctx, principal, err
	}
	handle, _ := selection.FromRequest(ctx)
	if err := teammate.Validate(handle); err != nil {
		return ctx, ClaimPrincipal{}, api.NewError(http.StatusBadRequest, "invalid_teammate", err.Error(), "", nil)
	}
	return ctx, principal, nil
}

// ResolveCapabilityPrincipal shares ordinary credential handling with claims.
// Only claim callers retain the historical keyless invalid-bearer fallback.
func ResolveCapabilityPrincipal(
	ctx context.Context, cfg Config, projectID int64, authz string,
	body api.ClaimActionBody, operation HostFederationOperation,
	allowEnrollment bool, capability string, keylessBearerFallback bool,
) (context.Context, ClaimPrincipal, error) {
	if cfg.HostAccess != nil {
		if requestPrincipal, ok := PrincipalFromContext(ctx); ok {
			if !ValidHostPrincipal(requestPrincipal) {
				return ctx, ClaimPrincipal{}, api.NewError(http.StatusUnauthorized, "auth_required",
					"valid host principal required", "", nil)
			}
			return ctx, HostClaimPrincipal(cfg, body, requestPrincipal.Subject), nil
		}
		if allowEnrollment && hasBearerHeader(authz) {
			return resolveEnrollmentCapabilityPrincipal(ctx, cfg, projectID, authz, body, operation, capability)
		}
		return ctx, ClaimPrincipal{}, api.NewError(http.StatusUnauthorized, "auth_required",
			"host principal or scoped federation bearer required", "", nil)
	}
	if requestPrincipal, ok := PrincipalFromContext(ctx); ok {
		if err := EnsureAttributedWriteAllowed(ctx); err != nil {
			return ctx, ClaimPrincipal{}, err
		}
		principal := localClaimPrincipalWithHolder(cfg, body, ActorFor(ctx, body.Holder))
		principal.IdentityToken = requestPrincipal.Kind == PrincipalDBToken
		principal.RequestPrincipal = &requestPrincipal
		principal.OwnerAuthority = ProjectOwnerAuthority(ctx)
		return claimRequestContext(ctx, principal), principal, nil
	}
	if cfg.Auth.Token != "" {
		if principal, ok, err := resolveLocalClaimPrincipal(ctx, cfg, authz, body, false); ok || err != nil {
			return claimRequestContext(ctx, principal), principal, err
		}
		if allowEnrollment && hasBearerHeader(authz) {
			return resolveEnrollmentCapabilityPrincipal(ctx, cfg, projectID, authz, body, operation, capability)
		}
		return ctx, ClaimPrincipal{}, localAuthError(cfg, authz)
	}

	if allowEnrollment && hasBearerHeader(authz) {
		authorizedCtx, principal, err := resolveEnrollmentCapabilityPrincipal(
			ctx, cfg, projectID, authz, body, operation, capability,
		)
		if err == nil {
			return authorizedCtx, principal, nil
		}
		if !keylessBearerFallback || cfg.InsecureReadonly || cfg.HostFederationAccess != nil {
			return ctx, ClaimPrincipal{}, err
		}
	}

	if cfg.InsecureReadonly {
		return ctx, ClaimPrincipal{}, localAuthError(cfg, authz)
	}
	principal := localClaimPrincipal(cfg, body)
	principal.OwnerAuthority = ProjectOwnerAuthority(ctx)
	return claimRequestContext(ctx, principal), principal, nil
}

// HostClaimPrincipal identifies a claim holder that a mounting application
// authenticated.
func HostClaimPrincipal(cfg Config, body api.ClaimActionBody, subject string) ClaimPrincipal {
	principal := localClaimPrincipalWithHolder(cfg, body, HostClaimHolder(subject))
	principal.ClientKind = hostClaimClientKind
	principal.AuthenticatedHost = true
	return principal
}

// HostClaimHolder derives the stored claim holder from a host subject without
// exposing the subject.
func HostClaimHolder(subject string) string {
	digest := sha256.Sum256([]byte("kata:host-claim-holder:v1\x00" + subject))
	return "host:" + base64.RawURLEncoding.EncodeToString(digest[:])
}

func resolveEnrollmentCapabilityPrincipal(
	ctx context.Context,
	cfg Config,
	projectID int64,
	authz string,
	body api.ClaimActionBody,
	operation HostFederationOperation,
	capability string,
) (context.Context, ClaimPrincipal, error) {
	authorizedCtx, fed, err := AuthorizeFederationRequest(ctx, cfg, authz, projectID, capability,
		operation)
	if err != nil {
		return ctx, ClaimPrincipal{}, err
	}
	return authorizedCtx, ClaimPrincipal{
		HolderInstanceUID: fed.SpokeInstanceUID,
		Holder:            fed.Actor,
		ClientKind:        strings.TrimSpace(body.ClientKind),
		Enrollment:        true,
		Federation:        &fed}, nil
}

// AuthorizeClaimStatusRead authorizes a claim status read and returns the
// authorized context.
func AuthorizeClaimStatusRead(
	ctx context.Context,
	cfg Config,
	projectID int64,
	authz string,
) (context.Context, string, error) {
	if cfg.HostAccess != nil {
		if requestPrincipal, ok := PrincipalFromContext(ctx); ok {
			if ValidHostPrincipal(requestPrincipal) {
				return ctx, "", nil
			}
			return ctx, "", api.NewError(http.StatusUnauthorized, "auth_required",
				"valid host principal required", "", nil)
		}
		if hasBearerHeader(authz) {
			authorizedCtx, principal, err := AuthorizeFederationRequest(ctx, cfg, authz, projectID, "claim",
				FederationTransportOperation("getIssueLeaseStatus"))
			return authorizedCtx, principal.Actor, err
		}
		return ctx, "", api.NewError(http.StatusUnauthorized, "auth_required",
			"host principal or scoped federation bearer required", "", nil)
	}
	if cfg.Auth.Token == "" {
		if hasBearerHeader(authz) {
			authorizedCtx, principal, err := AuthorizeFederationRequest(ctx, cfg, authz, projectID, "claim",
				FederationTransportOperation("getIssueLeaseStatus"))
			return authorizedCtx, principal.Actor, err
		}
		if cfg.InsecureReadonly {
			return ctx, "", localAuthError(cfg, authz)
		}
		principal := localClaimPrincipal(cfg, api.ClaimActionBody{})
		principal.OwnerAuthority = ProjectOwnerAuthority(ctx)
		return claimRequestContext(ctx, principal), "", nil
	}
	if principal, ok, err := resolveLocalClaimPrincipal(ctx, cfg, authz, api.ClaimActionBody{}, true); ok || err != nil {
		return claimRequestContext(ctx, principal), "", err
	}
	authorizedCtx, principal, err := AuthorizeFederationRequest(ctx, cfg, authz, projectID, "claim",
		FederationTransportOperation("getIssueLeaseStatus"))
	return authorizedCtx, principal.Actor, err
}

func resolveLocalClaimPrincipal(
	ctx context.Context,
	cfg Config,
	authz string,
	body api.ClaimActionBody,
	allowBootstrap bool,
) (ClaimPrincipal, bool, error) {
	switch {
	case cfg.Auth.Token == "":
		if cfg.InsecureReadonly {
			return ClaimPrincipal{}, false, nil
		}
		principal := localClaimPrincipal(cfg, body)
		principal.OwnerAuthority = ProjectOwnerAuthority(ctx)
		return principal, true, nil
	case validLocalBearer(cfg.Auth.Token, authz):
		if cfg.Auth.RequireTokenIdentity && !allowBootstrap {
			return ClaimPrincipal{}, false, api.NewError(http.StatusForbidden, "bootstrap_token_write_forbidden",
				"bootstrap token cannot perform attributed writes; use a user token", "", nil)
		}
		principal := localClaimPrincipal(cfg, body)
		principal.OwnerAuthority = true // configured bearer verified above
		return principal, true, nil
	case cfg.Auth.RequireTokenIdentity && hasBearerHeader(authz):
		if cfg.DB == nil {
			return ClaimPrincipal{}, false, api.NewError(http.StatusInternalServerError, "internal",
				"token identity requires a database", "", nil)
		}
		presented := strings.TrimPrefix(authz, AuthBearerPrefix)
		token, err := cfg.DB.ResolveAPIToken(ctx, presented)
		if err != nil {
			if errors.Is(err, db.ErrNotFound) {
				return ClaimPrincipal{}, false, nil
			}
			if api.IsRequestCanceled(ctx, err) {
				return ClaimPrincipal{}, false, api.NewRequestCanceledError(ctx)
			}
			return ClaimPrincipal{}, false, api.NewError(http.StatusInternalServerError, "internal",
				"token identity lookup failed", "", nil)
		}
		principal := localClaimPrincipalWithHolder(cfg, body, token.Actor)
		principal.IdentityToken = true
		nativePrincipal := PrincipalFromAPIToken(token)
		principal.RequestPrincipal = &nativePrincipal
		return principal, true, nil
	default:
		return ClaimPrincipal{}, false, nil
	}
}

func claimRequestContext(ctx context.Context, principal ClaimPrincipal) context.Context {
	if principal.OwnerAuthority {
		// Only validated daemon credentials or the derived owner-local transport
		// grant this authority. Holder labels are attribution, never access.
		var limits []string
		if decision, _ := ctx.Value(ProjectAccessContextKey{}).(*ProjectAccessDecision); decision != nil {
			decision.Owner = true
			limits = decision.FixedUIDs
			decision.ProjectUIDs = NarrowProjectUIDs(nil, limits)
			decision.Targets = nil
		}
		ctx = db.WithAuthorizedProjects(ctx, limits)
	}
	if principal.RequestPrincipal == nil {
		return ctx
	}
	return WithPrincipal(ctx, *principal.RequestPrincipal)
}

func localClaimPrincipal(cfg Config, body api.ClaimActionBody) ClaimPrincipal {
	return localClaimPrincipalWithHolder(cfg, body, body.Holder)
}

func localClaimPrincipalWithHolder(cfg Config, body api.ClaimActionBody, holder string) ClaimPrincipal {
	return ClaimPrincipal{
		HolderInstanceUID: cfg.DB.InstanceUID(),
		Holder:            strings.TrimSpace(holder),
		ClientKind:        strings.TrimSpace(body.ClientKind),
	}
}

func hasBearerHeader(authz string) bool {
	return strings.HasPrefix(authz, AuthBearerPrefix)
}

func validLocalBearer(token, authz string) bool {
	if token == "" || !strings.HasPrefix(authz, AuthBearerPrefix) {
		return false
	}
	presented := strings.TrimPrefix(authz, AuthBearerPrefix)
	return subtle.ConstantTimeCompare([]byte(presented), []byte(token)) == 1
}

func localAuthError(cfg Config, authz string) error {
	if cfg.Auth.Token == "" {
		return api.NewError(http.StatusUnauthorized, "auth_required",
			"mutations and event stream require authentication; daemon is in --insecure-readonly mode", "", nil)
	}
	if !strings.HasPrefix(authz, AuthBearerPrefix) {
		return api.NewError(http.StatusUnauthorized, "auth_required",
			"Authorization bearer required", "", nil)
	}
	return api.NewError(http.StatusForbidden, "auth_invalid", "token mismatch", "", nil)
}
