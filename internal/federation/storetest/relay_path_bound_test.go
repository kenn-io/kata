package storetest

import (
	"crypto/ed25519"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation/federationtest"
)

func TestRelayCrossBranchDeliveryAtMaximumDepth(t *testing.T) {
	root := federationtest.NewRelayMatrixNode(t, "sqlite", "hub-member-root")
	project, err := root.Store.CreateProject(t.Context(), "cross-branch-project")
	require.NoError(t, err)
	root.Project = project
	_, err = root.Store.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
	require.NoError(t, err)
	public := root.Signer.PrivateKey.Public().(ed25519.PublicKey)
	require.NoError(t, root.Store.PinRootAuthority(t.Context(), db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: root.Store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}))

	makeBranch := func(side string) ([]*federationtest.RelayMatrixNode, *federationtest.RelayMatrixNode) {
		hubs := []*federationtest.RelayMatrixNode{root}
		parent := root
		for depth := 2; depth <= db.MaxRelayHubs; depth++ {
			child := federationtest.NewRelayMatrixNode(t, "sqlite", fmt.Sprintf("hub-member-%s-%d", side, depth))
			federationtest.EnrollRelayMatrixReplica(t, parent, child, fmt.Sprintf("%s-hub-%d", side, depth), true)
			hubs = append(hubs, child)
			parent = child
		}
		leaf := federationtest.NewRelayMatrixNode(t, "sqlite", "leaf-member-"+side)
		federationtest.EnrollRelayMatrixReplica(t, parent, leaf, side+"-leaf", false)
		return hubs, leaf
	}

	sourceHubs, sourceLeaf := makeBranch("source")
	destinationHubs, destinationLeaf := makeBranch("destination")
	issue, sourceEvent, err := sourceLeaf.Store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: sourceLeaf.Project.ID, Author: "source-assistant", Title: "Cross-branch delivery"})
	require.NoError(t, err)

	// Send the source up the deepest valid branch, through the shared root, and
	// down a second deepest branch. The maximum emitted path is the source leaf
	// plus both eight-hub paths with their shared root counted once.
	federationtest.SyncRelayMatrixNode(t, sourceLeaf)
	for depth := len(sourceHubs) - 1; depth > 0; depth-- {
		federationtest.SyncRelayMatrixNode(t, sourceHubs[depth])
	}
	for depth := 1; depth < len(destinationHubs); depth++ {
		federationtest.SyncRelayMatrixNode(t, destinationHubs[depth])
	}
	leafBinding, err := destinationLeaf.Store.FederationBindingByProject(t.Context(), destinationLeaf.Project.ID)
	require.NoError(t, err)
	pending, err := destinationHubs[len(destinationHubs)-1].Store.PendingRelayDeliveries(t.Context(), leafBinding.RelayConfig.BindingUID, db.RelayStreamEvent, 10)
	require.NoError(t, err)
	var issueDelivery *db.RelayEnvelope
	for i := range pending {
		if pending[i].SourceUID == sourceEvent.UID {
			issueDelivery = &pending[i]
			break
		}
	}
	require.NotNil(t, issueDelivery, "the source issue is pending for the final leaf")
	require.Equal(t, 2*db.MaxRelayHubs, len(issueDelivery.Path), "the deepest cross-branch delivery uses the full visited-path bound")
	federationtest.SyncRelayMatrixNode(t, destinationLeaf)

	mirrored, err := destinationLeaf.Store.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	require.Equal(t, issue.UID, mirrored.UID)
}
