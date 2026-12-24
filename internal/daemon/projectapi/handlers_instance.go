package projectapi

import (
	"context"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/version"
)

// registerInstanceHandlers installs /api/v1/instance — the local kata
// installation's stable identifier alongside the daemon's build version and
// the database's schema_version. The instance UID is set by db.Open at first
// init and never changes; this endpoint surfaces it for future federation
// spoke discovery and lets the spoke negotiate wire/schema compatibility
// without a follow-up /health round trip.
func registerInstanceHandlers(humaAPI huma.API, cfg httpd.Config) {
	huma.Register(humaAPI, huma.Operation{
		OperationID: "instance",
		Method:      "GET",
		Path:        "/api/v1/instance",
	}, func(ctx context.Context, _ *struct{}) (*api.InstanceResponse, error) {
		uid := cfg.DB.InstanceUID()
		if uid == "" {
			return nil, api.NewError(503, "instance_uid_unset",
				"meta.instance_uid not yet set", "", nil)
		}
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
		policy, err := httpd.LoadUIPolicy(ctx, cfg)
		if err != nil {
			return nil, httpd.InternalAPIError(err)
		}
		out.Body.WebUICapabilities = policy.Capabilities
		out.Body.IssueSubtreeTokens = true
		out.Body.IssueStatusSync = true
		out.Body.IssuePublish = true
		out.Body.IssueStatusLink = true
		out.Body.FederationSigningRequired = cfg.FederationSigningRequired
		out.Body.Auth = instanceAuthInfo(ctx, cfg)
		return out, nil
	})
}

func instanceAuthInfo(ctx context.Context, cfg httpd.Config) api.AuthInfoOut {
	principal, ok := httpd.PrincipalFromContext(ctx)
	if !ok {
		return api.AuthInfoOut{
			Kind: httpd.RequestAuthKind(ctx), CloseRequiresEvidence: httpd.CloseRequiresEvidence(ctx),
			TokenAuditRead: httpd.TokenAuditReadAllowed(ctx),
		}
	}
	out := api.AuthInfoOut{
		Kind:      httpd.RequestAuthKind(ctx),
		Actor:     principal.Actor,
		ExpiresAt: principal.ExpiresAt,
		Access:    string(principal.Access),
	}
	if principal.Scope != nil {
		out.Scope = httpd.TokenScopeOut(principal.Scope)
		out.AllowedActions = httpd.IssueScopedAllowedActions(httpd.EffectiveUIPolicy(ctx, cfg, false).Capabilities.Writable)
	}
	out.CloseRequiresEvidence = httpd.CloseRequiresEvidence(ctx)
	out.TokenAuditRead = httpd.TokenAuditReadAllowed(ctx)
	return out
}
