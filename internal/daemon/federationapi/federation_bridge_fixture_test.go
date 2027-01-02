package federationapi_test

import (
	"crypto/ed25519"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

type bridgeHubFixture struct {
	store db.Storage
	root  daemontest.ProjectAccessFixture
}

// newBridgeHubFixture starts a real hub daemon whose restricted project is
// federated and pinned, so a local daemon can bridge it through a catalog entry.
func newBridgeHubFixture(t *testing.T) bridgeHubFixture {
	t.Helper()
	rootStore := daemontest.OpenReplicaServiceStore(t)
	root := daemontest.NewProjectAccessFixture(t, rootStore)
	_, err := rootStore.EnableProjectFederation(t.Context(), root.Private.ID, "admin")
	require.NoError(t, err)
	public, private, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	require.NoError(t, rootStore.PinRootAuthority(t.Context(), db.RootKeyPin{ProjectUID: root.Private.UID, AuthorityUID: rootStore.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}))
	// Relay deliveries need the hub's root attribution signer. The access
	// fixture's server has none, so serve the same store through one that does.
	signer := db.RootAttributionSigner{AuthorityUID: rootStore.InstanceUID(), PrivateKey: private}
	server := testenv.NewServer(httpd.Config{DB: rootStore, RootSigning: httpd.NewRootSigning(signer), Broadcaster: root.Broadcaster, Auth: config.AuthConfig{Token: "bootstrap-test-token", RequireTokenIdentity: true}})
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	root.Server = httptest.NewServer(server.Handler())
	t.Cleanup(root.Server.Close)
	return bridgeHubFixture{store: rootStore, root: root}
}

func (h bridgeHubFixture) catalog(url string) []config.CatalogDaemonConfig {
	return []config.CatalogDaemonConfig{{Name: "selected-hub", URL: url, InstanceUID: h.store.InstanceUID(), Token: "member-test-token", AllowInsecure: true}}
}

// newBridgeLocalDaemon starts the bridging daemon with the default on-disk
// credential store under a temporary KATA_HOME.
func newBridgeLocalDaemon(t *testing.T, store db.Storage, catalog []config.CatalogDaemonConfig) daemontest.ProjectAccessFixture {
	t.Helper()
	server := testenv.NewServer(httpd.Config{DB: store, Auth: config.AuthConfig{Token: "local-owner-test-token"}, FederationCredentials: config.DefaultFederationCredentialStore(), FederationCatalog: catalog})
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	endpoint := httptest.NewServer(server.Handler())
	t.Cleanup(endpoint.Close)
	return daemontest.ProjectAccessFixture{Store: store, Server: endpoint}
}

var bridgeOwnerHeaders = map[string]string{"Authorization": "Bearer local-owner-test-token"}

func bridgeConnectBody(hubProject string, preflight bool) map[string]any {
	return map[string]any{"hub_catalog": "selected-hub", "hub_project": hubProject, "project_name": "shared-replica", "actor": "local-member", "preflight": preflight}
}
