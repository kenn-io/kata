package storetest

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation/federationtest"
	"go.kenn.io/kata/internal/jsonl"
)

// Tasks that were linked to a private task while the project was disconnected
// sync once the links are gone. The hub and the bridge's own peers get the
// tasks, and never learn that the private one exists.
func TestRelayPublishesIssuesWhosePrivateLinkWasRemoved(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			rootCtx := db.WithRootAttribution(ctx, root.Signer, root.Account)
			shared, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{ProjectID: root.Project.ID, Title: "Shared task", Author: root.Account})
			require.NoError(t, err)
			relay := federationtest.NewRelayMatrixNode(t, backend, "relay-member")
			federationtest.EnrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			federationtest.SyncRelayMatrixNode(t, relay)

			_, err = relay.Store.LeaveFederationReplica(ctx, relay.Project.ID)
			require.NoError(t, err)
			home, err := relay.Store.CreateProject(ctx, "private-project")
			require.NoError(t, err)
			private, _, err := relay.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: home.ID, Title: "Private task", Author: relay.Account})
			require.NoError(t, err)
			known, err := relay.Store.IssueByUID(ctx, shared.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			_, _, err = relay.Store.CreateLinkAndEvent(ctx,
				db.CreateLinkParams{FromIssueID: known.ID, ToIssueID: private.ID, Type: "related", Author: relay.Account},
				db.LinkEventParams{EventType: "issue.linked", EventIssueID: known.ID, FromShortID: known.ShortID, FromUID: known.UID, ToShortID: private.ShortID, ToUID: private.UID, Actor: relay.Account})
			require.NoError(t, err)
			offline, _, err := relay.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: relay.Project.ID, Title: "Offline task", Body: "first text", Author: relay.Account,
				Links: []db.InitialLink{{Type: "related", ToNumber: private.ID}, {Type: "blocks", ToNumber: known.ID}},
			})
			require.NoError(t, err)
			for _, issue := range []db.Issue{known, offline} {
				links, err := relay.Store.LinksByIssue(ctx, issue.ID)
				require.NoError(t, err)
				for _, link := range links {
					if link.Type != "related" {
						continue
					}
					_, err = relay.Store.DeleteLinkAndEvent(ctx, link,
						db.LinkEventParams{EventType: "issue.unlinked", EventIssueID: issue.ID, FromShortID: issue.ShortID, FromUID: issue.UID, ToShortID: private.ShortID, ToUID: private.UID, Actor: relay.Account})
					require.NoError(t, err)
				}
			}
			// One edit drops a private link and changes two shared ones.
			mixed, _, err := relay.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: relay.Project.ID, Title: "Mixed edit", Author: relay.Account,
				Links: []db.InitialLink{{Type: "blocks", ToNumber: private.ID}, {Type: "blocks", ToNumber: known.ID}},
			})
			require.NoError(t, err)
			_, err = relay.Store.EditIssueAtomic(ctx, db.EditIssueAtomicParams{IssueID: mixed.ID, Actor: relay.Account,
				RemoveBlocks: []int64{private.ID, known.ID}, AddBlocks: []int64{offline.ID}})
			require.NoError(t, err)
			edited := "edited text"
			_, _, _, err = relay.Store.EditIssue(ctx, db.EditIssueParams{IssueID: offline.ID, Body: &edited, Actor: relay.Account})
			require.NoError(t, err)

			reconnectRelay(t, root, relay)
			_, _, err = relay.Store.CreateComment(ctx, db.CreateCommentParams{IssueID: offline.ID, Author: relay.Account, Body: "written after reconnecting"})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)
			leaf := federationtest.NewRelayMatrixNode(t, backend, "leaf-member")
			federationtest.EnrollRelayMatrixReplica(t, relay, leaf, "leaf-project", false)
			federationtest.SyncRelayMatrixNode(t, leaf)

			for name, node := range map[string]db.Storage{"hub": root.Store, "relay": relay.Store, "leaf": leaf.Store} {
				got, err := node.IssueByUID(ctx, offline.UID, db.IncludeDeletedNo)
				require.NoError(t, err, name)
				require.Equal(t, edited, got.Body, name)
				links, err := node.LinksByIssue(ctx, got.ID)
				require.NoError(t, err, name)
				require.Len(t, links, 2, name)
				for _, link := range links {
					require.Equal(t, "blocks", link.Type, name)
				}
				comments, err := node.CommentsByIssue(ctx, got.ID)
				require.NoError(t, err, name)
				require.Len(t, comments, 1, name)
				got, err = node.IssueByUID(ctx, mixed.UID, db.IncludeDeletedNo)
				require.NoError(t, err, name)
				links, err = node.LinksByIssue(ctx, got.ID)
				require.NoError(t, err, name)
				require.Len(t, links, 1, name)
				peer, err := node.IssueByID(ctx, links[0].ToIssueID)
				require.NoError(t, err, name)
				require.Equal(t, offline.UID, peer.UID, name)
				if name == "relay" {
					continue
				}
				var history bytes.Buffer
				require.NoError(t, jsonl.Export(ctx, node, &history, jsonl.ExportOptions{IncludeDeleted: true}), name)
				require.Contains(t, history.String(), offline.UID, name)
				require.NotContains(t, history.String(), private.UID, name)
				require.NotContains(t, history.String(), `"`+private.ShortID+`"`, name)
			}
		})
	}
}

// A backup of a project that left its hub still carries the hub's receipts. It
// can be restored as a new instance, which gets its own identity.
func TestRelayBackupRestoresAsNewInstance(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			relay := federationtest.NewRelayMatrixNode(t, backend, "relay-member")
			federationtest.EnrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			accepted, _, err := relay.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.Project.ID, Title: "Accepted task", Author: relay.Account})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)
			_, err = relay.Store.LeaveFederationReplica(ctx, relay.Project.ID)
			require.NoError(t, err)
			var backup bytes.Buffer
			require.NoError(t, jsonl.Export(ctx, relay.Store, &backup, jsonl.ExportOptions{IncludeDeleted: true}))

			restored := federationtest.OpenRelayMatrixStore(t, backend, false)
			own := restored.InstanceUID()
			require.NoError(t, jsonl.ImportWithOptions(ctx, &backup, restored, jsonl.ImportOptions{RequireFreshTarget: true, NewInstance: true}))

			require.Equal(t, own, restored.InstanceUID())
			former, err := restored.FormerInstanceUIDs(ctx)
			require.NoError(t, err)
			require.Contains(t, former, relay.Store.InstanceUID())
			_, err = restored.IssueByUID(ctx, accepted.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
		})
	}
}
