package daemontest

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/testfix"
)

// HistoricalUIReferenceHostAccess is a host that refuses one project.
type HistoricalUIReferenceHostAccess struct {
	DeniedProjectID int64
}

// Authorize refuses requests that touch the denied project.
func (a HistoricalUIReferenceHostAccess) Authorize(_ context.Context, request httpd.HostAccessRequest) (httpd.HostAccessDecision, error) {
	if request.Operation.AllProjects || slices.Contains(request.Operation.ProjectIDs, a.DeniedProjectID) {
		return httpd.HostAccessDecision{}, httpd.ErrHostAccessDenied
	}
	return httpd.HostAccessDecision{}, nil
}

// DenyingUILaunchHostAccess is a host that refuses every request.
type DenyingUILaunchHostAccess struct{}

// Authorize refuses the request.
func (DenyingUILaunchHostAccess) Authorize(context.Context, httpd.HostAccessRequest) (httpd.HostAccessDecision, error) {
	return httpd.HostAccessDecision{}, httpd.ErrHostAccessDenied
}

// UICapabilityCredentials is a credential store that answers every lookup with
// Credential.
type UICapabilityCredentials struct {
	config.FederationCredentialStore
	Credential config.FederationCredential
}

// FederationCredential returns Credential.
func (c UICapabilityCredentials) FederationCredential(context.Context, string) (config.FederationCredential, bool, error) {
	return c.Credential, true, nil
}

// ScopedUIReferencesHostAccess is a host that refuses one project and records
// each request.
type ScopedUIReferencesHostAccess struct {
	DeniedProjectID int64
	Requests        []httpd.HostAccessRequest
}

// Authorize records the request and refuses the denied project.
func (a *ScopedUIReferencesHostAccess) Authorize(
	_ context.Context,
	request httpd.HostAccessRequest,
) (httpd.HostAccessDecision, error) {
	a.Requests = append(a.Requests, request)
	if slices.Contains(request.Operation.ProjectIDs, a.DeniedProjectID) {
		return httpd.HostAccessDecision{}, httpd.ErrHostAccessDenied
	}
	return httpd.HostAccessDecision{}, nil
}

// BearerProxyOpts carries the per-test bearer policy for
// StartBearerProxyTestServer. Token is the static or bootstrap value
// requireBearer compares the Authorization header against; identity-mode is
// opt-in (RequireTokenIdentity must be true AND Token must be non-empty since
// checkAuthStartup enforces that pairing, but Serve uses raw NewServer so the
// constraint is also relied on by the tests below).
type BearerProxyOpts struct {
	Token                string
	RequireTokenIdentity bool
}

// StartBearerProxyTestServer is the sibling of startTrustedProxyTestServer
// that also wires bearer auth. The two layers stack in production: requireBearer
// runs first and admits/refuses; withTrustedProxyActor runs second and
// overwrites the principal on trusted listeners. None of the original
// trusted-proxy e2e tests exercise that stacking, so this helper exists to add
// targeted coverage. Returns the server, the DB (so identity-mode tests can
// mint DB tokens against the same store the daemon resolves through), and a
// log capture so tests can assert on the slog warning emitted when a
// trusted-proxy header overwrites an upstream bearer-derived principal.
func StartBearerProxyTestServer(t *testing.T, headerName string, auth BearerProxyOpts) (*httptest.Server, *sqlitestore.Store, *testfix.SyncBuffer) {
	t.Helper()
	l, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)

	d := OpenTestDB(t)
	logs := &testfix.SyncBuffer{}
	cfg := httpd.Config{
		DB:        d.Db,
		StartedAt: d.Now,
		Logger:    slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelWarn})),
		Auth: config.AuthConfig{
			Token:                auth.Token,
			RequireTokenIdentity: auth.RequireTokenIdentity,
			Proxy: config.ProxyConfig{
				TrustedActorHeader:    headerName,
				TrustedProxyListeners: []string{l.Addr().String()},
			},
		},
	}
	srv := testenv.NewServer(cfg)
	t.Cleanup(func() { _ = srv.Close() })
	ts := httptest.NewUnstartedServer(srv.Handler())
	require.NoError(t, ts.Listener.Close())
	ts.Listener = l
	ts.Start()
	t.Cleanup(ts.Close)
	return ts, d.Db, logs
}

// NewUISessionManager returns a writable browser session manager with fixed
// random input.
func NewUISessionManager(t *testing.T, origin, instance string) *httpd.WebSessionManager {
	t.Helper()
	manager, err := httpd.NewWebSessionManager(httpd.WebSessionManagerConfig{
		Origin:     origin,
		InstanceID: instance,
		Entropy:    bytes.NewReader(bytes.Repeat([]byte{0x61}, 32*20)),
		Writable:   true,
		Updates:    "sse",
	})
	require.NoError(t, err)
	return manager
}

// UIIssueUIDs lists the UIDs of issues in order.
func UIIssueUIDs(issues []db.UIIssue) []string {
	uids := make([]string, 0, len(issues))
	for _, issue := range issues {
		uids = append(uids, issue.UID)
	}
	return uids
}
