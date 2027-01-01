package storetest

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation/federationtest"
	"go.kenn.io/kata/internal/jsonl"
)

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
