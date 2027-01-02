package federation_test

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
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/testenv"
)

func TestManagedFederationPinnedEnrollmentAndSync(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	t.Setenv("KATA_AUTH_TOKEN", "unrelated-override")
	hub := testenv.NewServer(httpd.Config{DB: openReconcileStore(t), Auth: config.AuthConfig{Token: testCatalogBearer}})
	t.Cleanup(func() { require.NoError(t, hub.Close()) })
	var bearer atomic.Value
	bearer.Store("Bearer " + testCatalogBearer)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, bearer.Load(), r.Header.Get("Authorization"), r.URL.Path)
		hub.Handler().ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	cfg, err := config.ParseDaemonCatalog("config.toml", fmt.Appendf(nil, "[[daemon]]\nname='primary'\nurl=%q\ntoken=%q\ncertificate=%q\n", server.URL, testCatalogBearer, cert))
	require.NoError(t, err)
	catalog := cfg.Daemons[0]
	client, err := federation.NewHubClient(t.Context(), catalog)
	require.NoError(t, err)
	store := openReconcileStore(t)
	credentials := config.DefaultFederationCredentialStore()
	require.NoError(t, federation.ReconcileMapping(t.Context(), store, credentials, client, catalog, testMapping(), nil))
	project, err := store.ProjectByName(t.Context(), "spoke-project")
	require.NoError(t, err)
	credential, found, err := credentials.FederationCredential(t.Context(), project.UID)
	require.NoError(t, err)
	require.True(t, found)
	require.NotEmpty(t, credential.Token)
	require.NotEqual(t, testCatalogBearer, credential.Token)
	bearer.Store("Bearer " + credential.Token)
	binding, err := store.FederationBindingByProject(t.Context(), project.ID)
	require.NoError(t, err)
	require.NoError(t, federation.SyncFederationOnce(t.Context(), store, binding, credential))

	// A mapping that predates the pin must pick it up on reconciliation
	// without replacing its existing enrollment.
	credential.Certificate = ""
	require.NoError(t, credentials.StoreFederationCredential(t.Context(), project.UID, credential))
	bearer.Store("Bearer " + testCatalogBearer)
	require.NoError(t, federation.ReconcileMapping(t.Context(), store, credentials, client, catalog, testMapping(), nil))
	updated, found, err := credentials.FederationCredential(t.Context(), project.UID)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, credential.Token, updated.Token)
	require.Equal(t, string(cert), updated.Certificate)
}
