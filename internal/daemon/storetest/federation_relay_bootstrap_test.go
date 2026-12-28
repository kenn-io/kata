package storetest

import (
	"crypto/ed25519"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
)

// R3/R9: an enabled root must enroll its first relay with the daemon's existing
// signing key, without waiting for another issue mutation to establish a pin.
// A restored public pin cannot silently switch to a different private key.
func TestRelayEnrollmentInitialRootSigningPin(t *testing.T) {
	for _, mode := range []string{"fresh", "key_conflict"} {
		t.Run(mode, func(t *testing.T) {
			projectAccessBackends(t, func(t *testing.T, store db.Storage) {
				fixture := daemontest.NewProjectAccessFixture(t, store)
				_, err := store.EnableProjectFederation(t.Context(), fixture.Private.ID, "admin")
				require.NoError(t, err)
				public, private, err := ed25519.GenerateKey(nil)
				require.NoError(t, err)
				var previous db.RootKeyPin
				if mode == "key_conflict" {
					previousPublic, _, err := ed25519.GenerateKey(nil)
					require.NoError(t, err)
					previous = db.RootKeyPin{ProjectUID: fixture.Private.UID, AuthorityUID: store.InstanceUID(), KeyID: db.RootPublicKeyID(previousPublic), PublicKey: previousPublic}
					require.NoError(t, store.PinRootAuthority(t.Context(), previous))
				}
				signer := db.RootAttributionSigner{AuthorityUID: store.InstanceUID(), PrivateKey: private}
				server := daemon.NewServer(httpd.Config{DB: store, Auth: config.AuthConfig{Token: "bootstrap-test-token", RequireTokenIdentity: true}, RootSigning: httpd.NewRootSigning(signer)})
				t.Cleanup(func() { require.NoError(t, server.Close()) })
				endpoint := httptest.NewServer(server.Handler())
				t.Cleanup(endpoint.Close)
				request := daemontest.ProjectAccessFixture{Store: store, Server: endpoint}
				body := map[string]any{"project_id": fixture.Private.ID, "spoke_instance_uid": "00000000000000000000000002", "token": "narrow-enrollment-test-token", "capabilities": "claim,pull,push", "relay": map[string]any{"protocol_version": 1, "serve_downstream": true}}
				code, _, raw := request.Request(t, http.MethodPost, "/api/v1/federation/enrollments", "member", body, nil)
				if mode == "key_conflict" {
					require.Equal(t, http.StatusConflict, code, string(raw))
					pin, err := store.RootAuthority(t.Context(), fixture.Private.UID)
					require.NoError(t, err)
					require.Equal(t, previous.KeyID, pin.KeyID)
					enrollments, err := store.ListFederationEnrollments(t.Context())
					require.NoError(t, err)
					require.Empty(t, enrollments)
					return
				}
				require.Equal(t, http.StatusOK, code, string(raw))
				pin, err := store.RootAuthority(t.Context(), fixture.Private.UID)
				require.NoError(t, err)
				require.Equal(t, db.RootPublicKeyID(public), pin.KeyID)
				require.Equal(t, store.InstanceUID(), pin.AuthorityUID)
				require.Contains(t, string(raw), pin.KeyID)
				// An exact replay preserves the same active root pin and narrow grant.
				code, _, raw = request.Request(t, http.MethodPost, "/api/v1/federation/enrollments", "member", body, nil)
				require.Equal(t, http.StatusOK, code, string(raw))
				enrollments, err := store.ListFederationEnrollments(t.Context())
				require.NoError(t, err)
				require.Len(t, enrollments, 1)
			})
		})
	}
}

func TestRelayMetadataReportsRestoredRootKeyConflictForRemotePeer(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		fixture := daemontest.NewProjectAccessFixture(t, store)
		_, err := store.EnableProjectFederation(t.Context(), fixture.Private.ID, "admin")
		require.NoError(t, err)
		_, currentKey, err := ed25519.GenerateKey(nil)
		require.NoError(t, err)
		start := func(key ed25519.PrivateKey) *httpd.Server {
			server := daemon.NewServer(httpd.Config{DB: store, Auth: config.AuthConfig{Token: "bootstrap-test-token", RequireTokenIdentity: true}, RootSigning: httpd.NewRootSigning(db.RootAttributionSigner{AuthorityUID: store.InstanceUID(), PrivateKey: key})})
			t.Cleanup(func() { require.NoError(t, server.Close()) })
			return server
		}
		current := start(currentKey)
		owner := httptest.NewServer(current.Handler())
		t.Cleanup(owner.Close)
		request := daemontest.ProjectAccessFixture{Store: store, Server: owner}
		body := map[string]any{"project_id": fixture.Private.ID, "spoke_instance_uid": "00000000000000000000000002", "token": "narrow-enrollment-test-token", "capabilities": "claim,pull,push", "relay": map[string]any{"protocol_version": 1, "serve_downstream": true}}
		code, _, raw := request.Request(t, http.MethodPost, "/api/v1/federation/enrollments", "member", body, nil)
		require.Equal(t, http.StatusOK, code, string(raw))

		metadata := func(server *httpd.Server) (int, []byte) {
			// Exercise the normal TCP listener with a remote peer address, rather
			// than letting httptest's loopback address grant owner authority.
			endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				r.RemoteAddr = "192.0.2.1:12345"
				server.Handler().ServeHTTP(w, r)
			}))
			t.Cleanup(endpoint.Close)
			remote := daemontest.ProjectAccessFixture{Store: store, Server: endpoint}
			status, _, response := remote.Request(t, http.MethodGet, fmt.Sprintf("/api/v1/projects/%d/federation/metadata", fixture.Private.ID), "", nil, map[string]string{"Authorization": "Bearer narrow-enrollment-test-token"})
			return status, response
		}
		code, raw = metadata(current)
		require.Equal(t, http.StatusOK, code, string(raw))
		_, restoredKey, err := ed25519.GenerateKey(nil)
		require.NoError(t, err)
		code, raw = metadata(start(restoredKey))
		require.Equal(t, http.StatusConflict, code, string(raw))
		require.Equal(t, "root_signing_key_conflict", daemontest.BridgeErrorCode(t, raw))
	})
}
