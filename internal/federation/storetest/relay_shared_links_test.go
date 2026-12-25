package storetest

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/federation/federationtest"
)

// Use the existing real HTTP matrix nodes and transport, including both peer
// arrival orders at each hop; no special reference or projection fixture.
func TestRelaySharedLinksAcrossHops(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		for _, reverse := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/reverse=%v", backend, reverse), func(t *testing.T) {
				ctx := t.Context()
				root := federationtest.NewRelayMatrixNode(t, backend, "root-member")
				hub := federationtest.NewRelayMatrixNode(t, backend, "hub-member")
				leaf := federationtest.NewRelayMatrixNode(t, backend, "leaf-member")
				roots := []*federationtest.RelayMatrixNode{root, root}
				hubs := []*federationtest.RelayMatrixNode{{Store: hub.Store, HTTP: hub.HTTP, Signer: hub.Signer, UserToken: hub.UserToken, Account: hub.Account, Credentials: hub.Credentials},
					{Store: hub.Store, HTTP: hub.HTTP, Signer: hub.Signer, UserToken: hub.UserToken, Account: hub.Account, Credentials: hub.Credentials}}
				leaves := []*federationtest.RelayMatrixNode{{Store: leaf.Store, HTTP: leaf.HTTP, Signer: leaf.Signer, UserToken: leaf.UserToken, Account: leaf.Account, Credentials: leaf.Credentials},
					{Store: leaf.Store, HTTP: leaf.HTTP, Signer: leaf.Signer, UserToken: leaf.UserToken, Account: leaf.Account, Credentials: leaf.Credentials}}
				var projects [2]db.Project
				var issues [2]db.Issue
				for i, name := range []string{"first-shared", "second-shared"} {
					project, err := root.Store.CreateProject(ctx, name)
					require.NoError(t, err)
					projects[i] = project
					_, err = root.Store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
					require.NoError(t, err)
					root.Project = project
					federationtest.EnrollRelayMatrixReplica(t, roots[i], hubs[i], name+"-hub", true)
					federationtest.SyncRelayMatrixNode(t, hubs[i])
					federationtest.EnrollRelayMatrixReplica(t, hubs[i], leaves[i], name+"-leaf", false)
					federationtest.SyncRelayMatrixNode(t, leaves[i])
					issues[i], _, err = root.Store.CreateIssue(feddb.WithRootAttribution(ctx, root.Signer, root.Account), db.CreateIssueParams{ProjectID: project.ID, Author: "assistant", Title: "Shared endpoint"})
					require.NoError(t, err)
				}
				_, _, err := root.Store.CreateLinkAndEvent(feddb.WithRootAttribution(ctx, root.Signer, root.Account), db.CreateLinkParams{FromIssueID: issues[0].ID, ToIssueID: issues[1].ID, Type: "blocks", Author: root.Account},
					db.LinkEventParams{EventType: "issue.linked", EventIssueID: issues[0].ID, Actor: root.Account, FromUID: issues[0].UID, ToUID: issues[1].UID, FromShortID: issues[0].ShortID, ToShortID: issues[1].ShortID})
				require.NoError(t, err)
				rootCtx := feddb.WithRootAttribution(ctx, root.Signer, root.Account)
				newParent, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{ProjectID: projects[0].ID, Title: "New parent", Author: root.Account})
				require.NoError(t, err)
				linkEvent := func(eventType string, parent db.Issue) db.LinkEventParams {
					return db.LinkEventParams{EventType: eventType, EventIssueID: issues[0].ID, Actor: root.Account, FromUID: issues[0].UID, ToUID: parent.UID, FromShortID: issues[0].ShortID, ToShortID: parent.ShortID}
				}
				oldLink, _, err := root.Store.CreateLinkAndEvent(rootCtx, db.CreateLinkParams{FromIssueID: issues[0].ID, ToIssueID: issues[1].ID, Type: "parent", Author: root.Account}, linkEvent("issue.linked", issues[1]))
				require.NoError(t, err)
				order := []int{0, 1}
				if reverse {
					order = []int{1, 0}
				}
				for _, nodes := range [][]*federationtest.RelayMatrixNode{hubs, leaves} {
					for _, i := range order {
						federationtest.SyncRelayMatrixNode(t, nodes[i])
					}
					links, err := nodes[0].Store.LinksByIssue(ctx, issueIDForRelayMatrix(t, nodes[0], issues[0].UID))
					require.NoError(t, err)
					require.Len(t, links, 2)
					for _, link := range links {
						require.Equal(t, issues[1].UID, link.ToIssueUID)
					}
				}
				_, err = root.Store.(db.ParentLinkReplacementStorage).ReplaceParentAndEvents(rootCtx, db.ReplaceParentAndEventsParams{
					ExpectedParentLinkID: oldLink.ID, ExpectedParentIssueID: issues[1].ID,
					Link:        db.CreateLinkParams{FromIssueID: issues[0].ID, ToIssueID: newParent.ID, Type: "parent", Author: root.Account},
					UnlinkEvent: linkEvent("issue.unlinked", issues[1]), LinkEvent: linkEvent("issue.linked", newParent),
				})
				require.NoError(t, err)
				for _, nodes := range [][]*federationtest.RelayMatrixNode{hubs, leaves} {
					for _, i := range order {
						federationtest.SyncRelayMatrixNode(t, nodes[i])
					}
					childID := issueIDForRelayMatrix(t, nodes[0], issues[0].UID)
					parent, err := nodes[0].Store.ParentOf(ctx, childID)
					require.NoError(t, err)
					require.Equal(t, newParent.UID, parent.ToIssueUID)
					links, err := nodes[0].Store.LinksByIssue(ctx, childID)
					require.NoError(t, err)
					require.Len(t, links, 2)
				}
			})
		}
	}
}
