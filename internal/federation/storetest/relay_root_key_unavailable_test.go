package storetest

import (
	"crypto/ed25519"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation/federationtest"
)

// A relay pushing to a hub that restarted without its root key gets the
// recovery error the hub operator needs, and its write stays pending.
func TestRelayAcceptanceReportsUnavailableRootKey(t *testing.T) {
	root := federationtest.NewRelayMatrixNode(t, "sqlite", "company-member")
	personal := federationtest.NewRelayMatrixNode(t, "sqlite", "personal-member")
	project, err := root.Store.CreateProject(t.Context(), "shared-project")
	require.NoError(t, err)
	root.Project = project
	_, err = root.Store.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
	require.NoError(t, err)
	public := root.Signer.PrivateKey.Public().(ed25519.PublicKey)
	require.NoError(t, root.Store.PinRootAuthority(t.Context(), db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: root.Store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}))
	federationtest.EnrollRelayMatrixReplica(t, root, personal, "personal-alias", false)
	federationtest.SyncRelayMatrixNode(t, personal)

	root.UseRootKey(t, nil)
	_, _, err = personal.Store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: personal.Project.ID, Author: "leaf-agent", Title: "Waits for the hub's key"})
	require.NoError(t, err)
	binding, err := personal.Store.FederationBindingByProject(t.Context(), personal.Project.ID)
	require.NoError(t, err)
	// Sync stops earlier, at the metadata handshake. Post the retained batch
	// directly, as a relay already past its handshake would.
	pending, err := personal.Store.PendingRelayDeliveries(t.Context(), binding.RelayConfig.BindingUID, db.RelayStreamEvent, 100)
	require.NoError(t, err)
	require.NotEmpty(t, pending)
	before, err := root.Store.MaxEventID(t.Context())
	require.NoError(t, err)
	code, raw := postRelayCredentialRequest(t, root.HTTP, fmt.Sprintf("/api/v1/projects/%d/federation/relay:accept", root.Project.ID), personal.Credential.Token, db.RelayBatch{Stream: db.RelayStreamEvent, Envelopes: pending})
	require.Equal(t, http.StatusConflict, code, string(raw))
	require.Contains(t, string(raw), "root_signing_key_unavailable")
	require.Contains(t, string(raw), fmt.Sprintf("kata federation root-key repin --project id:%d", project.ID))
	after, err := root.Store.MaxEventID(t.Context())
	require.NoError(t, err)
	require.Equal(t, before, after, "the refused write never commits on the hub")
}
