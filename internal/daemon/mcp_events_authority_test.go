package daemon_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/mcpevents"
)

func TestMCPEventsPrincipalFromContext(t *testing.T) {
	ctx := t.Context()
	for _, tc := range []struct {
		name string
		p    daemon.Principal
		want mcpevents.Principal
	}{
		{"db token", daemon.Principal{Kind: daemon.PrincipalDBToken, TokenID: 42, Actor: "example-user"},
			mcpevents.Principal{Authority: "db_token", Subject: "42", Actor: "example-user"}},
		{"static token", daemon.Principal{Kind: daemon.PrincipalStaticToken, Subject: "credential-fingerprint"},
			mcpevents.Principal{Authority: "static_token", Subject: "credential-fingerprint"}},
		{"host keeps the exact subject bytes", daemon.Principal{Kind: daemon.PrincipalHost, Subject: " Tenant/One ", Actor: "example-user"},
			mcpevents.Principal{Authority: "host", Subject: " Tenant/One ", Actor: "example-user"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := daemon.MCPEventsPrincipalFromContext(daemon.WithPrincipal(ctx, tc.p))
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
	for _, p := range []daemon.Principal{
		{Kind: daemon.PrincipalBootstrap},
		{Kind: daemon.PrincipalStaticToken},
		{Kind: daemon.PrincipalTrustedProxy, Actor: "example-user"},
		{Kind: daemon.PrincipalTrustedProxyAbsent},
		{Kind: daemon.PrincipalWebLocal},
		{Kind: daemon.PrincipalDBToken, Actor: "example-user"}, // no token id
		{Kind: daemon.PrincipalHost, Subject: " ", Actor: "example-user"},
		{Kind: daemon.PrincipalHost, Subject: "tenant"}, // no actor
	} {
		_, err := daemon.MCPEventsPrincipalFromContext(daemon.WithPrincipal(ctx, p))
		assert.ErrorIs(t, err, mcpevents.ErrForbidden, string(p.Kind))
	}
	_, err := daemon.MCPEventsPrincipalFromContext(ctx)
	assert.ErrorIs(t, err, mcpevents.ErrForbidden, "a request with no principal and no owner authority")

	a, _ := daemon.MCPEventsPrincipalFromContext(daemon.WithPrincipal(ctx, daemon.Principal{Kind: daemon.PrincipalHost, Subject: "tenant-1", Actor: "shared"}))
	b, _ := daemon.MCPEventsPrincipalFromContext(daemon.WithPrincipal(ctx, daemon.Principal{Kind: daemon.PrincipalHost, Subject: "tenant-2", Actor: "shared"}))
	assert.NotEqual(t, a.Key(), b.Key())
}
