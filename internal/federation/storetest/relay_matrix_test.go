package storetest

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	clientpkg "go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/federation/federationtest"
)

var errRelayPullPostCommitLookup = errors.New("post-commit event lookup failed")

type relayPullEventLookupFailureStorage struct {
	db.Storage
	db.RelayArtifactStorage
	feddb.RelayResetStore
}

func (s relayPullEventLookupFailureStorage) EventsByUIDs(context.Context, int64, []string) ([]db.Event, error) {
	return nil, errRelayPullPostCommitLookup
}

func TestRelayPullPublishesAcceptedEventsWithoutPostCommitLookup(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			root := federationtest.NewRelayMatrixNode(t, backend, "company-member")
			personal := federationtest.NewRelayMatrixNode(t, backend, "personal-member")
			project, err := root.Store.CreateProject(t.Context(), "shared-project")
			require.NoError(t, err)
			root.Project = project
			_, err = root.Store.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
			require.NoError(t, err)
			federationtest.EnrollRelayMatrixReplica(t, root, personal, "personal-alias", true)
			federationtest.SyncRelayMatrixNode(t, personal)

			issue, source, err := root.Store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Author: "source-assistant", Title: "upstream event"})
			require.NoError(t, err)
			binding, err := personal.Store.FederationBindingByProject(t.Context(), personal.Project.ID)
			require.NoError(t, err)
			var callbackProjectID int64
			var published []db.Event
			artifactStore, ok := personal.Store.(db.RelayArtifactStorage)
			require.True(t, ok)
			resetStore, ok := personal.Store.(feddb.RelayResetStore)
			require.True(t, ok)
			syncErr := federation.SyncFederationOnceWithPulledEvents(t.Context(), relayPullEventLookupFailureStorage{Storage: personal.Store, RelayArtifactStorage: artifactStore, RelayResetStore: resetStore}, binding, personal.Credential, clientpkg.Opts{}, func(projectID int64, events []db.Event) {
				callbackProjectID = projectID
				published = append(published, events...)
			})

			mirrored, err := personal.Store.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedYes)
			require.NoError(t, err, "the received event must already be committed")
			require.Equal(t, issue.UID, mirrored.UID)
			require.NoError(t, syncErr)
			require.Equal(t, personal.Project.ID, callbackProjectID)
			require.Len(t, published, 1)
			require.Equal(t, source.UID, published[0].UID)
		})
	}
}

// R1/R4/R5/A2: real HTTP through two hubs, two leaf devices, and a second
// personal relay. Each of the three backend roles independently varies.
// Artifact reuse, reset/crash/privacy and producer gates extend this topology;
// passing event/receipt transport alone does not complete those gates.
func TestRelayBidirectionalBackendMatrix(t *testing.T) {
	for _, rootBackend := range []string{"sqlite", "postgres"} {
		for _, relayBackend := range []string{"sqlite", "postgres"} {
			for _, leafBackend := range []string{"sqlite", "postgres"} {
				t.Run(fmt.Sprintf("%s_%s_%s", rootBackend, relayBackend, leafBackend), func(t *testing.T) {
					root := federationtest.NewRelayMatrixNode(t, rootBackend, "company-member")
					personal := federationtest.NewRelayMatrixNode(t, relayBackend, "personal-member")
					second := federationtest.NewRelayMatrixNode(t, relayBackend, "second-member")
					firstLeaf := federationtest.NewRelayMatrixNode(t, leafBackend, "first-member")
					secondLeaf := federationtest.NewRelayMatrixNode(t, leafBackend, "second-member")
					project, err := root.Store.CreateProject(t.Context(), "shared-project")
					require.NoError(t, err)
					root.Project = project
					_, err = root.Store.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
					require.NoError(t, err)
					public := root.Signer.PrivateKey.Public().(ed25519.PublicKey)
					pin := db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: root.Store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}
					require.NoError(t, root.Store.PinRootAuthority(t.Context(), pin))
					federationtest.EnrollRelayMatrixReplica(t, root, personal, "personal-alias", true)
					federationtest.EnrollRelayMatrixReplica(t, root, second, "second-alias", true)
					federationtest.EnrollRelayMatrixReplica(t, personal, firstLeaf, "first-alias", false)
					federationtest.EnrollRelayMatrixReplica(t, personal, secondLeaf, "second-leaf-alias", false)
					issue, source, err := firstLeaf.Store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: firstLeaf.Project.ID, Author: "source-assistant", Title: "Leaf-origin task"})
					require.NoError(t, err)
					federationtest.SyncRelayMatrixNode(t, firstLeaf)
					federationtest.SyncRelayMatrixNode(t, personal)
					for _, node := range []*federationtest.RelayMatrixNode{personal, firstLeaf, secondLeaf, second} {
						federationtest.SyncRelayMatrixNode(t, node)
					}
					for _, node := range []*federationtest.RelayMatrixNode{root, personal, firstLeaf, secondLeaf, second} {
						mirrored, err := node.Store.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedYes)
						require.NoError(t, err)
						require.Equal(t, "source-assistant", mirrored.Author)
						require.Equal(t, "company-member", mirrored.AccountableActor)
						proof, err := node.Store.EntityAttribution(t.Context(), project.UID, "issue", issue.UID)
						require.NoError(t, err)
						require.NoError(t, db.VerifyRootReceipt(pin, proof))
						require.Equal(t, source.UID, proof.EventUID)
						require.Equal(t, source.ContentHash, proof.ContentHash)
					}
					_, _, err = root.Store.CreateComment(feddb.WithRootAttribution(t.Context(), root.Signer, root.Account), db.CreateCommentParams{IssueID: issueIDForRelayMatrix(t, root, issue.UID), Author: root.Account, Body: "Root-origin reply", Teammate: "reviewer"})
					require.NoError(t, err)
					for _, node := range []*federationtest.RelayMatrixNode{personal, firstLeaf, secondLeaf, second} {
						federationtest.SyncRelayMatrixNode(t, node)
						federationtest.SyncRelayMatrixNode(t, node)
					}
					for _, node := range []*federationtest.RelayMatrixNode{root, personal, firstLeaf, secondLeaf, second} {
						comments, err := node.Store.CommentsByIssue(t.Context(), issueIDForRelayMatrix(t, node, issue.UID))
						require.NoError(t, err)
						require.Len(t, comments, 1)
						require.Equal(t, "Root-origin reply", comments[0].Body)
						require.Equal(t, "company-member", comments[0].AccountableActor)
						require.Equal(t, "reviewer", comments[0].Teammate)
					}
				})
			}
		}
	}
}

func issueIDForRelayMatrix(t *testing.T, node *federationtest.RelayMatrixNode, uid string) int64 {
	t.Helper()
	issue, err := node.Store.IssueByUID(t.Context(), uid, db.IncludeDeletedYes)
	require.NoError(t, err)
	return issue.ID
}
