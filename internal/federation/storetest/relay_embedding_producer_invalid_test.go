package storetest

import (
	"crypto/ed25519"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/embedding"
	"go.kenn.io/kata/internal/federation/federationtest"
)

// R7: malformed configuration retained by an older backup defers embedding
// generation while ordinary relay enrollment and issue replication continue.
func TestMalformedProducerRelayContinues(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		for _, mode := range []string{"existing_enrollment", "new_enrollment"} {
			t.Run(backend+"/"+mode, func(t *testing.T) {
				ctx := t.Context()
				root := federationtest.NewRelayMatrixNode(t, backend, "root-member")
				relay := federationtest.NewRelayMatrixNode(t, backend, "relay-member")
				project, err := root.Store.CreateProject(ctx, "invalid-producer-project")
				require.NoError(t, err)
				root.Project = project
				_, err = root.Store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
				require.NoError(t, err)
				public := root.Signer.PrivateKey.Public().(ed25519.PublicKey)
				require.NoError(t, root.Store.PinRootAuthority(ctx, db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: root.Store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}))
				if mode == "existing_enrollment" {
					federationtest.EnrollRelayMatrixReplica(t, root, relay, "existing-relay", true)
				}
				client, err := embedding.New(embedding.Config{BaseURL: "https://embedding.example", Model: "example-model", Dims: 2})
				require.NoError(t, err)
				recipe, err := client.ArtifactIdentity("", "", "")
				require.NoError(t, err)
				recipe.Dimensions = 0
				raw, err := json.Marshal(db.ProjectEmbeddingProducer{ProducerInstanceUID: root.Store.InstanceUID(), Recipe: recipe})
				require.NoError(t, err)
				metadata, err := json.Marshal(map[string]jsontext.Value{db.ProjectEmbeddingMetadataKey: raw})
				require.NoError(t, err)
				// This seeds the explicit retained-backup contract; normal patches reject it.
				if pg, ok := root.Store.(*pgstore.Store); ok {
					_, err = pg.ExecContext(ctx, `UPDATE projects SET metadata=$1 WHERE id=$2`, string(metadata), project.ID)
				} else {
					_, err = root.Store.(*sqlitestore.Store).ExecContext(ctx, `UPDATE projects SET metadata=? WHERE id=?`, string(metadata), project.ID)
				}
				require.NoError(t, err)
				issue, _, err := root.Store.CreateIssue(feddb.WithRootAttribution(ctx, root.Signer, root.Account), db.CreateIssueParams{ProjectID: project.ID, Title: "Content survives invalid embedding configuration", Author: "assistant"})
				require.NoError(t, err)
				if mode == "new_enrollment" {
					federationtest.EnrollRelayMatrixReplica(t, root, relay, "new-relay", true)
				}
				federationtest.SyncRelayMatrixNode(t, relay)
				received, err := relay.Store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				require.Equal(t, issue.Title, received.Title)
			})
		}
	}
}
