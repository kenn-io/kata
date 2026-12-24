package httpd

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
)

// PrincipalKind identifies how a request was authenticated.
type PrincipalKind string

const (
	// PrincipalDBToken is a DB-backed user token with an actor.
	PrincipalDBToken PrincipalKind = "db_token"
	// PrincipalBootstrap is the identity-mode bootstrap/admin token.
	PrincipalBootstrap PrincipalKind = "bootstrap"
	// PrincipalStaticToken is the legacy configured bearer token outside
	// identity mode. It is not an attributed actor, but token-admin routes
	// audit it as bootstrap/admin rather than as the target actor.
	PrincipalStaticToken PrincipalKind = "static_token"
	// PrincipalTrustedProxy is set by the trusted-proxy middleware when an
	// accepted request on a trusted listener carries the configured actor
	// header. The Principal.Actor field holds the verified header value.
	PrincipalTrustedProxy PrincipalKind = "trusted_proxy"
	// PrincipalTrustedProxyAbsent is set by the trusted-proxy middleware
	// when a request on a trusted listener is missing the configured actor
	// header (or its value is empty). Writes against this principal are
	// rejected; reads pass through.
	PrincipalTrustedProxyAbsent PrincipalKind = "trusted_proxy_absent"
	// PrincipalHost is supplied in process by a mounted service's host access
	// adapter. It never comes from a network header.
	PrincipalHost PrincipalKind = "host"
	// PrincipalWebLocal is issued through the owner-local launch proof or the
	// direct owner-local loopback browser boundary. It permits ordinary attributed
	// writes without granting bearer-token administration authority.
	PrincipalWebLocal PrincipalKind = "web_local"
)

// Principal is the request-local identity derived by auth middleware.
type Principal struct {
	Kind      PrincipalKind
	Actor     string
	Subject   string
	TokenID   int64
	Name      *string
	Scope     *db.APITokenScope
	ExpiresAt *time.Time
	Access    db.APITokenAccess
}

// ReadOnly reports whether the principal is a database token minted with read access.
func (p Principal) ReadOnly() bool { return p.Access == db.APITokenAccessRead }

type principalContextKey struct{}
type insecureReadonlyContextKey struct{}
type unauthenticatedPrivateNetworkContextKey struct{}

// WithPrincipal attaches an authenticated request principal to ctx.
func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, principalContextKey{}, p)
}

// PrincipalFromContext returns the authenticated request principal, if any.
func PrincipalFromContext(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(principalContextKey{}).(Principal)
	return p, ok
}

// ValidHostPrincipal reports whether a host principal names both a subject and
// an actor.
func ValidHostPrincipal(principal Principal) bool {
	return principal.Kind == PrincipalHost &&
		strings.TrimSpace(principal.Subject) != "" &&
		strings.TrimSpace(principal.Actor) != ""
}

func withInsecureReadonlyRequest(ctx context.Context) context.Context {
	return context.WithValue(ctx, insecureReadonlyContextKey{}, true)
}

// InsecureReadonlyRequest reports whether the request came in under the
// unauthenticated read-only mode.
func InsecureReadonlyRequest(ctx context.Context) bool {
	v, _ := ctx.Value(insecureReadonlyContextKey{}).(bool)
	return v
}

func withUnauthenticatedPrivateNetworkRequest(ctx context.Context) context.Context {
	return context.WithValue(ctx, unauthenticatedPrivateNetworkContextKey{}, true)
}

// UnauthenticatedPrivateNetworkRequest reports whether private network trust
// admitted the request without a token.
func UnauthenticatedPrivateNetworkRequest(ctx context.Context) bool {
	v, _ := ctx.Value(unauthenticatedPrivateNetworkContextKey{}).(bool)
	return v
}

// ActorFor returns the authenticated actor, or requestActor when the request
// has none.
func ActorFor(ctx context.Context, requestActor string) string {
	if p, ok := PrincipalFromContext(ctx); ok && p.Actor != "" {
		return p.Actor
	}
	return requestActor
}

// AttributedActor returns the actor to record for a write, and an error when
// the caller may not write.
func AttributedActor(ctx context.Context, requestActor string) (string, error) {
	if err := EnsureAttributedWriteAllowed(ctx); err != nil {
		return "", err
	}
	actor := ActorFor(ctx, requestActor)
	if err := ValidateActor(actor); err != nil {
		return "", err
	}
	return actor, nil
}

// EnsureAttributedWriteAllowed refuses callers that may only read.
func EnsureAttributedWriteAllowed(ctx context.Context) error {
	p, ok := PrincipalFromContext(ctx)
	if !ok {
		return nil
	}
	if p.ReadOnly() {
		return errTokenReadOnly()
	}
	switch p.Kind {
	case PrincipalBootstrap:
		return api.NewError(403, "bootstrap_token_write_forbidden",
			"bootstrap token cannot perform attributed writes; use a user token", "", nil)
	case PrincipalTrustedProxyAbsent:
		return api.NewError(400, "actor_header_required",
			"actor header required on this listener but was missing or empty", "", nil)
	default:
		return nil
	}
}

// EnsureTokenAdminAllowed refuses callers that may not manage tokens.
func EnsureTokenAdminAllowed(ctx context.Context) error {
	p, ok := PrincipalFromContext(ctx)
	if !ok || p.Kind == PrincipalBootstrap || p.Kind == PrincipalStaticToken {
		return nil
	}
	return api.NewError(403, "token_admin_forbidden",
		"token administration requires the bootstrap token or a local no-auth session", "", nil)
}

// TokenAuditReadAllowed reports the same effective read authority as
// GET /api/v1/tokens. It stays separate from ordinary UI writability: a
// bootstrap browser session is issue-read-only but may inspect the redacted
// credential ledger, while an owner-local browser session may edit issues but
// may not administer or inspect credentials.
func TokenAuditReadAllowed(ctx context.Context) bool {
	if InsecureReadonlyRequest(ctx) || UnauthenticatedPrivateNetworkRequest(ctx) {
		return false
	}
	p, ok := PrincipalFromContext(ctx)
	return !ok || p.Kind == PrincipalBootstrap || p.Kind == PrincipalStaticToken
}

// PrincipalTokenAuditReadAllowed reports whether principal may read the token
// audit events.
func PrincipalTokenAuditReadAllowed(principal Principal) bool {
	return principal.Kind == PrincipalBootstrap || principal.Kind == PrincipalStaticToken
}

// TokenAdminAuditActor returns the actor to record for a token change.
func TokenAdminAuditActor(ctx context.Context, fallback string) string {
	if p, ok := PrincipalFromContext(ctx); ok &&
		(p.Kind == PrincipalBootstrap || p.Kind == PrincipalStaticToken) {
		return db.BootstrapActor
	}
	return fallback
}

// WebLocalActor is the actor the task page writes as on a local daemon without
// accounts.
const WebLocalActor = "kata-web"

// OwnerLocalTransportContextKey marks a request that arrived over the owner's
// local transport.
type OwnerLocalTransportContextKey struct{}

// TUIBypassAllowed reports whether the caller may close an issue as done from
// the TUI without evidence.
func TUIBypassAllowed(ctx context.Context, source, reason string) bool {
	if source != "tui" || reason != "done" {
		return false
	}
	if WebSessionAuthenticated(ctx) {
		return false
	}
	if p, ok := PrincipalFromContext(ctx); ok {
		switch p.Kind {
		case PrincipalDBToken, PrincipalTrustedProxy, PrincipalTrustedProxyAbsent, PrincipalHost, PrincipalWebLocal:
			return false
		}
	}
	return OwnerLocalTransport(ctx)
}

// CloseRequiresEvidence reports whether the caller must give evidence to close
// an issue as done.
func CloseRequiresEvidence(ctx context.Context) bool {
	return !TUIBypassAllowed(ctx, "tui", "done")
}

// WithOwnerLocalTransport derives the local TUI trust fact from the accepted
// listener and the live HTTP request before Huma projects the request onto a
// context.Context handler.
func WithOwnerLocalTransport(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := context.WithValue(r.Context(), OwnerLocalTransportContextKey{}, ownerLocalRequest(r))
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// ownerLocalRequest recognizes daemon requests that stay inside the
// owner-local host boundary. Unix sockets are owner-local by construction.
// Loopback TCP additionally requires a direct loopback peer and no forwarding
// headers, preserving the Windows TUI while excluding reverse-proxy requests.
// Missing and unknown address types fail closed.
func ownerLocalRequest(r *http.Request) bool {
	if requestHasForwardingHeaders(r) {
		return false
	}
	addr, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
	if !ok || addr == nil {
		return false
	}
	switch local := addr.(type) {
	case *net.UnixAddr:
		return true
	case *net.TCPAddr:
		return local.IP.IsLoopback() && requestPeerIsLoopback(r)
	default:
		return false
	}
}

// OwnerLocalTransport reports whether the request arrived over the owner's
// local transport.
func OwnerLocalTransport(ctx context.Context) bool {
	trusted, _ := ctx.Value(OwnerLocalTransportContextKey{}).(bool)
	return trusted
}

// PrincipalFromAPIToken returns the principal that tok authenticates.
func PrincipalFromAPIToken(tok db.APIToken) Principal {
	return Principal{
		Kind:      PrincipalDBToken,
		Actor:     tok.Actor,
		TokenID:   tok.ID,
		Name:      tok.Name,
		Scope:     tok.Scope,
		ExpiresAt: tok.ExpiresAt,
		Access:    tok.Access,
	}
}

// StaticTokenSubject binds durable subscriptions to the authenticating credential
// without storing that credential. Replacing it revokes the old subscriptions.
func StaticTokenSubject(token string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(token)))
}
