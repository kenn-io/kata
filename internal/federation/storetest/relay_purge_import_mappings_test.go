package storetest

import (
	"strings"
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
				ProjectID:         relay.Project.ID,
				Source:            "beads",
				Actor:             relay.Account,
				SourceOwnsContent: true,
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
					{
						ExternalID: "bd-purged",
						Title:      "Purged Beads task",
						Body:       "secret-body-must-not-linger",
						Author:     relay.Account,
						Status:     "open",
						CreatedAt:  base.Add(3 * time.Minute),
						UpdatedAt:  base.Add(3 * time.Minute),
					},
				},
			}

			first, _, err := relay.Store.ImportBatch(ctx, batch)
			require.NoError(t, err)
			require.Equal(t, 3, first.Created)
			require.Equal(t, 1, first.Comments)
			require.Equal(t, 1, first.Links)
			federationtest.SyncRelayMatrixNode(t, relay)

			// Purge the third imported task on the hub so the bridged spoke installs
			// a fresh checkpoint reset.
			purgedMapping, err := relay.Store.ImportMappingBySource(ctx, relay.Project.ID, "beads", "issue", "bd-purged")
			require.NoError(t, err)
			purgedLocal, err := relay.Store.IssueByID(ctx, *purgedMapping.IssueID)
			require.NoError(t, err)
			purgedOnRoot, err := root.Store.IssueByUID(ctx, purgedLocal.UID, db.IncludeDeletedYes)
			require.NoError(t, err)

			beforeBinding, err := relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
			require.NoError(t, err)
			_, err = root.Store.PurgeIssue(ctx, purgedOnRoot.ID, "admin", new("cleanup"))
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)

			afterBinding, err := relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
			require.NoError(t, err)
			require.Greater(t, afterBinding.RelayConfig.ResetEpoch, beforeBinding.RelayConfig.ResetEpoch, "purge must advance the relay reset epoch")
			_, err = relay.Store.IssueByUID(ctx, purgedLocal.UID, db.IncludeDeletedYes)
			require.ErrorIs(t, err, db.ErrNotFound)

			// Purged issue's source_snapshot must NOT linger in saved mapping metadata.
			for row, err := range relay.Store.ExportMeta(ctx) {
				require.NoError(t, err)
				require.False(t, strings.HasPrefix(row.Key, db.FederationImportMappingMetadataPrefix+relay.Project.UID+"."), "unmatched saved mapping lingered after relay reset: %s", row.Key)
				require.NotEqual(t, db.FederationImportMappingPendingPrefix+relay.Project.UID, row.Key)
				require.NotContains(t, row.Value, "secret-body-must-not-linger")
			}

			// Re-running the Beads import for the two surviving tasks must stay idempotent.
			surviving := batch
			surviving.Items = batch.Items[:2]
			repeat, _, err := relay.Store.ImportBatch(ctx, surviving)
			require.NoError(t, err)
			require.Equal(t, 0, repeat.Created)
			require.Equal(t, 2, repeat.Unchanged)
			require.Equal(t, 0, repeat.Comments)
			require.Equal(t, 0, repeat.Links)
		})
	}
}
