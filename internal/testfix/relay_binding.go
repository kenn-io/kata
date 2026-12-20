package testfix

import (
	"crypto/ed25519"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

// BindTestSpoke creates a spoke before relay negotiation.
func BindTestSpoke(t *testing.T, store db.Storage, project db.Project) {
	t.Helper()
	_, err := store.UpsertFederationBinding(t.Context(), db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://daemon.example", HubProjectID: 7, HubProjectUID: project.UID,
		Actor: "member", Enabled: true, PushEnabled: true, ReplayHorizonEventID: 1,
	})
	require.NoError(t, err)
}

// RecordRelayAuthority pins a synthetic authority and records a negotiated relay path.
func RecordRelayAuthority(t *testing.T, store db.Storage, project db.Project, serveDownstream bool) (string, string) {
	t.Helper()
	const root = "00000000000000000000000001"
	const upstream = "00000000000000000000000002"
	public, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	require.NoError(t, store.PinRootAuthority(t.Context(), db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: root, KeyID: db.RootPublicKeyID(public), PublicKey: public}))
	_, err = store.SetRelayBindingConfig(t.Context(), project.ID, db.RelayBindingConfig{
		ProtocolVersion: db.RelayProtocolVersion, BindingUID: "00000000000000000000000003",
		UpstreamInstanceUID: upstream, AuthorityUID: root, HubPath: []string{root, upstream, store.InstanceUID()}, LocalActor: "member", ResetEpoch: 1, ServeDownstream: serveDownstream,
	})
	require.NoError(t, err)
	return root, upstream
}
