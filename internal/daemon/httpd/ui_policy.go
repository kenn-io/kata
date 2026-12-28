package httpd

import (
	"context"

	"go.kenn.io/kata/internal/agentsview"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
)

// RequestAuthKind names how the current request authenticated so clients can
// label a connection that carries no account. Requests without a principal
// are owner-local unless an explicit unauthenticated network mode admitted them.
func RequestAuthKind(ctx context.Context) string {
	if principal, ok := PrincipalFromContext(ctx); ok {
		return string(principal.Kind)
	}
	switch {
	case InsecureReadonlyRequest(ctx):
		return "insecure_readonly"
	case UnauthenticatedPrivateNetworkRequest(ctx):
		return "unauthenticated_private_network"
	default:
		return "none"
	}
}

// LocalEmbeddingsAdministrator reports whether the caller may change the local
// embeddings setup.
func LocalEmbeddingsAdministrator(ctx context.Context, insecureReadonly bool, sessions *WebSessionManager) bool {
	return ProjectOwnerAuthority(ctx) && !insecureReadonly && (sessions == nil || sessions.Writable())
}

// RedactLocalEmbeddingsStatus removes the setup detail and indexing counts
// reserved for daemon administrators while keeping the active indexing state.
// CanTurnOff stays because it also tells viewers that search by meaning is on;
// the control itself is shown only to administrators.
func RedactLocalEmbeddingsStatus(snapshot *api.LocalEmbeddingsStatus) {
	snapshot.CanChange = false
	snapshot.CanRestart = false
	if snapshot.Job != nil && snapshot.Job.Error != "" {
		snapshot.Job.Error = "Search by meaning could not be turned on. Ask a daemon administrator for details."
	}
	if snapshot.Indexing != nil {
		snapshot.Indexing.Done, snapshot.Indexing.Total, snapshot.Indexing.ETASeconds, snapshot.Indexing.Cause = 0, 0, nil, ""
	}
}

// TokenScopeOut converts a token scope to its API form.
func TokenScopeOut(scope *db.APITokenScope) *api.TokenScopeOut {
	if scope == nil {
		return nil
	}
	return &api.TokenScopeOut{
		Kind: string(scope.Kind), ProjectUID: scope.ProjectUID, RootIssueUID: scope.RootIssueUID,
	}
}

// UIPolicy is what the web UI may show and do for one caller.
type UIPolicy struct {
	AnyEnabledSpoke    bool                `json:"any_enabled_spoke"`
	Capabilities       api.UICapabilities  `json:"capabilities"`
	Origin             string              `json:"origin"`
	OriginStable       bool                `json:"origin_stable"`
	ProjectAccessActor string              `json:"project_access_actor,omitempty"`
	ProjectAccessEpoch int64               `json:"project_access_epoch,omitempty"`
	HistoryTargets     []string            `json:"history_targets,omitempty"`
	HistoryService     *agentsview.Service `json:"-"`
}

// LoadUIPolicy returns the caller's UI policy, including whether any project
// is an enabled spoke.
func LoadUIPolicy(ctx context.Context, cfg Config) (UIPolicy, error) {
	anyEnabledSpoke := false
	if cfg.DB != nil {
		bindings, err := cfg.DB.ListFederationBindings(ctx)
		if err != nil {
			return UIPolicy{}, err
		}
		for _, binding := range bindings {
			if binding.Role == db.FederationRoleSpoke && binding.Enabled {
				anyEnabledSpoke = true
				break
			}
		}
	}
	return EffectiveUIPolicy(ctx, cfg, anyEnabledSpoke), nil
}

// EffectiveUIPolicy returns the caller's UI policy.
func EffectiveUIPolicy(ctx context.Context, cfg Config, anyEnabledSpoke bool) UIPolicy {
	policy := UIPolicy{AnyEnabledSpoke: anyEnabledSpoke, Capabilities: api.UICapabilities{
		Writable: !cfg.InsecureReadonly, Updates: "sse", ActorPolicy: "request",
	}}
	policy.Capabilities.Attachments = cfg.Docbank != nil || anyEnabledSpoke
	if cfg.WebSessions != nil {
		principal, _ := PrincipalFromContext(ctx)
		policy.Capabilities.Writable = cfg.WebSessions.CanWrite(principal)
		policy.Capabilities.Updates = cfg.WebSessions.Updates()
	}
	if listener, ok := ctx.Value(webListenerContextKey{}).(ListenerPolicy); ok {
		policy.Origin = listener.Origin
		policy.OriginStable = listener.OriginStable
	} else if cfg.WebSessions != nil {
		policy.Origin = cfg.WebSessions.Origin()
		policy.OriginStable = cfg.WebSessions.OriginStable()
	}
	if InsecureReadonlyRequest(ctx) {
		policy.Capabilities.Writable = false
		policy.Capabilities.Updates = "poll"
	}
	if principal, ok := PrincipalFromContext(ctx); ok && principal.ReadOnly() {
		policy.Capabilities.Writable = false
	}
	if principal, ok := PrincipalFromContext(ctx); ok && principal.Actor != "" {
		policy.Capabilities.ActorPolicy = "identity"
	}
	policy.Capabilities.AuthKind = RequestAuthKind(ctx)
	policy.Capabilities.CloseRequiresEvidence = CloseRequiresEvidence(ctx)
	policy.Capabilities.TokenAuditRead = TokenAuditReadAllowed(ctx)
	policy.Capabilities.AccessAdmin = !cfg.InsecureReadonly && TokenAuditReadAllowed(ctx)
	policy.Capabilities.DaemonSettings = cfg.DaemonSettings != nil && LocalEmbeddingsAdministrator(ctx, cfg.InsecureReadonly, cfg.WebSessions)
	if cfg.WebSessions != nil {
		principal, _ := PrincipalFromContext(ctx)
		policy.Capabilities.AccessAdmin = policy.Capabilities.AccessAdmin && cfg.WebSessions.CanAdministerAccess(principal)
	}
	if principal, ok := PrincipalFromContext(ctx); ok {
		policy.Capabilities.Account = principal.Actor
		policy.Capabilities.ExpiresAt = principal.ExpiresAt
		if principal.Scope != nil {
			policy.Capabilities.Scope = TokenScopeOut(principal.Scope)
			policy.Capabilities.AllowedActions = IssueScopedAllowedActions(policy.Capabilities.Writable)
		}
		// Only this computer's own browser searches by meaning across projects.
		state := cfg.Search()
		policy.Capabilities.SearchByMeaning = principal.Kind == PrincipalWebLocal &&
			policy.Capabilities.Writable && state.Embedder != nil && state.VectorIndex != nil &&
			cfg.EmbeddingUnavailableReason == ""
	}
	return policy
}
