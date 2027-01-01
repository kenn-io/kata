package storetest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation/federationtest"
)

// A bridged spoke keeps Beads import mappings across a hub purge and relay
// checkpoint reset, so the next Beads import reports unchanged instead of
// creating duplicate issues, comments, and links.
func TestRelayPurgeKeepsBeadsImportMappings(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			relay := federationtest.NewRelayMatrixNode(t, backend, "relay-member")
			federationtest.EnrollRelayMatrixReplica(t, root, relay, "beads-project", true)
			federationtest.SyncRelayMatrixNode(t, relay)

			base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
			batch := db.ImportBatchParams{
				ProjectID: relay.Project.ID,
				Source:    "beads",
				Actor:     relay.Account,
				Items: []db.ImportItem{
					{
						ExternalID: "bd-1",
						Title:      "First Beads task",
						Body:       "Original description",
						Author:     relay.Account,
						Status:     "open",
						CreatedAt:  base,
						UpdatedAt:  base,
						Labels:     []string{"sync"},
						Comments: []db.ImportComment{
							{ExternalID: "bd-c-1", Author: relay.Account, Body: "Imported note", CreatedAt: base.Add(time.Minute)},
						},
						Links: []db.ImportLink{
							{Type: "blocks", TargetExternalID: "bd-2"},
						},
					},
					{
						ExternalID: "bd-2",
						Title:      "Second Beads task",
						Author:     relay.Account,
						Status:     "open",
						CreatedAt:  base.Add(2 * time.Minute),
						UpdatedAt:  base.Add(2 * time.Minute),
					},
				},
			}

			first, _, err := relay.Store.ImportBatch(ctx, batch)
			require.NoError(t, err)
			require.Equal(t, 2, first.Created)
			require.Equal(t, 1, first.Comments)
			require.Equal(t, 1, first.Links)
			federationtest.SyncRelayMatrixNode(t, relay)

			// Create and sync an unrelated task on the hub, then purge it so the
			// bridged spoke installs a fresh checkpoint reset.
			rootCtx := db.WithRootAttribution(ctx, root.Signer, root.Account)
			unrelated, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Unrelated hub task", Author: "admin",
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)

			beforeBinding, err := relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
			require.NoError(t, err)
			_, err = root.Store.PurgeIssue(ctx, unrelated.ID, "admin", new("cleanup"))
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)

			afterBinding, err := relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
			require.NoError(t, err)
			require.Greater(t, afterBinding.RelayConfig.ResetEpoch, beforeBinding.RelayConfig.ResetEpoch, "purge must advance the relay reset epoch")
			_, err = relay.Store.IssueByUID(ctx, unrelated.UID, db.IncludeDeletedYes)
			require.ErrorIs(t, err, db.ErrNotFound)

			// Re-running the same Beads import must stay idempotent.
			repeat, _, err := relay.Store.ImportBatch(ctx, batch)
			require.NoError(t, err)
			require.Equal(t, 0, repeat.Created)
			require.Equal(t, 2, repeat.Unchanged)
			require.Equal(t, 0, repeat.Comments)
			require.Equal(t, 0, repeat.Links)
		})
	}
}
