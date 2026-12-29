package federationapi_test

import (
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/federation"
)

func TestFederationBridgePinnedSyncAndDisconnect(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	hub := newBridgeHubFixture(t)
	var bearer atomic.Value
	bearer.Store("Bearer member-test-token")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, bearer.Load(), r.Header.Get("Authorization"), r.URL.Path)
		hub.root.Server.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	cfg, err := config.ParseDaemonCatalog("config.toml", fmt.Appendf(nil, "[[daemon]]\nname='selected-hub'\nurl=%q\ntoken='member-test-token'\ncertificate=%q\n", server.URL, cert))
	require.NoError(t, err)
	store := daemontest.OpenReplicaServiceStore(t)
	local := newBridgeLocalDaemon(t, store, cfg.Daemons)
	code, _, raw := local.Request(t, http.MethodPost, "/api/v1/federation/bridges", "", bridgeConnectBody(hub.root.Private.Name, false), bridgeOwnerHeaders)
	require.Equal(t, http.StatusOK, code, string(raw))

	// Reload the saved grant, as a restarted daemon does.
	credential, found, err := config.DefaultFederationCredentialStore().FederationCredential(t.Context(), hub.root.Private.UID)
	require.NoError(t, err)
	require.True(t, found)
	require.NotEmpty(t, credential.Token)
	require.NotEqual(t, cfg.Daemons[0].Token, credential.Token)
	bearer.Store("Bearer " + credential.Token)
	project, err := store.ProjectByUID(t.Context(), hub.root.Private.UID)
	require.NoError(t, err)
	binding, err := store.FederationBindingByProject(t.Context(), project.ID)
	require.NoError(t, err)
	assert.NoError(t, federation.SyncFederationOnce(t.Context(), store, binding, credential))
	code, _, raw = local.Request(t, http.MethodPost, "/api/v1/federation/bridges/shared-replica/disconnect", "", map[string]any{}, bridgeOwnerHeaders)
	require.Equal(t, http.StatusOK, code, string(raw))
	_, found, err = config.DefaultFederationCredentialStore().FederationCredential(t.Context(), hub.root.Private.UID)
	require.NoError(t, err)
	assert.False(t, found)
}
