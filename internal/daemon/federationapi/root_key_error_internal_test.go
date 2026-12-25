package federationapi

import (
	"crypto/ed25519"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/testfix"
)

func TestRootKeyRepinUsesProjectID(t *testing.T) {
	err := httpd.RootSigningKeyAPIError(&feddb.RootSigningKeyError{ProjectID: 42, Project: "review notes"})
	var got *api.APIError
	require.ErrorAs(t, err, &got)
	const command = `kata federation root-key repin --project id:42`
	require.Contains(t, got.Message, command)
	require.Equal(t, command, got.Hint)
}

func TestRelayHandshakeRepinUsesProjectID(t *testing.T) {
	ctx := t.Context()
	store := testfix.OpenStore(t)
	project, err := store.CreateProject(ctx, "Sam's notes")
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
	require.NoError(t, err)
	_, oldKey, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	require.NoError(t, store.PinRootAuthority(ctx, signerRootPin(project.UID, db.RootAttributionSigner{AuthorityUID: store.InstanceUID(), PrivateKey: oldKey})))
	_, newKey, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	for message, key := range map[string]ed25519.PrivateKey{
		"root signing key is unavailable":              nil,
		"root pin differs from the loaded signing key": newKey,
	} {
		signing := httpd.NewRootSigning(db.RootAttributionSigner{AuthorityUID: store.InstanceUID(), PrivateKey: key})
		_, err := relayHandshake(ctx, store, signing, project.ID, "peer", false)
		var got *api.APIError
		require.ErrorAs(t, err, &got)
		require.Equal(t, message, got.Message)
		require.Contains(t, got.Hint, fmt.Sprintf("kata federation root-key repin --project id:%d", project.ID))
	}
}
