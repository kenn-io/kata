package daemon

import (
	"context"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/version"
)

const pathInstance = "/api/v1/instance"

// setInstanceProgress records the read in progress. It keeps the read that was
// active when the caller canceled or when the advertised budget expired.
func setInstanceProgress(ctx context.Context, leg string) {
	t := requestBudgetTrackerFromContext(ctx)
	if t == nil || ctx.Err() != nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	expired := t.clientBudget > 0 && time.Since(t.startedAt) >= t.clientBudget
	if expired && t.leg != "" {
		return
	}
	t.handler, t.leg = "instance", leg
}

// registerInstanceHandlers installs /api/v1/instance — the local kata
// installation's stable identifier alongside the daemon's build version and
// the database's schema_version. The instance UID is set by db.Open at first
// init and never changes; this endpoint surfaces it for future federation
// spoke discovery and lets the spoke negotiate wire/schema compatibility
// without a follow-up /health round trip.
func registerInstanceHandlers(humaAPI huma.API, cfg ServerConfig) {
	huma.Register(humaAPI, huma.Operation{
		OperationID: "instance",
		Method:      "GET",
		Path:        pathInstance,
	}, func(ctx context.Context, _ *struct{}) (*api.InstanceResponse, error) {
		uid := cfg.DB.InstanceUID()
		if uid == "" {
			return nil, api.NewError(503, "instance_uid_unset",
				"meta.instance_uid not yet set", "", nil)
		}
		setInstanceProgress(ctx, "schema_version")
		schema, err := cfg.DB.SchemaVersion(ctx)
		if err != nil {
			return nil, api.NewError(500, "schema_version_unavailable",
				err.Error(), "", nil)
		}
		sv := int64(schema)
		out := &api.InstanceResponse{}
		out.Body.InstanceUID = uid
		out.Body.Version = version.Version
		out.Body.SchemaVersion = sv
		out.Body.RelayProtocolVersion = db.RelayProtocolVersion
		out.Body.ProvenanceProtocolVersion = 1
		out.Body.EmbeddingArtifactProtocolVersion = 1
		out.Body.WebUIContractVersion = api.UISnapshotContractVersion
		setInstanceProgress(ctx, "federation_bindings")
		policy, err := loadUIPolicy(ctx, cfg)
		if err != nil {
			return nil, internalAPIError(err)
		}
		setInstanceProgress(ctx, "")
		out.Body.WebUICapabilities = policy.Capabilities
		out.Body.IssueSubtreeTokens = true
		out.Body.IssueStatusSync = true
		out.Body.IssuePublish = true
		out.Body.FederationSigningRequired = cfg.FederationSigningRequired
		out.Body.Auth = instanceAuthInfo(ctx, cfg)
		return out, nil
	})
}

func instanceAuthInfo(ctx context.Context, cfg ServerConfig) api.AuthInfoOut {
	principal, ok := PrincipalFromContext(ctx)
	if !ok {
		return api.AuthInfoOut{
			Kind: requestAuthKind(ctx), CloseRequiresEvidence: closeRequiresEvidence(ctx),
			TokenAuditRead: tokenAuditReadAllowed(ctx),
		}
	}
	out := api.AuthInfoOut{
		Kind:      requestAuthKind(ctx),
		Actor:     principal.Actor,
		ExpiresAt: principal.ExpiresAt,
		Access:    string(principal.Access),
	}
	if principal.Scope != nil {
		out.Scope = tokenScopeOut(principal.Scope)
		out.AllowedActions = issueScopedAllowedActions(effectiveUIPolicy(ctx, cfg, false).Capabilities.Writable)
	}
	out.CloseRequiresEvidence = closeRequiresEvidence(ctx)
	out.TokenAuditRead = tokenAuditReadAllowed(ctx)
	return out
}

// requestAuthKind names how the current request authenticated so clients can
// label a connection that carries no account. Requests without a principal
// are owner-local unless an explicit unauthenticated network mode admitted them.
func requestAuthKind(ctx context.Context) string {
	if principal, ok := PrincipalFromContext(ctx); ok {
		return string(principal.Kind)
	}
	switch {
	case insecureReadonlyRequest(ctx):
		return "insecure_readonly"
	case unauthenticatedPrivateNetworkRequest(ctx):
		return "unauthenticated_private_network"
	default:
		return "none"
	}
}
