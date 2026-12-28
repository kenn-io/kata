package eventapi_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/eventapi"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/mcpevents"
)

func TestMCPEventsPrincipalFromContext(t *testing.T) {
	ctx := t.Context()
	for _, tc := range []struct {
		name string
		p    httpd.Principal
		want mcpevents.Principal
	}{
		{"db token", httpd.Principal{Kind: httpd.PrincipalDBToken, TokenID: 42, Actor: "example-user"},
			mcpevents.Principal{Authority: "db_token", Subject: "42", Actor: "example-user"}},
		{"static token", httpd.Principal{Kind: httpd.PrincipalStaticToken, Subject: "credential-fingerprint"},
			mcpevents.Principal{Authority: "static_token", Subject: "credential-fingerprint"}},
		{"host keeps the exact subject bytes", httpd.Principal{Kind: httpd.PrincipalHost, Subject: " Tenant/One ", Actor: "example-user"},
			mcpevents.Principal{Authority: "host", Subject: " Tenant/One ", Actor: "example-user"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := eventapi.MCPEventsPrincipalFromContext(httpd.WithPrincipal(ctx, tc.p))
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
	for _, p := range []httpd.Principal{
		{Kind: httpd.PrincipalBootstrap},
		{Kind: httpd.PrincipalStaticToken},
		{Kind: httpd.PrincipalTrustedProxy, Actor: "example-user"},
		{Kind: httpd.PrincipalTrustedProxyAbsent},
		{Kind: httpd.PrincipalWebLocal},
		{Kind: httpd.PrincipalDBToken, Actor: "example-user"}, // no token id
		{Kind: httpd.PrincipalHost, Subject: " ", Actor: "example-user"},
		{Kind: httpd.PrincipalHost, Subject: "tenant"}, // no actor
	} {
		_, err := eventapi.MCPEventsPrincipalFromContext(httpd.WithPrincipal(ctx, p))
		assert.ErrorIs(t, err, mcpevents.ErrForbidden, string(p.Kind))
	}
	_, err := eventapi.MCPEventsPrincipalFromContext(ctx)
	assert.ErrorIs(t, err, mcpevents.ErrForbidden, "a request with no principal and no owner authority")

	a, _ := eventapi.MCPEventsPrincipalFromContext(httpd.WithPrincipal(ctx, httpd.Principal{Kind: httpd.PrincipalHost, Subject: "tenant-1", Actor: "shared"}))
	b, _ := eventapi.MCPEventsPrincipalFromContext(httpd.WithPrincipal(ctx, httpd.Principal{Kind: httpd.PrincipalHost, Subject: "tenant-2", Actor: "shared"}))
	assert.NotEqual(t, a.Key(), b.Key())
}
