package storetest

import (
	"crypto/ed25519"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/federation/federationtest"
)

// relayResetHierarchy builds root -> relay (serving downstream) -> device and
// synchronizes every hop so each node holds the same verified issues.
func relayResetHierarchy(t *testing.T, backend string) (root, relay, device *federationtest.RelayMatrixNode, pin db.RootKeyPin) {
	t.Helper()
	root = federationtest.NewRelayMatrixNode(t, backend, "root-member")
	relay = federationtest.NewRelayMatrixNode(t, backend, "relay-member")
	device = federationtest.NewRelayMatrixNode(t, backend, "device-member")
	project, err := root.Store.CreateProject(t.Context(), "shared-project")
	require.NoError(t, err)
	root.Project = project
	_, err = root.Store.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
	require.NoError(t, err)
	public := root.Signer.PrivateKey.Public().(ed25519.PublicKey)
	pin = db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: root.Store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}
	require.NoError(t, root.Store.PinRootAuthority(t.Context(), pin))
	federationtest.EnrollRelayMatrixReplica(t, root, relay, "relay-alias", true)
	federationtest.SyncRelayMatrixNode(t, relay)
	federationtest.EnrollRelayMatrixReplica(t, relay, device, "device-alias", false)
	federationtest.SyncRelayMatrixNode(t, device)
	return root, relay, device, pin
}

func createRootIssue(t *testing.T, root *federationtest.RelayMatrixNode, title string) db.Issue {
	t.Helper()
	issue, _, err := root.Store.CreateIssue(feddb.WithRootAttribution(t.Context(), root.Signer, root.Account), db.CreateIssueParams{ProjectID: root.Project.ID, Author: "source-agent", Title: title})
	require.NoError(t, err)
	return issue
}

// requireRootIssueSet checks that a node holds exactly the root's verified
// issues, with creation proof that verifies against the root pin.
func requireRootIssueSet(t *testing.T, node *federationtest.RelayMatrixNode, projectUID string, pin db.RootKeyPin, present []db.Issue, absent []db.Issue) {
	t.Helper()
	for _, issue := range present {
		got, err := node.Store.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedYes)
		require.NoError(t, err, "%s must hold %q", node.Account, issue.Title)
		require.Equal(t, issue.Title, got.Title)
		require.Equal(t, "verified", got.Verification)
		require.Equal(t, "root-member", got.AccountableActor)
		proof, err := node.Store.EntityAttribution(t.Context(), projectUID, "issue", issue.UID)
		require.NoError(t, err)
		require.NoError(t, db.VerifyRootReceipt(pin, proof))
	}
	for _, issue := range absent {
		_, err := node.Store.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedYes)
		require.ErrorIs(t, err, db.ErrNotFound, "%s must not hold %q", node.Account, issue.Title)
	}
}

// A root purge must not force an operator to dismantle a healthy hierarchy:
// the relay installs the root reset while keeping its downstream grant, and
// the device installs the forwarded checkpoint on its next sync.
func TestRelayRootResetKeepsDownstreamHierarchy(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			root, relay, device, pin := relayResetHierarchy(t, backend)
			kept := createRootIssue(t, root, "Kept issue")
			purged := createRootIssue(t, root, "Purged issue")
			federationtest.SyncRelayMatrixNode(t, relay)
			federationtest.SyncRelayMatrixNode(t, device)
			requireRootIssueSet(t, device, root.Project.UID, pin, []db.Issue{kept, purged}, nil)

			_, err := root.Store.PurgeIssue(t.Context(), purged.ID, "admin", nil)
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)
			requireRootIssueSet(t, relay, root.Project.UID, pin, []db.Issue{kept}, []db.Issue{purged})
			deviceBinding, err := device.Store.FederationBindingByProject(t.Context(), device.Project.ID)
			require.NoError(t, err)
			bootstrap := relay.Store.(feddb.RelayResetBootstrapStore)
			required, err := bootstrap.RelayEnrollmentNeedsReset(t.Context(), deviceBinding.RelayConfig.BindingUID)
			require.NoError(t, err)
			require.True(t, required, "the relay advertises the forwarded reset to its downstream")
			federationtest.SyncRelayMatrixNode(t, device)
			requireRootIssueSet(t, device, root.Project.UID, pin, []db.Issue{kept}, []db.Issue{purged})
			required, err = bootstrap.RelayEnrollmentNeedsReset(t.Context(), deviceBinding.RelayConfig.BindingUID)
			require.NoError(t, err)
			require.False(t, required, "the downstream grant stays active in its new epoch")

			after := createRootIssue(t, root, "After the reset")
			federationtest.SyncRelayMatrixNode(t, relay)
			federationtest.SyncRelayMatrixNode(t, device)
			requireRootIssueSet(t, device, root.Project.UID, pin, []db.Issue{kept, after}, []db.Issue{purged})
			quarantines, err := device.Store.ActiveFederationQuarantinesByProject(t.Context(), device.Project.ID)
			require.NoError(t, err)
			require.Empty(t, quarantines)
		})
	}
}

// A delivery the device never acknowledged is superseded by the forwarded
// checkpoint: the device must not resurrect an issue the root purged.
func TestRelayRootResetSupersedesUnacknowledgedDownstreamDeliveries(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			root, relay, device, pin := relayResetHierarchy(t, backend)
			kept := createRootIssue(t, root, "Kept issue")
			federationtest.SyncRelayMatrixNode(t, relay)
			federationtest.SyncRelayMatrixNode(t, device)

			transient := createRootIssue(t, root, "Transient issue")
			federationtest.SyncRelayMatrixNode(t, relay)
			requireRootIssueSet(t, relay, root.Project.UID, pin, []db.Issue{kept, transient}, nil)
			_, err := root.Store.PurgeIssue(t.Context(), transient.ID, "admin", nil)
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)
			federationtest.SyncRelayMatrixNode(t, device)
			requireRootIssueSet(t, device, root.Project.UID, pin, []db.Issue{kept}, []db.Issue{transient})
			federationtest.SyncRelayMatrixNode(t, device)
			requireRootIssueSet(t, device, root.Project.UID, pin, []db.Issue{kept}, []db.Issue{transient})

			after := createRootIssue(t, root, "After the reset")
			federationtest.SyncRelayMatrixNode(t, relay)
			federationtest.SyncRelayMatrixNode(t, device)
			requireRootIssueSet(t, device, root.Project.UID, pin, []db.Issue{kept, after}, []db.Issue{transient})
			quarantines, err := device.Store.ActiveFederationQuarantinesByProject(t.Context(), device.Project.ID)
			require.NoError(t, err)
			require.Empty(t, quarantines)
		})
	}
}
