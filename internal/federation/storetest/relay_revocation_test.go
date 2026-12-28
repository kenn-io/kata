package storetest

import (
	"crypto/ed25519"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/federation/federationtest"
)

// R6/A4: after learning that its upstream grant is revoked, a personal
// relay must stop admitting downstream traffic. Temporary unavailability
// is not revocation and does not discard queued source events.
func TestRelayUpstreamRevocationStopsDescendants(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			root := federationtest.NewRelayMatrixNode(t, backend, "company-member")
			personal := federationtest.NewRelayMatrixNode(t, backend, "personal-member")
			leaf := federationtest.NewRelayMatrixNode(t, backend, "leaf-member")
			project, err := root.Store.CreateProject(t.Context(), "shared-project")
			require.NoError(t, err)
			root.Project = project
			_, err = root.Store.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
			require.NoError(t, err)
			public := root.Signer.PrivateKey.Public().(ed25519.PublicKey)
			require.NoError(t, root.Store.PinRootAuthority(t.Context(), db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: root.Store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}))
			federationtest.EnrollRelayMatrixReplica(t, root, personal, "personal-alias", true)
			federationtest.EnrollRelayMatrixReplica(t, personal, leaf, "leaf-alias", false)
			unavailable := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
			}))
			t.Cleanup(unavailable.Close)
			outageCredential := personal.Credential
			outageCredential.HubURL = unavailable.URL
			binding, err := personal.Store.FederationBindingByProject(t.Context(), personal.Project.ID)
			require.NoError(t, err)
			require.Error(t, federation.SyncFederationOnce(t.Context(), personal.Store, binding, outageCredential))
			binding, err = personal.Store.FederationBindingByProject(t.Context(), personal.Project.ID)
			require.NoError(t, err)
			require.False(t, binding.RelayConfig.UpstreamRevoked, "temporary outage is not revocation")
			federationtest.SyncRelayMatrixNode(t, personal)
			grants, err := root.Store.ListFederationEnrollments(t.Context())
			require.NoError(t, err)
			require.Len(t, grants, 1)
			require.NoError(t, root.Store.RevokeFederationEnrollment(t.Context(), grants[0].ID))
			require.Error(t, federation.SyncFederationOnce(t.Context(), personal.Store, binding, personal.Credential))
			binding, err = personal.Store.FederationBindingByProject(t.Context(), personal.Project.ID)
			require.NoError(t, err)
			require.True(t, binding.RelayConfig.UpstreamRevoked, "known upstream rejection must be durable")
			_, err = personal.Store.AuthorizeFederationToken(t.Context(), leaf.Credential.Token, personal.Project.ID, "pull")
			require.Error(t, err, "known upstream revocation closes downstream admission")
		})
	}
}
