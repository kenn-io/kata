package federationapi_test

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/daemon/replica"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/testenv"
)

// A bridge's status shows the sync retry the runner is holding for it, like
// the federation status routes do.
func TestFederationBridgeStatusShowsSyncRetry(t *testing.T) {
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	credentials := daemontest.NewReplicaCredentialStore()
	result, err := replica.EnsureFederationReplica(t.Context(), store, credentials, nil, daemontest.RelayReplicaParams(t, store))
	require.NoError(t, err)
	retry := api.FederationSyncRetry{Reason: "refused", HTTPStatus: http.StatusForbidden, Failures: 5, NextAttemptAt: time.Date(2026, 1, 1, 0, 15, 0, 0, time.UTC)}
	server := testenv.NewServer(httpd.Config{
		DB: store, Auth: config.AuthConfig{Token: "local-owner-test-token"}, FederationCredentials: credentials,
		FederationSyncRetry: func(projectID int64, _ string) (api.FederationSyncRetry, bool) {
			return retry, projectID == result.Project.ID
		},
	})
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	endpoint := httptest.NewServer(server.Handler())
	t.Cleanup(endpoint.Close)
	request := daemontest.ProjectAccessFixture{Store: store, Server: endpoint}
	code, _, raw := request.Request(t, http.MethodGet, "/api/v1/federation/bridges/"+result.Project.Name, "", nil, map[string]string{"Authorization": "Bearer local-owner-test-token"})
	require.Equal(t, http.StatusOK, code, string(raw))
	var body api.FederationBridgeStatusBody
	require.NoError(t, json.Unmarshal(raw, &body))
	require.NotNil(t, body.Federation)
	require.Equal(t, &retry, body.Federation.SyncRetry)
}
