package storetest

import (
	"crypto/ed25519"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/federation/federationtest"
)

// A root purge travels root -> relay -> relay -> device as a forward of a
// forward. A relay whose own downstream still owes work the root has not
// accepted refuses its installation with the exact error that names that
// downstream, and succeeds once the root receipt has reached it.
func TestRelayRootResetForwardsThroughTwoRelays(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			root := federationtest.NewRelayMatrixNode(t, backend, "root-member")
			upper := federationtest.NewRelayMatrixNode(t, backend, "upper-relay-member")
			lower := federationtest.NewRelayMatrixNode(t, backend, "lower-relay-member")
			device := federationtest.NewRelayMatrixNode(t, backend, "device-member")
			sibling := federationtest.NewRelayMatrixNode(t, backend, "sibling-member")
			project, err := root.Store.CreateProject(t.Context(), "shared-project")
			require.NoError(t, err)
			root.Project = project
			_, err = root.Store.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
			require.NoError(t, err)
			public := root.Signer.PrivateKey.Public().(ed25519.PublicKey)
			pin := db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: root.Store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}
			require.NoError(t, root.Store.PinRootAuthority(t.Context(), pin))
			federationtest.EnrollRelayMatrixReplica(t, root, upper, "upper-alias", true)
			federationtest.SyncRelayMatrixNode(t, upper)
			federationtest.EnrollRelayMatrixReplica(t, upper, lower, "lower-alias", true)
			federationtest.SyncRelayMatrixNode(t, lower)
			federationtest.EnrollRelayMatrixReplica(t, lower, device, "device-alias", false)
			federationtest.EnrollRelayMatrixReplica(t, lower, sibling, "sibling-alias", false)
			kept := createRootIssue(t, root, "Kept issue")
			purged := createRootIssue(t, root, "Purged issue")
			for _, node := range []*federationtest.RelayMatrixNode{upper, lower, device, sibling} {
				federationtest.SyncRelayMatrixNode(t, node)
			}
			requireRootIssueSet(t, device, root.Project.UID, pin, []db.Issue{kept, purged}, nil)

			_, err = root.Store.PurgeIssue(t.Context(), purged.ID, "admin", nil)
			require.NoError(t, err)
			for _, node := range []*federationtest.RelayMatrixNode{upper, lower, device, sibling} {
				federationtest.SyncRelayMatrixNode(t, node)
				requireRootIssueSet(t, node, root.Project.UID, pin, []db.Issue{kept}, []db.Issue{purged})
			}

			// The root purges again and the upper relay has already forwarded that
			// reset when the sibling pushes its own issue to the lower relay, which
			// queues it for the offline device. The lower relay now owes the device
			// work the root has not accepted yet, so its installation must refuse
			// until the root receipt lands.
			second := createRootIssue(t, root, "Second purge")
			federationtest.SyncRelayMatrixNode(t, upper)
			federationtest.SyncRelayMatrixNode(t, lower)
			_, err = root.Store.PurgeIssue(t.Context(), second.ID, "admin", nil)
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, upper)
			local, _, err := sibling.Store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: sibling.Project.ID, Title: "Sibling issue", Author: "sibling-agent"})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, sibling)
			lowerBinding, err := lower.Store.FederationBindingByProject(t.Context(), lower.Project.ID)
			require.NoError(t, err)
			deviceBinding, err := device.Store.FederationBindingByProject(t.Context(), device.Project.ID)
			require.NoError(t, err)
			err = federation.SyncFederationOnce(t.Context(), lower.Store, lowerBinding, lower.Credential)
			require.ErrorIs(t, err, db.ErrFederationResetBlockedByPendingPush)
			require.ErrorContains(t, err, "downstream enrollment "+deviceBinding.RelayConfig.BindingUID+" still holds events deliveries the root has not accepted; let it synchronize or revoke it, then retry")
			retained, err := lower.Store.IssueByUID(t.Context(), local.UID, db.IncludeDeletedYes)
			require.NoError(t, err, "a refused installation keeps the relay's projection")
			require.Equal(t, "Sibling issue", retained.Title)

			// The upper relay carries the sibling's issue to the root and brings
			// the receipt back; the lower relay then installs and forwards.
			federationtest.SyncRelayMatrixNode(t, upper)
			federationtest.SyncRelayMatrixNode(t, lower)
			requireRootIssueSet(t, lower, root.Project.UID, pin, []db.Issue{kept, retained}, []db.Issue{purged, second})
			federationtest.SyncRelayMatrixNode(t, device)
			requireRootIssueSet(t, device, root.Project.UID, pin, []db.Issue{kept, retained}, []db.Issue{purged, second})
			federationtest.SyncRelayMatrixNode(t, sibling)
			requireRootIssueSet(t, sibling, root.Project.UID, pin, []db.Issue{kept, retained}, []db.Issue{purged, second})
			for _, node := range []*federationtest.RelayMatrixNode{device, sibling} {
				quarantines, err := node.Store.ActiveFederationQuarantinesByProject(t.Context(), node.Project.ID)
				require.NoError(t, err)
				require.Empty(t, quarantines)
			}
		})
	}
}
