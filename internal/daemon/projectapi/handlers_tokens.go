package projectapi

import (
	"context"
	"errors"
	"math"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
)

func registerTokenHandlers(humaAPI huma.API, cfg httpd.Config) {
	huma.Register(humaAPI, huma.Operation{
		OperationID: "createToken",
		Method:      "POST",
		Path:        "/api/v1/tokens",
	}, func(ctx context.Context, in *api.CreateTokenRequest) (*api.CreateTokenResponse, error) {
		if err := httpd.EnsureTokenAdminAllowed(ctx); err != nil {
			return nil, err
		}
		if (cfg.Auth.Token != "" || in.Body.Scope != nil || in.Body.Access == string(db.APITokenAccessRead)) && !cfg.Auth.RequireTokenIdentity {
			return nil, api.NewError(409, "token_identity_mode_required",
				"identity tokens are not accepted while auth.require_token_identity is false",
				"set auth.require_token_identity = true and restart the daemon before creating identity tokens", nil)
		}
		if err := db.ValidateTokenActor(in.Body.Actor); err != nil {
			return nil, api.NewError(400, "validation", err.Error(), "", nil)
		}
		teams, err := db.NormalizeInitialTeams(in.Body.TeamUIDs)
		if err != nil {
			return nil, api.NewError(400, "validation", err.Error(), "", nil)
		}
		if err := validateInitialTeamAccess(ctx, cfg.DB, teams); err != nil {
			return nil, err
		}
		plaintext, err := httpd.NewPlaintextToken()
		if err != nil {
			return nil, httpd.InternalAPIError(err)
		}
		var name *string
		if trimmed := strings.TrimSpace(in.Body.Name); trimmed != "" {
			name = &trimmed
		}
		scope, expiresAt, err := validateTokenGrantRequest(ctx, cfg, in.Body.Scope, in.Body.ExpiresInSeconds)
		if err != nil {
			return nil, err
		}
		tok, event, err := cfg.DB.CreateAPIToken(ctx, db.CreateAPITokenParams{
			PlaintextToken: plaintext,
			Actor:          in.Body.Actor,
			Name:           name,
			AdminActor:     httpd.TokenAdminAuditActor(ctx, db.BootstrapActor),
			Scope:          scope,
			ExpiresAt:      expiresAt,
			TeamUIDs:       teams,
			Access:         db.APITokenAccess(in.Body.Access),
		})
		if err != nil {
			return nil, httpd.InternalAPIError(err)
		}
		cfg.Publish().Event(event.ProjectID, event)
		out := &api.CreateTokenResponse{}
		out.Body.Token = tokenOut(tok, httpd.DaemonObservationTime(cfg))
		out.Body.Plaintext = plaintext
		return out, nil
	})

	huma.Register(humaAPI, huma.Operation{
		OperationID: "listTokens",
		Method:      "GET",
		Path:        "/api/v1/tokens",
	}, func(ctx context.Context, _ *struct{}) (*api.ListTokensResponse, error) {
		if err := httpd.EnsureTokenAdminAllowed(ctx); err != nil {
			return nil, err
		}
		toks, err := cfg.DB.ListAPITokens(ctx)
		if err != nil {
			return nil, httpd.InternalAPIError(err)
		}
		out := &api.ListTokensResponse{}
		observedAt := httpd.DaemonObservationTime(cfg)
		out.Body.ObservedAt = observedAt
		out.Body.Tokens = make([]api.TokenOut, 0, len(toks))
		for _, tok := range toks {
			out.Body.Tokens = append(out.Body.Tokens, tokenOut(tok, observedAt))
		}
		return out, nil
	})

	huma.Register(humaAPI, huma.Operation{
		OperationID: "revokeToken",
		Method:      "POST",
		Path:        "/api/v1/tokens/{id}/actions/revoke",
	}, func(ctx context.Context, in *api.RevokeTokenRequest) (*api.RevokeTokenResponse, error) {
		if err := httpd.EnsureTokenAdminAllowed(ctx); err != nil {
			return nil, err
		}
		tok, evt, err := cfg.DB.RevokeAPIToken(ctx, in.ID, httpd.TokenAdminAuditActor(ctx, db.BootstrapActor))
		if errors.Is(err, db.ErrNotFound) {
			return nil, api.NewError(404, "token_not_found", "token not found", "", nil)
		}
		if err != nil {
			return nil, httpd.InternalAPIError(err)
		}
		out := &api.RevokeTokenResponse{}
		out.Body.Token = tokenOut(tok, httpd.DaemonObservationTime(cfg))
		out.Body.Event = &evt
		return out, nil
	})
}

func tokenOut(tok db.APIToken, observedAt time.Time) api.TokenOut {
	out := api.TokenOut{
		ID:         tok.ID,
		Actor:      tok.Actor,
		Name:       tok.Name,
		CreatedAt:  tok.CreatedAt,
		LastUsedAt: tok.LastUsedAt,
		RevokedAt:  tok.RevokedAt,
		State:      tokenLifecycleState(tok, observedAt),
		ExpiresAt:  tok.ExpiresAt,
		Access:     string(tok.Access),
	}
	if tok.Scope != nil {
		out.Scope = httpd.TokenScopeOut(tok.Scope)
	}
	return out
}

func tokenLifecycleState(tok db.APIToken, observedAt time.Time) string {
	if tok.RevokedAt != nil {
		return "revoked"
	}
	if tok.ExpiresAt != nil && !observedAt.UTC().Before(tok.ExpiresAt.UTC()) {
		return "expired"
	}
	return "live"
}

func validateTokenGrantRequest(
	ctx context.Context,
	cfg httpd.Config,
	requested *api.TokenScopeIn,
	expiresInSeconds int64,
) (*db.APITokenScope, *time.Time, error) {
	if requested == nil {
		if expiresInSeconds == 0 {
			return nil, nil, nil
		}
		if expiresInSeconds < 0 || expiresInSeconds > math.MaxInt64/int64(time.Second) {
			return nil, nil, api.NewError(400, "invalid_token_expiration", "expires_in_seconds must be a positive, non-overflowing duration", "", nil)
		}
		expiresAt := time.Now().UTC().Add(time.Duration(expiresInSeconds) * time.Second)
		return nil, &expiresAt, nil
	}
	if expiresInSeconds <= 0 || expiresInSeconds > math.MaxInt64/int64(time.Second) {
		return nil, nil, api.NewError(400, "invalid_token_scope",
			"scoped tokens require a positive, non-overflowing expires_in_seconds", "", nil)
	}
	scope := &db.APITokenScope{
		Kind:         db.APITokenScopeKind(requested.Kind),
		ProjectUID:   requested.ProjectUID,
		RootIssueUID: requested.RootIssueUID,
	}
	expiresAt := time.Now().UTC().Add(time.Duration(expiresInSeconds) * time.Second)
	if err := db.ValidateAPITokenGrant(scope, &expiresAt); err != nil {
		return nil, nil, api.NewError(400, "invalid_token_scope", err.Error(), "", nil)
	}
	project, err := httpd.ActiveProjectByUID(ctx, cfg.DB, scope.ProjectUID)
	if err != nil {
		return nil, nil, api.NewError(400, "invalid_token_scope",
			"token scope root and project must identify an active issue in one active project", "", nil)
	}
	root, err := cfg.DB.IssueByUID(ctx, scope.RootIssueUID, db.IncludeDeletedNo)
	if err != nil || root.ProjectID != project.ID {
		return nil, nil, api.NewError(400, "invalid_token_scope",
			"token scope root and project must identify an active issue in one active project", "", nil)
	}
	if binding, bindingErr := cfg.DB.FederationBindingByProject(ctx, project.ID); bindingErr == nil {
		if binding.Role == db.FederationRoleSpoke {
			return nil, nil, api.NewError(409, "scoped_token_spoke_forbidden",
				"issue-scoped tokens must be created on the project's authoritative hub",
				"target the trusted hub daemon and create the credential there", nil)
		}
	} else if !errors.Is(bindingErr, db.ErrNotFound) {
		return nil, nil, httpd.InternalAPIError(bindingErr)
	}
	return scope, &expiresAt, nil
}
