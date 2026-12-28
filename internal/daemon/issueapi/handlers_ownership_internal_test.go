package issueapi

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testfix"
)

// The task page's name is this computer's user only on a daemon that
// authenticates no callers and does not share the project.
func TestClaimHandoffActor(t *testing.T) {
	for _, tc := range []struct {
		name      string
		configure func(*httpd.Config)
		remote    bool
		federated bool
		want      string
	}{
		{name: "local daemon", want: httpd.WebLocalActor},
		{name: "request from another computer", remote: true},
		{name: "shared token", configure: func(c *httpd.Config) { c.Auth.Token = "example-token" }},
		{name: "federated project", federated: true},
		{name: "host access", configure: func(c *httpd.Config) {
			c.HostAccess = struct{ httpd.HostAccessController }{}
		}},
		{name: "embedding application", configure: func(c *httpd.Config) { c.TrustCallerAuthentication = true }},
		{name: "trusted proxy", configure: func(c *httpd.Config) {
			c.Auth.Proxy.TrustedActorHeader = "X-Kata-Actor"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testfix.OpenStore(t)
			project, err := d.CreateProject(t.Context(), "a")
			require.NoError(t, err)
			if tc.federated {
				_, err = d.UpsertFederationBinding(t.Context(), db.FederationBinding{
					ProjectID: project.ID, Role: db.FederationRoleHub,
					HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true,
				})
				require.NoError(t, err)
			}
			cfg := httpd.Config{DB: d}
			if tc.configure != nil {
				tc.configure(&cfg)
			}
			ctx := t.Context()
			if !tc.remote {
				ctx = context.WithValue(ctx, httpd.OwnerLocalTransportContextKey{}, true)
			}

			actor, err := claimHandoffActor(ctx, cfg, project.ID)

			require.NoError(t, err)
			assert.Equal(t, tc.want, actor)
		})
	}
}
