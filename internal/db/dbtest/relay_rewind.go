package dbtest

import (
	"crypto/ed25519"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

// RunRelayRewind checks that a restored upstream receives the original bytes.
func RunRelayRewind(t *testing.T, store db.Storage) {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "rewind-project")
	require.NoError(t, err)
	root := "00000000000000000000000002"
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example", HubProjectID: 42, HubProjectUID: project.UID, Actor: "member", PushEnabled: true, Enabled: true})
	require.NoError(t, err)
	public, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	require.NoError(t, store.PinRootAuthority(ctx, db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: root, KeyID: db.RootPublicKeyID(public), PublicKey: public}))
	config := db.RelayBindingConfig{ProtocolVersion: db.RelayProtocolVersion, BindingUID: "00000000000000000000000005", UpstreamInstanceUID: root, AuthorityUID: root, HubPath: []string{root, store.InstanceUID()}, LocalActor: "member", ResetEpoch: 1}
	_, err = store.SetRelayBindingConfig(ctx, project.ID, config)
	require.NoError(t, err)
	through, err := store.RelayAcknowledgedThrough(ctx, config.BindingUID, 1, db.RelayStreamEvent)
	require.NoError(t, err)
	require.Zero(t, through)
	for _, title := range []string{"First", "Second"} {
		_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: title, Author: "member"})
		require.NoError(t, err)
	}
	offered, err := store.PendingRelayDeliveries(ctx, config.BindingUID, db.RelayStreamEvent, 10)
	require.NoError(t, err)
	require.Len(t, offered, 2)
	require.NoError(t, store.AckRelayDeliveries(ctx, config.BindingUID, 1, db.RelayStreamEvent, offered[1].Sequence, offered[1].Digest))
	through, err = store.RelayAcknowledgedThrough(ctx, config.BindingUID, 1, db.RelayStreamEvent)
	require.NoError(t, err)
	require.Equal(t, offered[1].Sequence, through)
	changed, err := store.RewindRelayDeliveries(ctx, config.BindingUID, 1, offered[0].Sequence)
	require.NoError(t, err)
	require.True(t, changed)
	through, err = store.RelayAcknowledgedThrough(ctx, config.BindingUID, 1, db.RelayStreamEvent)
	require.NoError(t, err)
	require.Equal(t, offered[0].Sequence, through)
	replayed, err := store.PendingRelayDeliveries(ctx, config.BindingUID, db.RelayStreamEvent, 10)
	require.NoError(t, err)
	require.Equal(t, offered[1:], replayed)
	binding, err := store.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	require.True(t, binding.RelayConfig.UpstreamRestored)
	changed, err = store.RewindRelayDeliveries(ctx, config.BindingUID, 1, offered[0].Sequence)
	require.NoError(t, err)
	require.False(t, changed)
	_, err = store.RewindRelayDeliveries(ctx, config.BindingUID, 2, 0)
	require.Error(t, err)
}
