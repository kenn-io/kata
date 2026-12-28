package federationapi_test

import (
	"crypto/ed25519"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/db"
)

// Downstream relay is an explicit opt-in: an enrollment that omits
// serve_downstream succeeds and creates a leaf grant.
func TestRelayEnrollmentDefaultsToLeaf(t *testing.T) {
	store := daemontest.OpenReplicaServiceStore(t)
	f := daemontest.NewProjectAccessFixture(t, store)
	ctx := t.Context()
	_, err := store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: f.Private.ID, Role: db.FederationRoleHub, HubProjectID: f.Private.ID, HubProjectUID: f.Private.UID, Enabled: true})
	require.NoError(t, err)
	pub, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	require.NoError(t, store.PinRootAuthority(ctx, db.RootKeyPin{ProjectUID: f.Private.UID, AuthorityUID: store.InstanceUID(), KeyID: db.RootPublicKeyID(pub), PublicKey: pub}))
	//nolint:gosec // This is a deterministic fixture credential, never an operational secret.
	body := map[string]any{"spoke_instance_uid": "00000000000000000000000006", "project_id": f.Private.ID, "capabilities": "claim,pull,push", "token": "leaf-relay-default-test-token", "relay": map[string]any{"protocol_version": 1}}
	status, _, raw := f.Request(t, http.MethodPost, "/api/v1/federation/enrollments", "member", body, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	enrollments, err := store.ListFederationEnrollments(ctx)
	require.NoError(t, err)
	require.Len(t, enrollments, 1)
	require.Equal(t, db.RelayProtocolVersion, enrollments[0].RelayProtocolVersion)
	require.False(t, enrollments[0].RelayServeDownstream)
}
